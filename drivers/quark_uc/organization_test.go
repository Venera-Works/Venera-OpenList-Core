package quark

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestQuarkOrganizationChecksTaskAndUpload(t *testing.T) {
	old := base.RestyClient
	base.RestyClient = resty.New().SetRetryCount(3)
	t.Cleanup(func() { base.RestyClient = old })
	moves, polls := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		if r.Method == "POST" {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
		}
		response := `{"code":0,"status":200}`
		switch r.URL.Path {
		case "/file/move":
			moves++
			ids, ok := body["filelist"].([]any)
			if !ok || len(ids) != 1 || ids[0] != "f1" || body["to_pdir_fid"] != "d1" {
				t.Error("incorrect file or parent")
			}
			response = `{"code":0,"data":{"task_id":"moving"}}`
		case "/task":
			polls++
			if r.URL.Query().Get("task_id") != "moving" {
				t.Error("incorrect task")
			}
			response = `{"code":0,"data":{"task_id":"moving","status":2}}`
			if polls > 1 {
				response = `{"code":0,"data":{"status":2,"failed_count":1}}`
			}
		case "/file/rename":
			if body["fid"] != "f1" || body["file_name"] != "新卷.cbz" {
				t.Error("incorrect rename")
			}
		case "/file/upload/pre":
			if body["file_name"] != "stage.json" || body["pdir_fid"] != "d1" {
				t.Error("incorrect upload")
			}
			response = `{"code":0,"data":{"task_id":"up1","fid":"created"}}`
		case "/file/update/hash":
			if body["task_id"] != "up1" {
				t.Error("incorrect upload task")
			}
			response = `{"code":0,"data":{"finish":true,"fid":"created"}}`
		case "/file/sort":
			response = `{"code":0,"data":{"list":[{"fid":"a","file_name":"A","file":true},{"fid":"a","file_name":"B","file":true}]},"metadata":{"_total":2}}`
		default:
			t.Error("unexpected request", r.URL.Path)
		}
		io.WriteString(w, response)
	}))
	defer server.Close()
	d := &QuarkOrUC{config: driver.Config{Name: "Quark"}, conf: Conf{api: server.URL}}
	file := &model.Object{ID: "f1", Name: "old.cbz"}
	dir := &model.Object{ID: "d1", IsFolder: true}
	if err := d.MoveOrganizationFile(t.Context(), file, dir); err != nil {
		t.Fatal(err)
	}
	if err := d.RenameOrganizationFile(t.Context(), file, "新卷.cbz"); err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateOrganizationMetadata(t.Context(), dir, "stage.json", []byte("{}"))
	if err != nil || id != "created" {
		t.Fatal(id, err)
	}
	if err = d.MoveOrganizationFile(t.Context(), file, dir); err == nil || moves != 2 || polls != 2 {
		t.Fatal("accepted failed task or replayed move", err, moves, polls)
	}
	if _, err = d.ListForOrganization(t.Context(), dir); err == nil {
		t.Fatal("accepted duplicate file ID")
	}
}
