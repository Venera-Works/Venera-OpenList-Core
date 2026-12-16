package _123_open

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/go-resty/resty/v2"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

var ( // 不同情况下获取的AccessTokenQPS限制不同 如下模块化易于拓展
	Api = "https://open-api.123pan.com"

	UserInfo        = InitApiInfo(Api+"/api/v1/user/info", 1)
	FileList        = InitApiInfo(Api+"/api/v2/file/list", 3)
	DownloadInfo    = InitApiInfo(Api+"/api/v1/file/download_info", 5)
	DirectLink      = InitApiInfo(Api+"/api/v1/direct-link/url", 5)
	Mkdir           = InitApiInfo(Api+"/upload/v1/file/mkdir", 2)
	Move            = InitApiInfo(Api+"/api/v1/file/move", 1)
	Rename          = InitApiInfo(Api+"/api/v1/file/name", 1)
	Trash           = InitApiInfo(Api+"/api/v1/file/trash", 2)
	UploadCreate    = InitApiInfo(Api+"/upload/v2/file/create", 2)
	UploadComplete  = InitApiInfo(Api+"/upload/v2/file/upload_complete", 0)
	UploadSHA1Reuse = InitApiInfo(Api+"/upload/v2/file/sha1_reuse", 2)

	OfflineDownload        = InitApiInfo(Api+"/api/v1/offline/download", 1)
	OfflineDownloadProcess = InitApiInfo(Api+"/api/v1/offline/download/process", 5)
)

func (d *Open123) Request(apiInfo *ApiInfo, method string, callback base.ReqCallback, resp interface{}) ([]byte, error) {
	return d.request(context.Background(), apiInfo, method, callback, resp)
}

func (d *Open123) request(ctx context.Context, apiInfo *ApiInfo, method string, callback base.ReqCallback, resp any) ([]byte, error) {
	refreshed := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, gen, valid := d.snapshot()
		if !valid {
			if refreshed {
				return nil, errs.Unauthorized
			}
			if err := d.refresh(ctx, gen); err != nil {
				return nil, err
			}
			refreshed = true
			token, gen, _ = d.snapshot()
		}
		req := base.APIRequest(method).SetContext(ctx)
		req.SetHeaders(map[string]string{
			"authorization": "Bearer " + token,
			"platform":      "open_platform",
			"Content-Type":  "application/json",
		})

		if callback != nil {
			callback(req)
		}
		if resp != nil {
			req.SetResult(resp)
		}

		log.Debugf("API: %s, QPS: %d, NowLen: %d", apiInfo.url, apiInfo.qps, apiInfo.NowLen())

		if err := apiInfo.RequireContext(req.Context()); err != nil {
			return nil, err
		}

		res, err := req.Execute(method, apiInfo.url)
		apiInfo.Release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if res != nil {
			if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
				return nil, failure
			}
		}
		if err != nil {
			return nil, err
		}
		body := res.Body()

		var reply BaseResp
		err = json.Unmarshal(body, &reply)
		if errs.ResourceLimit(reply.Code, reply.Message) {
			return nil, errs.RateLimited(res.Header())
		}
		if res.StatusCode() == 401 || reply.Code == 401 {
			if refreshed {
				return nil, errs.Unauthorized
			}
			if err = d.refresh(ctx, gen); err != nil {
				return nil, err
			}
			if method != http.MethodGet && method != http.MethodHead {
				return nil, errs.Unauthorized
			}
			refreshed = true
			continue
		}
		if err != nil {
			return nil, err
		}
		if res.IsError() || reply.Code != 0 {
			return nil, fmt.Errorf("123 status code: %d, code: %d", res.StatusCode(), reply.Code)
		}
		return body, nil
	}
}

func (d *Open123) SignURL(originURL, privateKey string, uid uint64, validDuration time.Duration) (newURL string, err error) {
	// 生成Unix时间戳
	ts := time.Now().Add(validDuration).Unix()

	// 生成随机数（建议使用UUID，不能包含中划线（-））
	rand := strings.ReplaceAll(uuid.New().String(), "-", "")

	// 解析URL
	objURL, err := url.Parse(originURL)
	if err != nil {
		return "", err
	}

	// 待签名字符串，格式：path-timestamp-rand-uid-privateKey
	unsignedStr := fmt.Sprintf("%s-%d-%s-%d-%s", objURL.Path, ts, rand, uid, privateKey)
	md5Hash := md5.Sum([]byte(unsignedStr))
	// 生成鉴权参数，格式：timestamp-rand-uid-md5hash
	authKey := fmt.Sprintf("%d-%s-%d-%x", ts, rand, uid, md5Hash)

	// 添加鉴权参数到URL查询参数
	v := objURL.Query()
	v.Add("auth_key", authKey)
	objURL.RawQuery = v.Encode()

	return objURL.String(), nil
}

func (d *Open123) getUserInfo(ctx context.Context) (*UserInfoResp, error) {
	var resp UserInfoResp

	if _, err := d.request(ctx, UserInfo, http.MethodGet, func(req *resty.Request) {
		req.SetContext(ctx)
	}, &resp); err != nil {
		return nil, err
	}

	return &resp, nil
}

func (d *Open123) getUID(ctx context.Context) (uint64, error) {
	if uid := d.uid.Load(); uid != 0 {
		return uid, nil
	}
	resp, err := d.getUserInfo(ctx)
	if err != nil {
		return 0, err
	}
	d.uid.Store(resp.Data.UID)
	return resp.Data.UID, nil
}

func (d *Open123) getFiles(ctx context.Context, parentFileId int64, limit int, lastFileId int64) (*FileListResp, error) {
	var resp FileListResp

	_, err := d.request(ctx, FileList, http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(
			map[string]string{
				"parentFileId": strconv.FormatInt(parentFileId, 10),
				"limit":        strconv.Itoa(limit),
				"lastFileId":   strconv.FormatInt(lastFileId, 10),
				"trashed":      "false",
				"searchMode":   "",
				"searchData":   "",
			})
	}, &resp)
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

func (d *Open123) getDownloadInfo(ctx context.Context, fileId int64) (*DownloadInfoResp, error) {
	var resp DownloadInfoResp

	_, err := d.request(ctx, DownloadInfo, http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(map[string]string{
			"fileId": strconv.FormatInt(fileId, 10),
		})
	}, &resp)
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

func (d *Open123) getDirectLink(ctx context.Context, fileId int64) (*DirectLinkResp, error) {
	var resp DirectLinkResp

	_, err := d.request(ctx, DirectLink, http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(map[string]string{
			"fileID": strconv.FormatInt(fileId, 10),
		})
	}, &resp)
	if err != nil {
		return nil, err
	}

	return &resp, nil
}

func (d *Open123) mkdir(ctx context.Context, parentID int64, name string) error {
	_, err := d.request(ctx, Mkdir, http.MethodPost, func(req *resty.Request) {
		req.SetBody(base.Json{
			"parentID": strconv.FormatInt(parentID, 10),
			"name":     name,
		})
	}, nil)
	if err != nil {
		return err
	}

	return nil
}

func (d *Open123) move(ctx context.Context, fileID, toParentFileID int64) error {
	_, err := d.request(ctx, Move, http.MethodPost, func(req *resty.Request) {
		req.SetBody(base.Json{
			"fileIDs":        []int64{fileID},
			"toParentFileID": toParentFileID,
		})
	}, nil)
	if err != nil {
		return err
	}

	return nil
}

func (d *Open123) rename(ctx context.Context, fileId int64, fileName string) error {
	_, err := d.request(ctx, Rename, http.MethodPut, func(req *resty.Request) {
		req.SetBody(base.Json{
			"fileId":   fileId,
			"fileName": fileName,
		})
	}, nil)
	if err != nil {
		return err
	}

	return nil
}

func (d *Open123) trash(ctx context.Context, fileId int64) error {
	_, err := d.request(ctx, Trash, http.MethodPost, func(req *resty.Request) {
		req.SetBody(base.Json{
			"fileIDs": []int64{fileId},
		})
	}, nil)
	if err != nil {
		return err
	}

	return nil
}

func (d *Open123) createOfflineDownloadTask(ctx context.Context, url string, dirID, callback string) (taskID int, err error) {
	body := base.Json{
		"url":   url,
		"dirID": dirID,
	}
	if len(callback) > 0 {
		body["callBackUrl"] = callback
	}
	var resp OfflineDownloadResp
	_, err = d.request(ctx, OfflineDownload, http.MethodPost, func(req *resty.Request) {
		req.SetBody(body)
	}, &resp)
	if err != nil {
		return 0, err
	}
	return resp.Data.TaskID, nil
}

func (d *Open123) queryOfflineDownloadStatus(ctx context.Context, taskID int) (process float64, status int, err error) {
	var resp OfflineDownloadProcessResp
	_, err = d.request(ctx, OfflineDownloadProcess, http.MethodGet, func(req *resty.Request) {
		req.SetQueryParams(map[string]string{
			"taskID": strconv.Itoa(taskID),
		})
	}, &resp)
	if err != nil {
		return .0, 0, err
	}
	return resp.Data.Process, resp.Data.Status, nil
}
