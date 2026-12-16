package onedrive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/go-resty/resty/v2"
	"gorm.io/gorm"
)

type tokenTestTransport func(*http.Request) (*http.Response, error)

func (f tokenTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func newTokenTestDriver(t *testing.T, handler http.HandlerFunc) *Onedrive {
	t.Helper()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	previousConfig := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = previousConfig })
	if err := db.InitWithError(database); err != nil {
		t.Fatal(err)
	}

	previousClient := base.RestyClient
	base.RestyClient = resty.New().SetTransport(tokenTestTransport(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/json")
		handler(recorder, req)
		return recorder.Result(), nil
	}))
	t.Cleanup(func() { base.RestyClient = previousClient })

	d := &Onedrive{
		Storage: model.Storage{Driver: config.Name, MountPath: "/onedrive-test"},
		Addition: Addition{
			Region:       "global",
			UseOnlineAPI: true,
			APIAddress:   "https://onedrive.test/refresh",
			RefreshToken: "original-refresh",
		},
		AccessToken: "expired-access",
	}
	if err := db.CreateStorage(&d.Storage); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRequestRefreshRetriesOnce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		rejectRefreshed bool
		noRetry         bool
		wantError       bool
		wantRequests    int
		wantRefreshes   int
	}{
		{name: "refresh_recovers", wantRequests: 2, wantRefreshes: 1},
		{name: "refreshed_token_rejected", rejectRefreshed: true, wantError: true, wantRequests: 2, wantRefreshes: 1},
		{name: "refresh_disabled", noRetry: true, wantError: true, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, refreshes := 0, 0
			d := newTokenTestDriver(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/refresh" {
					refreshes++
					if req.URL.Query().Get("refresh_ui") != "original-refresh" {
						t.Error("刷新请求未使用原刷新令牌")
					}
					fmt.Fprint(w, `{"access_token":"refreshed-access","refresh_token":"refreshed-refresh"}`)
					return
				}
				requests++
				if req.Header.Get("X-Test") != "preserved" {
					t.Error("重试丢失请求回调")
				}
				wantToken := "Bearer expired-access"
				if requests > 1 {
					wantToken = "Bearer refreshed-access"
				}
				if req.Header.Get("Authorization") != wantToken {
					t.Errorf("Authorization = %q，预期 %q", req.Header.Get("Authorization"), wantToken)
				}
				// 回归时用不同错误终止第三次请求，避免测试无限递归。
				if requests > 2 {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"code":"UnexpectedRetry","message":"unexpected retry"}}`)
					return
				}
				if requests == 1 || tc.rejectRefreshed {
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprint(w, `{"error":{"code":"InvalidAuthenticationToken","message":"token rejected"}}`)
					return
				}
				fmt.Fprint(w, `{"id":"root"}`)
			})
			var result struct {
				ID string `json:"id"`
			}
			body, err := d.Request(d.GetMetaUrl(false, "/"), http.MethodGet, func(req *resty.Request) {
				req.SetHeader("X-Test", "preserved")
			}, &result, tc.noRetry)
			if tc.wantError {
				if !errors.Is(err, errs.Unauthorized) || body != nil {
					t.Fatalf("预期令牌错误和空响应，实际响应 %q，错误 %v", body, err)
				}
			} else if err != nil || result.ID != "root" || string(body) != `{"id":"root"}` {
				t.Fatalf("刷新后未恢复响应：%q，结果 %+v，错误 %v", body, result, err)
			}
			if requests != tc.wantRequests || refreshes != tc.wantRefreshes {
				t.Fatalf("请求/刷新次数 = %d/%d，预期 %d/%d", requests, refreshes, tc.wantRequests, tc.wantRefreshes)
			}
			if refreshes != 0 {
				stored, err := db.GetStorageById(d.ID)
				if err != nil {
					t.Fatal(err)
				}
				var addition Addition
				if err := json.Unmarshal([]byte(stored.Addition), &addition); err != nil {
					t.Fatal(err)
				}
				if d.AccessToken != "refreshed-access" || addition.RefreshToken != "refreshed-refresh" {
					t.Fatal("刷新结果未更新访问令牌并持久化刷新令牌")
				}
			}
		})
	}
}

func TestGetDriveRefreshesExpiredToken(t *testing.T) {
	type contextKey struct{}
	for _, sharepoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("sharepoint_%t", sharepoint), func(t *testing.T) {
			requests, refreshes := 0, 0
			wantPath := "/v1.0/me/drive"
			if sharepoint {
				wantPath = "/v1.0/sites/test-site/drive"
			}
			d := newTokenTestDriver(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/refresh" {
					refreshes++
					fmt.Fprint(w, `{"access_token":"refreshed-access","refresh_token":"refreshed-refresh"}`)
					return
				}
				requests++
				if req.Method != http.MethodGet || req.URL.Path != wantPath || req.Context().Value(contextKey{}) != "quota" {
					t.Errorf("容量请求的路径、方法或上下文不正确：%s %s", req.Method, req.URL.Path)
				}
				if req.Header.Get("Authorization") != "Bearer refreshed-access" {
					w.WriteHeader(http.StatusUnauthorized)
					fmt.Fprint(w, `{"error":{"code":"InvalidAuthenticationToken","message":"expired token"}}`)
					return
				}
				fmt.Fprint(w, `{"id":"drive","quota":{"total":1000,"used":250}}`)
			})
			d.IsSharepoint, d.SiteId = sharepoint, "test-site"
			ctx := context.WithValue(context.Background(), contextKey{}, "quota")
			drive, err := d.getDrive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if drive.ID != "drive" || drive.Quota.Total != 1000 || drive.Quota.Used != 250 {
				t.Fatalf("容量结果不正确：%+v", drive)
			}
			if requests != 2 || refreshes != 1 {
				t.Fatalf("请求/刷新次数 = %d/%d，预期 2/1", requests, refreshes)
			}
		})
	}
}

func TestRenewalCoalescesFailures(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{500, `{"text":"invalid_grant"}`, "invalid_grant"},
		{400, `{"error":"invalid_client","error_description":"refresh_ui=private"}`, "invalid_client"},
		{401, `{"error":"invalid_grant"}`, "invalid_grant"},
		{429, `{"text":"private"}`, "rate_limited"},
		{503, `{"error":"invalid_grant"}`, "auth_service_error"},
		{200, `{}`, "auth_service_error"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var calls atomic.Int32
			d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if err := d.refreshToken(); errs.AuthCode(err) != tc.code {
						t.Errorf("unexpected error: %v", err)
					}
				})
			}
			wg.Wait()
			if calls.Load() != 1 {
				t.Fatalf("exchanges: %d", calls.Load())
			}
		})
	}
}

func TestOneDriveResourceStatuses(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{404, "", errs.ObjectNotFound},
		{403, `{"error":{"code":"accessDenied","message":"private file 404"}}`, nil},
		{403, `{"error":{"code":"activityLimitReached","message":"request throttled"}}`, &errs.RateLimitError{}},
		{429, "", &errs.RateLimitError{}},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/refresh" {
					t.Error("resource failure triggered token refresh")
				}
				w.Header().Set("Retry-After", "57")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := d.GetFile("/book.cbz")
			var limit *errs.RateLimitError
			switch tc.want.(type) {
			case *errs.RateLimitError:
				if !errors.As(err, &limit) || limit.RetryAfter != "57" {
					t.Errorf("lost cooldown: %v", err)
				}
			case nil:
				if err == nil || errs.IsNotFoundError(err) || errs.AuthCode(err) != "" {
					t.Error("permission error misclassified")
				}
			default:
				if !errors.Is(err, tc.want) {
					t.Errorf("missing resource: %v", err)
				}
			}
		})
	}
}

func TestUnsentExchangeCanRecover(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		sent  bool
	}{
		{"dns", &net.DNSError{Err: "not found", Name: "private"}, false},
		{"dial", &net.OpError{Op: "dial", Err: errors.New("private")}, false},
		{"response timeout", &net.OpError{Op: "read", Err: context.DeadlineExceeded}, true},
		{"interrupted", io.ErrUnexpectedEOF, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTokenTestDriver(t, func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected network call") })
			calls := 0
			base.RestyClient.SetTransport(tokenTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return nil, &url.Error{Op: "Get", URL: "https://invalid.test/?refresh_ui=private", Err: tc.cause}
				}
				recorder := httptest.NewRecorder()
				fmt.Fprint(recorder, `{"access_token":"next","refresh_token":"rotated"}`)
				return recorder.Result(), nil
			}))
			err := d.refreshToken()
			if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "refresh_ui") || errs.UncertainExchange(err) != tc.sent {
				t.Fatal("unsafe transport classification")
			}
			if tc.sent && !errors.Is(err, errs.RefreshUncertain) || !tc.sent && !errors.Is(err, errs.AuthService) {
				t.Fatal("incorrect transport code")
			}
			if err = d.refreshToken(); err == nil || calls != 1 {
				t.Fatal("missing backoff")
			}
			time.Sleep(errs.RetryDelay(err) + 50*time.Millisecond)
			err = d.refreshToken()
			if tc.sent {
				if !errors.Is(err, errs.RefreshUncertain) || calls != 1 {
					t.Fatal("ambiguous exchange was replayed")
				}
			} else if err != nil || calls != 2 || d.RefreshToken != "rotated" {
				t.Fatal("unsent exchange did not recover")
			}
		})
	}
}
