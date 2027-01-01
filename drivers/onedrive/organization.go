package onedrive

import (
	"context"
	"errors"
	"net/http"
	"path"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

// MoveForOrganization 用单次 PATCH 同时变更父目录和文件名，不产生中间文件。
func (d *Onedrive) MoveForOrganization(ctx context.Context, source model.Obj, target string) error {
	obj, ok := source.(*Object)
	if !ok || obj.IsDir() || obj.ETag == "" || obj.ETag == "*" {
		return errs.NotSupport
	}
	body := base.Json{"name": path.Base(target)}
	if path.Dir(obj.GetPath()) != path.Dir(target) {
		// Graph 移入根目录时也要求真实目录 ID，不能把 "root" 用作 ID。
		var parent File
		_, err := d.Request(d.GetMetaUrl(false, path.Dir(target)), http.MethodGet, func(r *resty.Request) {
			r.SetContext(ctx)
		}, &parent)
		if err != nil {
			return err
		}
		if parent.Id == "" || parent.File != nil {
			return errs.NotFolder
		}
		body["parentReference"] = base.Json{"id": parent.Id}
	}
	var result File
	_, err := d.Request(d.GetMetaUrl(false, obj.GetPath()), http.MethodPatch, func(r *resty.Request) {
		r.SetContext(ctx).SetHeader("If-Match", obj.ETag).
			SetQueryParam("@microsoft.graph.conflictBehavior", "fail").SetBody(body)
	}, &result)
	if err != nil {
		return err
	}
	if result.Id != obj.GetID() || result.Name != path.Base(target) {
		return errors.New("move not confirmed")
	}
	return nil
}

// CreateOrganizationText 的冲突策略必须放在 URL 中，普通 PUT 默认替换已有文件。
func (d *Onedrive) CreateOrganizationText(ctx context.Context, target string, content []byte) error {
	var result File
	_, err := d.Request(d.GetMetaUrl(false, target)+"/content", http.MethodPut, func(r *resty.Request) {
		r.SetContext(ctx).SetQueryParam("@microsoft.graph.conflictBehavior", "fail").
			SetHeader("If-None-Match", "*").SetHeader("Content-Type", "text/plain; charset=utf-8").SetBody(content)
	}, &result)
	if err != nil {
		return err
	}
	if result.Id == "" || result.Name != path.Base(target) || result.Size != int64(len(content)) {
		return errors.New("create not confirmed")
	}
	return nil
}
