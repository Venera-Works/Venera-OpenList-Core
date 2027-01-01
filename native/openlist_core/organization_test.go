package openlistcore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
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
