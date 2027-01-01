package _123_open

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestOrganization123KeepsBothAndRejectsMissingUploadID(t *testing.T) {
	oldClient, move, rename, create := base.RestyClient, Move, Rename, UploadCreate
	base.RestyClient = resty.New()
	t.Cleanup(func() { base.RestyClient, Move, Rename, UploadCreate = oldClient, move, rename, create })
	var count int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		count++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/move":
			ids, ok := body["fileIDs"].([]any)
			if !ok || len(ids) != 1 || ids[0] != float64(13) || body["toParentFileID"] != float64(79) {
				t.Error("wrong move")
			}
		case "/rename":
			if body["fileId"] != float64(13) || body["fileName"] != "新卷.cbz" {
				t.Error("wrong file name")
			}
		case "/create":
			if body["duplicate"] != float64(1) || body["parentFileId"] != float64(79) || body["containDir"] != false {
				t.Error("unsafe create")
			}
			if count == 3 {
				io.WriteString(w, `{"code":0,"data":{"fileID":17,"reuse":true}}`)
			} else {
				io.WriteString(w, `{"code":0,"data":{"reuse":true}}`)
			}
			return
		default:
			t.Error("unexpected endpoint")
		}
		io.WriteString(w, `{"code":0,"data":{}}`)
	}))
	defer server.Close()
	Move = InitApiInfo(server.URL+"/move", 0)
	Rename = InitApiInfo(server.URL+"/rename", 0)
	UploadCreate = InitApiInfo(server.URL+"/create", 0)
	d := &Open123{tm: &tokenManager{}, Addition: Addition{AccessToken: "fixture"}}
	file := File{FileId: 13, FileName: "old.cbz"}
	parent := &model.Object{ID: "79", IsFolder: true}
	if err := d.MoveOrganizationFile(t.Context(), file, parent); err != nil {
		t.Fatal(err)
	}
	if err := d.RenameOrganizationFile(t.Context(), file, "新卷.cbz"); err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateOrganizationMetadata(t.Context(), parent, "stage.json", []byte("{}"))
	if err != nil || id != "17" {
		t.Fatal(id, err)
	}
	if _, err = d.CreateOrganizationMetadata(t.Context(), parent, "stage.json", []byte("{}")); err == nil {
		t.Fatal("accepted missing ID")
	}
	if err = d.MoveOrganizationFile(t.Context(), file, &model.Object{ID: "bad", IsFolder: true}); err == nil || count != 4 {
		t.Fatal(err, count)
	}
}
