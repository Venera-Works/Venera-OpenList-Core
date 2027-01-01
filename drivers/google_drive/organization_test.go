package google_drive

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

type organizationTransport func(*http.Request) (*http.Response, error)

func (f organizationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGoogleOrganizationParentShortcutAndMultipart(t *testing.T) {
	old := base.RestyClient
	t.Cleanup(func() { base.RestyClient = old })
	writes := 0
	shortcut := false
	base.RestyClient = resty.New().SetTransport(organizationTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if q.Get("supportsAllDrives") != "true" {
			t.Fatal("shared drives disabled")
		}
		body := ""
		switch r.Method + " " + r.URL.Path {
		case "GET /drive/v3/files/root":
			body = `{"id":"real-parent","mimeType":"application/vnd.google-apps.folder","driveId":"shared"}`
		case "GET /drive/v3/files":
			if q.Get("driveId") != "shared" || q.Get("corpora") != "drive" || !strings.Contains(q.Get("q"), "'real-parent' in parents") {
				t.Fatal(q)
			}
			body = `{"files":[{"name":"别名","id":"shortcut","mimeType":"application/vnd.google-apps.shortcut","shortcutDetails":{"targetId":"outside","targetMimeType":"application/vnd.google-apps.folder"}},{"name":"工作","id":"target","mimeType":"application/vnd.google-apps.folder"}]}`
		case "GET /drive/v3/files/book":
			body = `{"id":"book","name":"Book.cbz","mimeType":"application/zip","parents":["real-parent"]}`
			if shortcut {
				body = `{"id":"book","name":"Book.cbz","mimeType":"application/vnd.google-apps.shortcut","parents":["real-parent"]}`
			}
		case "PATCH /drive/v3/files/book":
			writes++
			var data struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Name != "新卷.cbz" ||
				q.Get("removeParents") != "real-parent" || q.Get("addParents") != "target" {
				t.Fatal(err, q, data)
			}
			body = `{"id":"book"}`
		case "POST /upload/drive/v3/files":
			writes++
			kind, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || kind != "multipart/related" || q.Get("uploadType") != "multipart" {
				t.Fatal(err, kind)
			}
			reader := multipart.NewReader(r.Body, params["boundary"])
			part, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			var data struct {
				Name    string
				Parents []string
			}
			if err := json.NewDecoder(part).Decode(&data); err != nil || data.Name != "metadata.json" || len(data.Parents) != 1 || data.Parents[0] != "target" {
				t.Fatal(err, data)
			}
			payload, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(payload)
			if err != nil || string(content) != "{}" {
				t.Fatal(err, string(content))
			}
			body = `{"id":"created"}`
		default:
			t.Fatal(r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}))
	d := &GoogleDrive{AccessToken: "fixture"}
	root := &model.Object{ID: "root", IsFolder: true}
	children, err := d.ListForOrganization(t.Context(), root)
	if err != nil || len(children) != 2 || children[0].IsDir() || children[0].GetID() != "" || children[0].GetName() != "别名" {
		t.Fatal(err, children)
	}
	dest := children[1]
	file := &model.Object{ID: "book", Name: "Book.cbz"}
	if err = d.RelocateOrganizationFile(t.Context(), file, root, dest, "新卷.cbz"); err != nil {
		t.Fatal(err)
	}
	id, err := d.CreateOrganizationMetadata(t.Context(), dest, "metadata.json", []byte("{}"))
	if err != nil || id != "created" {
		t.Fatal(id, err)
	}
	shortcut = true
	if err = d.RelocateOrganizationFile(t.Context(), file, root, dest, "other.cbz"); err == nil || writes != 2 {
		t.Fatal("unexpected shortcut write", err, writes)
	}
}
