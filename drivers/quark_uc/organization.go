package quark

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/go-resty/resty/v2"
)

// 复用代理、连接池和账号刷新逻辑。独立客户端不继承全局重试策略，
// 禁止重定向导致写请求被重放，超时后由内核复核实际状态。
func (d *QuarkOrUC) organizationAPI(ctx context.Context) quarkAPI {
	shared := base.RestyClient.GetClient()
	client := &http.Client{
		Transport: shared.Transport,
		Timeout:   shared.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return quarkAPI{
		QuarkOrUC:    d,
		client:       resty.NewWithClient(client).SetRetryCount(0).SetHeader("User-Agent", base.UserAgent),
		oss:          client,
		organization: ctx,
	}
}

func checkOrganizationResponse(body []byte) error {
	var response struct {
		Code   *int `json:"code"`
		Status *int `json:"status"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Code == nil {
		return errors.New("quark: missing operation receipt")
	}
	if *response.Code != 0 || response.Status != nil && *response.Status != http.StatusOK {
		return fmt.Errorf("quark: operation rejected (code %d)", *response.Code)
	}
	return nil
}

// ListForOrganization 不沿用仅显示视频的界面筛选。总数缺失、翻页重复或
// 列表发生变化均不能视为目标名可用。
func (d *QuarkOrUC) ListForOrganization(ctx context.Context, dir model.Obj) ([]model.Obj, error) {
	api := d.organizationAPI(ctx)
	query := map[string]string{
		"pdir_fid":             dir.GetID(),
		"_size":                "100",
		"_fetch_total":         "1",
		"_sort":                "file_type:asc,file_name:asc",
		"fetch_all_file":       "1",
		"fetch_risk_file_name": "1",
	}
	files := make([]model.Obj, 0)
	ids := make(map[string]bool)
	total := -1
	for page := 1; ; page++ {
		var response struct {
			Data struct {
				List []struct {
					File
					MD5  string `json:"md5"`
					SHA1 string `json:"sha1"`
				} `json:"list"`
			} `json:"data"`
			Metadata struct {
				Total *int `json:"_total"`
				Page  *int `json:"_page"`
			} `json:"metadata"`
		}
		query["_page"] = strconv.Itoa(page)
		_, err := api.request("/file/sort", http.MethodGet, func(req *resty.Request) {
			req.SetQueryParams(query)
		}, &response)
		if err != nil {
			return nil, err
		}
		meta := response.Metadata
		if meta.Total == nil || *meta.Total < 0 || meta.Page != nil && *meta.Page != page ||
			total >= 0 && total != *meta.Total || response.Data.List == nil {
			return nil, errors.New("quark: incomplete folder listing")
		}
		total = *meta.Total
		for i := range response.Data.List {
			item := &response.Data.List[i]
			file := &item.File
			if file.Fid == "" || file.FileName == "" || ids[file.Fid] {
				return nil, errors.New("quark: inconsistent folder listing")
			}
			ids[file.Fid] = true
			file.FileName = html.UnescapeString(file.FileName)
			obj := fileToObj(*file)
			if len(item.SHA1) == 40 {
				obj.HashInfo = utils.NewHashInfo(utils.SHA1, item.SHA1)
			} else if len(item.MD5) == 32 {
				obj.HashInfo = utils.NewHashInfo(utils.MD5, item.MD5)
			}
			files = append(files, obj)
		}
		if len(files) == total {
			return files, nil
		}
		if len(files) > total || len(response.Data.List) == 0 {
			return nil, errors.New("quark: folder listing size mismatch")
		}
	}
}

type organizationReceipt struct {
	FID      string `json:"fid"`
	TaskID   string `json:"task_id"`
	Finish   *bool  `json:"finish"`
	Status   *int   `json:"status"`
	Failed   int    `json:"failed_count"`
	Snapshot struct {
		Failed int `json:"failed_count"`
	} `json:"creation_snapshot"`
}

func (api quarkAPI) operation(path string, body base.Json) (string, error) {
	var response struct {
		Data organizationReceipt `json:"data"`
	}
	_, err := api.request(path, http.MethodPost, func(req *resty.Request) {
		req.SetBody(body)
	}, &response)
	if err != nil {
		return "", err
	}
	data := response.Data
	if data.Failed != 0 || data.Snapshot.Failed != 0 {
		return "", errors.New("quark: operation did not complete")
	}
	if data.Finish != nil && *data.Finish {
		return data.FID, nil
	}
	if data.TaskID == "" {
		// 重命名为同步接口，可只返回业务成功码。移动必须有同步完成
		// 标志或可查询任务。创建操作还会按返回的 fid 核实目标目录。
		if data.Finish != nil || path == "/file/move" {
			return "", errors.New("quark: missing task receipt")
		}
		return data.FID, nil
	}

	ctx, cancel := context.WithTimeout(api.organization, 45*time.Second)
	defer cancel()
	api.organization = ctx
	for attempt := 0; ; attempt++ {
		var task struct {
			Data organizationReceipt `json:"data"`
		}
		_, err = api.request("/task", http.MethodGet, func(req *resty.Request) {
			req.SetQueryParam("task_id", data.TaskID)
			req.SetQueryParam("retry_index", strconv.Itoa(attempt))
		}, &task)
		if err != nil {
			return "", err
		}
		result := task.Data
		if result.Status == nil || result.TaskID != "" && result.TaskID != data.TaskID ||
			result.Failed != 0 || result.Snapshot.Failed != 0 {
			return "", errors.New("quark: invalid or failed task receipt")
		}
		switch *result.Status {
		case 2:
			if result.FID != "" {
				if data.FID != "" && data.FID != result.FID {
					return "", errors.New("quark: inconsistent task file ID")
				}
				return result.FID, nil
			}
			return data.FID, nil
		case 0, 1:
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Second):
			}
		default:
			return "", errors.New("quark: task failed")
		}
	}
}

func (d *QuarkOrUC) RenameOrganizationFile(ctx context.Context, file model.Obj, name string) error {
	if file.IsDir() || file.GetID() == "" {
		return errors.New("quark: expected a file ID")
	}
	_, err := d.organizationAPI(ctx).operation("/file/rename", base.Json{
		"fid":       file.GetID(),
		"file_name": name,
	})
	return err
}

func (d *QuarkOrUC) MoveOrganizationFile(ctx context.Context, file, targetDir model.Obj) error {
	if file.IsDir() || file.GetID() == "" || !targetDir.IsDir() || targetDir.GetID() == "" {
		return errors.New("quark: invalid move target or source")
	}
	_, err := d.organizationAPI(ctx).operation("/file/move", base.Json{
		"action_type":  1,
		"exclude_fids": []string{},
		"filelist":     []string{file.GetID()},
		"to_pdir_fid":  targetDir.GetID(),
	})
	return err
}

func (d *QuarkOrUC) CreateOrganizationDirectory(ctx context.Context, parent model.Obj, name string) (string, error) {
	id, err := d.organizationAPI(ctx).operation("/file", base.Json{
		"dir_init_lock": false,
		"dir_path":      "",
		"file_name":     name,
		"pdir_fid":      parent.GetID(),
	})
	if err == nil && id == "" {
		return "", errors.New("quark: missing created folder ID")
	}
	return id, err
}

// CreateOrganizationMetadata 只上传内核生成的 JSON，目标名由内核随机生成。
// 预上传、秒传和分片合并分别处理，不重复提交已确认完成的上传。
// 旧版接口可能不返回 fid，此时由内核严格复核临时名、大小和内容。
func (d *QuarkOrUC) CreateOrganizationMetadata(ctx context.Context, parent model.Obj, name string, content []byte) (string, error) {
	if len(content) > 1<<20 || !utf8.Valid(content) || !json.Valid(content) ||
		bytes.TrimSpace(content)[0] != '{' || !strings.HasSuffix(name, ".json") || strings.ContainsAny(name, "/\\") {
		return "", errors.New("quark: invalid organization metadata")
	}
	const mimeType = "application/json"
	api := d.organizationAPI(ctx)
	pre, err := api.upPre(name, mimeType, int64(len(content)), parent.GetID())
	if err != nil {
		return "", err
	}
	id := pre.Data.Fid
	if pre.Data.Finish {
		return id, nil
	}
	if pre.Data.TaskId == "" {
		return "", errors.New("quark: missing upload task ID")
	}

	md5sum := md5.Sum(content)
	sha1sum := sha1.Sum(content)
	result, err := api.upHash(hex.EncodeToString(md5sum[:]), hex.EncodeToString(sha1sum[:]), pre.Data.TaskId)
	if err != nil {
		return "", err
	}
	if result.Data.Fid != "" {
		if id != "" && id != result.Data.Fid {
			return "", errors.New("quark: inconsistent hash receipt")
		}
		id = result.Data.Fid
	}
	if result.Data.Finish {
		return id, nil
	}

	upload, err := url.Parse(pre.Data.UploadUrl)
	if err != nil || upload.Hostname() == "" || upload.User != nil ||
		upload.Scheme != "http" && upload.Scheme != "https" ||
		upload.Path != "" && upload.Path != "/" || upload.RawQuery != "" || upload.Fragment != "" ||
		pre.Data.Bucket == "" || strings.ContainsAny(pre.Data.Bucket, "/@:#?") ||
		pre.Data.ObjKey == "" || pre.Data.UploadId == "" || pre.Data.AuthInfo == "" ||
		pre.Metadata.PartSize <= 0 {
		return "", errors.New("quark: invalid upload receipt")
	}
	// 预上传返回的地址可能带 http 或 https 前缀，实际分片与合并请求统一使用 HTTPS。
	pre.Data.UploadUrl = upload.Host
	var etags []string
	for offset := 0; offset < len(content); {
		end := offset + min(pre.Metadata.PartSize, len(content)-offset)
		etag, err := api.upPart(ctx, pre, mimeType, len(etags)+1, bytes.NewReader(content[offset:end]))
		if err != nil {
			return "", err
		}
		if etag == "" || strings.ContainsAny(etag, "<>&") {
			return "", errors.New("quark: invalid upload part receipt")
		}
		etags = append(etags, etag)
		offset = end
	}
	if err := api.upCommit(pre, etags); err != nil {
		return "", err
	}
	finishedID, err := api.operation("/file/upload/finish", base.Json{
		"obj_key": pre.Data.ObjKey,
		"task_id": pre.Data.TaskId,
	})
	if err != nil {
		return "", err
	}
	if finishedID != "" {
		if id != "" && finishedID != id {
			return "", errors.New("quark: inconsistent upload receipt")
		}
		id = finishedID
	}
	return id, nil
}
