package google_drive

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

type tokenWriter struct{}

func (tokenWriter) SaveStorage(model.Storage, bool, error) error { return nil }

func TestSharedRefreshAndBoundedDenial(t *testing.T) {
	previous := base.RestyClient
	base.RestyClient = resty.New()
	t.Cleanup(func() { base.RestyClient = previous })
	for _, tc := range []struct {
		status     int
		body, code string
		requests   int32
	}{
		{200, `{"access_token":"second"}`, "unauthorized", 12},
		{401, `{"error":"invalid_grant","text":"refresh_ui=private"}`, "invalid_grant", 6},
		{429, `{}`, "rate_limited", 6},
		{500, `{"text":"invalid_client"}`, "invalid_client", 6},
		{502, `{"error":"invalid_client"}`, "auth_service_error", 6},
		{200, `{}`, "auth_service_error", 6},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var exchanges, requests atomic.Int32
			ready := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/refresh" {
					exchanges.Add(1)
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					return
				}
				if requests.Add(1) == 6 {
					close(ready)
				}
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Error("concurrent requests stalled")
				}
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"code":401}}`)
			}))
			defer server.Close()
			d := &GoogleDrive{Storage: model.Storage{EmbeddedWriter: tokenWriter{}}, AccessToken: "old", Addition: Addition{UseOnlineAPI: true, RefreshToken: "first", APIAddress: server.URL + "/refresh"}}
			var wg sync.WaitGroup
			for range 6 {
				wg.Go(func() {
					_, err := d.request(server.URL, http.MethodGet, nil, nil)
					if errs.AuthCode(err) != tc.code || (tc.code != "rate_limited" && err.Error() != tc.code) {
						t.Errorf("unexpected error: %v", err)
					}
				})
			}
			wg.Wait()
			if exchanges.Load() != 1 || requests.Load() != tc.requests || d.RefreshToken != "first" {
				t.Fatalf("unexpected requests/exchanges: %d/%d", requests.Load(), exchanges.Load())
			}
		})
	}
}

func TestGoogleResourceStatuses(t *testing.T) {
	previous := base.RestyClient
	base.RestyClient = resty.New()
	t.Cleanup(func() { base.RestyClient = previous })
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{404, `{"error":{"code":404,"message":"private"}}`, "not_found"},
		{403, `{"error":{"code":403,"message":"permission denied for file 404"}}`, ""},
		{403, `{"error":{"code":403,"errors":[{"reason":"userRateLimitExceeded"}]}}`, "rate_limited"},
		{403, `{"error":{"code":403,"message":"quota exceeded"}}`, "rate_limited"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "34")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			d := &GoogleDrive{AccessToken: "fixture"}
			_, err := d.request(server.URL, http.MethodGet, nil, nil)
			if err == nil {
				t.Fatal("missing resource error")
			}
			code := errs.AuthCode(err)
			if errs.IsNotFoundError(err) {
				code = "not_found"
			}
			if code != tc.code {
				t.Errorf("unexpected code %q", code)
			}
			if code == "rate_limited" && errs.RetryDelay(err) != 34*time.Second {
				t.Fatal("missing cooldown")
			}
		})
	}
}
