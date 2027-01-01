package _115_open

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	netutil "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

// 115 的移动接口允许逗号分隔多个 ID。整理时只允许一个文件，目录可为根目录 0。
func organizationID(obj model.Obj, directory bool) bool {
	id, err := strconv.ParseUint(obj.GetID(), 10, 64)
	return err == nil && (directory || id != 0) && directory == obj.IsDir()
}

func (d *Open115) RenameOrganizationFile(ctx context.Context, file model.Obj, name string) error {
	if !organizationID(file, false) {
		return errs.NotSupport
	}
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	// 常规 Rename 会原地修改源对象，整理需要保留复核前的文件快照。
	_, err := d.writeClient().UpdateFile(ctx, &sdk.UpdateFileReq{FileID: file.GetID(), FileName: name})
	return err
}

func (d *Open115) MoveOrganizationFile(ctx context.Context, file, targetDir model.Obj) error {
	if !organizationID(file, false) || !organizationID(targetDir, true) {
		return errs.NotSupport
	}
	return d.Move(ctx, file, targetDir)
}

// CreateOrganizationMetadata 只上传调用方分配的唯一临时名。115 无排他上传选项，
// 若成功回执未提供 ID，调用方须按临时名、长度和 SHA1 回查，之后才能改名。
func (d *Open115) CreateOrganizationMetadata(ctx context.Context, parent model.Obj, name string, content []byte) (string, error) {
	if !organizationID(parent, true) || len(content) == 0 || len(content) > 1<<20 {
		return "", errs.NotSupport
	}
	request := &sdk.UploadInitReq{
		FileName: name, FileSize: int64(len(content)), Target: parent.GetID(),
		FileID: fmt.Sprintf("%X", sha1.Sum(content)),
		PreID:  fmt.Sprintf("%X", sha1.Sum(content[:min(len(content), 128<<10)])),
	}
	if err := d.WaitLimit(ctx); err != nil {
		return "", err
	}
	init, err := d.writeClient().UploadInit(ctx, request)
	if err != nil {
		return "", err
	}
	if init.Status == 6 || init.Status == 7 || init.Status == 8 {
		first, last, ok := strings.Cut(init.SignCheck, "-")
		start, startErr := strconv.Atoi(first)
		end, endErr := strconv.Atoi(last)
		if !ok || startErr != nil || endErr != nil || start < 0 || end < start || end >= len(content) || init.SignKey == "" {
			return "", errors.New("invalid 115 upload challenge")
		}
		request.SignKey = init.SignKey
		request.SignVal = fmt.Sprintf("%X", sha1.Sum(content[start:end+1]))
		if err := d.WaitLimit(ctx); err != nil {
			return "", err
		}
		init, err = d.writeClient().UploadInit(ctx, request)
		if err != nil {
			return "", err
		}
	}
	if init.Status == 2 {
		return init.FileID, nil
	}
	callback := init.Callback.Value
	if init.Status != 1 || init.Bucket == "" || init.Object == "" || callback == nil || callback.Callback == "" || callback.CallbackVar == "" {
		return "", errors.New("invalid 115 upload initialization")
	}
	if err := d.WaitLimit(ctx); err != nil {
		return "", err
	}
	token, err := d.client().UploadGetToken(ctx)
	if err != nil {
		return "", err
	}
	client, err := netutil.NewOSSClient(token.Endpoint, token.AccessKeyId, token.AccessKeySecret, oss.SecurityToken(token.SecurityToken))
	if err != nil {
		return "", err
	}
	bucket, err := client.Bucket(init.Bucket)
	if err != nil {
		return "", err
	}
	var body []byte
	err = bucket.PutObject(init.Object, driver.NewLimitedUploadStream(ctx, bytes.NewReader(content)),
		oss.WithContext(ctx), oss.ContentLength(int64(len(content))),
		oss.Callback(base64.StdEncoding.EncodeToString([]byte(callback.Callback))),
		oss.CallbackVar(base64.StdEncoding.EncodeToString([]byte(callback.CallbackVar))),
		oss.CallbackResult(&body))
	if err != nil {
		return "", err
	}
	var reply struct {
		State bool `json:"state"`
		Data  struct {
			FileID json.Number `json:"file_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || !reply.State {
		return "", errors.New("115 metadata upload not confirmed")
	}
	return reply.Data.FileID.String(), nil
}
