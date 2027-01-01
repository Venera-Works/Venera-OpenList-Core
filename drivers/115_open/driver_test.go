package _115_open

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestEmbeddedTransportPreservesRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	previous := base.HttpClient
	base.HttpClient = server.Client()
	defer func() { base.HttpClient = previous }()
	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (embedded115Transport{}).RoundTrip(request)
	var limited *errs.RateLimitError
	if response != nil || !errors.As(err, &limited) || limited.RetryAfter != "90" {
		t.Fatalf("unexpected rate limit result: response=%v error=%v", response, err)
	}
}

var (
	setupDBOnce sync.Once
	setupDBErr  error
	rowSeq      int64
)

// 使用内存数据库验证真实持久化结果，不替换令牌保存逻辑。
func newTestDriver(t *testing.T, accessToken, refreshToken string) *Open115 {
	t.Helper()
	setupDBOnce.Do(func() {
		var gormDB *gorm.DB
		gormDB, setupDBErr = gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
		if setupDBErr != nil {
			return
		}
		conf.Conf = conf.DefaultConfig("testdata")
		setupDBErr = db.InitWithError(gormDB)
	})
	if setupDBErr != nil {
		t.Fatalf("failed to set up test database: %v", setupDBErr)
	}
	addition := Addition{AccessToken: accessToken, RefreshToken: refreshToken}
	addition.RootFolderID = "0"
	encoded, err := json.Marshal(addition)
	if err != nil {
		t.Fatal(err)
	}
	rowSeq++
	row := &model.Storage{
		Driver:    "115 Open",
		MountPath: fmt.Sprintf("/115open-test-%d", rowSeq),
		Addition:  string(encoded),
	}
	if err := db.CreateStorage(row); err != nil {
		t.Fatal(err)
	}
	d := &Open115{Storage: *row, Addition: addition}
	return d
}

func persistedAddition(t *testing.T, id uint) Addition {
	t.Helper()
	storage, err := db.GetStorageById(id)
	if err != nil {
		t.Fatal(err)
	}
	var addition Addition
	if err := json.Unmarshal([]byte(storage.Addition), &addition); err != nil {
		t.Fatal(err)
	}
	return addition
}

func clientField(c *sdk.Client, name string) string {
	return reflect.ValueOf(c).Elem().FieldByName(name).String()
}

func TestRefreshPreservesUsableTokens(t *testing.T) {
	for _, tc := range []struct {
		name         string
		accessToken  string
		refreshToken string
		want         [2]string
	}{
		{"missing refresh token", "new-access", "", [2]string{"new-access", "old-refresh"}},
		{"missing access token", "", "new-refresh", [2]string{"old-access", "new-refresh"}},
		{"empty response", "", "", [2]string{"old-access", "old-refresh"}},
		{"rotated pair", "new-access", "new-refresh", [2]string{"new-access", "new-refresh"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDriver(t, "old-access", "old-refresh")
			err := d.auth.Refresh(d, 0, func() (func(), error) {
				return d.applyTokens(sdk.RefreshTokenResp{AccessToken: tc.accessToken, RefreshToken: tc.refreshToken})
			})
			if (tc.accessToken == "" && tc.refreshToken == "" && !errors.Is(err, errs.AuthService)) || ((tc.accessToken != "" || tc.refreshToken != "") && err != nil) {
				t.Fatalf("unexpected refresh result: %v", err)
			}
			stored := persistedAddition(t, d.ID)
			for source, got := range map[string][2]string{
				"addition":   {d.Addition.AccessToken, d.Addition.RefreshToken},
				"database":   {stored.AccessToken, stored.RefreshToken},
				"sdk client": {clientField(d.client(), "accessToken"), clientField(d.client(), "refreshToken")},
			} {
				if got != tc.want {
					t.Errorf("%s tokens = %q, want %q", source, got, tc.want)
				}
			}
		})
	}
}

func TestInitRejectsMissingTokens(t *testing.T) {
	d := &Open115{}
	if err := d.Init(context.Background()); err == nil || err.Error() != "access token or refresh token is required" {
		t.Fatalf("unexpected initialization error: %v", err)
	}

}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestInitUsesEmbeddedClientBeforeRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		accessToken string
		refreshFail bool
		wantAccess  string
		wantPaths   []string
	}{
		{"existing access token", "old-access", false, "old-access", []string{"/open/user/info"}},
		{"refresh token only", "", false, "new-access", []string{"/open/refreshToken", "/open/user/info"}},
		{"refresh failure", "", true, "", []string{"/open/refreshToken"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDriver(t, tc.accessToken, "old-refresh")
			previousEmbedded, previousClient := conf.Embedded, base.HttpClient
			conf.Embedded = true
			t.Cleanup(func() {
				conf.Embedded, base.HttpClient = previousEmbedded, previousClient
			})
			var paths []string
			// 拦截 SDK 的全部请求，验证首次刷新也走嵌入式传输，不连接 115。
			base.HttpClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				paths = append(paths, request.URL.Path)
				var body string
				switch request.URL.Path {
				case "/open/refreshToken":
					if err := request.ParseForm(); err != nil {
						return nil, err
					}
					if request.Method != http.MethodPost || request.Form.Get("refresh_token") != "old-refresh" {
						t.Errorf("unexpected refresh request: method=%s form=%v", request.Method, request.Form)
					}
					body = `{"code":0,"data":{"access_token":"new-access","refresh_token":"new-refresh"}}`
					if tc.refreshFail {
						body = `{"code":40140114,"message":"refresh rejected"}`
					}
				case "/open/user/info":
					if got := request.Header.Get("Authorization"); got != "Bearer "+tc.wantAccess {
						t.Errorf("authorization = %q, want %q", got, "Bearer "+tc.wantAccess)
					}
					body = `{"state":true,"data":{"user_id":1}}`
				default:
					return nil, fmt.Errorf("unexpected request: %s", request.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    request,
				}, nil
			})}

			err := d.Init(context.Background())
			if tc.refreshFail {
				if !errors.Is(err, errs.AuthService) {
					t.Errorf("refresh error = %v, want service error", err)
				}
			} else {
				if err != nil {
					t.Fatalf("initialization failed: %v", err)
				}
				stored := persistedAddition(t, d.ID)
				if stored.AccessToken != tc.wantAccess {
					t.Errorf("persisted access token = %q, want %q", stored.AccessToken, tc.wantAccess)
				}
				if tc.accessToken == "" && stored.RefreshToken != "new-refresh" {
					t.Errorf("persisted refresh token = %q, want new-refresh", stored.RefreshToken)
				}
			}
			if !reflect.DeepEqual(paths, tc.wantPaths) {
				t.Errorf("request paths = %v, want %v", paths, tc.wantPaths)
			}
		})
	}
}

func TestRefreshContentEncoding(t *testing.T) {
	const pair = `{"state":1,"code":0,"data":{"access_token":"fresh","refresh_token":"next"}}`
	pack := func(format, payload string) []byte {
		t.Helper()
		var buf bytes.Buffer
		var w io.WriteCloser
		switch format {
		case "gzip":
			w = gzip.NewWriter(&buf)
		case "zlib":
			w = zlib.NewWriter(&buf)
		case "raw":
			var err error
			if w, err = flate.NewWriter(&buf, flate.DefaultCompression); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := io.WriteString(w, payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	compressed := pack("gzip", pair)
	for _, tc := range []struct {
		name, encoding string
		body           []byte
		wantErr        error
	}{
		{"gzip", "gzip", compressed, nil},
		{"zlib", "deflate", pack("zlib", pair), nil},
		{"裸 deflate", "deflate", pack("raw", pair), nil},
		{"压缩的业务拒绝", "gzip", pack("gzip", `{"code":40140114}`), errs.AuthService},
		{"缺少校验尾部", "gzip", compressed[:len(compressed)-1], errs.RefreshUncertain},
		{"未知编码", "br", []byte(pair), errs.RefreshUncertain},
		{"解压后超限", "gzip", pack("gzip", pair+strings.Repeat(" ", 1<<20)), errs.RefreshUncertain},
		{"原文超限", "identity", []byte(pair + strings.Repeat(" ", 1<<20)), errs.RefreshUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDriver(t, "expired", "single-use")
			prev, client := conf.Embedded, base.HttpClient
			conf.Embedded = true
			t.Cleanup(func() { conf.Embedded, base.HttpClient = prev, client })
			exchanges := 0
			base.HttpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				exchanges++
				if r.URL.String() != sdk.ApiRefreshToken || r.Header.Get("Accept-Encoding") != "identity" {
					t.Errorf("刷新请求不符合预期，路径 %s，编码 %q", r.URL.Path, r.Header.Get("Accept-Encoding"))
				}
				// 即使网关忽略 identity，也只能消费一次刷新令牌。
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Encoding", tc.encoding)
				rec.Header().Set("Content-Type", "application/json")
				rec.Write(tc.body)
				return rec.Result(), nil
			})}
			_, err := d.client().RefreshToken(context.Background())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("刷新结果 %v，期望 %v", err, tc.wantErr)
			}
			if tc.wantErr == errs.RefreshUncertain {
				if _, err := d.client().RefreshToken(context.Background()); !errors.Is(err, errs.RefreshUncertain) {
					t.Fatalf("未确认的刷新被重新提交，错误 %v", err)
				}
			}
			stored := persistedAddition(t, d.ID)
			access, refresh := "fresh", "next"
			if tc.wantErr != nil {
				access, refresh = "expired", "single-use"
			}
			if exchanges != 1 || stored.AccessToken != access || stored.RefreshToken != refresh {
				t.Fatalf("刷新次数或持久化令牌异常，实际请求 %d 次", exchanges)
			}
		})
	}
}

func TestSDKConcurrentDenialsShareExchange(t *testing.T) {
	d := newTestDriver(t, "expired", "single-use")
	previous, client := conf.Embedded, base.HttpClient
	conf.Embedded = true
	t.Cleanup(func() { conf.Embedded, base.HttpClient = previous, client })
	var exchanges, expired atomic.Int32
	const n = 8
	ready := make(chan struct{})
	base.HttpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"state":true,"data":{"user_id":1}}`
		if r.URL.String() == sdk.ApiRefreshToken {
			exchanges.Add(1)
			body = `{"code":0,"data":{"access_token":"fresh","refresh_token":"next"}}`
		} else if r.Header.Get("Authorization") == "Bearer expired" {
			if expired.Add(1) == n {
				close(ready)
			}
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Error("concurrent requests stalled")
			}
			body = `{"state":false,"code":99}`
		} else if r.Header.Get("Authorization") != "Bearer fresh" {
			t.Error("unexpected authorization")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if _, err := d.client().UserInfo(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if exchanges.Load() != 1 || persistedAddition(t, d.ID).RefreshToken != "next" {
		t.Fatal("expected one network exchange and a durable token pair")
	}
}

func TestSDKMutationDenialNeverReplays(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		read bool
		call func(*Open115) error
	}{
		{"mkdir", 99, false, func(d *Open115) error {
			_, err := d.MakeDir(context.Background(), &model.Object{ID: "0"}, "dir")
			return err
		}},
		{"delete", 40140123, false, func(d *Open115) error { return d.Remove(context.Background(), &Obj{Fid: "1", Pid: "0"}) }},
		{"upload init", 99, false, func(d *Open115) error {
			_, err := d.writeClient().UploadInit(context.Background(), &sdk.UploadInitReq{Target: "0"})
			return err
		}},
		{"download link", 99, true, func(d *Open115) error {
			_, err := d.client().DownURL(context.Background(), "test", "fixture")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDriver(t, "old", "first")
			prev, client := conf.Embedded, base.HttpClient
			conf.Embedded = true
			t.Cleanup(func() { conf.Embedded, base.HttpClient = prev, client })
			writes, exchanges := 0, 0
			base.HttpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					t.Error("expected POST")
				}
				var body string
				if r.URL.String() == sdk.ApiRefreshToken {
					exchanges++
					body = `{"code":0,"data":{"access_token":"new","refresh_token":"next"}}`
				} else {
					writes++
					body = fmt.Sprintf(`{"state":false,"code":%d}`, tc.code)
					if writes > 1 {
						body = `{"state":true,"data":{}}`
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			err := tc.call(d)
			if tc.read {
				if err != nil || writes != 2 {
					t.Fatalf("read retry: %v, calls %d", err, writes)
				}
			} else if !errors.Is(err, errs.Unauthorized) || writes != 1 {
				t.Fatalf("mutation: %v, calls %d", err, writes)
			}
			if exchanges != 1 || persistedAddition(t, d.ID).RefreshToken != "next" {
				t.Fatal("exchange was duplicated or not committed")
			}
		})
	}
}
