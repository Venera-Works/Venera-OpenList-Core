package baidu_netdisk

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

func (d *BaiduNetdisk) organizationRequest(ctx context.Context, params, form map[string]string, result any) error {
	data, err := d.requestContext(ctx, "https://pan.baidu.com/rest/2.0/xpan/file", http.MethodPost, func(r *resty.Request) {
		r.SetQueryParams(params).SetFormData(form)
	}, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, result)
}

// MoveForOrganization 在同一条管理请求中提交目录和新文件名，逐项检查同步结果。
func (d *BaiduNetdisk) MoveForOrganization(ctx context.Context, source model.Obj, target string) error {
	op := "rename"
	item := base.Json{"path": source.GetPath(), "newname": path.Base(target)}
	if path.Dir(source.GetPath()) != path.Dir(target) {
		op = "move"
		item["dest"] = path.Dir(target)
	}
	items, err := json.Marshal([]base.Json{item})
	if err != nil {
		return err
	}
	var result struct {
		Info []struct {
			Errno *int `json:"errno"`
		} `json:"info"`
	}
	err = d.organizationRequest(ctx, map[string]string{"method": "filemanager", "opera": op},
		map[string]string{"async": "0", "ondup": "fail", "filelist": string(items)}, &result)
	if err != nil {
		return err
	}
	if len(result.Info) != 1 || result.Info[0].Errno == nil || *result.Info[0].Errno != 0 {
		return errors.New("move not confirmed")
	}
	return nil
}

// CreateOrganizationText 仅处理单分片文本，预创建和合并都拒绝同名。
// 不复用普通上传的断点或秒传，避免继承其覆盖策略。
func (d *BaiduNetdisk) CreateOrganizationText(ctx context.Context, target string, content []byte) error {
	size := int64(len(content))
	if size == 0 || size > DefaultSliceSize {
		return errs.NotSupport
	}
	form := map[string]string{
		"path": target, "size": strconv.FormatInt(size, 10), "isdir": "0",
		"rtype": "0", "autoinit": "1", "block_list": fmt.Sprintf(`["%x"]`, md5.Sum(content)),
	}
	var pre PrecreateResp
	if err := d.organizationRequest(ctx, map[string]string{"method": "precreate"}, form, &pre); err != nil {
		return err
	}
	if pre.ReturnType != 1 || pre.Uploadid == "" || (pre.Path != "" && pre.Path != target) ||
		len(pre.BlockList) > 1 || (len(pre.BlockList) == 1 && pre.BlockList[0] != 0) {
		return errors.New("invalid precreate response")
	}
	if len(pre.BlockList) == 1 {
		server, err := d.getUploadUrl(target, pre.Uploadid)
		if err != nil {
			return err
		}
		access, generation := d.auth.Token(&d.AccessToken)
		params := map[string]string{
			"method": "upload", "access_token": access, "type": "tmpfile",
			"path": target, "uploadid": pre.Uploadid, "partseq": "0",
		}
		section := io.NewSectionReader(bytes.NewReader(content), 0, size)
		if err := d.uploadSlice(ctx, server, params, path.Base(target), section, generation); err != nil {
			return err
		}
	}
	delete(form, "autoinit")
	form["uploadid"] = pre.Uploadid
	var result File
	if err := d.organizationRequest(ctx, map[string]string{"method": "create"}, form, &result); err != nil {
		return err
	}
	if result.FsId == 0 || result.Path != target || result.Size != size || result.Isdir != 0 {
		return errors.New("create not confirmed")
	}
	return nil
}
