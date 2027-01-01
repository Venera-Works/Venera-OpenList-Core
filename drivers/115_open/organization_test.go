package _115_open

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestOrganization115UsesIDsAndVerifiesUploadReceipt(t *testing.T) {
	prev, client := conf.Embedded, base.HttpClient
	conf.Embedded = true
	t.Cleanup(func() { conf.Embedded, base.HttpClient = prev, client })
	d := newTestDriver(t, "test", "unused")
	file := &Obj{Fid: "111", Fn: "old.cbz", Fc: "1"}
	dst := &model.Object{ID: "34", IsFolder: true}
	calls := 0
	base.HttpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		body := `{"state":true,"data":{}}`
		switch "https://" + r.URL.Host + r.URL.Path {
		case sdk.ApiFsMove:
			if r.PostForm.Get("file_ids") != "111" || r.PostForm.Get("to_cid") != "34" {
				t.Fatal("wrong move")
			}
		case sdk.ApiFsUpdate:
			if r.PostForm.Get("file_id") != "111" || r.PostForm.Get("file_name") != "新卷.cbz" {
				t.Fatal("wrong rename")
			}
		case sdk.ApiFsUploadInit:
			if r.PostForm.Get("file_name") != "staging.json" || r.PostForm.Get("target") != "U_1_34" {
				t.Fatal("wrong upload parent")
			}
			body = `{"state":true,"data":{"status":2,"file_id":"73"}}`
			if calls == 4 {
				body = `{"state":true,"data":{"status":7,"sign_check":"0-300","sign_key":"k"}}`
			}
		default:
			return nil, fmt.Errorf("unexpected method %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	if err := d.MoveOrganizationFile(t.Context(), file, dst); err != nil {
		t.Fatal(err)
	}
	if err := d.RenameOrganizationFile(t.Context(), file, "新卷.cbz"); err != nil || file.Fn != "old.cbz" {
		t.Fatal(err, file.Fn)
	}
	id, err := d.CreateOrganizationMetadata(t.Context(), dst, "staging.json", []byte("{}"))
	if err != nil || id != "73" {
		t.Fatal(id, err)
	}
	if _, err = d.CreateOrganizationMetadata(t.Context(), dst, "staging.json", []byte("{}")); err == nil {
		t.Fatal("invalid challenge accepted")
	}
	if err = d.MoveOrganizationFile(t.Context(), &Obj{Fid: "4,5", Fc: "1"}, dst); err == nil || calls != 4 {
		t.Fatal("unexpected write", calls, err)
	}
}
