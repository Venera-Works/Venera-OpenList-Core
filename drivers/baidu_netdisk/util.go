package baidu_netdisk

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
)

// do others that not defined in Driver interface

func (d *BaiduNetdisk) refresh(ctx context.Context, generation uint64) error {
	return d.auth.Refresh(d, generation, func() (func(), error) {
		if strings.TrimSpace(d.RefreshToken) == "" {
			return nil, errs.Unauthorized
		}
		online := d.UseOnlineAPI && d.APIAddress != ""
		if (online && !base.ValidRelay(d.APIAddress)) || (!online && (strings.TrimSpace(d.ClientID) == "" || strings.TrimSpace(d.ClientSecret) == "")) {
			return nil, errs.ExchangeNotSent
		}
		if errs.DeferredBaiduRefresh(ctx) {
			return nil, errs.RefreshRequired
		}
		if err := op.BeginExchange(ctx, d); err != nil {
			return nil, err
		}
		var token base.Renewal
		var err error
		if online {
			token, err = base.OnlineRenewContext(ctx, d.APIAddress, "baiduyun_go", d.RefreshToken)
		} else {
			token, err = base.DecodeRenewal(base.TokenRequest().SetContext(ctx).SetQueryParams(map[string]string{
				"grant_type": "refresh_token", "refresh_token": d.RefreshToken,
				"client_id": d.ClientID, "client_secret": d.ClientSecret,
			}).Get("https://openapi.baidu.com/oauth/2.0/token"))
		}
		if errors.Is(err, errs.ExchangeNotSent) {
			return nil, err
		}
		if errors.Is(err, errs.AuthService) || (err == nil && strings.TrimSpace(token.Refresh) == "") {
			return nil, &errs.UnconfirmedRenewal{}
		}
		if err != nil {
			return nil, err
		}
		return func() { d.AccessToken, d.RefreshToken = token.Access, token.Refresh }, nil
	})
}

func (d *BaiduNetdisk) request(url, method string, callback base.ReqCallback, resp any) ([]byte, error) {
	return d.requestContext(context.Background(), url, method, callback, resp)
}

func (d *BaiduNetdisk) requestContext(ctx context.Context, url, method string, callback base.ReqCallback, resp any) ([]byte, error) {
	refreshed := false
	for attempt := 0; ; attempt++ {
		access, generation := d.auth.Token(&d.AccessToken)
		if access == "" {
			if err := d.refresh(ctx, generation); err != nil {
				return nil, err
			}
			refreshed = true
			access, generation = d.auth.Token(&d.AccessToken)
		}
		req := base.APIRequest(method).SetContext(ctx).SetQueryParam("access_token", access)
		if callback != nil {
			callback(req)
		}
		if resp != nil {
			req.SetResult(resp)
		}
		res, err := req.Execute(method, url)
		if res != nil {
			if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
				return nil, failure
			}
		}
		if err != nil {
			return nil, err
		}
		if res.StatusCode() >= 500 || len(res.Body()) == 0 {
			return nil, fmt.Errorf("baidu resource status code: %d", res.StatusCode())
		}
		errno := utils.Json.Get(res.Body(), "errno").ToInt()
		if errno == 0 {
			errno = utils.Json.Get(res.Body(), "error_code").ToInt()
		}
		switch errno {
		case 31034, 20012:
			// Preserve the bounded read retry when no delay was supplied.
			limit := errs.RateLimited(res.Header())
			if limit.RetryAfter != "" || attempt >= 2 || method != http.MethodGet {
				return nil, limit
			}
		case 20017:
			err := d.auth.Refresh(d, generation, func() (func(), error) { return nil, errs.InvalidGrant })
			if err == nil && !refreshed && method == http.MethodGet {
				refreshed = true
				continue
			}
			if err == nil {
				err = errs.Unauthorized
			}
			return nil, err
		case -6:
			return nil, errs.PermissionDenied
		case 111, 20016:
			if refreshed {
				return nil, errs.Unauthorized
			}
			if err := d.refresh(ctx, generation); err != nil {
				return nil, err
			}
			if method != http.MethodGet {
				return nil, errs.Unauthorized
			}
			refreshed = true
			continue
		case 0:
			if res.IsError() {
				return nil, fmt.Errorf("status code: %d", res.StatusCode())
			}
			return res.Body(), nil
		case 31023:
			if d.DownloadAPI == "crack_video" {
				return res.Body(), nil
			}
		}
		if attempt >= 2 || method != http.MethodGet {
			return nil, fmt.Errorf("baidu errno: %d", errno)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second << attempt):
		}
	}
}

func (d *BaiduNetdisk) get(path string, params map[string]string, resp any) ([]byte, error) {
	return d.getContext(context.Background(), path, params, resp)
}
func (d *BaiduNetdisk) getContext(ctx context.Context, path string, params map[string]string, resp any) ([]byte, error) {
	return d.requestContext(ctx, "https://pan.baidu.com/rest/2.0"+path, http.MethodGet, func(req *resty.Request) { req.SetQueryParams(params) }, resp)
}

func (d *BaiduNetdisk) postForm(pathname string, params map[string]string, form map[string]string, resp interface{}) ([]byte, error) {
	return d.request("https://pan.baidu.com/rest/2.0"+pathname, http.MethodPost, func(req *resty.Request) {
		req.SetQueryParams(params)
		req.SetFormData(form)
	}, resp)
}

func (d *BaiduNetdisk) getFiles(ctx context.Context, dir string) ([]File, error) {
	start := 0
	limit := 1000
	params := map[string]string{
		"method": "list",
		"dir":    dir,
		"web":    "web",
	}
	if d.OrderBy != "" {
		params["order"] = d.OrderBy
		if d.OrderDirection == "desc" {
			params["desc"] = "1"
		}
	}
	res := make([]File, 0)
	for {
		params["start"] = strconv.Itoa(start)
		params["limit"] = strconv.Itoa(limit)
		var resp ListResp
		_, err := d.getContext(ctx, "/xpan/file", params, &resp)
		if err != nil {
			return nil, err
		}
		if len(resp.List) == 0 {
			break
		}

		if d.OnlyListVideoFile {
			for _, file := range resp.List {
				if file.Isdir == 1 || file.Category == 1 {
					res = append(res, file)
				}
			}
		} else {
			res = append(res, resp.List...)
		}

		if len(resp.List) < limit {
			break
		}
		start += limit
	}
	return res, nil
}

func (d *BaiduNetdisk) linkOfficial(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	var resp DownloadResp
	params := map[string]string{
		"method": "filemetas",
		"fsids":  fmt.Sprintf("[%s]", file.GetID()),
		"dlink":  "1",
	}
	_, err := d.getContext(ctx, "/xpan/multimedia", params, &resp)
	if err != nil {
		return nil, err
	}
	if len(resp.List) == 0 {
		return nil, errs.AuthService
	}
	u := fmt.Sprintf("%s&access_token=%s", resp.List[0].Dlink, d.auth.Access(&d.AccessToken))
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetHeader("User-Agent", "pan.baidu.com").Head(u)
	if err != nil {
		return nil, err
	}
	if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
		return nil, failure
	}
	u = res.Header().Get("location")
	if u == "" {
		return nil, fmt.Errorf("baidu download status code: %d", res.StatusCode())
	}

	exp := time.Hour
	return &model.Link{
		URL: u,
		Header: http.Header{
			"User-Agent": []string{"pan.baidu.com"},
		},
		Expiration: &exp,
	}, nil
}

func (d *BaiduNetdisk) linkCrack(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	var resp DownloadResp2
	param := map[string]string{
		"target": fmt.Sprintf("[\"%s\"]", file.GetPath()),
		"dlink":  "1",
		"web":    "5",
		"origin": "dlna",
	}
	_, err := d.requestContext(ctx, "https://pan.baidu.com/api/filemetas", http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(param)
	}, &resp)
	if err != nil {
		return nil, err
	}

	if len(resp.Info) == 0 {
		return nil, errs.AuthService
	}
	return &model.Link{
		URL: resp.Info[0].Dlink,
		Header: http.Header{
			"User-Agent": []string{d.CustomCrackUA},
		},
	}, nil
}

func (d *BaiduNetdisk) linkCrackVideo(ctx context.Context, file model.Obj, _ model.LinkArgs) (*model.Link, error) {
	param := map[string]string{
		"type":       "VideoURL",
		"path":       file.GetPath(),
		"fs_id":      file.GetID(),
		"devuid":     "0%1",
		"clienttype": "1",
		"channel":    "android_15_25010PN30C_bd-netdisk_1523a",
		"nom3u8":     "1",
		"dlink":      "1",
		"media":      "1",
		"origin":     "dlna",
	}
	resp, err := d.requestContext(ctx, "https://pan.baidu.com/api/mediainfo", http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(param)
	}, nil)
	if err != nil {
		return nil, err
	}

	return &model.Link{
		URL: utils.Json.Get(resp, "info", "dlink").ToString(),
		Header: http.Header{
			"User-Agent": []string{d.CustomCrackUA},
		},
	}, nil
}

func (d *BaiduNetdisk) manage(opera string, filelist any) ([]byte, error) {
	params := map[string]string{
		"method": "filemanager",
		"opera":  opera,
	}
	marshal, _ := utils.Json.MarshalToString(filelist)
	return d.postForm("/xpan/file", params, map[string]string{
		"async":    "0",
		"filelist": marshal,
		"ondup":    "fail",
	}, nil)
}

func (d *BaiduNetdisk) create(path string, size int64, isdir int, uploadid, block_list string, resp any, mtime, ctime int64) ([]byte, error) {
	params := map[string]string{
		"method": "create",
	}
	form := map[string]string{
		"path":  path,
		"size":  strconv.FormatInt(size, 10),
		"isdir": strconv.Itoa(isdir),
		"rtype": "3",
	}
	if mtime != 0 && ctime != 0 {
		joinTime(form, ctime, mtime)
	}

	if uploadid != "" {
		form["uploadid"] = uploadid
	}
	if block_list != "" {
		form["block_list"] = block_list
	}
	return d.postForm("/xpan/file", params, form, resp)
}

func joinTime(form map[string]string, ctime, mtime int64) {
	form["local_mtime"] = strconv.FormatInt(mtime, 10)
	form["local_ctime"] = strconv.FormatInt(ctime, 10)
}

const (
	DefaultSliceSize int64 = 4 * utils.MB
	VipSliceSize     int64 = 16 * utils.MB
	SVipSliceSize    int64 = 32 * utils.MB

	MaxSliceNum       = 2048 // 文档写的是 1024/没写 ，但实际测试是 2048
	SliceStep   int64 = 1 * utils.MB
)

func (d *BaiduNetdisk) getSliceSize(filesize int64) int64 {
	// 非会员固定为 4MB
	if d.vipType == 0 {
		if d.CustomUploadPartSize != 0 {
			log.Warnf("[baidu_netdisk] CustomUploadPartSize is not supported for non-vip user, use DefaultSliceSize")
		}
		if filesize > MaxSliceNum*DefaultSliceSize {
			log.Warnf("[baidu_netdisk] File size(%d) is too large, may cause upload failure", filesize)
		}

		return DefaultSliceSize
	}

	if d.CustomUploadPartSize != 0 {
		if d.CustomUploadPartSize < DefaultSliceSize {
			log.Warnf("[baidu_netdisk] CustomUploadPartSize(%d) is less than DefaultSliceSize(%d), use DefaultSliceSize", d.CustomUploadPartSize, DefaultSliceSize)
			return DefaultSliceSize
		}

		if d.vipType == 1 && d.CustomUploadPartSize > VipSliceSize {
			log.Warnf("[baidu_netdisk] CustomUploadPartSize(%d) is greater than VipSliceSize(%d), use VipSliceSize", d.CustomUploadPartSize, VipSliceSize)
			return VipSliceSize
		}

		if d.vipType == 2 && d.CustomUploadPartSize > SVipSliceSize {
			log.Warnf("[baidu_netdisk] CustomUploadPartSize(%d) is greater than SVipSliceSize(%d), use SVipSliceSize", d.CustomUploadPartSize, SVipSliceSize)
			return SVipSliceSize
		}

		return d.CustomUploadPartSize
	}

	maxSliceSize := DefaultSliceSize

	switch d.vipType {
	case 1:
		maxSliceSize = VipSliceSize
	case 2:
		maxSliceSize = SVipSliceSize
	}

	// upload on low bandwidth
	if d.LowBandwithUploadMode {
		size := DefaultSliceSize

		for size <= maxSliceSize {
			if filesize <= MaxSliceNum*size {
				return size
			}

			size += SliceStep
		}
	}

	if filesize > MaxSliceNum*maxSliceSize {
		log.Warnf("[baidu_netdisk] File size(%d) is too large, may cause upload failure", filesize)
	}

	return maxSliceSize
}

func (d *BaiduNetdisk) quota(ctx context.Context) (model.DiskUsage, error) {
	var resp QuotaResp
	_, err := d.requestContext(ctx, "https://pan.baidu.com/api/quota", http.MethodGet, func(req *resty.Request) {
		req.SetContext(ctx)
	}, &resp)
	if err != nil {
		return model.DiskUsage{}, err
	}
	return model.DiskUsage{TotalSpace: resp.Total, UsedSpace: resp.Used}, nil
}

// getUploadUrl 从开放平台获取上传域名/地址，并发请求会被合并，结果会在 uploadid 生命周期内复用。
// 如果获取失败，则返回 Upload API设置项。
func (d *BaiduNetdisk) getUploadUrl(path, uploadID string) (string, error) {
	if !d.UseDynamicUploadAPI || uploadID == "" {
		return d.UploadAPI, nil
	}
	url, err := d.requestForUploadUrl(path, uploadID)
	if errs.AuthCode(err) != "" || errors.Is(err, errs.PermissionDenied) {
		return "", err
	}
	if err != nil {
		return d.UploadAPI, nil
	}
	return url, nil
}

// requestForUploadUrl 请求获取上传地址。
// 实测此接口不需要认证，传method和upload_version就行，不过还是按文档规范调用。
// https://pan.baidu.com/union/doc/Mlvw5hfnr
func (d *BaiduNetdisk) requestForUploadUrl(path, uploadId string) (string, error) {
	params := map[string]string{
		"method":         "locateupload",
		"appid":          "250528",
		"path":           path,
		"uploadid":       uploadId,
		"upload_version": "2.0",
	}
	apiUrl := "https://d.pcs.baidu.com/rest/2.0/pcs/file"
	var resp UploadServerResp
	_, err := d.request(apiUrl, http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(params)
	}, &resp)
	if err != nil {
		return "", err
	}
	// 应该是https开头的一个地址
	var uploadUrl string
	if len(resp.Servers) > 0 {
		uploadUrl = resp.Servers[0].Server
	} else if len(resp.BakServers) > 0 {
		uploadUrl = resp.BakServers[0].Server
	}
	if uploadUrl == "" {
		return "", errors.New("upload URL is empty")
	}
	return uploadUrl, nil
}

// func encodeURIComponent(str string) string {
// 	r := url.QueryEscape(str)
// 	r = strings.ReplaceAll(r, "+", "%20")
// 	return r
// }

func DecryptMd5(encryptMd5 string) string {
	if _, err := hex.DecodeString(encryptMd5); err == nil {
		return encryptMd5
	}

	var out strings.Builder
	out.Grow(len(encryptMd5))
	for i, n := 0, int64(0); i < len(encryptMd5); i++ {
		if i == 9 {
			n = int64(unicode.ToLower(rune(encryptMd5[i])) - 'g')
		} else {
			n, _ = strconv.ParseInt(encryptMd5[i:i+1], 16, 64)
		}
		out.WriteString(strconv.FormatInt(n^int64(15&i), 16))
	}

	encryptMd5 = out.String()
	return encryptMd5[8:16] + encryptMd5[:8] + encryptMd5[24:32] + encryptMd5[16:24]
}

func EncryptMd5(originalMd5 string) string {
	reversed := originalMd5[8:16] + originalMd5[:8] + originalMd5[24:32] + originalMd5[16:24]

	var out strings.Builder
	out.Grow(len(reversed))
	for i, n := 0, int64(0); i < len(reversed); i++ {
		n, _ = strconv.ParseInt(reversed[i:i+1], 16, 64)
		n ^= int64(15 & i)
		if i == 9 {
			out.WriteRune(rune(n) + 'g')
		} else {
			out.WriteString(strconv.FormatInt(n, 16))
		}
	}
	return out.String()
}
