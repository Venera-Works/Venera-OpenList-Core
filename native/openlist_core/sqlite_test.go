package openlistcore

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSQLiteDSNPreservesExistingParameters(t *testing.T) {
	for _, tc := range []struct{ dsn, params, want string }{
		{"core.db", "mode=rw", "core.db?mode=rw"},
		{"core.db?cache=shared", "mode=rw", "core.db?cache=shared&mode=rw"},
		{"core.db?", "mode=rw", "core.db?mode=rw"},
		{"core.db?cache=shared&", "mode=rw", "core.db?cache=shared&mode=rw"},
		{"core.db?cache=shared", "", "core.db?cache=shared"},
	} {
		if got := appendDSNParams(tc.dsn, tc.params); got != tc.want {
			t.Errorf("appendDSNParams(%q, %q) = %q, want %q", tc.dsn, tc.params, got, tc.want)
		}
	}
}

func TestEmbeddedSQLiteUsesWALAndBusyTimeout(t *testing.T) {
	c := &core{}
	if _, err := c.initialize(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.close(); err != nil {
			t.Error(err)
		}
	})
	connection := db.GetDb()
	var mode string
	if err := connection.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	for pragma, want := range map[string]int{"busy_timeout": 10000, "synchronous": 1} {
		var got int
		if err := connection.Raw("PRAGMA " + pragma).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s = %d, want %d", pragma, got, want)
		}
	}
}

type tokenStorageDriver struct {
	driver.Driver
	storage  model.Storage
	addition map[string]string
}

func (d *tokenStorageDriver) GetStorage() *model.Storage     { return &d.storage }
func (d *tokenStorageDriver) GetAddition() driver.Additional { return d.addition }

func TestRotatedTokenSaveHandlesDatabaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name                string
		locked              bool
		releaseAfterFailure bool
		wantAttempts        int
		wantToken           string
	}{
		{"锁释放后保存新令牌", true, true, 2, "rotated"},
		{"持续锁定时停止重试", true, false, 5, "original"},
		{"非锁错误不重试", false, false, 1, "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			c := &core{}
			if _, err := c.initialize(directory, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := c.close(); err != nil {
					t.Error(err)
				}
			})
			connection := db.GetDb()
			sqlConnection, err := connection.DB()
			if err != nil {
				t.Fatal(err)
			}
			sqlConnection.SetMaxOpenConns(1)
			// 立即返回锁错误，让测试覆盖保存重试，而不是驱动内部的等待。
			if err := connection.Exec("PRAGMA busy_timeout=0").Error; err != nil {
				t.Fatal(err)
			}
			storage := model.Storage{MountPath: "/token-save", Driver: "test", Addition: `{"refresh_token":"original"}`}
			if err := db.CreateStorage(&storage); err != nil {
				t.Fatal(err)
			}
			table := connection.NamingStrategy.TableName("Storage")
			var transaction *gorm.DB
			if tc.locked {
				other, err := gorm.Open(openSQLite(filepath.Join(directory, "openlist.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
				if err != nil {
					t.Fatal(err)
				}
				otherSQL, err := other.DB()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = otherSQL.Close() })
				transaction = other.Begin()
				if err := transaction.Exec(fmt.Sprintf("UPDATE %q SET addition=addition WHERE id=?", table), storage.ID).Error; err != nil {
					t.Fatal(err)
				}
				defer func() {
					if transaction != nil {
						_ = transaction.Rollback().Error
					}
				}()
			} else {
				if err := connection.Exec(fmt.Sprintf("CREATE TRIGGER reject_storage_save BEFORE UPDATE ON %q BEGIN SELECT RAISE(ABORT, 'storage write rejected'); END", table)).Error; err != nil {
					t.Fatal(err)
				}
			}
			attempts := 0
			if err := connection.Callback().Update().After("gorm:update").Register("test:storage-save", func(result *gorm.DB) {
				attempts++
				if tc.releaseAfterFailure && result.Error != nil && transaction != nil {
					if err := transaction.Rollback().Error; err != nil {
						t.Error(err)
					}
					transaction = nil
				}
			}); err != nil {
				t.Fatal(err)
			}
			saveErr := op.MustSaveDriverStorage(&tokenStorageDriver{storage: storage, addition: map[string]string{"refresh_token": "rotated"}})
			if (tc.wantToken == "original" && saveErr != errs.AuthPersist) || (tc.wantToken == "rotated" && saveErr != nil) {
				t.Fatalf("unexpected persistence result: %v", saveErr)
			}
			if attempts != tc.wantAttempts {
				t.Errorf("save attempts = %d, want %d", attempts, tc.wantAttempts)
			}
			if transaction != nil {
				if err := transaction.Rollback().Error; err != nil {
					t.Fatal(err)
				}
				transaction = nil
			}
			persisted, err := db.GetStorageById(storage.ID)
			if err != nil {
				t.Fatal(err)
			}
			var addition map[string]string
			if err := json.Unmarshal([]byte(persisted.Addition), &addition); err != nil {
				t.Fatal(err)
			}
			if addition["refresh_token"] != tc.wantToken {
				t.Errorf("persisted refresh token = %q, want %q", addition["refresh_token"], tc.wantToken)
			}
		})
	}
}

func TestPendingRotationRecoversAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	c := &core{}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.close(); err != nil {
			t.Error(err)
		}
	})
	first, err := c.saveAccount("pending", "123 Open", "test", json.RawMessage(`{"AccessToken":"old"}`))
	if err != nil {
		t.Fatal(err)
	}
	revision := first.(map[string]any)["auth_revision"].(int64)
	version := first.(map[string]any)["addition"].(map[string]any)["auth_version"]
	mounted, err := c.storage("pending")
	if err != nil {
		t.Fatal(err)
	}
	connection := db.GetDb()
	sqlDB, err := connection.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if err := connection.Exec("PRAGMA busy_timeout=0").Error; err != nil {
		t.Fatal(err)
	}
	other, err := gorm.Open(openSQLite(filepath.Join(dir, "openlist.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	otherSQL, err := other.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer otherSQL.Close()
	lock := other.Begin()
	defer lock.Rollback()
	table := connection.NamingStrategy.TableName("Storage")
	if err := lock.Exec(fmt.Sprintf("UPDATE %q SET addition=addition", table)).Error; err != nil {
		t.Fatal(err)
	}
	row := *mounted.GetStorage()
	row.Addition = `{"AccessToken":"rotated"}`
	if err := row.EmbeddedWriter.SaveStorage(row, true, nil); err != errs.AuthPersist {
		t.Fatalf("save: %v", err)
	}
	check := func(persisted bool) int64 {
		t.Helper()
		result, err := c.accounts()
		if err != nil {
			t.Fatal(err)
		}
		accounts := result.(map[string]any)["accounts"].([]map[string]any)
		if len(accounts) != 1 {
			t.Fatal("missing account")
		}
		receipt := accounts[0]
		if !persisted && (receipt["committed_auth_revision"] != revision || receipt["committed_auth_version"] != version) {
			t.Fatal("pending state replaced committed baseline")
		}
		if persisted && (receipt["committed_auth_revision"] != receipt["auth_revision"] || receipt["committed_auth_version"] != receipt["addition"].(map[string]any)["auth_version"]) {
			t.Fatal("wrong committed metadata")
		}
		if receipt["persisted"] != persisted || receipt["addition"].(map[string]any)["AccessToken"] != "rotated" {
			t.Fatal("receipt lost pending rotation")
		}
		if !persisted && (receipt["auth_state"] != "pending" || receipt["refresh_error_code"] != "auth_persist_failed") {
			t.Fatal("missing pending state")
		}
		return receipt["auth_revision"].(int64)
	}
	pending := check(false)
	if pending <= revision {
		t.Fatal("rotation did not advance revision")
	}
	if _, err := c.saveAccount("pending", "123 Open", "changed", json.RawMessage(`{"AccessToken":"old"}`), &revision); err == nil || errorResponse(err).Code != "auth_conflict" {
		t.Fatal("stale edit accepted")
	}
	if err := lock.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if check(true) != pending {
		t.Fatal("retry advanced revision")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	if check(true) != pending {
		t.Fatal("restart lost revision")
	}
}

type grantProbe func(*http.Request) (*http.Response, error)

func (f grantProbe) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func Test115RefreshAcrossRestarts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		truncated bool
	}{
		{"重启后轮换并复用新令牌", false},
		{"响应截断后重启不重放", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := &core{}
			t.Cleanup(func() { _ = c.close() })
			var exchanges, oldReads, freshReads int
			probe := grantProbe(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/open/user/info":
					switch r.Header.Get("Authorization") {
					case "Bearer old":
						oldReads++
						if oldReads > 1 {
							fmt.Fprint(rec, `{"state":false,"code":99}`)
							return rec.Result(), nil
						}
					case "Bearer fresh":
						freshReads++
					default:
						t.Fatal("挂载使用了未知的访问令牌")
					}
					fmt.Fprint(rec, `{"state":true,"data":{"user_id":1}}`)
				case "/open/refreshToken":
					exchanges++
					if r.PostFormValue("refresh_token") != "first" {
						t.Fatal("刷新时没有使用已保存的令牌")
					}
					rec.Header().Set("Content-Encoding", "gzip")
					w := gzip.NewWriter(rec)
					fmt.Fprint(w, `{"state":1,"code":0,"data":{"access_token":"fresh","refresh_token":"next"}}`)
					if err := w.Close(); err != nil {
						t.Fatal(err)
					}
					if tc.truncated {
						rec.Body.Truncate(rec.Body.Len() - 1)
					}
				default:
					t.Fatalf("意外请求 %s", r.URL.Path)
				}
				return rec.Result(), nil
			})
			open := func() {
				t.Helper()
				if _, err := c.initialize(dir, ""); err != nil {
					t.Fatal(err)
				}
				base.HttpClient.Transport = probe
			}
			open()
			raw := json.RawMessage(`{"access_token":"old","refresh_token":"first","auth_version":"v1"}`)
			if _, err := c.saveAccount("115", "115 Open", "115", raw); err != nil {
				t.Fatal(err)
			}
			// 首次重启时访问令牌过期，第二次重启只能依据 SQLite 中的刷新结果挂载。
			for restart := 1; restart <= 2; restart++ {
				if err := c.close(); err != nil {
					t.Fatal(err)
				}
				open()
				_, err := c.storage("115")
				if tc.truncated && !errors.Is(err, errs.RefreshUncertain) || !tc.truncated && err != nil {
					t.Fatalf("第 %d 次重启挂载结果异常 %v", restart, err)
				}
			}
			data, err := c.accounts()
			if err != nil {
				t.Fatal(err)
			}
			row := data.(map[string]any)["accounts"].([]map[string]any)[0]
			grant := row["addition"].(map[string]any)
			if exchanges != 1 || oldReads != 2 || row["persisted"] != true || row["auth_unconfirmed"] != tc.truncated {
				t.Fatalf("重启后授权状态异常，刷新 %d 次，旧令牌读取 %d 次", exchanges, oldReads)
			}
			if tc.truncated {
				if freshReads != 0 || row["refresh_error_code"] != "auth_refresh_uncertain" || grant["refresh_token"] != "first" {
					t.Fatal("未确认的授权被采纳或错误分类丢失")
				}
			} else if freshReads != 2 || row["auth_state"] != "ready" || row["auth_revision"] != int64(2) ||
				grant["access_token"] != "fresh" || grant["refresh_token"] != "next" {
				t.Fatal("轮换后的令牌未正确保存或重启后没有复用")
			}
		})
	}
}

func TestSingleUseIntentBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failMarker bool
		outcome    string
	}{
		{"marker write rejected", true, "auth_persist_failed"},
		{"lost response", false, "auth_refresh_uncertain"},
		{"rate limited", false, "rate_limited"},
		{"rejected", false, "invalid_grant"},
		{"unsent", false, "auth_service_error"},
		{"dial", false, "auth_service_error"},
		{"rotated", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &core{}
			dir := t.TempDir()
			if _, err := c.initialize(dir, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.close() })
			if tc.failMarker {
				table := db.GetDb().NamingStrategy.TableName("authRecord")
				if err := db.GetDb().Exec(fmt.Sprintf("CREATE TRIGGER deny_intent BEFORE UPDATE ON %q WHEN NEW.unconfirmed = 1 BEGIN SELECT RAISE(ABORT, 'marker refused'); END", table)).Error; err != nil {
					t.Fatal(err)
				}
			}
			var exchangeID string
			calls := 0
			base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
				recorder := httptest.NewRecorder()
				recorder.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/refresh" {
					fmt.Fprint(recorder, `{"errno":0}`)
					return recorder.Result(), nil
				}
				calls++
				var marker authRecord
				if err := db.GetDb().Where("account = ?", "one").Take(&marker).Error; err != nil || !marker.Unconfirmed || marker.Revision != 1 {
					t.Error("exchange sent before marker commit")
				}
				data, err := c.accounts()
				if err != nil {
					return nil, err
				}
				row := data.(map[string]any)["accounts"].([]map[string]any)[0]
				if row["auth_unconfirmed"] != true || row["auth_state"] != "unknown" || row["persisted"] != true || row["committed_auth_revision"] != row["auth_revision"] || row["committed_auth_version"] != "v1" {
					t.Error("unsafe in-flight receipt")
				}
				exchangeID = marker.ExchangeID
				if exchangeID == "" || row["auth_exchange_id"] != exchangeID || row["auth_exchange_settled"] != false || marker.ExchangeSettled {
					t.Error("missing exchange identity or premature settlement")
				}
				if tc.name == "dial" {
					return nil, &net.OpError{Op: "dial", Err: errors.New("no route")}
				}
				switch tc.outcome {
				case "auth_refresh_uncertain":
					return nil, io.ErrUnexpectedEOF
				case "auth_service_error":
					return nil, &net.DNSError{Err: "no address"}
				case "invalid_grant":
					recorder.WriteHeader(500)
					fmt.Fprint(recorder, `{"text":"invalid_grant"}`)
				case "rate_limited":
					recorder.Header().Set("Retry-After", "60")
					recorder.WriteHeader(429)
				default:
					fmt.Fprint(recorder, `{"access_token":"access","refresh_token":"next"}`)
				}
				return recorder.Result(), nil
			}))
			raw := json.RawMessage(`{"refresh_token":"first","auth_version":"v1","api_url_address":"https://relay.invalid/refresh"}`)
			saved, err := c.saveAccount("one", "BaiduNetdisk", "one", raw)
			if errs.AuthCode(err) != tc.outcome || (tc.outcome == "" && err != nil) {
				t.Fatalf("outcome %v", err)
			}
			if tc.failMarker && calls != 0 || !tc.failMarker && calls != 1 {
				t.Fatalf("exchanges %d", calls)
			}
			data, err := c.accounts()
			if err != nil {
				t.Fatal(err)
			}
			row := data.(map[string]any)["accounts"].([]map[string]any)[0]
			if row["auth_unconfirmed"] != (tc.outcome == "auth_refresh_uncertain") {
				t.Fatal("intent not settled correctly")
			}
			settled := tc.outcome == "rate_limited" || tc.outcome == "auth_service_error"
			if tc.outcome == "" {
				exchangeID = ""
				receipt := saved.(map[string]any)
				if receipt["auth_exchange_id"] != "" || receipt["auth_exchange_settled"] != false {
					t.Fatal("new grant retained old evidence")
				}
			}
			if row["auth_exchange_id"] != exchangeID || row["auth_exchange_settled"] != settled {
				t.Fatal("incorrect exchange outcome")
			}
			if err := c.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.initialize(dir, ""); err != nil {
				t.Fatal(err)
			}
			base.RestyClient.SetTransport(denyNetwork{})
			reopened, err := c.accounts()
			if err != nil {
				t.Fatal(err)
			}
			restored := reopened.(map[string]any)["accounts"].([]map[string]any)[0]
			for _, key := range []string{"auth_exchange_id", "auth_exchange_settled", "auth_unconfirmed", "auth_revision", "refresh_error_code"} {
				if restored[key] != row[key] {
					t.Fatalf("restart changed %s", key)
				}
			}
			if tc.outcome == "rate_limited" {
				_, err := c.storage("one")
				var limited *errs.RateLimitError
				if !errors.As(err, &limited) || limited.RetryAfter != "60" {
					t.Fatal("restart lost rate limit cooldown")
				}
			}
			if tc.outcome == "" {
				if row["committed_auth_revision"] != int64(2) || row["committed_auth_version"] == "v1" {
					t.Fatal("rotation not committed")
				}
				if _, err := c.saveAccount("one", "BaiduNetdisk", "old", raw); !errors.Is(err, errs.AuthConflict) {
					t.Fatal("spent grant restored")
				}
			}
		})
	}
}

func TestRestartWithInterruptedGrant(t *testing.T) {
	dir := t.TempDir()
	c := &core{}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.close() })
	base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/refresh" {
			t.Error("unconfirmed grant replayed")
		}
		rec := httptest.NewRecorder()
		fmt.Fprint(rec, `{"errno":0}`)
		return rec.Result(), nil
	}))
	raw := json.RawMessage(`{"AccessToken":"access","refresh_token":"single","auth_version":"v1","api_url_address":"https://relay.invalid/refresh"}`)
	if _, err := c.saveAccount("a", "BaiduNetdisk", "original", raw); err != nil {
		t.Fatal(err)
	}
	d, err := c.storage("a")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate process loss between the durable intent and the response.
	if err := op.BeginExchange(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	inflight, err := c.accounts()
	if err != nil {
		t.Fatal(err)
	}
	intent := inflight.(map[string]any)["accounts"].([]map[string]any)[0]["auth_exchange_id"]
	if intent == "" || intent == nil {
		t.Fatal("missing interrupted exchange ID")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/refresh" {
			t.Error("old grant sent")
		}
		rec := httptest.NewRecorder()
		fmt.Fprint(rec, `{"errno":0}`)
		return rec.Result(), nil
	}))
	if _, err := c.storage("a"); !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("lost durable marker")
	}
	restored, err := c.accounts()
	if err != nil {
		t.Fatal(err)
	}
	receipt := restored.(map[string]any)["accounts"].([]map[string]any)[0]
	if receipt["auth_exchange_id"] != intent || receipt["auth_exchange_settled"] != false || receipt["auth_unconfirmed"] != true {
		t.Fatal("interruption was settled or changed identity")
	}
	rev := int64(1)
	if _, err := c.saveAccount("a", "BaiduNetdisk", "rename", raw, &rev); !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("rename cleared marker")
	}
	next := json.RawMessage(`{"AccessToken":"new","refresh_token":"new-grant","auth_version":"v2","auth_parents":["v1"],"auth_unconfirmed":true,"auth_exchange_id":"foreign","auth_exchange_settled":true}`)
	data, err := c.saveAccount("a", "BaiduNetdisk", "new", next, &rev)
	if err != nil {
		t.Fatal(err)
	}
	row := data.(map[string]any)
	if row["auth_unconfirmed"] != false || row["committed_auth_version"] != "v2" || row["committed_auth_revision"] != int64(2) {
		t.Fatal("trusted successor missing")
	}
	if row["auth_exchange_id"] != "" || row["auth_exchange_settled"] != false {
		t.Fatal("successor retained exchange evidence")
	}
	for _, key := range []string{"auth_exchange_id", "auth_exchange_settled"} {
		if _, ok := row["addition"].(map[string]any)[key]; ok {
			t.Fatal("local evidence entered addition")
		}
	}
	if _, ok := row["addition"].(map[string]any)["auth_unconfirmed"]; ok {
		t.Fatal("receipt entered grant data")
	}
	if _, err := c.saveAccount("a", "BaiduNetdisk", "old", raw); !errors.Is(err, errs.AuthConflict) {
		t.Fatal("old snapshot was accepted")
	}
}

func TestLegacyExchangeBaselineAndPendingSuccessor(t *testing.T) {
	for _, failIntent := range []bool{true, false} {
		t.Run(fmt.Sprintf("fail_intent_%t", failIntent), func(t *testing.T) {
			dir := t.TempDir()
			c := &core{}
			if _, err := c.initialize(dir, ""); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.close() })
			storage := model.Storage{MountPath: accountMount("legacy"), Remark: accountRemark("legacy", "legacy"), Driver: "BaiduNetdisk", Addition: `{"refresh_token":"first","use_online_api":true,"api_url_address":"https://relay.invalid/refresh","token_updated_at":123}`}
			if err := db.CreateStorage(&storage); err != nil {
				t.Fatal(err)
			}
			if err := c.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.initialize(dir, ""); err != nil {
				t.Fatal(err)
			}
			receipt := func() map[string]any {
				t.Helper()
				data, err := c.accounts()
				if err != nil {
					t.Fatal(err)
				}
				return data.(map[string]any)["accounts"].([]map[string]any)[0]
			}
			before := receipt()
			if before["auth_revision"] != int64(0) || before["committed_auth_version"] != "" || before["auth_exchange_id"] != "" {
				t.Fatal("startup synthesized a baseline")
			}
			conn := db.GetDb()
			authTable := conn.NamingStrategy.TableName("authRecord")
			if failIntent {
				if err := conn.Exec(fmt.Sprintf("CREATE TRIGGER reject_intent BEFORE INSERT ON %q BEGIN SELECT RAISE(ABORT,'refused'); END", authTable)).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				if err := conn.Exec(fmt.Sprintf("CREATE TRIGGER reject_successor BEFORE UPDATE ON %q WHEN NEW.revision > 1 BEGIN SELECT RAISE(ABORT,'refused'); END", authTable)).Error; err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			var baseline, exchangeID string
			base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/refresh" {
					fmt.Fprint(rec, `{"errno":0}`)
					return rec.Result(), nil
				}
				calls++
				row := receipt()
				baseline, _ = row["committed_auth_version"].(string)
				exchangeID, _ = row["auth_exchange_id"].(string)
				if baseline == "" || exchangeID == "" || row["auth_revision"] != int64(1) || row["auth_unconfirmed"] != true || row["auth_exchange_settled"] != false {
					t.Fatal("missing durable baseline during exchange")
				}
				original, err := db.GetStorageById(storage.ID)
				if err != nil {
					t.Fatal(err)
				}
				var old map[string]any
				if json.Unmarshal([]byte(original.Addition), &old) != nil || old["refresh_token"] != "first" || old["token_updated_at"] != float64(123) || old["auth_version"] != baseline {
					t.Fatal("intent changed or failed to anchor old grant")
				}
				fmt.Fprint(rec, `{"access_token":"fresh","refresh_token":"rotated"}`)
				return rec.Result(), nil
			}))
			if _, err := c.storage("legacy"); !errors.Is(err, errs.AuthPersist) {
				t.Fatalf("expected persistence failure, got %v", err)
			}
			pending := receipt()
			durable, err := db.GetStorageById(storage.ID)
			if err != nil {
				t.Fatal(err)
			}
			if failIntent {
				if calls != 0 || durable.Addition != storage.Addition || pending["auth_revision"] != int64(0) || pending["committed_auth_version"] != "" || pending["auth_exchange_id"] != "" || pending["auth_unconfirmed"] != false {
					t.Fatal("uncommitted baseline published or grant consumed")
				}
				return
			}
			next := pending["addition"].(map[string]any)
			parents, ok := next["auth_parents"].([]any)
			if !ok || len(parents) == 0 || parents[0] != baseline || next["auth_version"] == baseline || next["refresh_token"] != "rotated" || pending["auth_revision"] != int64(2) || pending["committed_auth_revision"] != int64(1) || pending["committed_auth_version"] != baseline || pending["persisted"] != false || pending["auth_exchange_id"] != "" || calls != 1 {
				t.Fatal("pending successor is not anchored to the committed grant")
			}
			// Take a consistent on-disk snapshot with the intent committed but
			// the successor still in RAM. Reopen it independently after close.
			if err := conn.Exec("DROP TRIGGER reject_successor").Error; err != nil {
				t.Fatal(err)
			}
			crashDir := t.TempDir()
			if err := conn.Exec("VACUUM INTO ?", filepath.Join(crashDir, "openlist.db")).Error; err != nil {
				t.Fatal(err)
			}
			if err := c.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.initialize(crashDir, ""); err != nil {
				t.Fatal(err)
			}
			base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/refresh" {
					t.Fatal("recovery consumed the old grant")
				}
				rec := httptest.NewRecorder()
				fmt.Fprint(rec, `{"errno":0}`)
				return rec.Result(), nil
			}))
			restored := receipt()
			if restored["auth_unconfirmed"] != true || restored["auth_exchange_id"] != exchangeID || restored["committed_auth_version"] != baseline || restored["auth_revision"] != int64(1) {
				t.Fatal("restart did not restore the exact intent")
			}
			if _, err := c.storage("legacy"); !errors.Is(err, errs.RefreshUncertain) {
				t.Fatal("restart lost replay protection")
			}
			raw, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			expected := pending["committed_auth_revision"].(int64)
			saved, err := c.saveAccount("legacy", "BaiduNetdisk", "restored", raw, &expected)
			if err != nil {
				t.Fatal(err)
			}
			final := saved.(map[string]any)
			if final["committed_auth_version"] != next["auth_version"] || final["auth_revision"] != int64(2) || final["auth_unconfirmed"] != false || final["auth_exchange_id"] != "" || final["auth_exchange_settled"] != false {
				t.Fatal("conditional repair invented a new history")
			}
		})
	}
}
