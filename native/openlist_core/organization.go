package openlistcore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"

	"github.com/OpenListTeam/OpenList/v4/drivers/onedrive"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

var (
	errOrganizationUnsupported   = errors.New("unsupported organization operation")
	errOrganizationConflict      = errors.New("organization destination exists")
	errOrganizationSourceChanged = errors.New("organization source changed")
	organizationDrivers          = map[string]map[string]bool{
		"BaiduNetdisk": {"move": true, "create": true},
		"Onedrive":     {"move": true, "create": true},
		"115 Open":     {"move": true, "create": true, "idDirectories": true},
		"123 Open":     {"move": true, "create": true, "idDirectories": true},
		"Quark":        {"move": true, "create": true, "idDirectories": true},
		"GoogleDrive":  {"move": true, "create": true, "idDirectories": true},
	}
)

// 仅接受由驱动原生拒绝重名的操作。普通 op.Put 可替换已有文件，不能作为后备。
type organizationDriver interface {
	driver.Driver
	driver.IRootPath
	MoveForOrganization(context.Context, model.Obj, string) error
	CreateOrganizationText(context.Context, string, []byte) error
}

func organizationVersion(storage driver.Driver, entry model.Obj) string {
	if entry.IsDir() || !organizationDrivers[storage.Config().Name]["move"] ||
		entry.GetID() == "" || entry.GetID() == "0" || entry.ModTime().Unix() <= 0 {
		return ""
	}
	var tag string
	if organizationDrivers[storage.Config().Name]["idDirectories"] {
		tag = entry.GetName() + ":" + entry.GetHash().String()
	}
	if storage.Config().Name == "Onedrive" {
		obj, ok := entry.(*onedrive.Object)
		if !ok || obj.ETag == "" || obj.ETag == "*" || strings.HasPrefix(obj.ETag, "W/") {
			return ""
		}
		tag = obj.ETag
	}
	// 版本仅用于同一账号、同一路径的复核，不改变原有 eTag 和缓存语义。
	value := fmt.Sprintf("%q:%q:%q:%d:%d:%q", storage.GetStorage().MountPath, entry.GetPath(),
		entry.GetID(), entry.GetSize(), entry.ModTime().UnixMilli(), tag)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func organizationFilePath(p string) bool {
	return p != "/" && p == remotePath(p) && !strings.Contains(p, "\\") && strings.IndexFunc(p, unicode.IsControl) == -1
}

func organizeFile(ctx context.Context, storage driver.Driver, method string, args fileArguments) (any, error) {
	if organizationDrivers[storage.Config().Name]["idDirectories"] {
		return organizeByID(ctx, storage, method, args)
	}
	if method != "moveForOrganization" && method != "createOrganizationText" {
		return nil, errOrganizationUnsupported
	}
	d, ok := storage.(organizationDriver)
	if !ok || args.OrganizationProtocol != 1 || !organizationFilePath(args.Path) {
		return nil, errOrganizationUnsupported
	}
	support := organizationDrivers[storage.Config().Name]
	move := method == "moveForOrganization"
	dest := args.Path
	if move {
		dest = args.Destination
		if !support["move"] || args.SourceVersion == "" || !organizationFilePath(dest) || dest == args.Path {
			return nil, errOrganizationUnsupported
		}
	} else if !support["create"] {
		return nil, errOrganizationUnsupported
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 两个驱动都按完整路径列目录。直接访问驱动，避开目录缓存和并发中的旧查询。
	root := d.GetRootPath()
	if !path.IsAbs(root) {
		return nil, errOrganizationUnsupported
	}
	list := func(dir string) ([]model.Obj, error) {
		return d.List(ctx, &model.Object{Path: dir, IsFolder: true}, model.ListArgs{Refresh: true})
	}
	target := path.Join(root, dest)
	entries, err := list(path.Dir(target))
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.GetName(), path.Base(target)) {
			return nil, errOrganizationConflict
		}
	}
	// 远端可能已执行但响应丢失，错误路径同样要清除缓存。
	defer op.InvalidateEmbeddedPath(storage, dest)
	if !move {
		if err := d.CreateOrganizationText(ctx, target, []byte(args.Content)); err != nil {
			return nil, err
		}
		return map[string]any{"created": true}, nil
	}

	source := path.Join(root, args.Path)
	if path.Dir(source) != path.Dir(target) {
		entries, err = list(path.Dir(source))
		if err != nil {
			return nil, err
		}
	}
	var current model.Obj
	for _, entry := range entries {
		if entry.GetName() != path.Base(source) {
			continue
		}
		if current != nil || entry.GetPath() != source || organizationVersion(storage, entry) != args.SourceVersion {
			return nil, errOrganizationSourceChanged
		}
		current = entry
	}
	if current == nil {
		return nil, errOrganizationSourceChanged
	}
	defer op.InvalidateEmbeddedPath(storage, args.Path)
	if err := d.MoveForOrganization(ctx, current, target); err != nil {
		return nil, err
	}
	return map[string]any{"moved": true}, nil
}
