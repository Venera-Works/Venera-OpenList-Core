package google_drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

const (
	organizationFiles = "https://www.googleapis.com/drive/v3/files"
	folderMime        = "application/vnd.google-apps.folder"
	shortcutMime      = "application/vnd.google-apps.shortcut"
)

type organizationEntry struct {
	File
	DriveID string   `json:"driveId"`
	Parents []string `json:"parents"`
	Trashed bool     `json:"trashed"`
}

// 整理只使用真实目录。子目录继承父目录的共享盘范围，避免为枚举到的每个目录再发一次请求。
type organizationFolder struct {
	*model.ObjThumb
	driveID string
}

func (d *GoogleDrive) organizationRequest(ctx context.Context, method, url string, setup base.ReqCallback, result any) error {
	// 保留现有传输、代理和超时，禁止重定向及写请求的自动重试。
	client := *base.RestyClient.GetClient()
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	api := resty.NewWithClient(&client).SetHeader("User-Agent", base.UserAgent)
	_, err := d.requestWithClient(url, method, func(req *resty.Request) {
		req.SetContext(ctx)
		setup(req)
	}, result, api)
	return err
}

func validOrganizationID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\'?#%\x00\r\n")
}

func validOrganizationName(name string) bool {
	return utf8.ValidString(name) && strings.TrimSpace(name) != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\\x00")
}

func (d *GoogleDrive) organizationEntry(ctx context.Context, id string) (organizationEntry, error) {
	var entry organizationEntry
	if !validOrganizationID(id) {
		return entry, errs.ObjectNotFound
	}
	err := d.organizationRequest(ctx, http.MethodGet, organizationFiles+"/"+id, func(req *resty.Request) {
		req.SetQueryParam("fields", "id,name,mimeType,parents,driveId,trashed")
	}, &entry)
	if err != nil {
		return entry, err
	}
	if entry.Trashed || !validOrganizationID(entry.Id) || entry.Id == "root" ||
		(id != "root" && id != entry.Id) || entry.MimeType == "" {
		return entry, errs.ObjectNotFound
	}
	if entry.MimeType == shortcutMime || entry.MimeType == "application/vnd.google-apps.drive-sdk" {
		return entry, errs.NotSupport
	}
	return entry, nil
}

func (d *GoogleDrive) organizationParent(ctx context.Context, dir model.Obj) (string, string, error) {
	if dir == nil || !dir.IsDir() {
		return "", "", errs.NotFolder
	}
	if folder, ok := dir.(*organizationFolder); ok {
		return folder.GetID(), folder.driveID, nil
	}
	// 根目录可能是 root 别名、共享盘根或自定义目录，必须让 Drive 返回实际 ID 和类型。
	entry, err := d.organizationEntry(ctx, dir.GetID())
	if err != nil {
		return "", "", err
	}
	if entry.MimeType != folderMime {
		return "", "", errs.NotFolder
	}
	return entry.Id, entry.DriveID, nil
}

// ListForOrganization 不经普通浏览的快捷方式解引用和批量目标查询。
func (d *GoogleDrive) ListForOrganization(ctx context.Context, dir model.Obj) ([]model.Obj, error) {
	id, driveID, err := d.organizationParent(ctx, dir)
	if err != nil {
		return nil, err
	}
	query := make(map[string]string)
	query["fields"] = FilesListFields + ",incompleteSearch"
	query["q"] = fmt.Sprintf("'%s' in parents and trashed = false", id)
	query["includeItemsFromAllDrives"] = "true"
	query["pageSize"] = "1000"
	if driveID != "" {
		query["corpora"] = "drive"
		query["driveId"] = driveID
	}
	var result []model.Obj
	seen := make(map[string]bool)
	for {
		var page struct {
			Items         []File `json:"files"`
			NextPageToken string `json:"nextPageToken"`
			Incomplete    bool   `json:"incompleteSearch"`
		}
		err = d.organizationRequest(ctx, http.MethodGet, organizationFiles, func(req *resty.Request) {
			req.SetQueryParams(query)
		}, &page)
		if err != nil {
			return nil, err
		}
		if page.Incomplete || page.Items == nil || (page.NextPageToken != "" && seen[page.NextPageToken]) {
			return nil, errors.New("incomplete Google Drive listing")
		}
		for _, item := range page.Items {
			if item.MimeType == shortcutMime || item.MimeType == "application/vnd.google-apps.drive-sdk" {
				// 保留同名占位以阻止创建或改名，绝不暴露目标 ID，也不能作为子目录遍历。
				result = append(result, &model.Object{Name: item.Name})
				continue
			}
			if !validOrganizationID(item.Id) || item.MimeType == "" || item.Name == "" {
				return nil, errors.New("invalid Google Drive listing entry")
			}
			obj := fileToObj(item)
			if obj.IsDir() {
				result = append(result, &organizationFolder{ObjThumb: obj, driveID: driveID})
			} else {
				result = append(result, obj)
			}
		}
		if page.NextPageToken == "" {
			return result, nil
		}
		seen[page.NextPageToken] = true
		query["pageToken"] = page.NextPageToken
	}
}

func (d *GoogleDrive) RelocateOrganizationFile(ctx context.Context, file, sourceDir, targetDir model.Obj, name string) error {
	if file == nil || file.IsDir() || !validOrganizationID(file.GetID()) || !validOrganizationName(name) {
		return errs.NotFile
	}
	sourceID, _, err := d.organizationParent(ctx, sourceDir)
	if err != nil {
		return err
	}
	if targetDir == nil || !targetDir.IsDir() {
		return errs.NotFolder
	}
	targetID := sourceID
	if targetDir.GetID() != sourceDir.GetID() {
		targetID, _, err = d.organizationParent(ctx, targetDir)
		if err != nil {
			return err
		}
	}
	entry, err := d.organizationEntry(ctx, file.GetID())
	if err != nil {
		return err
	}
	if entry.MimeType == folderMime || entry.Name != file.GetName() ||
		len(entry.Parents) != 1 || entry.Parents[0] != sourceID {
		return errs.ObjectNotFound
	}
	var updated File
	err = d.organizationRequest(ctx, http.MethodPatch, organizationFiles+"/"+entry.Id, func(req *resty.Request) {
		req.SetQueryParam("fields", "id").SetBody(base.Json{"name": name})
		if sourceID != targetID {
			req.SetQueryParam("removeParents", entry.Parents[0]).SetQueryParam("addParents", targetID)
		}
	}, &updated)
	if err != nil {
		return err
	}
	if updated.Id != file.GetID() {
		return errors.New("unexpected Google Drive update result")
	}
	return nil
}

// 两种新增都只调用 files.create，绝不传入已有文件 ID。Drive 允许同名，
// 调用方须在写入前检查目标，并在写入后按返回 ID 和名称重新确认唯一性。
func (d *GoogleDrive) CreateOrganizationDirectory(ctx context.Context, parent model.Obj, name string) (string, error) {
	return d.createOrganizationEntry(ctx, parent, name, nil)
}

func (d *GoogleDrive) CreateOrganizationMetadata(ctx context.Context, parent model.Obj, name string, content []byte) (string, error) {
	if len(content) > 1<<20 || !strings.HasSuffix(strings.ToLower(name), ".json") ||
		!utf8.Valid(content) || !json.Valid(content) {
		return "", errors.New("invalid Google Drive organization metadata")
	}
	return d.createOrganizationEntry(ctx, parent, name, content)
}

func (d *GoogleDrive) createOrganizationEntry(ctx context.Context, parent model.Obj, name string, content []byte) (string, error) {
	if !validOrganizationName(name) {
		return "", errors.New("invalid Google Drive organization name")
	}
	id, _, err := d.organizationParent(ctx, parent)
	if err != nil {
		return "", err
	}
	metadata := base.Json{"name": name, "parents": []any{id}, "mimeType": folderMime}
	url := organizationFiles
	var body any = metadata
	contentType := "application/json"
	if content != nil {
		metadata["mimeType"] = "application/json"
		url = "https://www.googleapis.com/upload/drive/v3/files"
		var buffer bytes.Buffer
		writer := multipart.NewWriter(&buffer)
		// Drive 规定 multipart/related 的第一部分为描述，第二部分为文件原文。
		part, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
		if err != nil {
			return "", err
		}
		if err = json.NewEncoder(part).Encode(metadata); err != nil {
			return "", err
		}
		part, err = writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json"}})
		if err != nil {
			return "", err
		}
		if _, err = part.Write(content); err != nil {
			return "", err
		}
		if err = writer.Close(); err != nil {
			return "", err
		}
		body = buffer.Bytes()
		contentType = "multipart/related; boundary=" + writer.Boundary()
	}
	var created File
	err = d.organizationRequest(ctx, http.MethodPost, url, func(req *resty.Request) {
		req.SetQueryParam("fields", "id").SetHeader("Content-Type", contentType).SetBody(body)
		if content != nil {
			req.SetQueryParam("uploadType", "multipart")
		}
	}, &created)
	if err != nil {
		return "", err
	}
	if !validOrganizationID(created.Id) || created.Id == "root" || created.Id == id {
		return "", errors.New("missing Google Drive creation receipt")
	}
	return created.Id, nil
}
