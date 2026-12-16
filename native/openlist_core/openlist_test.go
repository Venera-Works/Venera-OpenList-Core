package openlistcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/go-resty/resty/v2"
)

type cachedLinkDriver struct {
	driver.Driver
	links int
	gets  int
}

func (d *cachedLinkDriver) Init(context.Context) error { return nil }
func (d *cachedLinkDriver) Drop(context.Context) error { return nil }
func (d *cachedLinkDriver) GetRootId() string          { return "0" }
func (d *cachedLinkDriver) Get(context.Context, string) (model.Obj, error) {
	d.gets++
	return &model.Object{ID: "file", Name: "book.cbz", Size: 10}, nil
}
func (d *cachedLinkDriver) List(context.Context, model.Obj, model.ListArgs) ([]model.Obj, error) {
	return []model.Obj{&model.Object{ID: "file", Name: "book.cbz", Size: 10}}, nil
}
func (d *cachedLinkDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	d.links++
	expiration := time.Minute
	return &model.Link{URL: fmt.Sprintf("https://files.example/book.cbz?v=%d", d.links), Expiration: &expiration}, nil
}

type startupDriver struct {
	*cachedLinkDriver
	initialize func(*model.Storage) error
}

func (d *startupDriver) Init(context.Context) error {
	return d.initialize(d.GetStorage())
}

func coreWithStoredAccounts(t *testing.T, initialize func(*model.Storage) error, ids ...string) (*core, string) {
	t.Helper()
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
	for _, id := range ids {
		storage := model.Storage{
			MountPath: accountMount(id),
			Driver:    "Quark",
			Remark:    accountRemark(id, id),
			Addition:  `{"cookie":"test-cookie","root_folder_id":"0"}`,
		}
		if err := db.CreateStorage(&storage); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	constructor, err := op.GetDriver("Quark")
	if err != nil {
		t.Fatal(err)
	}
	op.RegisterDriver(func() driver.Driver {
		return &startupDriver{&cachedLinkDriver{Driver: constructor()}, initialize}
	})
	t.Cleanup(func() { op.RegisterDriver(constructor) })
	return c, directory
}

func listStoredAccount(c *core, id string) error {
	_, err := c.fileOperation("list", json.RawMessage(fmt.Sprintf(`{"accountId":%q,"path":"/"}`, id)))
	return err
}

func TestLazyMountIsolatesAccounts(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	releaseSlowMount := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer workers.Wait()
	defer releaseSlowMount()

	var slowMounts atomic.Int32
	blockSlowMount := false
	c, directory := coreWithStoredAccounts(t, func(storage *model.Storage) error {
		if accountID(*storage) == "slow" && slowMounts.Add(1) == 1 && blockSlowMount {
			close(started)
			<-release
		}
		return nil
	}, "slow", "available")
	if _, err := c.initialize(directory, ""); err != nil {
		t.Fatal(err)
	}
	if slowMounts.Load() != 0 || len(op.GetAllStorages()) != 0 {
		t.Fatal("initialize mounted saved accounts")
	}
	blockSlowMount = true

	list := func(id string) <-chan error {
		done := make(chan error, 1)
		workers.Go(func() { done <- listStoredAccount(c, id) })
		return done
	}
	wait := func(name string, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish", name)
		}
	}
	first := list("slow")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first read did not start mounting its account")
	}
	second := list("slow")
	wait("read of another account while the slow mount is blocked", list("available"))
	releaseSlowMount()
	wait("first read", first)
	wait("second read", second)
	if attempts := slowMounts.Load(); attempts != 1 {
		t.Fatalf("concurrent reads mounted the same account %d times", attempts)
	}
}

func TestFailedMountRetriesWithUpdatedProxy(t *testing.T) {
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(direct.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() != direct.URL+"/probe" {
			t.Errorf("unexpected proxy request: %s", r.URL)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxy.Close)

	var client *resty.Client
	attempts := 0
	c, directory := coreWithStoredAccounts(t, func(_ *model.Storage) error {
		attempts++
		if client == nil {
			client = base.RestyClient
		}
		response, err := client.R().Get(direct.URL + "/probe")
		if err != nil {
			return err
		}
		if response.StatusCode() != http.StatusOK {
			return fmt.Errorf("mount probe returned HTTP %d", response.StatusCode())
		}
		return nil
	}, "retry")
	if _, err := c.initialize(directory, ""); err != nil {
		t.Fatal(err)
	}
	if err := listStoredAccount(c, "retry"); err == nil {
		t.Fatal("read succeeded while the account mount failed")
	}
	if _, err := c.initialize(directory, proxy.URL); err != nil {
		t.Fatal(err)
	}
	if err := listStoredAccount(c, "retry"); err != nil {
		t.Fatalf("retry with updated proxy: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected one failed mount and one retry, got %d attempts", attempts)
	}
}

func TestEditAndDeleteAccountsBeforeFirstMount(t *testing.T) {
	c, directory := coreWithStoredAccounts(t, func(_ *model.Storage) error { return nil }, "edit", "delete")
	if _, err := c.initialize(directory, ""); err != nil {
		t.Fatal(err)
	}
	if len(op.GetAllStorages()) != 0 {
		t.Fatal("fixture accounts were already mounted")
	}
	before, err := c.findAccount("edit")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.saveAccount("edit", "Quark", "Renamed", json.RawMessage(`{"cookie":"updated-cookie"}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.deleteAccount("delete"); err != nil {
		t.Fatal(err)
	}
	accounts, err := c.allAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].ID != before.ID || accountName(accounts[0]) != "Renamed" {
		t.Fatalf("editing and deleting did not preserve the updated account: %+v", accounts)
	}
	var addition map[string]any
	if err := json.Unmarshal([]byte(accounts[0].Addition), &addition); err != nil {
		t.Fatal(err)
	}
	if addition["cookie"] != "updated-cookie" {
		t.Fatal("edited credentials were not persisted")
	}
}

func TestEmbeddedLinkReusesCacheAndRefreshesExplicitly(t *testing.T) {
	constructor, err := op.GetDriver("Quark")
	if err != nil {
		t.Fatal(err)
	}
	fake := &cachedLinkDriver{Driver: constructor()}
	op.RegisterDriver(func() driver.Driver { return fake })
	defer op.RegisterDriver(constructor)
	c := &core{}
	if _, err := c.initialize(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if _, err := c.saveAccount("cached", "Quark", "cache", json.RawMessage(`{"cookie":"test"}`)); err != nil {
		t.Fatal(err)
	}
	call := func(method, p string, refresh bool) {
		t.Helper()
		raw, err := json.Marshal(fileArguments{AccountID: "cached", Path: p, Refresh: refresh})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.fileOperation(method, raw); err != nil {
			t.Fatal(err)
		}
	}
	call("list", "/", false)
	call("link", "/book.cbz", false)
	call("link", "/book.cbz", false)
	if fake.links != 1 || fake.gets != 0 {
		t.Fatalf("ordinary reads missed caches: links=%d gets=%d", fake.links, fake.gets)
	}
	call("link", "/book.cbz", true)
	if fake.links != 2 || fake.gets != 1 {
		t.Fatalf("expired link was not refreshed: links=%d gets=%d", fake.links, fake.gets)
	}
	call("list", "/", true)
	call("link", "/book.cbz", false)
	if fake.links != 3 || fake.gets != 1 {
		t.Fatalf("directory refresh did not invalidate link: links=%d gets=%d", fake.links, fake.gets)
	}
}

func TestRateLimitResponsePreservesRetryAfter(t *testing.T) {
	err := fmt.Errorf("list directory: %w", &errs.RateLimitError{RetryAfter: "120"})
	result := errorResponse(err)
	if result.Code != "rate_limited" || result.RetryAfter != "120" {
		t.Fatalf("unexpected rate limit response: %+v", result)
	}
	for _, message := range []string{"HTTP 429 Too Many Requests", "code: 123, message: 操作过于频繁"} {
		if result := errorResponse(fmt.Errorf("%s", message)); result.Code != "rate_limited" {
			t.Fatalf("did not classify %q: %+v", message, result)
		}
	}
	if result := errorResponse(fmt.Errorf("file 429.jpg not found")); result.Code == "rate_limited" {
		t.Fatal("filename was classified as rate limiting")
	}
}

func TestRegisteredDriversMatchSupportedAccounts(t *testing.T) {
	drivers := op.GetDriverInfoMap()
	if len(drivers) != len(allowedDrivers)+1 {
		t.Fatalf("registered %d drivers, want %d", len(drivers), len(allowedDrivers)+1)
	}
	for name := range allowedDrivers {
		if _, ok := drivers[name]; !ok {
			t.Errorf("supported driver %q is not registered", name)
		}
	}
	if _, ok := drivers["UC"]; !ok {
		t.Error("quark_uc did not register UC")
	}
	if _, ok := drivers["QuarkOpen"]; ok {
		t.Error("QuarkOpen is still registered")
	}
	for _, name := range []string{"UC", "QuarkOpen"} {
		if _, ok := allowedDrivers[name]; ok {
			t.Errorf("unsupported account driver %q is allowed", name)
		}
	}
}

func TestCancelBeforeTaskRegistration(t *testing.T) {
	core := &core{tasks: map[string]*taskState{}, pendingCancels: map[string]struct{}{}}
	if _, err := core.taskOperation("cancel", "cancelled-before-start", "account-a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := core.contextFor("cancelled-before-start", "account-a")
	defer cancel()
	if ctx.Err() != context.Canceled {
		t.Fatalf("early cancellation was not applied: %v", ctx.Err())
	}
	other, cancelOther := core.contextFor("unrelated-task", "account-a")
	defer cancelOther()
	if other.Err() != nil {
		t.Fatalf("early cancellation affected another task: %v", other.Err())
	}
	core.finishTask("cancelled-before-start", "")
	if _, err := core.taskOperation("releaseTask", "cancelled-before-start", ""); err != nil {
		t.Fatal(err)
	}

	if _, err := core.taskOperation("cancel", "released-before-start", "account-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := core.taskOperation("releaseTask", "released-before-start", ""); err != nil {
		t.Fatal(err)
	}
	fresh, cancelFresh := core.contextFor("released-before-start", "account-a")
	defer cancelFresh()
	if fresh.Err() != nil {
		t.Fatalf("release did not clear pending cancellation: %v", fresh.Err())
	}
	core.finishTask("unrelated-task", "")
	core.finishTask("released-before-start", "")
	if _, err := core.taskOperation("releaseTask", "unrelated-task", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := core.taskOperation("releaseTask", "released-before-start", ""); err != nil {
		t.Fatal(err)
	}

	core.tasksMu.RLock()
	pending := len(core.pendingCancels)
	tasks := len(core.tasks)
	core.tasksMu.RUnlock()
	if pending != 0 {
		t.Fatalf("pending cancellations leaked: %d", pending)
	}
	if tasks != 0 {
		t.Fatalf("released tasks leaked: %d", tasks)
	}
}

func TestNormalizeAdditionKeepsValuesAndAddsDefaults(t *testing.T) {
	addition, err := normalizeAddition("Quark", json.RawMessage(`{"cookie":"test-cookie"}`))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(addition), &values); err != nil {
		t.Fatal(err)
	}
	if values["cookie"] != "test-cookie" {
		t.Fatalf("authorization values changed: %#v", values)
	}
	if values["root_folder_id"] != "0" || values["order_by"] != "none" || values["order_direction"] != "asc" {
		t.Fatalf("missing Quark defaults: %#v", values)
	}
	for _, key := range []string{"use_online_api", "api_url_address"} {
		if _, ok := values[key]; ok {
			t.Errorf("obsolete Quark default %q is present", key)
		}
	}
}

func TestSaveAccountReplacesQuarkOpenAndKeepsStorage(t *testing.T) {
	c := &core{tasks: map[string]*taskState{}, pendingCancels: map[string]struct{}{}}
	if _, err := c.initialize(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/config" || r.Header.Get("Cookie") != "test-cookie" {
			t.Errorf("unexpected Quark initialization request: %s, cookie %q", r.URL.Path, r.Header.Get("Cookie"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"code":0}`))
	}))
	t.Cleanup(server.Close)
	base.RestyClient.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
		r.URL = server.URL + "/config"
		return nil
	})
	old := model.Storage{
		MountPath:       "/venera/existing-quark",
		Driver:          "QuarkOpen",
		Remark:          accountRemark("legacy-quark", "Old Quark"),
		Addition:        `{"root_folder_id":"existing-root","app_id":"old-app"}`,
		Disabled:        true,
		CacheExpiration: 42,
		Sort:            model.Sort{OrderBy: "name", OrderDirection: "desc"},
	}
	if err := db.CreateStorage(&old); err != nil {
		t.Fatal(err)
	}
	result, err := c.saveAccount("legacy-quark", "Quark", "Quark", json.RawMessage(`{"cookie":"test-cookie","root_folder_id":"existing-root"}`))
	if err != nil {
		t.Fatal(err)
	}
	if values := result.(map[string]any); values["id"] != "legacy-quark" || values["driver"] != "Quark" {
		t.Fatalf("unexpected saved account: %#v", values)
	}
	updated, err := c.findAccount("legacy-quark")
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != old.ID || updated.MountPath != old.MountPath || updated.CacheExpiration != old.CacheExpiration || updated.Sort != old.Sort {
		t.Fatalf("existing storage configuration changed: %#v", updated)
	}
	if updated.Driver != "Quark" || updated.Disabled || updated.Status != op.WORK || accountName(*updated) != "Quark" {
		t.Fatalf("legacy account was not replaced: %#v", updated)
	}
	var addition map[string]any
	if err := json.Unmarshal([]byte(updated.Addition), &addition); err != nil {
		t.Fatal(err)
	}
	if addition["cookie"] != "test-cookie" || addition["root_folder_id"] != "existing-root" {
		t.Fatalf("account addition was not preserved: %#v", addition)
	}
	loaded, err := c.storage("legacy-quark")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Config().Name != "Quark" || loaded.GetStorage().ID != old.ID {
		t.Fatalf("Quark driver was not loaded for the existing storage: %#v", loaded.GetStorage())
	}
	if _, err := c.saveAccount("legacy-quark", "BaiduNetdisk", "Other", json.RawMessage(`{}`)); err == nil || err.Error() != "account driver cannot be changed" {
		t.Fatalf("unexpected result changing Quark to another driver: %v", err)
	}
}

func TestInvokeInitializeCloseAndReopen(t *testing.T) {
	directory := t.TempDir()
	initializeRequest := func(dataDir string) string {
		arguments, err := json.Marshal(map[string]string{"dataDir": dataDir, "proxy": ""})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(request{Method: "initialize", Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	assertRequestRoundTrip := func(dataDir string) {
		var decoded request
		if err := json.Unmarshal([]byte(initializeRequest(dataDir)), &decoded); err != nil {
			t.Fatal(err)
		}
		var arguments struct {
			DataDir string `json:"dataDir"`
		}
		if err := json.Unmarshal(decoded.Arguments, &arguments); err != nil {
			t.Fatal(err)
		}
		if arguments.DataDir != dataDir {
			t.Fatalf("data directory changed during JSON encoding: %q", arguments.DataDir)
		}
	}
	assertRequestRoundTrip(`C:\\OpenList\\quoted"directory`)
	initialize := func() map[string]any {
		raw := Invoke(initializeRequest(directory))
		var response response
		if err := json.Unmarshal([]byte(raw), &response); err != nil {
			t.Fatal(err)
		}
		if response.Error != nil {
			t.Fatalf("initialize failed: %#v", response.Error)
		}
		return response.Data.(map[string]any)
	}
	initialized := initialize()
	if initialized["ready"] != true {
		t.Fatal("initialize did not report ready")
	}
	drivers := initialized["drivers"].([]any)
	if len(drivers) != len(allowedDrivers) {
		t.Fatalf("initialize returned %d drivers, want %d", len(drivers), len(allowedDrivers))
	}
	for _, driver := range drivers {
		if _, ok := allowedDrivers[driver.(string)]; !ok {
			t.Errorf("initialize returned unsupported driver %q", driver)
		}
	}
	if raw := Invoke(`{"method":"accounts","arguments":{}}`); raw == "" {
		t.Fatal("accounts returned no response")
	}
	if raw := Invoke(`{"method":"close","arguments":{}}`); raw == "" {
		t.Fatal("close returned no response")
	}
	if initialize()["ready"] != true {
		t.Fatal("reopen did not report ready")
	}
	Invoke(`{"method":"close","arguments":{}}`)
}

func TestReplaceMounted123AndRejectLateWrite(t *testing.T) {
	c := &core{}
	directory := t.TempDir()
	for range 2 {
		data, err := c.initialize(directory, "")
		if err != nil || data.(map[string]any)["auth_protocol"] != 1 {
			t.Fatalf("initialize: %v", err)
		}
	}
	t.Cleanup(func() {
		if err := c.close(); err != nil {
			t.Error(err)
		}
	})
	first, err := c.saveAccount("binding", "123 Open", "old", json.RawMessage(`{"AccessToken":"previous","RefreshToken":"previous-refresh","auth_version":"imported","token_updated_at":123,"auth_parents":["imported","one","one","two","3","4","5","6","7","8","9"]}`))
	if err != nil {
		t.Fatal(err)
	}
	firstRow := first.(map[string]any)
	before := firstRow["addition"].(map[string]any)
	if before["auth_version"] != "imported" || before["token_updated_at"] != float64(123) || len(before["auth_parents"].([]any)) != 8 {
		t.Fatal("import metadata changed")
	}
	revision := firstRow["auth_revision"].(int64)
	old, err := c.storage("binding")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("refresh_ui") != "replacement" {
			t.Error("wrong refresh grant")
		}
		fmt.Fprint(w, `{"access_token":"replacement-access","refresh_token":"rotated","expires_in":3600}`)
	}))
	defer server.Close()
	raw := json.RawMessage(fmt.Sprintf(`{"RefreshToken":"replacement","api_url_address":%q}`, server.URL))
	result, err := c.saveAccount("binding", "123 Open", "new", raw, &revision)
	if err != nil {
		t.Fatal(err)
	}
	row := result.(map[string]any)
	addition := row["addition"].(map[string]any)
	if calls.Load() != 1 || addition["AccessToken"] != "replacement-access" || addition["RefreshToken"] != "rotated" || row["persisted"] != true || row["auth_state"] != "ready" || row["auth_revision"].(int64) <= revision {
		t.Fatal("replacement reused stale state")
	}
	if parents := addition["auth_parents"].([]any); len(parents) != 8 || parents[1] != "imported" {
		t.Fatal("wrong grant lineage")
	}
	if err := op.SaveDriverStorage(old); !errors.Is(err, errs.AuthConflict) {
		t.Fatalf("late save: %v", err)
	}
	if _, err := c.saveAccount("binding", "123 Open", "stale", raw, &revision); !errors.Is(err, errs.AuthConflict) {
		t.Fatalf("stale edit: %v", err)
	}
	stored, err := c.findAccount("binding")
	if err != nil || strings.Contains(stored.Addition, "previous") {
		t.Fatal("old tokens remained in storage")
	}
	if err := c.deleteAccount("binding"); err != nil {
		t.Fatal(err)
	}
	if err := op.SaveDriverStorage(old); !errors.Is(err, errs.AuthConflict) {
		t.Fatalf("late save after delete: %v", err)
	}
	if _, err := c.findAccount("binding"); err == nil {
		t.Fatal("deleted account resurrected")
	}
}

func TestTransferErrorsMatchSynchronousReceipts(t *testing.T) {
	for _, cause := range []error{errs.InvalidGrant, errs.InvalidClient, errs.AuthService, errs.RefreshUncertain, errs.AuthPersist, &errs.RateLimitError{RetryAfter: "90"}} {
		c := &core{}
		_, cancel := c.contextFor("task", "account")
		err := fmt.Errorf(`https://example.invalid/?refresh_ui=private {"access_token":"private"}: %w`, cause)
		c.completeTask("task", err, 7)
		cancel()
		data, e := c.taskOperation("taskStatus", "task", "")
		if e != nil {
			t.Fatal(e)
		}
		status := data.(map[string]any)
		got := status["error"].(*rpcError)
		want := errorResponse(revisionError{err, 7})
		if *got != *want || got.Code != errs.AuthCode(cause) || status["auth_revision"] != int64(7) || strings.Contains(encode(status, nil), "private") {
			t.Fatal("unsafe or inconsistent task error")
		}
	}
}

func TestDeferredBaiduLazyMount(t *testing.T) {
	c := &core{}
	dir := t.TempDir()
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.close() })
	row := model.Storage{MountPath: accountMount("bd"), Remark: accountRemark("bd", "bd"), Driver: "BaiduNetdisk", Addition: `{"refresh_token":"first","use_online_api":true,"api_url_address":"https://example.invalid/refresh"}`}
	if err := db.CreateStorage(&row); err != nil {
		t.Fatal(err)
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	base.RestyClient.SetTransport(denyNetwork{})
	for _, method := range []string{"test", "list", "stat", "link", "readText"} {
		_, err := c.fileOperation(method, json.RawMessage(`{"accountId":"bd","defer_baidu_refresh":true}`))
		if !errors.Is(err, errs.RefreshRequired) {
			t.Fatalf("%s: %v", method, err)
		}
	}
	a, err := c.account("bd")
	if err != nil {
		t.Fatal(err)
	}
	if result := a.result(false); result["auth_exchange_id"] != "" || result["auth_exchange_settled"] != false || result["committed_auth_version"] != "" {
		t.Fatal("preflight minted exchange evidence or a baseline")
	}
	if result := a.result(false); result["refresh_error_code"] != "" || result["auth_revision"] != int64(0) || result["auth_state"] == "invalid" {
		t.Fatal("preflight mutated grant")
	}
}

type denyNetwork struct{}

func (denyNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected network call")
}

type deniedTransferDriver struct{ *cachedLinkDriver }

func (d *deniedTransferDriver) Link(context.Context, model.Obj, model.LinkArgs) (*model.Link, error) {
	return nil, fmt.Errorf("refresh_ui=private: %w", &errs.RateLimitError{RetryAfter: "23"})
}

func TestDownloadReportsAuthErrorOnTaskStatus(t *testing.T) {
	constructor, err := op.GetDriver("Quark")
	if err != nil {
		t.Fatal(err)
	}
	op.RegisterDriver(func() driver.Driver { return &deniedTransferDriver{&cachedLinkDriver{Driver: constructor()}} })
	t.Cleanup(func() { op.RegisterDriver(constructor) })
	c := &core{}
	if _, err := c.initialize(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.close() })
	saved, err := c.saveAccount("download", "Quark", "download", json.RawMessage(`{"cookie":"dummy"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(fileArguments{TaskID: "transfer", AccountID: "download", Path: "/file", LocalPath: t.TempDir()})
	if _, err := c.fileOperation("download", raw); err != nil {
		t.Fatal(err)
	}
	c.tasksMu.RLock()
	task := c.tasks["transfer"]
	c.tasksMu.RUnlock()
	select {
	case <-task.doneSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("transfer did not finish")
	}
	result, err := c.taskOperation("taskStatus", "transfer", "")
	if err != nil {
		t.Fatal(err)
	}
	status := result.(map[string]any)
	failure, ok := status["error"].(*rpcError)
	if !ok || failure.Code != "rate_limited" || failure.RetryAfter != "23" || status["auth_revision"] != saved.(map[string]any)["auth_revision"] || strings.Contains(encode(status, nil), "private") {
		t.Fatal("transfer lost rate limit or exposed request data")
	}
}

type uncertainTransport struct{ calls atomic.Int32 }

func (t *uncertainTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return nil, fmt.Errorf("lost response for %s", r.URL)
}

func TestUncertainRefreshCannotReplayAfterRestart(t *testing.T) {
	dir := t.TempDir()
	c := &core{}
	transport := &uncertainTransport{}
	initialize := func() {
		if _, err := c.initialize(dir, ""); err != nil {
			t.Fatal(err)
		}
		base.RestyClient.SetTransport(transport)
	}
	initialize()
	t.Cleanup(func() { _ = c.close() })
	raw := json.RawMessage(`{"refresh_token":"one-shot"}`)
	_, err := c.saveAccount("baidu", "BaiduNetdisk", "test", raw)
	if !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("transport failure misclassified")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	initialize()
	if _, err = c.storage("baidu"); !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("mount lost unknown state")
	}
	if _, err = c.saveAccount("baidu", "BaiduNetdisk", "renamed", raw); !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("save lost unknown state")
	}
	if transport.calls.Load() != 1 {
		t.Fatal("unknown grant was replayed")
	}
}

func TestResourceFailuresMatchTaskReceipts(t *testing.T) {
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{errors.New("baidu errno: 31034"), "rate_limited"},
		{errors.New("request: errno: 20012"), "rate_limited"},
		{errors.New("code: 5113, message: private"), "rate_limited"},
		{errors.New("list: code: 406, message: private"), "rate_limited"},
		{errors.New("request throttled"), "rate_limited"},
		{errors.New("quota exceeded"), "rate_limited"},
		{errors.New("exceed max concurrency"), "rate_limited"},
		{fmt.Errorf("private: %w", errs.ObjectNotFound), "not_found"},
		{fmt.Errorf("private: %w", errs.PermissionDenied), "operation_failed"},
		{errors.New("HTTP 403 forbidden"), "operation_failed"},
		{errors.New("resource status code: 406"), "operation_failed"},
		{errors.New("file 404 406 5113 31034 20012.jpg"), "operation_failed"},
		{errors.New("https://example.invalid/?errno=31034&code=5113"), "operation_failed"},
		{fmt.Errorf("quota exceeded: %w", errs.AuthService), "auth_service_error"},
		{fmt.Errorf("throttled: %w", errs.InvalidGrant), "invalid_grant"},
	} {
		c := &core{}
		_, cancel := c.contextFor("resource", "test")
		c.completeTask("resource", tc.cause, 3)
		cancel()
		data, err := c.taskOperation("taskStatus", "resource", "")
		if err != nil {
			t.Fatal(err)
		}
		got := data.(map[string]any)["error"].(*rpcError)
		syncErr := errorResponse(revisionError{tc.cause, 3})
		if got.Code != tc.code || *got != *syncErr || strings.Contains(encode(data, nil), "private") {
			t.Errorf("unexpected resource receipt: %s, want %s", got.Code, tc.code)
		}
	}
}

func TestBaiduRelayFailureRemainsUnconfirmedAfterRestart(t *testing.T) {
	dir := t.TempDir()
	c := &core{}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(500)
		fmt.Fprint(w, `{"text":"invalid_grant may be unrelated","access_token":"private","refresh_token":"private"}`)
	}))
	defer server.Close()
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.close() })
	raw := json.RawMessage(fmt.Sprintf(`{"refresh_token":"one-shot","api_url_address":%q}`, server.URL))
	if _, err := c.saveAccount("bd", "BaiduNetdisk", "test", raw); !errors.Is(err, errs.AuthService) {
		t.Fatal("ambiguous failure misclassified")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.storage("bd"); !errors.Is(err, errs.AuthService) {
		t.Fatal("unconfirmed grant retried or misclassified")
	}
	if _, err := c.saveAccount("bd", "BaiduNetdisk", "rename", raw); !errors.Is(err, errs.AuthService) {
		t.Fatal("renaming a grant cannot resolve an uncertain exchange")
	}
	data, err := c.accounts()
	if err != nil {
		t.Fatal(err)
	}
	row := data.(map[string]any)["accounts"].([]map[string]any)[0]
	if row["auth_exchange_id"] == "" || row["auth_exchange_settled"] != false || row["auth_unconfirmed"] != true {
		t.Fatal("ambiguous reply settled a one-shot grant")
	}
	if calls.Load() != 1 || row["auth_state"] != "unknown" || row["refresh_error_code"] != "auth_service_error" || strings.Contains(encode(data, nil), "private") {
		t.Fatal("grant replayed or error credentials exposed")
	}
}

type quiescingDriver struct {
	*cachedLinkDriver
	started, cancelled, finish chan struct{}
}

func (d *quiescingDriver) List(ctx context.Context, _ model.Obj, _ model.ListArgs) ([]model.Obj, error) {
	close(d.started)
	select {
	case <-ctx.Done():
		close(d.cancelled)
	case <-d.finish:
		return nil, errors.New("not cancelled")
	}
	<-d.finish
	row := *d.GetStorage()
	row.Addition = `{"cookie":"final","root_folder_id":"0"}`
	if err := row.EmbeddedWriter.SaveStorage(row, true, nil); err != nil {
		return nil, err
	}
	return nil, ctx.Err()
}

func TestQuiesceWaitsForFinalReceipt(t *testing.T) {
	constructor, err := op.GetDriver("Quark")
	if err != nil {
		t.Fatal(err)
	}
	started, cancelled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	op.RegisterDriver(func() driver.Driver {
		return &quiescingDriver{&cachedLinkDriver{Driver: constructor()}, started, cancelled, finish}
	})
	t.Cleanup(func() { op.RegisterDriver(constructor) })
	c := &core{}
	if _, err := c.initialize(t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { release(); _ = c.close() })
	result, err := c.saveAccount("alias", "Quark", "old", json.RawMessage(`{"cookie":"start"}`))
	if err != nil {
		t.Fatal(err)
	}
	initial := result.(map[string]any)["auth_revision"].(int64)
	old, err := c.storage("alias")
	if err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { read <- listStoredAccount(c, "alias") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("list did not start")
	}
	quiesced := make(chan error, 1)
	go func() {
		result, err := c.call(request{Method: "quiesceAccount", Arguments: json.RawMessage(`{"accountId":"alias"}`)})
		if err == nil && result.(map[string]any)["quiesced"] != true {
			err = errors.New("missing receipt")
		}
		quiesced <- err
	}()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("read without task ID was not cancelled")
	}
	select {
	case <-quiesced:
		t.Fatal("freeze did not wait for read")
	default:
	}
	release()
	select {
	case err := <-quiesced:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("quiesce deadlocked")
	}
	if err := <-read; !errors.Is(err, context.Canceled) {
		t.Fatal("incorrect read outcome")
	}
	data, err := c.accounts()
	if err != nil {
		t.Fatal(err)
	}
	row := data.(map[string]any)["accounts"].([]map[string]any)[0]
	rev := row["auth_revision"].(int64)
	if rev <= initial || row["committed_auth_revision"] != rev || row["addition"].(map[string]any)["cookie"] != "final" {
		t.Fatal("lost final rotation")
	}
	if _, err := c.storage("alias"); !errors.Is(err, errs.AuthConflict) {
		t.Fatal("frozen mount was admitted")
	}
	if err := op.SaveDriverStorage(old); !errors.Is(err, errs.AuthConflict) {
		t.Fatal("retired writer was admitted")
	}
	if _, err := c.saveAccount("alias", "Quark", "stale", json.RawMessage(`{"cookie":"old"}`)); !errors.Is(err, errs.AuthConflict) {
		t.Fatal("unconditional unfreeze")
	}
	if _, err := c.saveAccount("alias", "Quark", "restored", json.RawMessage(`{"cookie":"new"}`), &rev); err != nil {
		t.Fatal(err)
	}
	if err := c.quiesceAccount("alias"); err != nil {
		t.Fatal(err)
	}
	if err := c.deleteAccount("alias"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.quiesceAccount("alias"); err != nil {
			t.Fatal(err)
		}
	}
	if err := op.SaveDriverStorage(old); !errors.Is(err, errs.AuthConflict) {
		t.Fatal("late write recreated old alias")
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledTaskEarlyReleaseAndIDReuse(t *testing.T) {
	c := &core{}
	_, cancel, old := c.registerTask("task", "a")
	defer cancel()
	if _, err := c.taskOperation("releaseTask", "task", ""); err == nil {
		t.Fatal("uncompleted transfer reported success")
	}
	if _, err := c.taskOperation("cancel", "task", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.taskOperation("releaseTask", "task", ""); err != nil {
		t.Fatal(err)
	}
	data, err := c.taskOperation("taskStatus", "task", "")
	if err != nil || data.(map[string]any)["done"] != false {
		t.Fatal("cancellation reported premature completion")
	}
	_, cancelNext, next := c.registerTask("task", "b")
	defer cancelNext()
	old.complete(nil, 1)
	if old.err == nil || c.tasks["task"] != next {
		t.Fatal("late completion interfered with new task")
	}
	next.complete(errs.AuthPersist, 42)
	data, err = c.taskOperation("taskStatus", "task", "")
	if err != nil || data.(map[string]any)["auth_revision"] != int64(42) || data.(map[string]any)["error"].(*rpcError).Code != "auth_persist_failed" {
		t.Fatal("missing terminal receipt")
	}
	if _, err = c.taskOperation("releaseTask", "task", ""); err != nil {
		t.Fatal(err)
	}
	_, cancelLast, last := c.registerTask("last", "a")
	cancelLast()
	if _, err = c.taskOperation("releaseTask", "last", ""); err != nil {
		t.Fatal(err)
	}
	last.complete(context.Canceled, 3)
	if len(c.tasks) != 0 || len(c.running) != 0 {
		t.Fatal("released task retained")
	}
}

func TestSettlementRequiresCommitAndMatchesOneAttempt(t *testing.T) {
	c := &core{}
	dir := t.TempDir()
	if _, err := c.initialize(dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.close() })
	base.RestyClient.SetTransport(grantProbe(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/refresh" {
			t.Fatal("unexpected exchange")
		}
		rec := httptest.NewRecorder()
		fmt.Fprint(rec, `{"errno":0}`)
		return rec.Result(), nil
	}))
	raw := json.RawMessage(`{"AccessToken":"access","refresh_token":"first","auth_version":"original","api_url_address":"https://relay.invalid/refresh"}`)
	data, err := c.saveAccount("a", "BaiduNetdisk", "name", raw)
	if err != nil {
		t.Fatal(err)
	}
	if row := data.(map[string]any); row["auth_exchange_id"] != "" || row["auth_exchange_settled"] != false {
		t.Fatal("plain save invented an exchange")
	}
	d, err := c.storage("a")
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.account("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := op.BeginExchange(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	first := a.result(true)["auth_exchange_id"]
	if first == "" || first == nil {
		t.Fatal("missing exchange identity")
	}
	conn := db.GetDb()
	table := conn.NamingStrategy.TableName("authRecord")
	if err := conn.Exec(fmt.Sprintf("CREATE TRIGGER fail_settlement BEFORE UPDATE ON %q WHEN NEW.exchange_settled=1 BEGIN SELECT RAISE(ABORT,'settlement refused'); END", table)).Error; err != nil {
		t.Fatal(err)
	}
	row := *d.GetStorage()
	if err := row.EmbeddedWriter.SaveStorage(row, true, errs.ExchangeNotSent); !errors.Is(err, errs.AuthPersist) {
		t.Fatal("missing terminal commit failure")
	}
	pending := a.result(true)
	if pending["auth_exchange_id"] != first || pending["auth_exchange_settled"] != false || pending["auth_unconfirmed"] != true || pending["persisted"] != false {
		t.Fatal("uncommitted settlement escaped")
	}
	if err := conn.Exec("DROP TRIGGER fail_settlement").Error; err != nil {
		t.Fatal(err)
	}
	settled := a.result(true)
	if settled["auth_exchange_id"] != first || settled["auth_exchange_settled"] != true || settled["auth_unconfirmed"] != false || settled["persisted"] != true {
		t.Fatal("retry did not commit the same exchange")
	}
	// Advance only the fixture's local cooldown, not the exchange identity.
	a.mu.Lock()
	a.retryAt = time.Now().Add(-time.Second)
	a.mu.Unlock()
	renamed, err := c.saveAccount("a", "BaiduNetdisk", "renamed", raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := renamed.(map[string]any); got["auth_exchange_id"] != first || got["auth_exchange_settled"] != true || got["auth_revision"] != int64(1) {
		t.Fatal("rename changed exchange evidence")
	}
	d, err = c.storage("a")
	if err != nil {
		t.Fatal(err)
	}
	if err := op.BeginExchange(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	second := a.result(true)
	if second["auth_exchange_id"] == first || second["auth_exchange_id"] == "" || second["auth_exchange_settled"] != false || second["auth_unconfirmed"] != true {
		t.Fatal("new intent inherited historical evidence")
	}
	if err := d.GetStorage().EmbeddedWriter.SaveStorage(*d.GetStorage(), true, errs.RefreshUncertain); err != nil {
		t.Fatal(err)
	}
	if err := op.SaveDriverStorage(d); !errors.Is(err, errs.RefreshUncertain) {
		t.Fatal("stale ready save cleared uncertainty")
	}
	if got := a.result(true); got["auth_exchange_id"] != second["auth_exchange_id"] || got["auth_exchange_settled"] != false || got["auth_unconfirmed"] != true {
		t.Fatal("uncertain evidence changed")
	}
}
