package quark

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/cookie"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
)

type quarkAPI struct {
	*QuarkOrUC
	client *resty.Client
	oss    *http.Client
	// 仅整理流程使用独立的请求上下文、单次写入客户端和严格业务回执。
	organization context.Context
}

func (d *QuarkOrUC) api() quarkAPI {
	return quarkAPI{QuarkOrUC: d, client: base.RestyClient, oss: base.HttpClient}
}

func (d *QuarkOrUC) request(pathname string, method string, callback base.ReqCallback, resp interface{}) ([]byte, error) {
	return d.api().request(pathname, method, callback, resp)
}

func (d quarkAPI) request(pathname string, method string, callback base.ReqCallback, resp interface{}) ([]byte, error) {
	u := d.conf.api + pathname
	current, gen := d.auth.Token(&d.Cookie)
	req := d.client.R()
	if d.organization != nil {
		if err := d.organization.Err(); err != nil {
			return nil, err
		}
		if d.config.Name != "Quark" {
			return nil, errs.NotSupport
		}
		req.SetContext(d.organization).ForceContentType("application/json")
	}
	req.SetHeaders(map[string]string{
		"Cookie":  current,
		"Accept":  "application/json, text/plain, */*",
		"Referer": d.conf.referer,
	})
	req.SetQueryParam("pr", d.conf.pr)
	req.SetQueryParam("fr", "pc")
	if callback != nil {
		callback(req)
	}
	if resp != nil {
		req.SetResult(resp)
	}
	var e Resp
	req.SetError(&e)
	res, err := req.Execute(method, u)
	if res != nil {
		if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
			return nil, failure
		}
	}
	if err != nil {
		return nil, err
	}
	next := current
	if c := cookie.GetCookie(res.Cookies(), "__puus"); c != nil && c.Value != "" {
		next = cookie.SetStr(next, "__puus", c.Value)
	}
	if d.UseTransCodingAddress && d.config.Name == "Quark" {
		if c := cookie.GetCookie(res.Cookies(), "__pus"); c != nil && c.Value != "" {
			next = cookie.SetStr(next, "__pus", c.Value)
		}
	}
	if next != current {
		if err := d.auth.Refresh(d.QuarkOrUC, gen, func() (func(), error) { return func() { d.Cookie = next }, nil }); err != nil {
			return nil, err
		}
	}
	if res.IsSuccess() {
		// Look for a limit in a successful HTTP envelope without changing
		// the driver's handling of other business responses.
		code := utils.Json.Get(res.Body(), "code").ToInt()
		status := utils.Json.Get(res.Body(), "status").ToInt()
		if status == 429 || ((code != 0 || status >= 400) && errs.ResourceLimit(code, utils.Json.Get(res.Body(), "message").ToString())) {
			return nil, errs.RateLimited(res.Header())
		}
	}
	if e.Status == 429 || errs.ResourceLimit(e.Code, e.Message) {
		return nil, errs.RateLimited(res.Header())
	}
	if e.Status >= 400 || e.Code != 0 {
		return nil, errors.New(e.Message)
	}
	if d.organization != nil {
		if !res.IsSuccess() {
			return nil, fmt.Errorf("quark: HTTP %d", res.StatusCode())
		}
		if err := checkOrganizationResponse(res.Body()); err != nil {
			return nil, err
		}
		if auth, ok := resp.(*UpAuthResp); ok && auth.Data.AuthKey == "" {
			return nil, errors.New("quark: missing upload authorization")
		}
	}
	return res.Body(), nil
}

func (d *QuarkOrUC) GetFiles(parent string) ([]model.Obj, error) {
	files := make([]model.Obj, 0)
	page := 1
	size := 100
	query := map[string]string{
		"pdir_fid":             parent,
		"_size":                strconv.Itoa(size),
		"_fetch_total":         "1",
		"fetch_all_file":       "1",
		"fetch_risk_file_name": "1",
	}
	if d.OrderBy != "none" {
		query["_sort"] = "file_type:asc," + d.OrderBy + ":" + d.OrderDirection
	}
	for {
		query["_page"] = strconv.Itoa(page)
		var resp SortResp
		_, err := d.request("/file/sort", http.MethodGet, func(req *resty.Request) {
			req.SetQueryParams(query)
		}, &resp)
		if err != nil {
			return nil, err
		}
		for _, file := range resp.Data.List {
			file.FileName = html.UnescapeString(file.FileName)
			if d.OnlyListVideoFile {
				// 开启后 只列出视频文件和文件夹
				if file.IsDir() || file.Category == 1 {
					files = append(files, &file)
				}
			} else {
				files = append(files, &file)
			}
		}

		if page*size >= resp.Metadata.Total {
			break
		}
		page++
	}

	return files, nil
}

func (d *QuarkOrUC) getDownloadLink(file model.Obj) (*model.Link, error) {
	data := base.Json{
		"fids": []string{file.GetID()},
	}
	var resp DownResp
	ua := d.conf.ua
	_, err := d.request("/file/download", http.MethodPost, func(req *resty.Request) {
		req.SetHeader("User-Agent", ua).
			SetBody(data)
	}, &resp)
	if err != nil {
		return nil, err
	}

	return &model.Link{
		URL: resp.Data[0].DownloadUrl,
		Header: http.Header{
			"Cookie":     []string{d.auth.Access(&d.Cookie)},
			"Referer":    []string{d.conf.referer},
			"User-Agent": []string{ua},
		},
		Concurrency: 3,
		PartSize:    10 * utils.MB,
	}, nil
}

func (d *QuarkOrUC) getTranscodingLink(file model.Obj) (*model.Link, error) {
	data := base.Json{
		"fid":         file.GetID(),
		"resolutions": "low,normal,high,super,2k,4k",
		"supports":    "fmp4_av,m3u8,dolby_vision",
	}
	var resp TranscodingResp
	ua := d.conf.ua

	_, err := d.request("/file/v2/play/project", http.MethodPost, func(req *resty.Request) {
		req.SetHeader("User-Agent", ua).
			SetBody(data)
	}, &resp)
	if err != nil {
		return nil, err
	}

	for _, info := range resp.Data.VideoList {
		if info.VideoInfo.URL != "" {
			return &model.Link{
				URL:           info.VideoInfo.URL,
				ContentLength: info.VideoInfo.Size,
				Concurrency:   3,
				PartSize:      10 * utils.MB,
			}, nil
		}
	}

	return nil, errors.New("no link found")
}

func (d quarkAPI) upPre(name, mimeType string, size int64, parentId string) (UpPreResp, error) {
	now := time.Now()
	data := base.Json{
		"ccp_hash_update": true,
		"dir_name":        "",
		"file_name":       name,
		"format_type":     mimeType,
		"l_created_at":    now.UnixMilli(),
		"l_updated_at":    now.UnixMilli(),
		"pdir_fid":        parentId,
		"size":            size,
		//"same_path_reuse": true,
	}
	var resp UpPreResp
	_, err := d.request("/file/upload/pre", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, &resp)
	return resp, err
}

func (d quarkAPI) upHash(md5, sha1, taskId string) (HashResp, error) {
	data := base.Json{
		"md5":     md5,
		"sha1":    sha1,
		"task_id": taskId,
	}
	if d.organization == nil {
		log.Debugf("hash: %+v", data)
	}
	var resp HashResp
	_, err := d.request("/file/update/hash", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, &resp)
	return resp, err
}

func (d quarkAPI) uploadURL(pre UpPreResp) string {
	host := pre.Data.UploadUrl
	if d.organization == nil {
		host = host[7:]
	}
	return fmt.Sprintf("https://%s.%s/%s", pre.Data.Bucket, host, pre.Data.ObjKey)
}

func (d quarkAPI) upPart(ctx context.Context, pre UpPreResp, mineType string, partNumber int, bytes io.Reader) (string, error) {
	// func (driver QuarkOrUC) UpPart(pre UpPreResp, mineType string, partNumber int, bytes []byte, account *model.Account, md5Str, sha1Str string) (string, error) {
	timeStr := time.Now().UTC().Format(http.TimeFormat)
	data := base.Json{
		"auth_info": pre.Data.AuthInfo,
		"auth_meta": fmt.Sprintf(`PUT

%s
%s
x-oss-date:%s
x-oss-user-agent:aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit
/%s/%s?partNumber=%d&uploadId=%s`,
			mineType, timeStr, timeStr, pre.Data.Bucket, pre.Data.ObjKey, partNumber, pre.Data.UploadId),
		"task_id": pre.Data.TaskId,
	}
	var resp UpAuthResp
	_, err := d.request("/file/upload/auth", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data).SetContext(ctx)
	}, &resp)
	if err != nil {
		return "", err
	}
	//if partNumber == 1 {
	//	finish, err := driver.UpHash(md5Str, sha1Str, pre.Data.TaskId, account)
	//	if err != nil {
	//		return "", err
	//	}
	//	if finish {
	//		return "finish", nil
	//	}
	//}
	u := d.uploadURL(pre)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", resp.Data.AuthKey)
	req.Header.Set("Content-Type", mineType)
	req.Header.Set("Referer", "https://pan.quark.cn/")
	req.Header.Set("x-oss-date", timeStr)
	req.Header.Set("x-oss-user-agent", "aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit")
	q := req.URL.Query()
	q.Add("partNumber", strconv.Itoa(partNumber))
	q.Add("uploadId", pre.Data.UploadId)
	req.URL.RawQuery = q.Encode()
	res, err := d.oss.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	if res.StatusCode != 200 {
		if d.organization != nil {
			if failure := errs.ResourceStatus(res.StatusCode, res.Header); failure != nil {
				return "", failure
			}
			return "", fmt.Errorf("quark: part upload failed (HTTP %d)", res.StatusCode)
		}
		respBody, _ := io.ReadAll(res.Body)
		return "", fmt.Errorf("up status: %d, error: %s", res.StatusCode, string(respBody))
	}
	return res.Header.Get("Etag"), nil
}

func (d quarkAPI) upCommit(pre UpPreResp, md5s []string) error {
	timeStr := time.Now().UTC().Format(http.TimeFormat)
	if d.organization == nil {
		log.Debugf("md5s: %+v", md5s)
	}
	bodyBuilder := strings.Builder{}
	bodyBuilder.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<CompleteMultipartUpload>
`)
	for i, m := range md5s {
		bodyBuilder.WriteString(fmt.Sprintf(`<Part>
<PartNumber>%d</PartNumber>
<ETag>%s</ETag>
</Part>
`, i+1, m))
	}
	bodyBuilder.WriteString("</CompleteMultipartUpload>")
	body := bodyBuilder.String()
	m := md5.New()
	m.Write([]byte(body))
	contentMd5 := base64.StdEncoding.EncodeToString(m.Sum(nil))
	callbackBytes, err := utils.Json.Marshal(pre.Data.Callback)
	if err != nil {
		return err
	}
	callbackBase64 := base64.StdEncoding.EncodeToString(callbackBytes)
	data := base.Json{
		"auth_info": pre.Data.AuthInfo,
		"auth_meta": fmt.Sprintf(`POST
%s
application/xml
%s
x-oss-callback:%s
x-oss-date:%s
x-oss-user-agent:aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit
/%s/%s?uploadId=%s`,
			contentMd5, timeStr, callbackBase64, timeStr,
			pre.Data.Bucket, pre.Data.ObjKey, pre.Data.UploadId),
		"task_id": pre.Data.TaskId,
	}
	if d.organization == nil {
		log.Debugf("xml: %s", body)
		log.Debugf("auth data: %+v", data)
	}
	var resp UpAuthResp
	_, err = d.request("/file/upload/auth", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, &resp)
	if err != nil {
		return err
	}
	u := d.uploadURL(pre)
	req := d.client.R()
	if d.organization != nil {
		req.SetContext(d.organization)
	}
	res, err := req.SetHeaders(map[string]string{
		"Authorization":    resp.Data.AuthKey,
		"Content-MD5":      contentMd5,
		"Content-Type":     "application/xml",
		"Referer":          "https://pan.quark.cn/",
		"x-oss-callback":   callbackBase64,
		"x-oss-date":       timeStr,
		"x-oss-user-agent": "aliyun-sdk-js/6.6.1 Chrome 98.0.4758.80 on Windows 10 64-bit",
	}).
		SetQueryParams(map[string]string{
			"uploadId": pre.Data.UploadId,
		}).SetBody(body).Post(u)
	if err != nil {
		return err
	}
	if res.StatusCode() != 200 {
		if d.organization != nil {
			if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
				return failure
			}
			return fmt.Errorf("quark: upload commit failed (HTTP %d)", res.StatusCode())
		}
		return fmt.Errorf("up status: %d, error: %s", res.StatusCode(), res.String())
	}
	return nil
}

func (d *QuarkOrUC) upFinish(pre UpPreResp) error {
	data := base.Json{
		"obj_key": pre.Data.ObjKey,
		"task_id": pre.Data.TaskId,
	}
	_, err := d.request("/file/upload/finish", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data)
	}, nil)
	if err != nil {
		return err
	}
	time.Sleep(time.Second)
	return nil
}

func (d *QuarkOrUC) memberInfo(ctx context.Context) (*MemberResp, error) {
	var resp MemberResp
	query := map[string]string{
		"fetch_subscribe": "false",
		"_ch":             "home",
		"fetch_identity":  "false",
	}
	_, err := d.request("/member", http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(query)
		req.SetContext(ctx)
	}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}
