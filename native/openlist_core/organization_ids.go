package openlistcore

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

var errOrganizationUnconfirmed = errors.New("organization result not confirmed")

// 只保存可供核对的路径，不把部分执行当成成功，也不自动重放发生错误的写请求。
type organizationPending struct {
	error
	location string
}

func (e *organizationPending) Unwrap() error { return e.error }

type idOrganizationDriver interface {
	driver.Driver
	driver.IRootId
	CreateOrganizationMetadata(context.Context, model.Obj, string, []byte) (string, error)
}
type splitOrganizationDriver interface {
	RenameOrganizationFile(context.Context, model.Obj, string) error
	MoveOrganizationFile(context.Context, model.Obj, model.Obj) error
}
type combinedOrganizationDriver interface {
	RelocateOrganizationFile(context.Context, model.Obj, model.Obj, model.Obj, string) error
}

type organizationFolder struct {
	dir   model.Obj
	files []model.Obj
}

// 一个 RPC 内共用同一段父目录的查询。写入后绕开普通浏览缓存重新按 ID 列目录。
type organizationLookup struct {
	ctx     context.Context
	driver  idOrganizationDriver
	folders map[string]*organizationFolder
}

func (l *organizationLookup) refresh(folder *organizationFolder) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	var files []model.Obj
	var err error
	if d, ok := l.driver.(interface {
		ListForOrganization(context.Context, model.Obj) ([]model.Obj, error)
	}); ok {
		files, err = d.ListForOrganization(l.ctx, folder.dir)
	} else {
		files, err = l.driver.List(l.ctx, folder.dir, model.ListArgs{Refresh: true})
	}
	if err != nil {
		return err
	}
	ids := make(map[string]bool, len(files))
	for _, entry := range files {
		id := entry.GetID()
		// Google Drive 的快捷方式只占用名称，不暴露实际目标。
		if id == "" && l.driver.Config().Name == "GoogleDrive" && !entry.IsDir() {
			continue
		}
		if id == "" || id == "0" || id == folder.dir.GetID() || ids[id] || entry.GetName() == "" {
			return errOrganizationConflict
		}
		ids[id] = true
	}
	folder.files = files
	return l.ctx.Err()
}

// 同名或仅大小写不同都禁止猜测。按浏览侧相同的名称映射检查冲突。
func (f *organizationFolder) find(name string) (model.Obj, error) {
	var found model.Obj
	for _, entry := range f.files {
		display := model.WrapObjName(entry).GetName()
		if !strings.EqualFold(display, name) {
			continue
		}
		if found != nil || display != name {
			return nil, errOrganizationConflict
		}
		found = entry
	}
	return found, nil
}

func (f *organizationFolder) vacant(name string) bool {
	if utils.MappingName(name) != name {
		return false
	}
	entry, err := f.find(name)
	return err == nil && entry == nil
}

func (l *organizationLookup) folder(dir string) (*organizationFolder, error) {
	if cached := l.folders[dir]; cached != nil {
		return cached, nil
	}
	var obj model.Obj
	if dir == "/" {
		root := l.driver.GetRootId()
		if root == "" {
			return nil, errOrganizationUnsupported
		}
		obj = &model.Object{ID: root, IsFolder: true}
	} else {
		parent, err := l.folder(path.Dir(dir))
		if err != nil {
			return nil, err
		}
		obj, err = parent.find(path.Base(dir))
		if err != nil {
			return nil, err
		}
		if obj == nil || !obj.IsDir() || obj.GetID() == "" {
			return nil, errOrganizationSourceChanged
		}
	}
	f := &organizationFolder{dir: obj}
	if err := l.refresh(f); err != nil {
		return nil, err
	}
	l.folders[dir] = f
	return f, nil
}

func organizeByID(ctx context.Context, storage driver.Driver, method string, args fileArguments) (any, error) {
	d, ok := storage.(idOrganizationDriver)
	if !ok || args.OrganizationProtocol != 1 {
		return nil, errOrganizationUnsupported
	}
	l := organizationLookup{ctx: ctx, driver: d, folders: make(map[string]*organizationFolder)}
	if method == "listForOrganization" {
		dir := strings.TrimSuffix(args.Path, "/")
		if args.Path == "/" {
			dir = "/"
		} else if !organizationFilePath(dir) {
			return nil, errOrganizationUnsupported
		}
		f, err := l.folder(dir)
		if err != nil {
			return nil, err
		}
		items := make([]map[string]any, 0, len(f.files))
		for _, file := range f.files {
			entry := model.WrapObjName(file)
			item := fileData(storage, path.Join(dir, entry.GetName()), entry, true)
			if file.GetID() == "" || model.ObjHasMask(file, model.NoMove|model.NoRename) {
				item["organizationBlocked"] = true
				delete(item, "organizationVersion")
			}
			items = append(items, item)
		}
		return map[string]any{"entries": items}, nil
	}
	target := args.Path
	if method == "moveForOrganization" {
		target = args.Destination
		if !organizationFilePath(args.Path) || args.SourceVersion == "" || args.Path == target {
			return nil, errOrganizationUnsupported
		}
	}
	if !organizationFilePath(target) {
		return nil, errOrganizationUnsupported
	}
	dst, err := l.folder(path.Dir(target))
	if err != nil {
		return nil, err
	}
	name := path.Base(target)
	if !dst.vacant(name) {
		return nil, errOrganizationConflict
	}
	if model.ObjHasMask(dst.dir, model.NoWrite) {
		return nil, errOrganizationUnsupported
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer op.InvalidateEmbeddedPath(storage, target)
	switch method {
	case "mkdirForOrganization":
		err = l.mkdir(dst, name)
	case "createOrganizationText":
		if !(name == "metadata.json" || strings.HasSuffix(name, ".metadata.json")) ||
			len(args.Content) > 1<<20 || !utf8.ValidString(args.Content) ||
			!strings.HasPrefix(strings.TrimSpace(args.Content), "{") || !json.Valid([]byte(args.Content)) {
			return nil, errOrganizationUnsupported
		}
		err = l.create(dst, target, []byte(args.Content))
	case "moveForOrganization":
		src, err := l.folder(path.Dir(args.Path))
		if err != nil {
			return nil, err
		}
		file, err := src.find(path.Base(args.Path))
		if err != nil {
			return nil, err
		}
		if file == nil || file.IsDir() || model.ObjHasMask(file, model.NoMove|model.NoRename) ||
			organizationVersion(storage, file) != args.SourceVersion {
			return nil, errOrganizationSourceChanged
		}
		if src != dst && src.dir.GetID() == dst.dir.GetID() {
			return nil, errOrganizationConflict
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		defer op.InvalidateEmbeddedPath(storage, args.Path)
		if err = l.move(src, dst, file, args.Path, target); err != nil {
			return nil, err
		}
		return map[string]any{"moved": true}, nil
	default:
		return nil, errOrganizationUnsupported
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"created": true}, nil
}

func (l *organizationLookup) mkdir(dst *organizationFolder, name string) error {
	var id string
	var err error
	switch d := l.driver.(type) {
	case interface {
		CreateOrganizationDirectory(context.Context, model.Obj, string) (string, error)
	}:
		id, err = d.CreateOrganizationDirectory(l.ctx, dst.dir, name)
	case driver.MkdirResult:
		var obj model.Obj
		obj, err = d.MakeDir(l.ctx, dst.dir, name)
		if err == nil {
			if obj == nil || obj.GetID() == "" {
				return errOrganizationUnconfirmed
			}
			id = obj.GetID()
		}
	case driver.Mkdir:
		err = d.MakeDir(l.ctx, dst.dir, name)
	default:
		return errOrganizationUnsupported
	}
	if err != nil {
		return err
	}
	created, err := l.created(dst, name, id)
	if err != nil {
		return err
	}
	if !created.IsDir() {
		return errOrganizationUnconfirmed
	}
	return nil
}

func (l *organizationLookup) created(dst *organizationFolder, name, id string) (model.Obj, error) {
	old := dst.files
	if err := l.refresh(dst); err != nil {
		return nil, err
	}
	file, err := dst.find(name)
	if err != nil {
		return nil, err
	}
	if file == nil || file.GetID() == "" || (id != "" && file.GetID() != id) {
		return nil, errOrganizationUnconfirmed
	}
	for _, prior := range old {
		if prior.GetID() == file.GetID() {
			return nil, errOrganizationConflict
		}
	}
	return file, nil
}

func (l *organizationLookup) create(dst *organizationFolder, target string, content []byte) (err error) {
	name := path.Base(target)
	upload := name
	split, staged := l.driver.(splitOrganizationDriver)
	if staged {
		// 普通上传不保证拒绝重名。用未占用的随机名上传，确认为新文件后才改名。
		upload = "venera-organize-" + rand.Text() + ".tmp.json"
		if !dst.vacant(upload) {
			return errOrganizationConflict
		}
		temp := path.Join(path.Dir(target), upload)
		defer op.InvalidateEmbeddedPath(l.driver, temp)
		defer func() {
			if err != nil {
				err = &organizationPending{err, temp}
			}
		}()
	}
	id, err := l.driver.CreateOrganizationMetadata(l.ctx, dst.dir, upload, content)
	if err != nil {
		return err
	}
	file, err := l.created(dst, upload, id)
	if err != nil {
		return err
	}
	if file.IsDir() || file.GetSize() != int64(len(content)) {
		return errOrganizationUnconfirmed
	}
	actual := file.GetHash()
	sha := actual.GetHash(utils.SHA1)
	if sha != "" && !strings.EqualFold(sha, fmt.Sprintf("%x", sha1.Sum(content))) {
		return errOrganizationUnconfirmed
	}
	md := actual.GetHash(utils.MD5)
	if len(md) == 32 && !strings.EqualFold(md, fmt.Sprintf("%x", md5.Sum(content))) {
		return errOrganizationUnconfirmed
	}
	// 秒传可能没有返回 ID。仅允许在随机临时名下按新 ID、长度和完整摘要核实。
	if id == "" && (!staged || (sha == "" && len(md) != 32)) {
		return errOrganizationUnconfirmed
	}
	if !staged {
		return nil
	}
	if !dst.vacant(name) {
		return errOrganizationConflict
	}
	if err = split.RenameOrganizationFile(l.ctx, file, name); err != nil {
		return err
	}
	_, err = l.confirm(dst, dst, file, upload, name)
	return err
}

// 每次修改后按原 ID、目标全名、大小及可用的内容摘要确认结果，禁止把自动追加后缀当成成功。
func (l *organizationLookup) confirm(src, dst *organizationFolder, file model.Obj, oldName, name string) (model.Obj, error) {
	if err := l.refresh(dst); err != nil {
		return nil, err
	}
	current, err := dst.find(name)
	if err != nil {
		return nil, err
	}
	if current == nil || current.IsDir() || current.GetID() != file.GetID() || current.GetSize() != file.GetSize() {
		return nil, errOrganizationUnconfirmed
	}
	for _, alg := range []*utils.HashType{utils.SHA1, utils.MD5, utils.SHA256} {
		if hash := file.GetHash().GetHash(alg); hash != "" && !strings.EqualFold(hash, current.GetHash().GetHash(alg)) {
			return nil, errOrganizationUnconfirmed
		}
	}
	if src != dst {
		if err := l.refresh(src); err != nil {
			return nil, err
		}
		for _, entry := range src.files {
			if entry.GetID() == file.GetID() {
				return nil, errOrganizationUnconfirmed
			}
		}
	}
	if other, err := src.find(oldName); err != nil || other != nil {
		return nil, errOrganizationUnconfirmed
	}
	return current, nil
}

func (l *organizationLookup) move(src, dst *organizationFolder, file model.Obj, source, target string) (err error) {
	oldName, name := path.Base(source), path.Base(target)
	if d, ok := l.driver.(combinedOrganizationDriver); ok {
		if err := d.RelocateOrganizationFile(l.ctx, file, src.dir, dst.dir, name); err != nil {
			return err
		}
		_, err = l.confirm(src, dst, file, oldName, name)
		return err
	}
	d, ok := l.driver.(splitOrganizationDriver)
	if !ok {
		return errOrganizationUnsupported
	}
	if src != dst && name != oldName {
		// 两步操作优先先移后改名。若中间位置已被占用，则尝试先改名。
		moveFirst := dst.vacant(oldName)
		intermediate := path.Join(path.Dir(target), oldName)
		if !moveFirst {
			if !src.vacant(name) {
				return errOrganizationConflict
			}
			intermediate = path.Join(path.Dir(source), name)
		}
		defer op.InvalidateEmbeddedPath(l.driver, intermediate)
		defer func() {
			if err != nil {
				err = &organizationPending{err, intermediate}
			}
		}()
		if moveFirst {
			if err = d.MoveOrganizationFile(l.ctx, file, dst.dir); err != nil {
				return err
			}
			file, err = l.confirm(src, dst, file, oldName, oldName)
			src = dst
		} else {
			if err = d.RenameOrganizationFile(l.ctx, file, name); err != nil {
				return err
			}
			file, err = l.confirm(src, src, file, oldName, name)
			if err == nil {
				// 先改名时，第一步的写后核对只刷新了源目录。
				err = l.refresh(dst)
			}
			oldName = name
		}
		if err != nil {
			return err
		}
		if !dst.vacant(name) {
			return errOrganizationConflict
		}
		if err = l.ctx.Err(); err != nil {
			return err
		}
	}
	if src == dst {
		err = d.RenameOrganizationFile(l.ctx, file, name)
	} else {
		err = d.MoveOrganizationFile(l.ctx, file, dst.dir)
	}
	if err != nil {
		return err
	}
	_, err = l.confirm(src, dst, file, oldName, name)
	return err
}
