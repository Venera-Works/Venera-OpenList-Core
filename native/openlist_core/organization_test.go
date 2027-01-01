package openlistcore

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

type organizationFixture struct {
	driver.Driver
	store          model.Storage
	files          map[string][]model.Obj
	moved, created string
}

func (d *organizationFixture) Config() driver.Config      { return driver.Config{Name: "BaiduNetdisk"} }
func (d *organizationFixture) GetStorage() *model.Storage { return &d.store }
func (d *organizationFixture) GetRootPath() string        { return "/books" }
func (d *organizationFixture) List(_ context.Context, dir model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	return d.files[dir.GetPath()], nil
}
func (d *organizationFixture) MoveForOrganization(_ context.Context, file model.Obj, dest string) error {
	d.moved = file.GetPath() + " -> " + dest
	return nil
}
func (d *organizationFixture) CreateOrganizationText(_ context.Context, dest string, data []byte) error {
	d.created = dest + " " + string(data)
	return nil
}

func TestOrganizationRejectsChangedSourceAndOccupiedDestination(t *testing.T) {
	file := &model.Object{ID: "1", Name: "A.cbz", Path: "/books/A.cbz", Size: 90, Modified: time.Unix(100, 0)}
	d := &organizationFixture{store: model.Storage{MountPath: "/test-org"}, files: map[string][]model.Obj{"/books": {file}}}
	args := fileArguments{OrganizationProtocol: 1, Path: "/A.cbz", SourceVersion: organizationVersion(d, file), Destination: "/Series/01.cbz"}
	move := func(want error) {
		t.Helper()
		_, err := organizeFile(context.Background(), d, "moveForOrganization", args)
		if !errors.Is(err, want) || want != nil && d.moved != "" {
			t.Fatalf("move: %s, err: %v, want: %v", d.moved, err, want)
		}
	}
	file.ID = "2"
	move(errOrganizationSourceChanged)
	file.ID = "1"
	d.files["/books/Series"] = []model.Obj{&model.Object{Name: "01.CBZ"}}
	move(errOrganizationConflict)
	delete(d.files, "/books/Series")
	move(nil)
	if d.moved != "/books/A.cbz -> /books/Series/01.cbz" {
		t.Fatal(d.moved)
	}
}

func TestOrganizationPathsAndExclusiveCreation(t *testing.T) {
	d := &organizationFixture{store: model.Storage{MountPath: "/test-org"}, files: map[string][]model.Obj{"/books": {&model.Object{Name: "metadata.json"}}}}
	args := fileArguments{OrganizationProtocol: 1, Content: "{}"}
	for _, name := range []string{"", "/", "other", "/../other", "/a/./x", "/a//b", "/a\\b", "/a\nb"} {
		args.Path = name
		if _, err := organizeFile(context.Background(), d, "createOrganizationText", args); !errors.Is(err, errOrganizationUnsupported) {
			t.Fatalf("%q: %v", name, err)
		}
	}
	args.Path = "/metadata.json"
	if _, err := organizeFile(context.Background(), d, "createOrganizationText", args); !errors.Is(err, errOrganizationConflict) || d.created != "" {
		t.Fatalf("conflict: %v, wrote: %q", err, d.created)
	}
	args.Path = "/Series/metadata.json"
	if _, err := organizeFile(context.Background(), d, "createOrganizationText", args); err != nil || d.created != "/books/Series/metadata.json {}" {
		t.Fatalf("create: %v, wrote: %q", err, d.created)
	}
}

// 模拟使用文件 ID、允许同名的网盘。各次列表返回独立快照，写回后应重新列目录。
type idFixture struct {
	driver.Driver
	store                                               model.Storage
	folders                                             map[string][]model.Object
	ops                                                 []string
	stopRename, suffix, duplicate, badDigest, noReceipt bool
	occupyAfterRename                                   bool
}

func fixtureFile(id, name string, dir bool) model.Object {
	return model.Object{ID: id, Name: name, IsFolder: dir, Modified: time.Unix(900, 0), Size: 11}
}
func newIDFixture() *idFixture {
	return &idFixture{store: model.Storage{MountPath: "/org-test"}, folders: map[string][]model.Object{
		"0":   {fixtureFile("100", "图书", true)},
		"100": {fixtureFile("200", "子目录", true), fixtureFile("1", "A.cbz", false)},
		"200": {},
	}}
}
func (d *idFixture) Config() driver.Config      { return driver.Config{Name: "115 Open"} }
func (d *idFixture) GetStorage() *model.Storage { return &d.store }
func (d *idFixture) GetRootId() string          { return "0" }
func (d *idFixture) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	if !args.Refresh || !dir.IsDir() {
		return nil, errors.New("invalid list")
	}
	var entries []model.Obj
	for _, obj := range d.folders[dir.GetID()] {
		entries = append(entries, &obj)
	}
	return entries, ctx.Err()
}
func (d *idFixture) change(file model.Obj, folder, name string) error {
	for key, entries := range d.folders {
		for i, entry := range entries {
			if entry.ID != file.GetID() {
				continue
			}
			if folder == "" {
				folder = key
			}
			if name != "" {
				entry.Name = name
			}
			if d.suffix {
				entry.Name += "(1)"
			}
			entry.Modified = entry.Modified.Add(time.Minute)
			d.folders[key] = append(entries[:i], entries[i+1:]...)
			d.folders[folder] = append(d.folders[folder], entry)
			if d.duplicate {
				entry.ID = "different"
				d.folders[folder] = append(d.folders[folder], entry)
			}
			return nil
		}
	}
	return errors.New("missing ID")
}
func (d *idFixture) MoveOrganizationFile(_ context.Context, file, parent model.Obj) error {
	d.ops = append(d.ops, "move:"+parent.GetID())
	return d.change(file, parent.GetID(), "")
}
func (d *idFixture) RenameOrganizationFile(_ context.Context, file model.Obj, name string) error {
	d.ops = append(d.ops, "rename:"+name)
	if d.stopRename {
		return errors.New("unconfirmed")
	}
	if d.occupyAfterRename {
		d.folders["200"] = append(d.folders["200"], fixtureFile("new", name, false))
	}
	return d.change(file, "", name)
}
func (d *idFixture) MakeDir(_ context.Context, dir model.Obj, name string) error {
	d.ops = append(d.ops, "mkdir:"+dir.GetID())
	d.folders[dir.GetID()] = append(d.folders[dir.GetID()], fixtureFile("333", name, true))
	return nil
}
func (d *idFixture) CreateOrganizationMetadata(_ context.Context, parent model.Obj, name string, content []byte) (string, error) {
	d.ops = append(d.ops, "upload:"+name)
	file := fixtureFile("77", name, false)
	file.Size = int64(len(content))
	if d.badDigest {
		content = []byte("different")
	}
	file.HashInfo = utils.NewHashInfo(utils.SHA1, fmt.Sprintf("%x", sha1.Sum(content)))
	d.folders[parent.GetID()] = append(d.folders[parent.GetID()], file)
	if d.noReceipt {
		return "", nil
	}
	return file.ID, nil
}
func (d *idFixture) moveArgs() fileArguments {
	return fileArguments{OrganizationProtocol: 1, Path: "/图书/A.cbz", Destination: "/图书/子目录/B.cbz", SourceVersion: organizationVersion(d, &d.folders["100"][1])}
}
func TestOrganizationIDDirectoriesAndTwoStepMove(t *testing.T) {
	for _, renameFirst := range []bool{false, true} {
		d := newIDFixture()
		if renameFirst {
			d.folders["200"] = []model.Object{fixtureFile("3", "A.cbz", false)}
		}
		args := d.moveArgs()
		result, err := organizeFile(t.Context(), d, "listForOrganization", fileArguments{OrganizationProtocol: 1, Path: "/图书/"})
		if err != nil {
			t.Fatal(err)
		}
		file := result.(map[string]any)["entries"].([]map[string]any)[1]
		if file["path"] != args.Path || file["organizationVersion"] != args.SourceVersion {
			t.Fatal(file)
		}
		_, err = organizeFile(t.Context(), d, "moveForOrganization", args)
		if err != nil {
			t.Fatal(err)
		}
		want := "move:200,rename:B.cbz"
		if renameFirst {
			want = "rename:B.cbz,move:200"
		}
		if strings.Join(d.ops, ",") != want || len(d.folders["100"]) != 1 {
			t.Fatal(d.ops)
		}
	}
	d := newIDFixture()
	_, err := organizeFile(t.Context(), d, "mkdirForOrganization", fileArguments{OrganizationProtocol: 1, Path: "/图书/新建"})
	if err != nil || strings.Join(d.ops, ",") != "mkdir:100" {
		t.Fatal(err, d.ops)
	}
}
func TestOrganizationIDRejectsAmbiguousPathsAndStaleVersion(t *testing.T) {
	for _, change := range []func(*idFixture){
		func(d *idFixture) { d.folders["0"] = append(d.folders["0"], fixtureFile("300", "图书", true)) },
		func(d *idFixture) { d.folders["100"][1].ID = "stale" },
		func(d *idFixture) { d.folders["100"][1].Modified = time.Unix(1000, 0) },
		func(d *idFixture) { d.folders["200"] = []model.Object{fixtureFile("7", "b.cbz", false)} },
		func(d *idFixture) {
			d.folders["200"] = []model.Object{fixtureFile("3", "A.cbz", false)}
			d.folders["100"] = append(d.folders["100"], fixtureFile("4", "B.cbz", false))
		},
	} {
		d := newIDFixture()
		args := d.moveArgs()
		change(d)
		if _, err := organizeFile(t.Context(), d, "moveForOrganization", args); err == nil || len(d.ops) != 0 {
			t.Fatal(err, d.ops)
		}
	}
}
func TestOrganizationIDRejectsUnconfirmedAndReportsIntermediate(t *testing.T) {
	race := newIDFixture()
	race.folders["200"] = []model.Object{fixtureFile("3", "A.cbz", false)}
	race.occupyAfterRename = true
	_, err := organizeFile(t.Context(), race, "moveForOrganization", race.moveArgs())
	if !errors.Is(err, errOrganizationConflict) || len(race.ops) != 1 || errorResponse(err).OrganizationPath != "/图书/B.cbz" {
		t.Fatalf("目标被占用后仍进行了移动: %v, %v", race.ops, err)
	}
	for _, option := range []string{"duplicate", "suffix", "interrupted"} {
		d := newIDFixture()
		d.duplicate = option == "duplicate"
		d.suffix = option == "suffix"
		d.stopRename = option == "interrupted"
		_, err := organizeFile(t.Context(), d, "moveForOrganization", d.moveArgs())
		if err == nil || errorResponse(err).OrganizationPath != "/图书/子目录/A.cbz" {
			t.Fatalf("%s: %v", option, err)
		}
		if option != "interrupted" && len(d.ops) != 1 {
			t.Fatalf("continued after ambiguous receipt: %v", d.ops)
		}
	}
}
func TestOrganizationIDStagedMetadataChecksDigestAndOccupancy(t *testing.T) {
	for _, bad := range []bool{false, true} {
		d := newIDFixture()
		d.noReceipt = true
		d.badDigest = bad
		args := fileArguments{OrganizationProtocol: 1, Path: "/图书/metadata.json", Content: "{}"}
		_, err := organizeFile(t.Context(), d, "createOrganizationText", args)
		if !strings.HasPrefix(d.ops[0], "upload:venera-organize-") {
			t.Fatal(d.ops)
		}
		if bad {
			if !errors.Is(err, errOrganizationUnconfirmed) || len(d.ops) != 1 {
				t.Fatal(err, d.ops)
			}
			continue
		}
		if err != nil || len(d.ops) != 2 || d.ops[1] != "rename:metadata.json" {
			t.Fatal(err, d.ops)
		}
		_, err = organizeFile(t.Context(), d, "createOrganizationText", args)
		if !errors.Is(err, errOrganizationConflict) || len(d.ops) != 2 {
			t.Fatal(err, d.ops)
		}
	}
}
