package _115_open

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"golang.org/x/time/rate"
)

type Open115 struct {
	model.Storage
	Addition
	auth       op.AuthGate
	limiter    *rate.Limiter
	parentPath string
}

// embedded115Transport follows base.HttpClient so proxy updates apply to the
// SDK client without changing its redirect or header behavior.
type embedded115Transport struct{}

func (embedded115Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport := http.DefaultTransport
	if client := base.HttpClient; client != nil && client.Transport != nil {
		transport = client.Transport
	}
	response, err := transport.RoundTrip(request)
	if err == nil && response.StatusCode == http.StatusTooManyRequests {
		defer response.Body.Close()
		return nil, &errs.RateLimitError{RetryAfter: errs.SafeRetryAfter(response.Header.Get("Retry-After"))}
	}
	return response, err
}
func (d *Open115) Config() driver.Config {
	return config
}

func (d *Open115) GetAddition() driver.Additional {
	return &d.Addition
}

// SDK v0.2.6 mutates both tokens before calling its callback. Give each
// call its own client and intercept the exchange before it hits the wire.
func (d *Open115) client() *sdk.Client      { return d.newClient(false) }
func (d *Open115) writeClient() *sdk.Client { return d.newClient(true) }
func (d *Open115) newClient(write bool) *sdk.Client {
	var access, refresh string
	gen := d.auth.Snapshot(func() { access, refresh = d.AccessToken, d.RefreshToken })
	var transport http.RoundTripper = http.DefaultTransport
	if conf.Embedded {
		transport = embedded115Transport{}
	}
	client := &http.Client{Transport: &grantTransport{d: d, generation: gen, transport: transport, write: write}, Timeout: base.DefaultTimeout}
	if write {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return sdk.New(sdk.WithAccessToken(access), sdk.WithRefreshToken(refresh)).SetHttpClient(client)
}

type grantTransport struct {
	write      bool
	d          *Open115
	generation uint64
	transport  http.RoundTripper
}

// 刷新响应在 Resty 解压前被截获。原文和解压结果都要完整读取，不能把截断的前缀当作令牌。
func readRefreshBody(res *http.Response) ([]byte, error) {
	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, errs.RefreshUncertain
	}
	src := bytes.NewReader(body)
	var decoder io.ReadCloser
	encoding := strings.Join(res.Header.Values("Content-Encoding"), ",")
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return body, nil
	case "gzip":
		decoder, err = gzip.NewReader(src)
	case "deflate":
		decoder, err = zlib.NewReader(src)
		if errors.Is(err, zlib.ErrHeader) {
			// 兼容未带 zlib 头的原始 DEFLATE 流。
			src.Reset(body)
			decoder, err = flate.NewReader(src), nil
		}
	default:
		return nil, errs.RefreshUncertain
	}
	if err != nil {
		return nil, errs.RefreshUncertain
	}
	defer decoder.Close()
	body, err = io.ReadAll(io.LimitReader(decoder, limit+1))
	if err != nil || len(body) > limit || src.Len() != 0 {
		return nil, errs.RefreshUncertain
	}
	return body, nil
}

func (t *grantTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host+req.URL.Path != sdk.ApiRefreshToken {
		res, err := t.transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if failure := errs.ResourceStatus(res.StatusCode, res.Header); failure != nil {
			_ = res.Body.Close()
			return nil, failure
		}
		// The SDK drops the headers on a business-code failure. Only inspect
		// a bounded prefix when a server actually supplied a cooldown.
		if errs.SafeRetryAfter(res.Header.Get("Retry-After")) != "" {
			prefix, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
			if err != nil {
				_ = res.Body.Close()
				return nil, err
			}
			var reply sdk.Error
			if json.Unmarshal(prefix, &reply) == nil && reply.Code != 0 && errs.ResourceLimit(int(reply.Code), reply.Message) {
				_ = res.Body.Close()
				return nil, errs.RateLimited(res.Header)
			}
			res.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(prefix), res.Body), res.Body}
		}
		return res, nil
	}
	sent := false
	defer func() {
		if !sent && req.Body != nil {
			_ = req.Body.Close()
		}
	}()
	d := t.d
	err := d.auth.Refresh(d, t.generation, func() (func(), error) {
		if strings.TrimSpace(d.RefreshToken) == "" {
			return nil, errs.Unauthorized
		}
		if err := op.BeginExchange(req.Context(), d); err != nil {
			return nil, err
		}
		refreshReq := req.Clone(req.Context())
		refreshReq.Header.Set("Accept-Encoding", "identity")
		sent = true
		res, err := t.transport.RoundTrip(refreshReq)
		if err != nil {
			var limit *errs.RateLimitError
			if errors.As(err, &limit) {
				return nil, limit
			}
			return nil, base.ExchangeError(err)
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusTooManyRequests {
			return nil, errs.RateLimited(res.Header)
		}
		body, err := readRefreshBody(res)
		if err != nil {
			return nil, err
		}
		if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
			return nil, errs.RefreshUncertain
		}
		if err = base.TokenError(res.StatusCode, res.Header, body); err != nil {
			if errors.Is(err, errs.AuthService) && (res.StatusCode >= 500 || !json.Valid(body)) {
				return nil, errs.RefreshUncertain
			}
			return nil, err
		}
		var reply sdk.AuthResp[sdk.RefreshTokenResp]
		if json.Unmarshal(body, &reply) != nil {
			return nil, errs.RefreshUncertain
		}
		if reply.Code != 0 || reply.Errno != 0 {
			return nil, errs.AuthService
		}
		apply, err := d.applyTokens(reply.Data)
		if err != nil {
			return nil, errs.RefreshUncertain
		}
		return apply, nil
	})
	if err != nil {
		return nil, err
	}
	// SDK v0.2.6 retries the original call if and only if RefreshToken
	// succeeds. The new pair is already committed. Do not let it reissue
	// a mutation, including creation of an upload session.
	if t.write {
		return nil, errs.Unauthorized
	}
	var token sdk.RefreshTokenResp
	d.auth.Snapshot(func() { token.AccessToken, token.RefreshToken = d.AccessToken, d.RefreshToken })
	body, err := json.Marshal(sdk.AuthResp[sdk.RefreshTokenResp]{Data: token})
	if err != nil {
		return nil, errs.AuthService
	}
	return &http.Response{StatusCode: http.StatusOK, Request: req,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(bytes.NewReader(body))}, nil
}

func (d *Open115) applyTokens(token sdk.RefreshTokenResp) (func(), error) {
	if strings.TrimSpace(token.AccessToken) == "" {
		token.AccessToken = ""
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		token.RefreshToken = ""
	}
	if token.AccessToken == "" && token.RefreshToken == "" {
		return nil, errs.AuthService
	}
	return func() {
		if token.AccessToken != "" {
			d.AccessToken = token.AccessToken
		}
		if token.RefreshToken != "" {
			d.RefreshToken = token.RefreshToken
		}
	}, nil
}

func (d *Open115) Init(ctx context.Context) error {
	if d.Addition.AccessToken == "" && d.Addition.RefreshToken == "" {
		return errors.New("access token or refresh token is required")
	}
	if d.Addition.AccessToken == "" {
		// 仅配置 refresh token 时先刷新，避免 SDK 先发送未认证请求。
		if _, err := d.client().RefreshToken(ctx); err != nil {
			return err
		}
		if d.AccessToken == "" {
			return errs.AuthService
		}
	}
	_, err := d.client().UserInfo(ctx)
	if err != nil {
		return err
	}
	if d.Addition.LimitRate > 0 {
		d.limiter = rate.NewLimiter(rate.Limit(d.Addition.LimitRate), 1)
	}
	if d.PageSize <= 0 {
		d.PageSize = 200
	} else if d.PageSize > 1150 {
		d.PageSize = 1150
	}

	// add parent path
	d.parentPath = "/"
	if d.GetRootId() != d.Config().DefaultRoot {
		folderInfo, err := d.client().GetFolderInfo(ctx, d.GetRootId())
		if err != nil {
			return err
		}

		if folderInfo.FileID != d.Config().DefaultRoot {
			d.parentPath = stdpath.Join(d.parentPath, folderInfo.FileName)
		}

		parentPaths := folderInfo.Paths
		slices.Reverse(parentPaths)
		for _, parentPathInfo := range parentPaths {
			if parentPathInfo.FileID == d.Config().DefaultRoot {
				d.parentPath = stdpath.Join("/", d.parentPath)
			} else {
				d.parentPath = stdpath.Join("/", parentPathInfo.FileName, d.parentPath)
			}
		}
	}
	return nil
}

func (d *Open115) WaitLimit(ctx context.Context) error {
	if d.limiter != nil {
		return d.limiter.Wait(ctx)
	}
	return nil
}

func (d *Open115) Drop(ctx context.Context) error {
	return nil
}

func (d *Open115) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	return d.listFiles(ctx, dir, false)
}

func (d *Open115) ListForOrganization(ctx context.Context, dir model.Obj) ([]model.Obj, error) {
	return d.listFiles(ctx, dir, true)
}

func (d *Open115) listFiles(ctx context.Context, dir model.Obj, organizing bool) ([]model.Obj, error) {
	var res []model.Obj
	pageSize := int64(d.PageSize)
	offset := int64(0)
	var total int64
	for {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		req := &sdk.GetFilesReq{
			CID:     dir.GetID(),
			Limit:   pageSize,
			Offset:  offset,
			ASC:     d.Addition.OrderDirection == "asc",
			O:       d.Addition.OrderBy,
			ShowDir: true,
		}
		if organizing {
			req.Cur = 1
		}
		resp, err := d.client().GetFiles(ctx, req)
		if err != nil {
			return nil, err
		}
		if offset == 0 {
			total = resp.Count
		}
		// 服务端可能限制单页大小，按实际返回数翻页，拒绝把不完整列表当成无冲突。
		if organizing && (resp.Data == nil || resp.Offset != offset || resp.Count != total ||
			offset+int64(len(resp.Data)) > total) || (len(resp.Data) == 0 && offset < resp.Count) {
			return nil, errors.New("invalid 115 file-list page")
		}
		res = append(res, utils.MustSliceConvert(resp.Data, func(src sdk.GetFilesResp_File) model.Obj {
			obj := Obj(src)
			return &obj
		})...)
		offset += int64(len(resp.Data))
		if offset >= resp.Count {
			break
		}
	}
	return res, nil
}

func (d *Open115) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	var ua string
	if args.Header != nil {
		ua = args.Header.Get("User-Agent")
	}
	if ua == "" {
		ua = base.UserAgent
	}
	obj, ok := file.(*Obj)
	if !ok {
		return nil, fmt.Errorf("can't convert obj")
	}
	pc := obj.Pc
	resp, err := d.client().DownURL(ctx, pc, ua)
	if err != nil {
		return nil, err
	}
	u, ok := resp[obj.GetID()]
	if !ok {
		return nil, fmt.Errorf("can't get link")
	}
	return &model.Link{
		URL: u.URL.URL,
		Header: http.Header{
			"User-Agent": []string{ua},
		},
	}, nil
}

func (d *Open115) Get(ctx context.Context, path string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	path = stdpath.Join(d.parentPath, path)
	resp, err := d.client().GetFolderInfoByPath(ctx, path)
	if err != nil {
		if errors.Is(err, sdk.ErrObjectNotFound) {
			return d.getFromParent(ctx, path, "")
		}
		return nil, err
	}
	obj := &Obj{
		Fid:  resp.FileID,
		Fn:   resp.FileName,
		Fc:   resp.FileCategory,
		Sha1: resp.Sha1,
		Pc:   resp.PickCode,
		FS:   resp.SizeByte,
		Upt:  parseTime(resp.UTime),
		UpPt: parseTime(resp.PTime),
	}
	if !obj.IsDir() && obj.ModTime().Unix() <= 0 {
		return d.getFromParent(ctx, path, obj.GetID())
	}
	return obj, nil
}

func (d *Open115) getFromParent(ctx context.Context, path, id string) (model.Obj, error) {
	path = stdpath.Clean(path)
	parent, name := stdpath.Split(path)
	parent = stdpath.Clean(parent)
	parentID := d.GetRootId()
	if stdpath.Clean(parent) != stdpath.Clean(d.parentPath) {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		parentInfo, err := d.client().GetFolderInfoByPath(ctx, parent)
		if err != nil {
			if !errors.Is(err, sdk.ErrObjectNotFound) {
				return nil, err
			}
			parentObj, err := d.getFromParent(ctx, parent, "")
			if err != nil {
				return nil, err
			}
			parentID = parentObj.GetID()
		} else {
			parentID = parentInfo.FileID
		}
	}
	files, err := d.List(ctx, &Obj{Fid: parentID, Fc: "0"}, model.ListArgs{})
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if (id != "" && file.GetID() == id) || (id == "" && file.GetName() == name) {
			return file, nil
		}
	}
	return nil, errs.ObjectNotFound
}

func (d *Open115) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	resp, err := d.writeClient().Mkdir(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, err
	}
	return &Obj{
		Fid:  resp.FileID,
		Pid:  parentDir.GetID(),
		Fn:   dirName,
		Fc:   "0",
		Upt:  time.Now().Unix(),
		Uet:  time.Now().Unix(),
		UpPt: time.Now().Unix(),
	}, nil
}

func (d *Open115) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.writeClient().Move(ctx, &sdk.MoveReq{
		FileIDs: srcObj.GetID(),
		ToCid:   dstDir.GetID(),
	})
	return err
}

func (d *Open115) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	_, err := d.writeClient().UpdateFile(ctx, &sdk.UpdateFileReq{
		FileID:   srcObj.GetID(),
		FileName: newName,
	})
	if err != nil {
		return nil, err
	}
	obj, ok := srcObj.(*Obj)
	if ok {
		obj.Fn = newName
		return srcObj, nil
	}
	return nil, nil
}

func (d *Open115) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.writeClient().Copy(ctx, &sdk.CopyReq{
		PID:     dstDir.GetID(),
		FileID:  srcObj.GetID(),
		NoDupli: "1",
	})
	return err
}

func (d *Open115) Remove(ctx context.Context, obj model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_obj, ok := obj.(*Obj)
	if !ok {
		return fmt.Errorf("can't convert obj")
	}
	_, err := d.writeClient().DelFile(ctx, &sdk.DelFileReq{
		FileIDs:  _obj.GetID(),
		ParentID: _obj.Pid,
	})
	if err != nil {
		return err
	}
	return nil
}

func (d *Open115) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	err := d.WaitLimit(ctx)
	if err != nil {
		return err
	}
	sha1 := file.GetHash().GetHash(utils.SHA1)
	if len(sha1) != utils.SHA1.Width {
		_, sha1, err = stream.CacheFullAndHash(file, &up, utils.SHA1)
		if err != nil {
			return err
		}
	}
	const PreHashSize int64 = 128 * utils.KB
	hashSize := PreHashSize
	if file.GetSize() < PreHashSize {
		hashSize = file.GetSize()
	}
	reader, err := file.RangeRead(http_range.Range{Start: 0, Length: hashSize})
	if err != nil {
		return err
	}
	sha1128k, err := utils.HashReader(utils.SHA1, reader)
	if err != nil {
		return err
	}
	// 1. Init
	resp, err := d.writeClient().UploadInit(ctx, &sdk.UploadInitReq{
		FileName: file.GetName(),
		FileSize: file.GetSize(),
		Target:   dstDir.GetID(),
		FileID:   strings.ToUpper(sha1),
		PreID:    strings.ToUpper(sha1128k),
	})
	if err != nil {
		return err
	}
	if resp.Status == 2 {
		up(100)
		return nil
	}
	// 2. two way verify
	if utils.SliceContains([]int{6, 7, 8}, resp.Status) {
		signCheck := strings.Split(resp.SignCheck, "-") //"sign_check": "2392148-2392298" 取2392148-2392298之间的内容(包含2392148、2392298)的sha1
		start, err := strconv.ParseInt(signCheck[0], 10, 64)
		if err != nil {
			return err
		}
		end, err := strconv.ParseInt(signCheck[1], 10, 64)
		if err != nil {
			return err
		}
		reader, err = file.RangeRead(http_range.Range{Start: start, Length: end - start + 1})
		if err != nil {
			return err
		}
		signVal, err := utils.HashReader(utils.SHA1, reader)
		if err != nil {
			return err
		}
		resp, err = d.writeClient().UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
			SignKey:  resp.SignKey,
			SignVal:  strings.ToUpper(signVal),
		})
		if err != nil {
			return err
		}
		if resp.Status == 2 {
			up(100)
			return nil
		}
	}
	// 3. get upload token
	tokenResp, err := d.client().UploadGetToken(ctx)
	if err != nil {
		return err
	}
	// 4. upload
	err = d.multpartUpload(ctx, file, up, tokenResp, resp)
	if err != nil {
		return err
	}
	return nil
}

func (d *Open115) OfflineDownload(ctx context.Context, uris []string, dstDir model.Obj) ([]string, error) {
	return d.writeClient().AddOfflineTaskURIs(ctx, uris, dstDir.GetID())
}

func (d *Open115) DeleteOfflineTask(ctx context.Context, infoHash string, deleteFiles bool) error {
	return d.writeClient().DeleteOfflineTask(ctx, infoHash, deleteFiles)
}

func (d *Open115) OfflineList(ctx context.Context) (*sdk.OfflineTaskListResp, error) {
	resp, err := d.client().OfflineTaskList(ctx, 1)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (d *Open115) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	userInfo, err := d.client().UserInfo(ctx)
	if err != nil {
		return nil, err
	}
	total, err := ParseInt64(userInfo.RtSpaceInfo.AllTotal.Size)
	if err != nil {
		return nil, err
	}
	used, err := ParseInt64(userInfo.RtSpaceInfo.AllUse.Size)
	if err != nil {
		return nil, err
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  used,
		},
	}, nil
}

// func (d *Open115) GetArchiveMeta(ctx context.Context, obj model.Obj, args model.ArchiveArgs) (model.ArchiveMeta, error) {
// 	// TODO get archive file meta-info, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ListArchive(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) ([]model.Obj, error) {
// 	// TODO list args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) Extract(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) (*model.Link, error) {
// 	// TODO return link of file args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ArchiveDecompress(ctx context.Context, srcObj, dstDir model.Obj, args model.ArchiveDecompressArgs) ([]model.Obj, error) {
// 	// TODO extract args.InnerPath path in the archive srcObj to the dstDir location, optional
// 	// a folder with the same name as the archive file needs to be created to store the extracted results if args.PutIntoNewDir
// 	// return errs.NotImplement to use an internal archive tool
// 	return nil, errs.NotImplement
// }

//func (d *Template) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
//	return nil, errs.NotSupport
//}

var _ driver.Driver = (*Open115)(nil)
