package _123_open

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestOfficialRefreshErrors(t *testing.T) {
	previousClient := base.RestyClient
	base.RestyClient = resty.New()
	t.Cleanup(func() { base.RestyClient = previousClient })

	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		body        string
		want        string
	}{
		{"official API error", 500, "application/json", `{"text":"refresh token rejected"}`, "auth_service_error"},
		{"OAuth error", 401, "application/json", `{"error_description":"invalid grant"}`, "invalid_grant"},
		{"rate limit", 429, "application/json", `{"message":"rate limited"}`, "rate_limited"},
		{"non-JSON error", 503, "text/html", `<html>unavailable</html>`, "auth_service_error"},
		{"HTTP error with tokens", 500, "application/json", `{"access_token":"unexpected-access","refresh_token":"unexpected-refresh","expires_in":3600}`, "auth_service_error"},
		{"error in success response", 200, "application/json", `{"text":"authorization rejected"}`, "auth_service_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("refresh_ui") != "original-refresh" ||
					r.URL.Query().Get("server_use") != "true" ||
					r.URL.Query().Get("driver_txt") != "123cloud_oa" {
					t.Error("incorrect official API refresh parameters")
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			driver := &Open123{
				Addition: Addition{
					UseOnlineAPI: true,
					APIAddress:   server.URL,
					AccessToken:  "original-access",
					RefreshToken: "original-refresh",
				},
				tm: &tokenManager{},
			}
			err := driver.flushAccessToken()
			if err == nil || errs.AuthCode(err) != tc.want || strings.Contains(err.Error(), "original-refresh") {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
			if driver.AccessToken != "original-access" || driver.RefreshToken != "original-refresh" {
				t.Fatal("failed refresh changed stored tokens")
			}
		})
	}
}

type tokenWriter struct{}

func (tokenWriter) SaveStorage(model.Storage, bool, error) error { return nil }

func TestBoundedAPIRetries(t *testing.T) {
	previous := base.RestyClient
	base.RestyClient = resty.New()
	t.Cleanup(func() { base.RestyClient = previous })
	for _, status := range []int{401, 429} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests, exchanges atomic.Int32
			const n = 6
			ready := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/token" {
					exchanges.Add(1)
					io.WriteString(w, `{"access_token":"new","refresh_token":"rotated","expires_in":3600}`)
					return
				}
				if requests.Add(1) == n {
					close(ready)
				}
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Error("concurrent requests stalled")
				}
				if status == 401 {
					io.WriteString(w, `{"code":401}`)
				} else {
					w.WriteHeader(429)
				}
			}))
			defer server.Close()
			d := &Open123{Storage: model.Storage{EmbeddedWriter: tokenWriter{}}, tm: &tokenManager{}, Addition: Addition{AccessToken: "old", RefreshToken: "old-refresh", UseOnlineAPI: true, APIAddress: server.URL + "/token"}}
			info := InitApiInfo(server.URL, 0)
			var wg sync.WaitGroup
			for range n {
				wg.Go(func() {
					_, err := d.Request(info, http.MethodGet, nil, nil)
					want := "unauthorized"
					if status == 429 {
						want = "rate_limited"
					}
					if errs.AuthCode(err) != want {
						t.Errorf("unexpected error: %v", err)
					}
				})
			}
			wg.Wait()
			if status == 401 && (requests.Load() != 2*n || exchanges.Load() != 1) || status == 429 && (requests.Load() != n || exchanges.Load() != 0) {
				t.Fatalf("calls: %d/%d", requests.Load(), exchanges.Load())
			}
		})
	}
}

func TestListValidatesProgress(t *testing.T) {
	const page1 = `{"lastFileId":1,"fileList":[{"fileId":1}]}`
	const page2 = `{"lastFileId":2,"fileList":[{"fileId":2}]}`
	const end = `{"lastFileId":-1,"fileList":[]}`
	for _, tc := range []struct {
		name  string
		pages []string
		valid bool
	}{
		{"empty folder", []string{end}, true},
		{"last page", []string{page1, end}, true},
		{"missing cursor", []string{`{"fileList":[]}`}, false},
		{"no data", []string{`{}`}, false},
		{"missing list", []string{`{"lastFileId":-1}`}, false},
		{"empty continuation", []string{`{"lastFileId":3,"fileList":[]}`}, false},
		{"zero", []string{`{"lastFileId":0,"fileList":[]}`}, false},
		{"repeat", []string{page1, page1}, false},
		{"cycle", []string{page1, page2, page1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldClient, oldAPI := base.RestyClient, FileList
			t.Cleanup(func() { base.RestyClient, FileList = oldClient, oldAPI })
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				w.Header().Set("Content-Type", "application/json")
				if i >= len(tc.pages) {
					t.Error("unexpected pagination")
					w.WriteHeader(400)
					return
				}
				fmt.Fprintf(w, `{"code":0,"data":%s}`, tc.pages[i])
			}))
			defer server.Close()
			base.RestyClient = resty.New()
			FileList = InitApiInfo(server.URL, 0)
			d := &Open123{tm: &tokenManager{}, Addition: Addition{AccessToken: "fixture"}}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			got, err := d.List(ctx, &model.Object{ID: "0"}, model.ListArgs{})
			if (err == nil) != tc.valid || int(calls.Load()) != len(tc.pages) || (!tc.valid && got != nil) || ctx.Err() != nil {
				t.Fatalf("bad list result: %v, calls %d", err, calls.Load())
			}
		})
	}
}

func TestListCancellationInterruptsHTTPAndQuota(t *testing.T) {
	for _, quota := range []bool{true, false} {
		t.Run(fmt.Sprintf("quota=%t", quota), func(t *testing.T) {
			oldClient, oldAPI := base.RestyClient, FileList
			t.Cleanup(func() { base.RestyClient, FileList = oldClient, oldAPI })
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if quota {
					t.Error("quota wait sent an HTTP request")
					return
				}
				close(started)
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
					t.Error("HTTP request did not cancel")
				}
			}))
			defer server.Close()
			base.RestyClient = resty.New()
			FileList = InitApiInfo(server.URL, 1)
			if quota {
				FileList.token <- struct{}{}
				base.RestyClient.OnBeforeRequest(func(_ *resty.Client, _ *resty.Request) error { t.Error("unexpected send"); return nil })
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := &Open123{tm: &tokenManager{}, Addition: Addition{AccessToken: "fixture"}}
			done := make(chan error, 1)
			go func() { _, err := d.List(ctx, &model.Object{ID: "0"}, model.ListArgs{}); done <- err }()
			if quota {
				time.Sleep(20 * time.Millisecond)
			} else {
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("request did not start")
				}
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("cancel stalled")
			}
		})
	}
}
