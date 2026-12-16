package baidu_netdisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func newTokenTestDriver(t *testing.T, handler http.HandlerFunc) *BaiduNetdisk {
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

	d := &BaiduNetdisk{
		Storage: model.Storage{Driver: config.Name, MountPath: "/baidu-test"},
		Addition: Addition{
			UseOnlineAPI: true,
			APIAddress:   "https://baidu.test/refresh",
			AccessToken:  "expired-access",
			RefreshToken: "original-refresh",
		},
	}
	if err := db.CreateStorage(&d.Storage); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRequestTokenRefreshConditions(t *testing.T) {
	for _, tc := range []struct {
		errno       int
		wantRefresh bool
	}{
		{errno: 111, wantRefresh: true},
		{errno: -6},
		{errno: 20016, wantRefresh: true},
		{errno: 20017},
		{errno: 31034},
	} {
		t.Run(strconv.Itoa(tc.errno), func(t *testing.T) {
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
				wantToken := "expired-access"
				if requests > 1 && tc.wantRefresh {
					wantToken = "refreshed-access"
				}
				if req.URL.Query().Get("access_token") != wantToken || req.URL.Query().Get("method") != "list" {
					t.Error("文件请求的令牌或回调参数不正确")
				}
				if requests == 1 {
					fmt.Fprintf(w, `{"errno":%d}`, tc.errno)
					return
				}
				fmt.Fprint(w, `{"errno":0,"list":[{"fs_id":42,"server_filename":"test.cbz"}]}`)
			})
			var result ListResp
			_, err := d.get("/xpan/file", map[string]string{"method": "list"}, &result)
			if tc.errno == -6 || tc.errno == 20017 {
				want := errs.InvalidGrant
				if tc.errno == -6 {
					want = errs.PermissionDenied
				}
				if !errors.Is(err, want) || requests != 1 || refreshes != 0 {
					t.Fatalf("unexpected denial: %v, %d/%d", err, requests, refreshes)
				}
				return
			}
			if err != nil || result.Errno != 0 || len(result.List) != 1 || result.List[0].FsId != 42 || result.List[0].ServerFilename != "test.cbz" {
				t.Fatalf("重试未恢复文件列表：%+v，错误 %v", result, err)
			}
			wantRefreshes := 0
			if tc.wantRefresh {
				wantRefreshes = 1
			}
			if requests != 2 || refreshes != wantRefreshes {
				t.Fatalf("请求/刷新次数 = %d/%d，预期 2/%d", requests, refreshes, wantRefreshes)
			}
			if tc.wantRefresh {
				stored, err := db.GetStorageById(d.ID)
				if err != nil {
					t.Fatal(err)
				}
				var addition Addition
				if err := json.Unmarshal([]byte(stored.Addition), &addition); err != nil {
					t.Fatal(err)
				}
				if addition.AccessToken != "refreshed-access" || addition.RefreshToken != "refreshed-refresh" {
					t.Fatal("刷新令牌未持久化")
				}
			} else if d.AccessToken != "expired-access" || d.RefreshToken != "original-refresh" {
				t.Fatal("非令牌错误改变了令牌")
			}
		})
	}
}

func TestRequestStopsWhenTokenRefreshFails(t *testing.T) {
	requests, refreshes := 0, 0
	d := newTokenTestDriver(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/refresh" {
			refreshes++
			fmt.Fprint(w, `{"text":"refresh rejected"}`)
			return
		}
		requests++
		fmt.Fprint(w, `{"errno":20016}`)
	})
	body, err := d.get("/xpan/file", map[string]string{"method": "list"}, nil)
	if !errors.Is(err, errs.AuthService) || body != nil {
		t.Fatalf("预期刷新错误和空响应，实际响应 %q，错误 %v", body, err)
	}
	if requests != 1 || refreshes != 1 || d.AccessToken != "expired-access" || d.RefreshToken != "original-refresh" {
		t.Fatalf("刷新失败后继续请求或改变了令牌：请求/刷新 %d/%d", requests, refreshes)
	}
}

func TestRefreshPreflightAndConcurrentExpiry(t *testing.T) {
	var refreshes, expired atomic.Int32
	const n = 8
	ready := make(chan struct{})
	d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refresh" {
			refreshes.Add(1)
			fmt.Fprint(w, `{"access_token":"second","refresh_token":"rotated"}`)
			return
		}
		if r.URL.Query().Get("access_token") != "second" {
			if !errs.DeferredBaiduRefresh(r.Context()) {
				if expired.Add(1) == n {
					close(ready)
				}
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Error("concurrent requests stalled")
				}
			}
			fmt.Fprint(w, `{"errno":20016}`)
			return
		}
		fmt.Fprint(w, `{"errno":0}`)
	})
	ctx := errs.WithDeferredBaiduRefresh(context.Background())
	if _, err := d.getContext(ctx, "/list", nil, nil); !errors.Is(err, errs.RefreshRequired) || refreshes.Load() != 0 {
		t.Fatalf("preflight: %v", err)
	}
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := d.get("/list", nil, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatalf("exchanges: %d", refreshes.Load())
	}
}

func TestUnknownExchangeNeverReplays(t *testing.T) {
	d := newTokenTestDriver(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	var calls atomic.Int32
	base.RestyClient.SetRetryCount(3).SetTransport(tokenTestTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, fmt.Errorf("transport failed at %s", r.URL)
	}))
	d.AccessToken = ""
	for range 2 {
		err := d.Init(context.Background())
		if !errors.Is(err, errs.RefreshUncertain) || strings.Contains(err.Error(), "refresh_ui") {
			t.Fatalf("unsafe outcome: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("exchanges: %d", calls.Load())
	}
}

func TestRefreshOnlyAndRepeatedExpiry(t *testing.T) {
	requests, refreshes := 0, 0
	d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/refresh" {
			refreshes++
			fmt.Fprint(w, `{"access_token":"second","refresh_token":"rotated"}`)
			return
		}
		requests++
		if r.URL.Query().Get("access_token") != "second" {
			t.Error("missing access token")
		}
		fmt.Fprint(w, `{"errno":111}`)
	})
	d.AccessToken = ""
	if err := d.Init(errs.WithDeferredBaiduRefresh(context.Background())); !errors.Is(err, errs.RefreshRequired) {
		t.Fatal(err)
	}
	if err := d.Init(context.Background()); !errors.Is(err, errs.Unauthorized) || requests != 1 || refreshes != 1 {
		t.Fatalf("init: %v, calls %d/%d", err, requests, refreshes)
	}
}

func TestRelayFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, code string
	}{
		{"grant", 500, `{"text":"invalid_grant"}`, "invalid_grant"},
		{"client", 500, `{"text":"invalid_client","access_token":"private","refresh_token":"private"}`, "invalid_client"},
		{"object", 500, `{"text":{"error":"invalid_grant","error_description":"private"}}`, "invalid_grant"},
		{"forwarded", 500, `{"text":"{\"error\":\"invalid_client\"}"}`, "invalid_client"},
		{"ambiguous", 500, `{"text":"invalid_grant may indicate an issue","access_token":"private","refresh_token":"private"}`, "auth_service_error"},
		{"relay error", 500, `{"text":"service unavailable"}`, "auth_service_error"},
		{"empty", 500, "", "auth_service_error"},
		{"ambiguous client", 500, `{"text":"invalid_client: check the service status"}`, "auth_service_error"},
		{"unrelated status", 404, `{"text":"resource missing"}`, "auth_service_error"},
		{"resource code", 500, `{"text":"code: 5113"}`, "auth_service_error"},
		{"gateway", 502, `{"text":"invalid_grant"}`, "auth_service_error"},
		{"error envelope", 200, `{"text":"unexpected","access_token":"private","refresh_token":"private"}`, "auth_service_error"},
		{"limited", 500, `{"text":{"code":429}}`, "rate_limited"},
		{"direct limit", 429, "", "rate_limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/refresh" {
					t.Error("unexpected request")
				}
				w.Header().Set("Retry-After", "47")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			base.RestyClient.SetRetryCount(3)
			for range 2 {
				_, gen := d.auth.Token(&d.AccessToken)
				err := d.refresh(context.Background(), gen)
				if errs.AuthCode(err) != tc.code || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "refresh_ui") {
					t.Fatal("incorrect or unsafe relay error")
				}
				if tc.code == "auth_service_error" && !errs.UncertainExchange(err) {
					t.Fatal("ambiguous exchange may replay")
				}
				if tc.code == "rate_limited" && errs.RetryDelay(err) != 47*time.Second {
					t.Fatal("missing rate limit cooldown")
				}
			}
			if calls != 1 || d.AccessToken != "expired-access" || d.RefreshToken != "original-refresh" {
				t.Fatal("replayed grant or accepted credentials from failure")
			}
			row, err := db.GetStorageById(d.ID)
			if err != nil || strings.Contains(row.Addition, "private") {
				t.Fatal("failed exchange changed storage")
			}
		})
	}
	if err := base.TokenError(500, http.Header{}, []byte(`{"text":"invalid_grant"}`)); !errors.Is(err, errs.AuthService) {
		t.Fatal("relay rule applied to direct OAuth")
	}
}

func TestBaiduResourceCooldown(t *testing.T) {
	for _, errno := range []int{31034, 20012} {
		t.Run(strconv.Itoa(errno), func(t *testing.T) {
			requests := 0
			d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Retry-After", "73")
				fmt.Fprintf(w, `{"errno":%d,"message":"private"}`, errno)
			})
			_, err := d.get("/xpan/file", nil, nil)
			var limited *errs.RateLimitError
			if !errors.As(err, &limited) || limited.RetryAfter != "73" || requests != 1 {
				t.Fatalf("expected business cooldown after one call, got %v (%d calls)", err, requests)
			}
		})
	}
}

func TestBaiduPersistentLimitWithoutRetryAfter(t *testing.T) {
	requests := 0
	d := newTokenTestDriver(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		fmt.Fprint(w, `{"errno":31034}`)
	})
	_, err := d.get("/xpan/file", nil, nil)
	if errs.AuthCode(err) != "rate_limited" || requests != 3 {
		t.Fatalf("persistent limit: %v (%d calls)", err, requests)
	}
}
