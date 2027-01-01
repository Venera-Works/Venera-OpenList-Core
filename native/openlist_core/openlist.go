// Package openlistcore exposes the six supported OpenList account drivers.
package openlistcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/115_open"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/123_open"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/baidu_netdisk"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/google_drive"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/onedrive"
	_ "github.com/OpenListTeam/OpenList/v4/drivers/quark_uc"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	openlistnet "github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

const accountPrefix = "venera-account:"

var allowedDrivers = map[string]struct{}{
	"BaiduNetdisk": {}, "Quark": {}, "115 Open": {}, "123 Open": {},
	"Onedrive": {}, "GoogleDrive": {},
}

type request struct {
	Method    string          `json:"method"`
	Arguments json.RawMessage `json:"arguments"`
}
type response struct {
	Data  any       `json:"data,omitempty"`
	Error *rpcError `json:"error,omitempty"`
}
type rpcError struct {
	OrganizationPath string `json:"organizationPath,omitempty"`
	Code             string `json:"code"`
	Message          string `json:"message"`
	Revision         int64  `json:"auth_revision,omitempty"`
	RetryAfter       string `json:"retryAfter,omitempty"`
}
type fileArguments struct {
	OrganizationProtocol int               `json:"organization_protocol"`
	SourceVersion        string            `json:"sourceVersion"`
	Destination          string            `json:"destination"`
	DeferRefresh         bool              `json:"defer_baidu_refresh"`
	AccountID            string            `json:"accountId"`
	Path                 string            `json:"path"`
	Headers              map[string]string `json:"headers"`
	Content              string            `json:"content"`
	LocalPath            string            `json:"localPath"`
	TaskID               string            `json:"taskId"`
	Refresh              bool              `json:"refresh"`
}
type taskState struct {
	owner         *core
	id            string
	ctx           context.Context
	releaseOnDone bool
	mu            sync.RWMutex
	cancel        context.CancelFunc
	accountID     string
	done          bool
	completed     int64
	total         int64
	message       string
	err           *rpcError
	revision      int64
	doneSignal    chan struct{}
}
type core struct {
	closeMu        sync.Mutex
	mu             sync.Mutex
	initialized    bool
	closing        bool
	dataDir        string
	tasksMu        sync.RWMutex
	tasks          map[string]*taskState
	running        map[*taskState]struct{}
	pendingCancels map[string]struct{}
	active         sync.WaitGroup
	accountsByID   sync.Map
}

var instance = &core{tasks: map[string]*taskState{}, pendingCancels: map[string]struct{}{}}

// Invoke is the only RPC entry point. It does not log request data.
func Invoke(raw string) (result string) {
	defer func() {
		if recover() != nil {
			result = encode(nil, &rpcError{Code: "internal", Message: "OpenList core operation failed"})
		}
	}()
	var req request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return encode(nil, &rpcError{Code: "invalid_request", Message: "invalid JSON request"})
	}
	if req.Method != "initialize" && req.Method != "close" && !isTaskOperation(req.Method) {
		release, err := instance.acquire()
		if err != nil {
			return encode(nil, errorResponse(err))
		}
		defer release()
	}
	data, err := instance.call(req)
	if err != nil {
		return encode(nil, errorResponse(err))
	}
	return encode(data, nil)
}

func encode(data any, err *rpcError) string {
	value, marshalErr := json.Marshal(response{Data: data, Error: err})
	if marshalErr != nil {
		return `{"error":{"code":"internal","message":"response encoding failed"}}`
	}
	return string(value)
}

type revisionError struct {
	error
	revision int64
}

func (e revisionError) Unwrap() error { return e.error }
func errorResponse(err error) *rpcError {
	code := errs.AuthCode(err)
	if code == "" {
		switch {
		case errors.Is(err, errOrganizationUnsupported):
			code = "unsupported"
		case errors.Is(err, errOrganizationConflict):
			code = "conflict"
		case errors.Is(err, errOrganizationSourceChanged):
			code = "source_changed"
		case errors.Is(err, errOrganizationUnconfirmed):
			code = "organization_unconfirmed"
		case errors.Is(err, errs.ObjectNotFound) || errors.Is(err, errs.StorageNotFound) || errs.IsNotFoundError(err):
			code = "not_found"
		case errors.Is(err, errs.PermissionDenied):
			code = "operation_failed"
		case rateLimitMessage.MatchString(err.Error()) || errs.ResourceLimit(0, err.Error()):
			code = "rate_limited"
		case strings.Contains(strings.ToLower(err.Error()), "status code: 401") || strings.Contains(strings.ToLower(err.Error()), "unauthorized"):
			code = "unauthorized"
		default:
			code = "operation_failed"
		}
	}
	// Never forward provider-controlled text (including nested JSON,
	// URLs, request headers or a local service-account file path).
	result := &rpcError{Code: code, Message: strings.ReplaceAll(code, "_", " ")}
	var pending *organizationPending
	if errors.As(err, &pending) {
		// 只带回本次请求的中间路径或内核分配的临时名，不透传驱动错误正文。
		result.OrganizationPath = pending.location
	}
	if errors.Is(err, errs.PermissionDenied) {
		result.Message = "permission denied"
	}
	var limited *errs.RateLimitError
	if errors.As(err, &limited) {
		result.RetryAfter = errs.SafeRetryAfter(limited.RetryAfter)
	}
	var version revisionError
	if errors.As(err, &version) {
		result.Revision = version.revision
	}
	return result
}

// Legacy SDKs format business failures as "code: N, message: ...".
// Anchor these fields so a URL, filename or "status code: 406" cannot match.
var rateLimitMessage = regexp.MustCompile(`(?i)\b(HTTP|status( code)?|code)[:\s]+429\b|(^|:\s+)(baidu\s+)?errno[:=\s]+(31034|20012)\b|(^|:\s+)code[:=\s]+(5113|406)\b`)

func isTaskOperation(method string) bool {
	return method == "cancel" || method == "cancelAll" || method == "cancelAccount" || method == "releaseTask" || method == "taskStatus"
}

func (c *core) call(req request) (any, error) {
	switch req.Method {
	case "initialize":
		var args struct {
			DataDir string `json:"dataDir"`
			Proxy   string `json:"proxy"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, err
		}
		return c.initialize(args.DataDir, args.Proxy)
	case "close":
		return nil, c.close()
	case "accounts":
		return c.accounts()
	case "saveAccount":
		if !c.ready() {
			return nil, fmt.Errorf("OpenList core is not initialized")
		}
		var args struct {
			ID       string          `json:"id"`
			Driver   string          `json:"driver"`
			Name     string          `json:"name"`
			Expected *int64          `json:"expected_auth_revision"`
			Addition json.RawMessage `json:"addition"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, err
		}
		return c.saveAccount(args.ID, args.Driver, args.Name, args.Addition, args.Expected)
	case "quiesceAccount":
		var args struct {
			AccountID string `json:"accountId"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, err
		}
		if err := c.quiesceAccount(args.AccountID); err != nil {
			return nil, err
		}
		return map[string]any{"quiesced": true}, nil
	case "deleteAccount":
		if !c.ready() {
			return nil, fmt.Errorf("OpenList core is not initialized")
		}
		var args struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, err
		}
		return nil, c.deleteAccount(args.ID)
	case "cancel", "cancelAll", "cancelAccount", "releaseTask", "taskStatus":
		var args struct {
			TaskID    string `json:"taskId"`
			AccountID string `json:"accountId"`
		}
		if err := json.Unmarshal(req.Arguments, &args); err != nil {
			return nil, err
		}
		return c.taskOperation(req.Method, args.TaskID, args.AccountID)
	default:
		if !c.ready() {
			return nil, fmt.Errorf("OpenList core is not initialized")
		}
		return c.fileOperation(req.Method, req.Arguments)
	}
}

func (c *core) initialize(dataDir, proxy string) (any, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("dataDir is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, fmt.Errorf("OpenList core is closing")
	}
	if c.initialized {
		if c.dataDir == dataDir {
			openlistnet.SetEmbeddedProxy(proxy)
			return initializedData(), nil
		}
		return nil, fmt.Errorf("OpenList core is already initialized for another data directory")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	conf.Conf = conf.DefaultConfig(dataDir)
	conf.Embedded = true
	openlistnet.SetEmbeddedProxy(proxy)
	conf.Conf.Log.Enable = false
	log.SetOutput(io.Discard)
	database, err := gorm.Open(openSQLite(path.Join(dataDir, "openlist.db")), &gorm.Config{
		Logger:         logger.Default.LogMode(logger.Silent),
		NamingStrategy: schema.NamingStrategy{TablePrefix: conf.Conf.Database.TablePrefix},
	})
	if err != nil {
		return nil, fmt.Errorf("open embedded database: %w", err)
	}
	if err := db.InitWithError(database); err != nil {
		if sqlDB, sqlErr := database.DB(); sqlErr == nil {
			_ = sqlDB.Close()
		}
		return nil, fmt.Errorf("initialize embedded database: %w", err)
	}
	if err := c.loadAccounts(); err != nil {
		db.Close()
		c.accountsByID.Clear()
		return nil, err
	}
	base.InitClient()
	// 账号驱动可能要联网刷新授权，由实际使用该账号的请求负责挂载。
	c.dataDir, c.initialized = dataDir, true
	return initializedData(), nil
}

func initializedData() map[string]any {
	return map[string]any{
		"auth_protocol": 1, "ready": true,
		"drivers":               []string{"BaiduNetdisk", "Quark", "115 Open", "123 Open", "Onedrive", "GoogleDrive"},
		"organization_protocol": 1, "organization_drivers": organizationDrivers,
	}
}

func (c *core) close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	c.mu.Lock()
	if !c.initialized {
		c.mu.Unlock()
		return nil
	}
	if c.closing {
		c.mu.Unlock()
		return nil
	}
	c.closing = true
	c.mu.Unlock()
	c.cancelTasks("", true)
	c.active.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	failed := false
	c.accountsByID.Range(func(_, v any) bool {
		a := v.(*account)
		a.mu.Lock()
		if a.flush(true) != nil {
			failed = true
		}
		a.mu.Unlock()
		return true
	})
	if failed {
		c.closing = false
		return errs.AuthPersist
	}
	c.accountsByID.Range(func(_, v any) bool {
		a := v.(*account)
		a.mu.Lock()
		a.binding = nil
		a.mu.Unlock()
		return true
	})
	op.ResetEmbeddedStorages(context.Background())
	c.tasksMu.Lock()
	c.tasks = map[string]*taskState{}
	c.running = nil
	c.pendingCancels = map[string]struct{}{}
	c.tasksMu.Unlock()
	if base.HttpClient != nil {
		base.HttpClient.CloseIdleConnections()
	}
	if base.RestyClient != nil {
		base.RestyClient.GetClient().CloseIdleConnections()
	}
	if base.NoRedirectClient != nil {
		base.NoRedirectClient.GetClient().CloseIdleConnections()
	}
	db.Close()
	c.accountsByID.Clear()
	c.initialized, c.closing, c.dataDir = false, false, ""
	return nil
}
func (c *core) ready() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.initialized && !c.closing }
func (c *core) acquire() (func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.initialized || c.closing {
		return nil, fmt.Errorf("OpenList core is not initialized")
	}
	c.active.Add(1)
	return c.active.Done, nil
}
func accountMount(id string) string {
	return "/venera/" + base64.RawURLEncoding.EncodeToString([]byte(id))
}
func accountRemark(id, name string) string { return accountPrefix + id + "\n" + name }
func accountID(storage model.Storage) string {
	return strings.Split(strings.TrimPrefix(storage.Remark, accountPrefix), "\n")[0]
}
func accountName(storage model.Storage) string {
	values := strings.SplitN(strings.TrimPrefix(storage.Remark, accountPrefix), "\n", 2)
	if len(values) == 2 {
		return values[1]
	}
	return ""
}

func (c *core) allAccounts() ([]model.Storage, error) {
	storages, _, err := db.GetStorages(1, 10000)
	if err != nil {
		return nil, err
	}
	result := make([]model.Storage, 0, len(storages))
	for _, storage := range storages {
		if strings.HasPrefix(storage.Remark, accountPrefix) {
			result = append(result, storage)
		}
	}
	return result, nil
}
func (c *core) findAccount(id string) (*model.Storage, error) {
	storages, err := c.allAccounts()
	if err != nil {
		return nil, err
	}
	for index := range storages {
		if accountID(storages[index]) == id {
			return &storages[index], nil
		}
	}
	return nil, fmt.Errorf("account not found")
}

func (c *core) saveAccount(id, driverName, name string, addition json.RawMessage, expected ...*int64) (any, error) {
	if !c.ready() {
		return nil, fmt.Errorf("OpenList core is not initialized")
	}
	if strings.TrimSpace(id) == "" || strings.ContainsAny(id, "\r\n") || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("account id and name are required")
	}
	if _, ok := allowedDrivers[driverName]; !ok {
		return nil, fmt.Errorf("unsupported driver")
	}
	if !json.Valid(addition) || string(addition) == "null" {
		return nil, fmt.Errorf("invalid account addition")
	}
	normalized, err := normalizeAddition(driverName, addition)
	if err != nil {
		return nil, err
	}
	a, err := c.account(id)
	if err != nil {
		return nil, err
	}
	a.admission.Lock()
	defer a.admission.Unlock()
	conditional := len(expected) > 0 && expected[0] != nil
	check := func() error {
		if a.frozen && !conditional {
			return errs.AuthConflict
		}
		if conditional {
			revision := a.record.Revision
			if a.row.MountPath == "" {
				revision = 0
			}
			if *expected[0] != revision {
				return revisionError{errs.AuthConflict, revision}
			}
		}
		if a.row.Driver != "" && a.row.Driver != driverName && !(a.row.Driver == "QuarkOpen" && driverName == "Quark") {
			return fmt.Errorf("account driver cannot be changed")
		}
		return nil
	}
	a.mu.Lock()
	err = check()
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	c.cancelTasks(id, false)
	a.users.Wait()
	a.mu.Lock()
	if err = check(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	row := a.row
	if key := grantFingerprint(driverName, normalized); key != "" && strings.Contains(a.record.Spent, key) {
		rev := a.record.Revision
		a.mu.Unlock()
		return nil, revisionError{errs.AuthConflict, rev}
	}
	normalized, changed, err := mergeGrant(row.Addition, normalized, true)
	if err != nil {
		a.mu.Unlock()
		return nil, err
	}
	// A caller retrying a failed disk write must not mount from its
	// original, already consumed grant. Flush the live snapshot first.
	if a.pending && changed && (len(expected) == 0 || expected[0] == nil) {
		revision := a.record.Revision
		if err = a.flush(false); err == nil {
			err = errs.AuthConflict
		}
		a.mu.Unlock()
		return nil, revisionError{err, revision}
	}
	if a.record.Unconfirmed && sameGrant(row.Addition, normalized, true) {
		failure := a.failure
		if failure == nil {
			failure = errs.RefreshUncertain
		}
		rev := a.record.Revision
		a.mu.Unlock()
		return nil, revisionError{failure, rev}
	}
	if a.currentError() != nil && sameGrant(row.Addition, normalized, errs.UncertainExchange(a.failure)) {
		err = a.currentError()
		a.mu.Unlock()
		return nil, err
	}
	if row.MountPath == "" {
		row = model.Storage{MountPath: accountMount(id), CacheExpiration: 1}
	}
	if changed || a.record.Revision == 0 {
		a.record.Revision++
	}
	if a.record.Unconfirmed {
		a.retireGrant(normalized)
	}
	if changed {
		a.record.clearExchange()
	}
	a.setFailure(nil)
	row.Driver, row.Remark, row.Addition = driverName, accountRemark(id, name), normalized
	row.Modified, row.Disabled, row.Status = time.Now(), false, ""
	a.row, a.pending, a.binding = row, true, nil
	err = a.flush(true)
	if err == nil {
		a.frozen = false
	}
	a.mu.Unlock()
	op.UnmountEmbedded(row.MountPath)
	if err != nil {
		return nil, revisionError{err, a.revision()}
	}
	if _, err = a.mount(context.Background()); err != nil {
		return nil, revisionError{err, a.revision()}
	}
	return a.result(false), nil
}

func normalizeAddition(driverName string, raw json.RawMessage) (string, error) {
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return "", err
	}
	if values == nil {
		return "", fmt.Errorf("account addition must be an object")
	}
	// Local receipts are not grant data, including during recovery.
	for _, key := range []string{"auth_exchange_id", "auth_exchange_settled", "auth_unconfirmed", "committed_auth_revision", "committed_auth_version", "auth_revision", "auth_state", "persisted", "refresh_error_code"} {
		delete(values, key)
	}
	// Accept legacy casing but persist only the driver's canonical key.
	aliases := map[string]string{}
	switch driverName {
	case "BaiduNetdisk":
		aliases = map[string]string{"access_token": "AccessToken", "RefreshToken": "refresh_token"}
	case "123 Open":
		aliases = map[string]string{"access_token": "AccessToken", "refresh_token": "RefreshToken", "client_id": "ClientID", "client_secret": "ClientSecret"}
	case "115 Open":
		aliases = map[string]string{"AccessToken": "access_token", "RefreshToken": "refresh_token"}
	case "GoogleDrive", "Onedrive":
		aliases = map[string]string{"RefreshToken": "refresh_token"}
		delete(values, "AccessToken")
		delete(values, "access_token")
	}
	for alias, key := range aliases {
		if v, ok := values[alias]; ok {
			if _, present := values[key]; !present {
				values[key] = v
			}
			delete(values, alias)
		}
	}
	defaults := map[string]map[string]any{
		"BaiduNetdisk": {"root_folder_path": "/", "download_api": "official", "use_online_api": true, "api_url_address": "https://api.oplist.org/baiduyun/renewapi", "upload_thread": "3"},
		"Quark":        {"root_folder_id": "0", "order_by": "none", "order_direction": "asc"},
		"115 Open":     {"root_folder_id": "0", "limit_rate": 1.0, "page_size": 200},
		"123 Open":     {"root_folder_id": "0", "use_online_api": true, "api_url_address": "https://api.oplist.org/123cloud/renewapi", "UploadThread": 3},
		"Onedrive":     {"root_folder_path": "/", "region": "global", "use_online_api": true, "api_url_address": "https://api.oplist.org/onedrive/renewapi", "chunk_size": 5},
		"GoogleDrive":  {"root_folder_id": "root", "use_online_api": true, "api_url_address": "https://api.oplist.org/googleui/renewapi", "chunk_size": 5},
	}
	for key, value := range defaults[driverName] {
		if _, ok := values[key]; !ok {
			values[key] = value
		}
	}
	encoded, err := json.Marshal(values)
	return string(encoded), err
}

func (c *core) quiesceAccount(id string) error {
	if !c.ready() || strings.TrimSpace(id) == "" {
		return fmt.Errorf("account id and initialized core required")
	}
	a, err := c.account(id)
	if err != nil {
		return err
	}
	// A lazy mount may still own admission. Signal it before waiting, then
	// cancel again after closing admission to cover concurrent registration.
	c.cancelTasks(id, false)
	a.admission.Lock()
	defer a.admission.Unlock()
	a.mu.Lock()
	a.frozen = true
	a.mu.Unlock()
	c.cancelTasks(id, false)
	a.users.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.flush(true); err != nil {
		return err
	}
	// Old callbacks can no longer commit to a frozen alias.
	a.binding = nil
	return nil
}

func (c *core) deleteAccount(id string) error {
	if !c.ready() {
		return fmt.Errorf("OpenList core is not initialized")
	}
	a, err := c.account(id)
	if err != nil {
		return err
	}
	a.admission.Lock()
	defer a.admission.Unlock()
	c.cancelTasks(id, false)
	a.users.Wait()
	a.mu.Lock()
	row := a.row
	if row.MountPath == "" {
		a.mu.Unlock()
		return fmt.Errorf("account not found")
	}
	record := authRecord{Account: id, Revision: a.record.Revision + 1, Spent: a.record.Spent}
	if a.record.Unconfirmed {
		if key := grantFingerprint(row.Driver, row.Addition); key != "" {
			record.Spent += key
		}
	}
	err = db.GetDb().Transaction(func(tx *gorm.DB) error {
		if row.ID != 0 {
			if err := tx.Delete(&model.Storage{}, row.ID).Error; err != nil {
				return err
			}
		}
		return tx.Save(&record).Error
	})
	if err != nil {
		a.mu.Unlock()
		return errs.AuthPersist
	}
	a.binding, a.pending, a.row, a.record = nil, false, model.Storage{}, record
	a.markCommitted()
	a.setFailure(nil)
	a.mu.Unlock()
	op.UnmountEmbedded(row.MountPath)
	return nil
}

func (c *core) storage(id string) (driver.Driver, error) {
	a, err := c.account(id)
	if err != nil {
		return nil, err
	}
	a.admission.Lock()
	defer a.admission.Unlock()
	return a.mount(context.Background())
}
func remotePath(value string) string {
	if value == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimPrefix(value, "/"))
}
func requestHeaders(values map[string]string) http.Header {
	result := make(http.Header, len(values))
	for key, value := range values {
		result.Set(key, value)
	}
	return result
}

func (c *core) fileOperation(method string, raw json.RawMessage) (data any, err error) {
	var args fileArguments
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	ctx, cancel, task := c.registerTask(args.TaskID, args.AccountID)
	a, err := c.account(args.AccountID)
	if err != nil {
		task.complete(err, 0)
		cancel()
		return nil, err
	}
	a.admission.Lock()
	locked := true
	defer func() {
		if locked {
			a.admission.Unlock()
		}
	}()
	if !c.ready() {
		cancel()
	}
	transfer := false
	a.users.Add(1)
	defer func() {
		if transfer {
			return
		}
		defer a.users.Done()
		if recovered := recover(); recovered != nil {
			task.complete(errors.New("operation failed"), a.revision())
			cancel()
			panic(recovered)
		}
		if err == nil && ctx.Err() != nil {
			err = ctx.Err()
			data = nil
		}
		revision := a.revision()
		if err != nil {
			err = revisionError{err, revision}
		} else if values, ok := data.(map[string]any); ok {
			values["auth_revision"] = revision
		} else if data == nil {
			data = map[string]any{"auth_revision": revision}
		}
		task.complete(err, revision)
		cancel()
	}()
	if args.DeferRefresh {
		switch method {
		case "list", "stat", "link", "readText", "test":
			ctx = errs.WithDeferredBaiduRefresh(ctx)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	storage, err := a.mount(ctx)
	if err != nil {
		return nil, err
	}
	a.admission.Unlock()
	locked = false
	if method == "upload" || method == "download" {
		data, err = c.startTransfer(ctx, cancel, method, args, storage, a, task)
		transfer = err == nil
		return data, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := remotePath(args.Path)
	switch method {
	case "test":
		_, err := op.List(ctx, storage, "/", model.ListArgs{Refresh: true})
		return map[string]any{"connected": err == nil}, err
	case "list":
		if args.Refresh {
			op.Cache.DeleteDirectoryTree(storage, p)
		}
		entries, err := op.List(ctx, storage, p, model.ListArgs{Refresh: args.Refresh})
		if err != nil {
			return nil, err
		}
		result := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			if args.Refresh && !entry.IsDir() {
				op.InvalidateEmbeddedLink(storage, path.Join(p, entry.GetName()))
			}
			result = append(result, fileData(storage, path.Join(p, entry.GetName()), entry, false))
		}
		return map[string]any{"entries": result}, nil
	case "stat":
		entry, err := op.Get(ctx, storage, p)
		if err != nil {
			return nil, err
		}
		return fileData(storage, p, entry, false), nil
	case "link":
		if args.Refresh {
			op.InvalidateEmbeddedPath(storage, p)
		}
		link, _, err := op.Link(ctx, storage, p, model.LinkArgs{Header: requestHeaders(args.Headers)})
		if err != nil {
			return nil, err
		}
		defer link.Close()
		return map[string]any{"url": link.URL, "headers": flatHeaders(link.Header)}, nil
	case "readText":
		data, err := readRemote(ctx, storage, p, requestHeaders(args.Headers))
		if err != nil {
			return nil, err
		}
		return map[string]any{"content": string(data)}, nil
	case "writeText":
		return nil, writeRemote(ctx, storage, p, []byte(args.Content), nil)
	case "listForOrganization", "mkdirForOrganization", "moveForOrganization", "createOrganizationText":
		a.organizationMu.Lock()
		defer a.organizationMu.Unlock()
		return organizeFile(ctx, storage, method, args)
	case "mkdir":
		return nil, op.MakeDir(ctx, storage, p)
	case "delete":
		return nil, op.Remove(ctx, storage, p)
	default:
		return nil, fmt.Errorf("unknown method")
	}
}

func fileData(storage driver.Driver, fullPath string, entry model.Obj, idListing bool) map[string]any {
	data := map[string]any{"name": entry.GetName(), "path": remotePath(fullPath), "isDirectory": entry.IsDir(), "size": entry.GetSize(), "modifiedAt": entry.ModTime().UnixMilli(), "eTag": ""}
	// 普通浏览可能筛选文件或解引用快捷方式，不能签发 ID 网盘的整理版本。
	if !idListing && organizationDrivers[storage.Config().Name]["idDirectories"] {
		return data
	}
	if version := organizationVersion(storage, model.UnwrapObjName(entry)); version != "" {
		data["organizationVersion"] = version
	}
	return data
}
func flatHeaders(headers http.Header) map[string]string {
	result := make(map[string]string, len(headers))
	for key, values := range headers {
		result[key] = strings.Join(values, ",")
	}
	return result
}

func readRemote(ctx context.Context, storage driver.Driver, p string, headers http.Header) ([]byte, error) {
	op.InvalidateEmbeddedPath(storage, p)
	link, entry, err := op.Link(ctx, storage, p, model.LinkArgs{Header: headers})
	if err != nil {
		return nil, err
	}
	defer link.Close()
	reader, err := stream.GetRangeReaderFromLink(entry.GetSize(), link)
	if err != nil {
		return nil, err
	}
	body, err := reader.RangeRead(ctx, http_range.Range{Start: 0, Length: -1})
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(body)
}

func writeRemote(ctx context.Context, storage driver.Driver, remote string, content []byte, progress func(float64)) error {
	file := &stream.FileStream{Ctx: ctx, Obj: &model.Object{Name: path.Base(remote), Size: int64(len(content)), Modified: time.Now()}, Reader: bytes.NewReader(content), Closers: utils.Closers{}}
	return op.Put(ctx, storage, path.Dir(remote), file, progress)
}

func (c *core) startTransfer(ctx context.Context, cancel context.CancelFunc, kind string, args fileArguments, storage driver.Driver, a *account, task *taskState) (any, error) {
	if args.TaskID == "" || args.LocalPath == "" {
		return nil, fmt.Errorf("taskId and localPath are required")
	}
	p := remotePath(args.Path)
	c.active.Add(1)
	go func() {
		defer c.active.Done()
		defer a.users.Done()
		defer cancel()
		defer func() {
			if recovered := recover(); recovered != nil {
				task.complete(errors.New("transfer failed"), a.revision())
			}
		}()
		err := ctx.Err()
		if err == nil && kind == "upload" {
			err = uploadFile(ctx, storage, p, args.LocalPath, task)
		} else if err == nil {
			err = downloadFile(ctx, storage, p, args.LocalPath, requestHeaders(args.Headers), task)
		}
		task.complete(err, a.revision())
	}()
	return map[string]any{"taskId": args.TaskID}, nil
}

func uploadFile(ctx context.Context, storage driver.Driver, remote, local string, task *taskState) error {
	file, err := os.Open(local)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	task.setProgress(0, info.Size())
	streamFile := &stream.FileStream{Ctx: ctx, Obj: &model.Object{Name: path.Base(remote), Size: info.Size(), Modified: info.ModTime()}, Reader: file, Closers: utils.Closers{file}}
	return op.Put(ctx, storage, path.Dir(remote), streamFile, func(percent float64) { task.setProgress(int64(percent*float64(info.Size())/100), info.Size()) })
}

func downloadFile(ctx context.Context, storage driver.Driver, remote, local string, headers http.Header, task *taskState) error {
	op.InvalidateEmbeddedPath(storage, remote)
	link, entry, err := op.Link(ctx, storage, remote, model.LinkArgs{Header: headers})
	if err != nil {
		return err
	}
	defer link.Close()
	reader, err := stream.GetRangeReaderFromLink(entry.GetSize(), link)
	if err != nil {
		return err
	}
	body, err := reader.RangeRead(ctx, http_range.Range{Start: 0, Length: -1})
	if err != nil {
		return err
	}
	defer body.Close()
	output, err := os.Create(local)
	if err != nil {
		return err
	}
	defer output.Close()
	task.setProgress(0, entry.GetSize())
	buffer := make([]byte, 128*1024)
	var copied int64
	for {
		count, readErr := body.Read(buffer)
		if count > 0 {
			written, writeErr := output.Write(buffer[:count])
			copied += int64(written)
			task.setProgress(copied, entry.GetSize())
			if writeErr != nil {
				return writeErr
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
}

func (task *taskState) setProgress(completed, total int64) {
	task.mu.Lock()
	task.completed, task.total = completed, total
	task.mu.Unlock()
}

func (c *core) contextFor(taskID, accountID string) (context.Context, context.CancelFunc) {
	ctx, cancel, _ := c.registerTask(taskID, accountID)
	return ctx, cancel
}

func (c *core) registerTask(taskID, accountID string) (context.Context, context.CancelFunc, *taskState) {
	ctx, cancel := context.WithCancel(context.Background())
	c.tasksMu.Lock()
	defer c.tasksMu.Unlock()
	if c.running == nil {
		c.running = make(map[*taskState]struct{})
	}
	task := &taskState{owner: c, id: taskID, ctx: ctx, cancel: cancel, accountID: accountID, message: "running", doneSignal: make(chan struct{})}
	c.running[task] = struct{}{}
	if taskID == "" {
		return ctx, cancel, task
	}
	if c.tasks == nil {
		c.tasks = map[string]*taskState{}
	}
	if old := c.tasks[taskID]; old != nil {
		old.cancel()
	}
	c.tasks[taskID] = task
	if _, cancelled := c.pendingCancels[taskID]; cancelled {
		delete(c.pendingCancels, taskID)
		cancel()
	}
	return ctx, cancel, c.tasks[taskID]
}

func (c *core) taskOperation(method, taskID, accountID string) (any, error) {
	if method == "cancelAll" {
		c.cancelTasks("", true)
		return nil, nil
	}
	if method == "cancelAccount" {
		c.cancelTasks(accountID, false)
		return nil, nil
	}
	switch method {
	case "cancel":
		if taskID == "" {
			return nil, fmt.Errorf("taskId is required")
		}
		c.tasksMu.Lock()
		task := c.tasks[taskID]
		if task == nil {
			if c.pendingCancels == nil {
				c.pendingCancels = map[string]struct{}{}
			}
			c.pendingCancels[taskID] = struct{}{}
			c.tasksMu.Unlock()
			return nil, nil
		}
		task.cancel()
		c.tasksMu.Unlock()
		return nil, nil
	case "releaseTask":
		c.tasksMu.Lock()
		defer c.tasksMu.Unlock()
		task := c.tasks[taskID]
		if task == nil {
			delete(c.pendingCancels, taskID)
			return nil, nil
		}
		task.mu.Lock()
		defer task.mu.Unlock()
		if !task.done {
			// A failed release of a non-cancelled task leaves its status
			// available, including when the task finishes before a later cancel.
			task.releaseOnDone = true
			// Keep the old error for live requests. A cancelled task has
			// accepted asynchronous cleanup, not a successful transfer.
			if task.ctx.Err() == nil {
				return nil, fmt.Errorf("task is still running")
			}
			return nil, nil
		}
		delete(c.tasks, taskID)
		return nil, nil
	case "taskStatus":
		c.tasksMu.RLock()
		task := c.tasks[taskID]
		c.tasksMu.RUnlock()
		if task == nil {
			return nil, fmt.Errorf("task not found")
		}
		task.mu.RLock()
		result := map[string]any{"done": task.done, "completed": task.completed, "total": task.total, "message": task.message}
		if task.err != nil {
			result["error"] = task.err
		}
		if task.done {
			result["auth_revision"] = task.revision
		}
		task.mu.RUnlock()
		return result, nil
	}
	return nil, fmt.Errorf("unknown task operation")
}

func (c *core) cancelTasks(accountID string, all bool) {
	c.tasksMu.RLock()
	defer c.tasksMu.RUnlock()
	for task := range c.running {
		if all || task.accountID == accountID {
			task.cancel()
		}
	}
}

func (c *core) finishTask(taskID, message string) {
	var err error
	if message != "" {
		err = errors.New(message)
	}
	c.completeTask(taskID, err, 0)
}

func (c *core) completeTask(taskID string, err error, revision int64) {
	c.tasksMu.RLock()
	task := c.tasks[taskID]
	c.tasksMu.RUnlock()
	if task == nil {
		return
	}
	task.complete(err, revision)
}

func (task *taskState) complete(err error, revision int64) {
	c := task.owner
	c.tasksMu.Lock()
	defer c.tasksMu.Unlock()
	task.mu.Lock()
	defer task.mu.Unlock()
	if task.done {
		return
	}
	delete(c.running, task)
	if task.releaseOnDone && c.tasks[task.id] == task {
		if task.ctx.Err() != nil {
			delete(c.tasks, task.id)
		} else {
			// A timeout can race cancellation. Keep a normal terminal receipt
			// available for polling, but bound retention after an early release.
			time.AfterFunc(time.Minute, func() {
				c.tasksMu.Lock()
				defer c.tasksMu.Unlock()
				if c.tasks[task.id] == task {
					delete(c.tasks, task.id)
				}
			})
		}
	}
	if err == nil {
		err = task.ctx.Err()
	}
	task.revision = revision
	if err != nil {
		task.err, task.message = errorResponse(revisionError{err, revision}), "failed"
	} else {
		task.message = "completed"
		if task.total > 0 {
			task.completed = task.total
		}
	}
	task.done = true
	close(task.doneSignal)
}
