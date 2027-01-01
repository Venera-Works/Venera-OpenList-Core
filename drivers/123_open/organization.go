package _123_open

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
)

// 目标目录允许根目录 0，解析失败不能按 0 处理。
func organizationID(obj model.Obj, directory bool) (int64, error) {
	id, err := strconv.ParseInt(obj.GetID(), 10, 64)
	if err != nil || id < 0 || (!directory && id == 0) || obj.IsDir() != directory {
		return 0, errs.NotSupport
	}
	return id, nil
}

func (d *Open123) RenameOrganizationFile(ctx context.Context, file model.Obj, name string) error {
	id, err := organizationID(file, false)
	if err != nil {
		return err
	}
	return d.rename(ctx, id, name)
}

func (d *Open123) MoveOrganizationFile(ctx context.Context, file, targetDir model.Obj) error {
	id, err := organizationID(file, false)
	if err != nil {
		return err
	}
	parentID, err := organizationID(targetDir, true)
	if err != nil {
		return err
	}
	return d.move(ctx, id, parentID)
}

// CreateOrganizationMetadata 上传唯一临时名，返回供调用方回查的新文件 ID。
// 上传 V2 的 duplicate=1 保留两者，发生冲突时自动加后缀，不能使用普通上传的 2（覆盖）。
func (d *Open123) CreateOrganizationMetadata(ctx context.Context, parent model.Obj, name string, content []byte) (string, error) {
	parentID, err := organizationID(parent, true)
	if err != nil {
		return "", err
	}
	if len(content) == 0 || len(content) > 1<<20 {
		return "", errs.NotSupport
	}
	size := int64(len(content))
	created, err := d.create(ctx, parentID, name, fmt.Sprintf("%x", md5.Sum(content)), size, 1, false)
	if err != nil {
		return "", err
	}
	if created.Data.Reuse {
		if created.Data.FileID <= 0 {
			return "", errors.New("missing 123 metadata file ID")
		}
		return strconv.FormatInt(created.Data.FileID, 10), nil
	}
	if created.Data.PreuploadID == "" || created.Data.SliceSize <= 0 ||
		len(created.Data.Servers) == 0 || created.Data.Servers[0] == "" {
		return "", errors.New("invalid 123 upload initialization")
	}
	file := &stream.FileStream{
		Ctx: ctx, Obj: &model.Object{Name: name, Size: size}, Reader: bytes.NewReader(content),
	}
	if err := d.Upload(ctx, file, created, func(float64) {}); err != nil {
		return "", err
	}
	// 只对明确的未完成回执继续轮询，授权、限流和不确定结果直接交给调用方。
	for range 60 {
		result, err := d.complete(ctx, created.Data.PreuploadID)
		if err != nil {
			return "", err
		}
		if result.Data.Completed {
			if result.Data.FileID <= 0 {
				return "", errors.New("missing 123 metadata file ID")
			}
			return strconv.FormatInt(result.Data.FileID, 10), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", errors.New("123 metadata upload completion timeout")
}
