package onedrive

import (
	"context"
	"fmt"
	"io"
	"net/http"
	stdpath "path"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	streamPkg "github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/avast/retry-go"
	"github.com/go-resty/resty/v2"
	jsoniter "github.com/json-iterator/go"
)

var onedriveHostMap = map[string]Host{
	"global": {
		Oauth: "https://login.microsoftonline.com",
		Api:   "https://graph.microsoft.com",
	},
	"cn": {
		Oauth: "https://login.chinacloudapi.cn",
		Api:   "https://microsoftgraph.chinacloudapi.cn",
	},
	"us": {
		Oauth: "https://login.microsoftonline.us",
		Api:   "https://graph.microsoft.us",
	},
	"de": {
		Oauth: "https://login.microsoftonline.de",
		Api:   "https://graph.microsoft.de",
	},
}

func (d *Onedrive) GetMetaUrl(auth bool, path string) string {
	host, _ := onedriveHostMap[d.Region]
	path = utils.EncodePath(path, true)
	if auth {
		return host.Oauth
	}
	if d.IsSharepoint {
		if path == "/" || path == "\\" {
			return fmt.Sprintf("%s/v1.0/sites/%s/drive/root", host.Api, d.SiteId)
		} else {
			return fmt.Sprintf("%s/v1.0/sites/%s/drive/root:%s:", host.Api, d.SiteId, path)
		}
	} else {
		if path == "/" || path == "\\" {
			return fmt.Sprintf("%s/v1.0/me/drive/root", host.Api)
		} else {
			return fmt.Sprintf("%s/v1.0/me/drive/root:%s:", host.Api, path)
		}
	}
}

func (d *Onedrive) refreshToken() error {
	_, gen := d.auth.Token(&d.AccessToken)
	return d.refresh(gen)
}
func (d *Onedrive) refresh(gen uint64) error {
	return d.auth.Refresh(d, gen, func() (func(), error) {
		var token base.Renewal
		var err error
		if d.UseOnlineAPI && d.APIAddress != "" {
			token, err = base.OnlineRenew(d.APIAddress, "onedrive_pr", d.RefreshToken)
		} else {
			if d.ClientID == "" || d.ClientSecret == "" {
				return nil, errs.AuthService
			}
			token, err = base.DecodeRenewal(base.TokenRequest().SetFormData(map[string]string{
				"grant_type": "refresh_token", "client_id": d.ClientID, "client_secret": d.ClientSecret,
				"redirect_uri": d.RedirectUri, "refresh_token": d.RefreshToken,
			}).Post(d.GetMetaUrl(true, "") + "/common/oauth2/v2.0/token"))
		}
		if err != nil {
			return nil, err
		}
		if token.Refresh == "" {
			return nil, errs.AuthService
		}
		return func() { d.AccessToken, d.RefreshToken = token.Access, token.Refresh }, nil
	})
}

func (d *Onedrive) Request(url, method string, callback base.ReqCallback, resp interface{}, noRetry ...bool) ([]byte, error) {
	if d.ref != nil {
		return d.ref.Request(url, method, callback, resp, noRetry...)
	}
	for attempt := 0; ; attempt++ {
		token, gen := d.auth.Token(&d.AccessToken)
		req := base.APIRequest(method).SetHeader("Authorization", "Bearer "+token)
		if callback != nil {
			callback(req)
		}
		if resp != nil {
			req.SetResult(resp)
		}
		var e RespErr
		res, err := req.SetError(&e).Execute(method, url)
		if res != nil {
			if failure := errs.ResourceStatus(res.StatusCode(), res.Header()); failure != nil {
				return nil, failure
			}
		}
		if err != nil {
			return nil, err
		}
		if errs.ResourceLimit(0, e.Error.Code, e.Error.Message) {
			return nil, errs.RateLimited(res.Header())
		}
		if e.Error.Code == "InvalidAuthenticationToken" || res.StatusCode() == 401 {
			if attempt > 0 || utils.IsBool(noRetry...) {
				return nil, errs.Unauthorized
			}
			if err = d.refresh(gen); err != nil {
				return nil, err
			}
			if method != http.MethodGet && method != http.MethodHead {
				return nil, errs.Unauthorized
			}
			continue
		}
		if e.Error.Code != "" || res.IsError() {
			return nil, fmt.Errorf("onedrive status code: %d", res.StatusCode())
		}
		return res.Body(), nil
	}
}

func (d *Onedrive) getFiles(path string) ([]File, error) {
	var res []File
	nextLink := d.GetMetaUrl(false, path) + "/children?$top=1000&$expand=thumbnails($select=medium)&$select=id,name,size,eTag,fileSystemInfo,content.downloadUrl,file,parentReference"
	for nextLink != "" {
		var files Files
		_, err := d.Request(nextLink, http.MethodGet, nil, &files)
		if err != nil {
			return nil, err
		}
		res = append(res, files.Value...)
		nextLink = files.NextLink
	}
	return res, nil
}

func (d *Onedrive) GetFile(path string) (*File, error) {
	var file File
	u := d.GetMetaUrl(false, path)
	_, err := d.Request(u, http.MethodGet, nil, &file)
	return &file, err
}

func (d *Onedrive) upSmall(ctx context.Context, dstDir model.Obj, stream model.FileStreamer) error {
	filepath := stdpath.Join(dstDir.GetPath(), stream.GetName())
	// 1. upload new file
	// ApiDoc: https://learn.microsoft.com/en-us/onedrive/developer/rest-api/api/driveitem_put_content?view=odsp-graph-online
	url := d.GetMetaUrl(false, filepath) + "/content"
	_, err := d.Request(url, http.MethodPut, func(req *resty.Request) {
		req.SetBody(driver.NewLimitedUploadStream(ctx, stream)).SetContext(ctx)
	}, nil)
	if err != nil {
		return fmt.Errorf("onedrive: Failed to upload new file(path=%v): %w", filepath, err)
	}

	// 2. update metadata
	err = d.updateMetadata(ctx, stream, filepath)
	if err != nil {
		return fmt.Errorf("onedrive: Failed to update file(path=%v) metadata: %w", filepath, err)
	}
	return nil
}

func (d *Onedrive) updateMetadata(ctx context.Context, stream model.FileStreamer, filepath string) error {
	url := d.GetMetaUrl(false, filepath)
	metadata := toAPIMetadata(stream)
	// ApiDoc: https://learn.microsoft.com/en-us/onedrive/developer/rest-api/api/driveitem_update?view=odsp-graph-online
	_, err := d.Request(url, http.MethodPatch, func(req *resty.Request) {
		req.SetBody(metadata).SetContext(ctx)
	}, nil)
	return err
}

func toAPIMetadata(stream model.FileStreamer) Metadata {
	metadata := Metadata{
		FileSystemInfo: &FileSystemInfoFacet{},
	}
	if !stream.ModTime().IsZero() {
		metadata.FileSystemInfo.LastModifiedDateTime = stream.ModTime()
	}
	if !stream.CreateTime().IsZero() {
		metadata.FileSystemInfo.CreatedDateTime = stream.CreateTime()
	}
	if stream.CreateTime().IsZero() && !stream.ModTime().IsZero() {
		metadata.FileSystemInfo.CreatedDateTime = stream.CreateTime()
	}
	return metadata
}

func (d *Onedrive) upBig(ctx context.Context, dstDir model.Obj, stream model.FileStreamer, up driver.UpdateProgress) error {
	url := d.GetMetaUrl(false, stdpath.Join(dstDir.GetPath(), stream.GetName())) + "/createUploadSession"
	metadata := map[string]any{"item": toAPIMetadata(stream)}
	res, err := d.Request(url, http.MethodPost, func(req *resty.Request) {
		req.SetBody(metadata).SetContext(ctx)
	}, nil)
	if err != nil {
		return err
	}
	DEFAULT := d.ChunkSize * 1024 * 1024
	ss, err := streamPkg.NewStreamSectionReader(stream, int(DEFAULT), &up)
	if err != nil {
		return err
	}

	uploadUrl := jsoniter.Get(res, "uploadUrl").ToString()
	var finish int64 = 0
	for finish < stream.GetSize() {
		if utils.IsCanceled(ctx) {
			return ctx.Err()
		}
		left := stream.GetSize() - finish
		byteSize := min(left, DEFAULT)
		utils.Log.Debugf("[Onedrive] upload range: %d-%d/%d", finish, finish+byteSize-1, stream.GetSize())
		rd, err := ss.GetSectionReader(finish, byteSize)
		if err != nil {
			return err
		}
		err = retry.Do(
			func() error {
				rd.Seek(0, io.SeekStart)
				req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadUrl, driver.NewLimitedUploadStream(ctx, rd))
				if err != nil {
					return err
				}
				req.ContentLength = byteSize
				req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", finish, finish+byteSize-1, stream.GetSize()))
				res, err := base.HttpClient.Do(req)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				// https://learn.microsoft.com/zh-cn/onedrive/developer/rest-api/api/driveitem_createuploadsession
				switch {
				case res.StatusCode == 404:
					return retry.Unrecoverable(errs.ObjectNotFound)
				case res.StatusCode == 429:
					return retry.Unrecoverable(&errs.RateLimitError{RetryAfter: errs.SafeRetryAfter(res.Header.Get("Retry-After"))})
				case res.StatusCode == 401:
					return retry.Unrecoverable(errs.Unauthorized)
				case res.StatusCode >= 500 && res.StatusCode <= 504:
					return fmt.Errorf("server error: %d", res.StatusCode)
				case res.StatusCode != 201 && res.StatusCode != 202 && res.StatusCode != 200:
					return retry.Unrecoverable(fmt.Errorf("upload status code: %d", res.StatusCode))
				default:
					return nil
				}
			},
			retry.Context(ctx),
			retry.Attempts(3), retry.LastErrorOnly(true),
			retry.DelayType(retry.BackOffDelay),
			retry.Delay(time.Second),
		)
		ss.FreeSectionReader(rd)
		if err != nil {
			return err
		}
		finish += byteSize
		up(float64(finish) * 100 / float64(stream.GetSize()))
	}
	return nil
}

func (d *Onedrive) getDrive(ctx context.Context) (*DriveResp, error) {
	var api string
	host, _ := onedriveHostMap[d.Region]
	if d.IsSharepoint {
		api = fmt.Sprintf("%s/v1.0/sites/%s/drive", host.Api, d.SiteId)
	} else {
		api = fmt.Sprintf("%s/v1.0/me/drive", host.Api)
	}
	var resp DriveResp
	_, err := d.Request(api, http.MethodGet, func(req *resty.Request) {
		req.SetContext(ctx)
	}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (d *Onedrive) getDirectUploadInfo(ctx context.Context, path string) (*model.HttpDirectUploadInfo, error) {
	// Create upload session
	url := d.GetMetaUrl(false, path) + "/createUploadSession"
	metadata := map[string]any{
		"item": map[string]any{
			"@microsoft.graph.conflictBehavior": "rename",
		},
	}

	res, err := d.Request(url, http.MethodPost, func(req *resty.Request) {
		req.SetBody(metadata).SetContext(ctx)
	}, nil)
	if err != nil {
		return nil, err
	}

	uploadUrl := jsoniter.Get(res, "uploadUrl").ToString()
	if uploadUrl == "" {
		return nil, fmt.Errorf("failed to get upload URL from response")
	}
	return &model.HttpDirectUploadInfo{
		UploadURL: uploadUrl,
		ChunkSize: d.ChunkSize * 1024 * 1024, // Convert MB to bytes
		Method:    "PUT",
	}, nil
}
