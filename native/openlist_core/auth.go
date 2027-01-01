package openlistcore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This table is local to the embedded core. The row survives deletion to
// prevent a stale save racing a delete + recreate from matching again.
type authRecord struct {
	Account         string `gorm:"primaryKey"`
	Revision        int64
	Failure         string
	Unconfirmed     bool
	ExchangeID      string
	ExchangeSettled bool
	RetryUntil      int64
	RetryAfter      string
	// Local only. Do not let a late export or an old alias restore a
	// previously spent one-shot token, even after delete/recreate.
	Spent string
}

type account struct {
	// Admission protects mount/rebind and registering users. Neither a
	// running operation nor its completion ever acquires admission.
	admission         sync.Mutex
	organizationMu    sync.Mutex
	frozen            bool
	exchanging        bool
	committedRevision int64
	committedVersion  string
	committedIntent   string
	users             sync.WaitGroup
	mu                sync.Mutex
	row               model.Storage
	record            authRecord
	pending           bool
	binding           *binding
	failure           error
	retryAt           time.Time
}

type binding struct {
	cacheID      string
	account      *account
	initializing bool
}

func (c *core) loadAccounts() error {
	if err := db.GetDb().AutoMigrate(&authRecord{}); err != nil {
		return err
	}
	var records []authRecord
	if err := db.GetDb().Find(&records).Error; err != nil {
		return err
	}
	rows, err := c.allAccounts()
	if err != nil {
		return err
	}
	versions := map[string]authRecord{}
	for _, v := range records {
		versions[v.Account] = v
	}
	for _, row := range rows {
		id := accountID(row)
		record := versions[id]
		record.Account = id
		a := &account{row: row, record: record}
		a.restore()
		c.accountsByID.Store(id, a)
	}
	return nil
}

func (c *core) account(id string) (*account, error) {
	if v, ok := c.accountsByID.Load(id); ok {
		return v.(*account), nil
	}
	// Legacy imports can also arrive after initialization. A read failure
	// must never be interpreted as permission to create a new row.
	rows, err := c.allAccounts()
	if err != nil {
		return nil, errs.AuthPersist
	}
	a := &account{record: authRecord{Account: id}}
	for _, row := range rows {
		if accountID(row) == id {
			a.row = row
			break
		}
	}
	if err := db.GetDb().Where("account = ?", id).Take(&a.record).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errs.AuthPersist
	}
	a.restore()
	v, _ := c.accountsByID.LoadOrStore(id, a)
	return v.(*account), nil
}

func (a *account) restore() {
	a.markCommitted()
	switch a.record.Failure {
	case "auth_refresh_uncertain":
		a.failure = errs.RefreshUncertain
	case "invalid_grant":
		a.failure = errs.InvalidGrant
	case "invalid_client":
		a.failure = errs.InvalidClient
	case "auth_service_error":
		if a.record.Unconfirmed {
			a.failure = &errs.UnconfirmedRenewal{}
		}
	}
	// Retain the local cooldown across restarts without generating a new
	// exchange or promoting a transient failure to an uncertain outcome.
	if !a.record.Unconfirmed && a.record.RetryUntil > time.Now().UnixMilli() {
		a.retryAt = time.UnixMilli(a.record.RetryUntil)
		switch a.record.Failure {
		case "rate_limited":
			a.failure = &errs.RateLimitError{RetryAfter: errs.SafeRetryAfter(a.record.RetryAfter)}
		case "auth_service_error":
			a.failure = errs.AuthService
		}
	}
	// A crash leaves only the durable marker, never a live exchange.
	if a.record.Unconfirmed && a.failure == nil {
		a.failure = errs.RefreshUncertain
	}
	if errs.UncertainExchange(a.failure) {
		a.record.Unconfirmed = true
	}
}

func (a *account) markCommitted() {
	a.committedRevision = 0
	a.committedVersion = ""
	a.committedIntent = ""
	if a.record.Unconfirmed {
		a.committedIntent = a.record.ExchangeID
	}
	if a.row.ID == 0 {
		return
	}
	var meta struct {
		Version string `json:"auth_version"`
	}
	_ = json.Unmarshal([]byte(a.row.Addition), &meta)
	a.committedRevision = a.record.Revision
	a.committedVersion = meta.Version
}

func grantFingerprint(driver, addition string) string {
	if driver != "BaiduNetdisk" && driver != "115 Open" {
		return ""
	}
	var grant struct {
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal([]byte(addition), &grant) != nil || grant.Refresh == "" {
		return ""
	}
	return fmt.Sprintf("%x;", sha256.Sum256([]byte(driver+"\x00"+grant.Refresh)))
}

func (a *account) retireGrant(next string) {
	previous := grantFingerprint(a.row.Driver, a.row.Addition)
	if previous != "" && previous != grantFingerprint(a.row.Driver, next) && !strings.Contains(a.record.Spent, previous) {
		a.record.Spent += previous
	}
}

// Preserve the exact legacy grant (including any timestamp) and add
// only its missing identity. Only BeginExchange may publish this baseline.
func exchangeBaseline(addition string) (string, error) {
	var values map[string]json.RawMessage
	if json.Unmarshal([]byte(addition), &values) != nil || values == nil {
		return "", errs.AuthPersist
	}
	version, _ := json.Marshal(uuid.NewString())
	values["auth_version"] = version
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", errs.AuthPersist
	}
	return string(encoded), nil
}

func (r *authRecord) clearExchange() {
	r.ExchangeID = ""
	r.ExchangeSettled = false
}

// Commit intent before sending a one-shot grant. Do not publish speculative
// pending credentials, or turn an in-process waiter into a failed mount.
func (b *binding) BeginExchange() error {
	a := b.account
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binding != b || a.exchanging || a.frozen {
		return errs.AuthConflict
	}
	if a.record.Unconfirmed {
		return errs.RefreshUncertain
	}
	if a.pending || a.row.ID == 0 || a.record.Revision != a.committedRevision {
		return errs.AuthPersist
	}
	if err := a.currentError(); err != nil {
		return err
	}
	marker := a.record
	if marker.Revision == 0 {
		marker.Revision = 1
	}
	baseline := a.row.Addition
	if strings.TrimSpace(a.committedVersion) == "" {
		var err error
		baseline, err = exchangeBaseline(baseline)
		if err != nil {
			return err
		}
	}
	marker.Failure = errs.RefreshUncertain.Error()
	marker.Unconfirmed = true
	marker.ExchangeID = uuid.NewString()
	marker.ExchangeSettled = false
	marker.RetryUntil, marker.RetryAfter = 0, ""
	if err := op.RetryStorageWrite(func() error {
		return db.GetDb().Transaction(func(tx *gorm.DB) error {
			if baseline != a.row.Addition {
				result := tx.Model(&model.Storage{}).Where("id = ? AND addition = ?", a.row.ID, a.row.Addition).Update("addition", baseline)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return errs.AuthConflict
				}
			}
			if a.committedRevision == 0 {
				var count int64
				if err := tx.Model(&authRecord{}).Where("account = ?", marker.Account).Count(&count).Error; err != nil {
					return err
				}
				if count == 0 {
					return tx.Create(&marker).Error
				}
			}
			result := tx.Model(&authRecord{}).
				Where("account = ? AND revision = ? AND (unconfirmed = ? OR unconfirmed IS NULL)", marker.Account, a.committedRevision, false).
				Select("Revision", "Failure", "Unconfirmed", "ExchangeID", "ExchangeSettled", "RetryUntil", "RetryAfter").Updates(&marker)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errs.AuthConflict
			}
			return nil
		})
	}); err != nil {
		return errs.AuthPersist
	}
	a.row.Addition = baseline
	a.record = marker
	a.markCommitted()
	a.exchanging = true
	return nil
}

func (b *binding) InterruptExchange() {
	a := b.account
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binding == b && a.exchanging {
		a.exchanging = false
		a.setFailure(errs.RefreshUncertain)
	}
}

func (a *account) flush(retry bool) error {
	if !a.pending {
		return nil
	}
	write := func() error {
		row := a.row
		err := db.GetDb().Transaction(func(tx *gorm.DB) error {
			if row.ID == 0 {
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
			} else {
				result := tx.Model(&row).Select("*").Updates(&row)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return errs.AuthConflict
				}
			}
			return tx.Save(&a.record).Error
		})
		if err == nil {
			a.row.ID = row.ID
			a.markCommitted()
			a.pending = false
		}
		return err
	}
	var err error
	if retry {
		err = op.RetryStorageWrite(write)
	} else {
		err = write()
	}
	if err != nil {
		return errs.AuthPersist
	}
	return nil
}

func (a *account) currentError() error {
	if a.failure != nil && (a.retryAt.IsZero() || time.Now().Before(a.retryAt)) {
		return a.failure
	}
	return nil
}

func (a *account) setFailure(err error) {
	a.failure = err
	a.record.Failure = errs.AuthCode(err)
	a.record.Unconfirmed = errs.UncertainExchange(err)
	a.retryAt = time.Time{}
	a.record.RetryUntil, a.record.RetryAfter = 0, ""
	if err != nil && !errors.Is(err, errs.InvalidGrant) && !errors.Is(err, errs.InvalidClient) && !errs.UncertainExchange(err) {
		a.retryAt = time.Now().Add(errs.RetryDelay(err))
		a.record.RetryUntil = a.retryAt.UnixMilli()
		var limit *errs.RateLimitError
		if errors.As(err, &limit) {
			a.record.RetryAfter = errs.SafeRetryAfter(limit.RetryAfter)
		}
	}
}

func (b *binding) SaveStorage(row model.Storage, rotation bool, cause error) error {
	a := b.account
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binding != b {
		return errs.AuthConflict
	}
	if !a.exchanging && a.record.Unconfirmed && (rotation || cause == nil) {
		// Neither an ordinary mount nor a stale driver save can settle an
		// exchange whose outcome was already lost.
		if a.failure != nil {
			return a.failure
		}
		return errs.RefreshUncertain
	}
	if a.exchanging && !rotation {
		// A panic before the result was captured must keep the durable marker.
		a.exchanging = false
		a.setFailure(errs.RefreshUncertain)
		return errs.RefreshUncertain
	}
	if a.exchanging {
		// The same intent is safe to retry only if its own response proves
		// non-consumption. A ready mount or an unrelated 429 proves nothing.
		var limit *errs.RateLimitError
		a.record.ExchangeSettled = errors.Is(cause, errs.ExchangeNotSent) || errors.As(cause, &limit)
		if cause == nil {
			a.retireGrant(row.Addition)
		}
	} else if rotation && (errors.Is(cause, errs.InvalidGrant) || errors.Is(cause, errs.InvalidClient) || errs.UncertainExchange(cause)) {
		a.record.clearExchange()
	}
	a.exchanging = false
	if rotation || cause == nil {
		a.setFailure(cause)
	} else if code := errs.AuthCode(cause); code != "" && a.record.Failure == "" {
		a.setFailure(cause)
	}
	if cause == nil {
		normalized, changed, err := mergeGrant(a.row.Addition, row.Addition, false)
		if err != nil {
			return err
		}
		if changed {
			a.record.clearExchange()
			a.record.Revision++
		}
		row.Addition = normalized
		row.EmbeddedWriter = nil
		a.row = row
	} else if !rotation {
		a.row.Status = "mount failed"
	}
	// During Init keep the usable in-memory credentials even if SQLite is
	// locked. The mount boundary reports the failed receipt to the caller.
	if !a.pending {
		a.pending = true
		if err := a.flush(true); err != nil && !b.initializing {
			return err
		}
	} else if !b.initializing {
		return errs.AuthPersist
	}
	return nil
}

func (a *account) mount(ctx context.Context) (driver.Driver, error) {
	a.mu.Lock()
	if a.frozen {
		a.mu.Unlock()
		return nil, errs.AuthConflict
	}
	if a.row.MountPath == "" {
		a.mu.Unlock()
		return nil, fmt.Errorf("account not found")
	}
	if err := a.flush(false); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if a.record.Unconfirmed && !a.exchanging && a.failure == nil {
		a.failure = errs.RefreshUncertain
	}
	if err := a.currentError(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	row := a.row
	if row.Disabled {
		a.mu.Unlock()
		return nil, fmt.Errorf("account is disabled")
	}
	if _, ok := allowedDrivers[row.Driver]; !ok {
		a.mu.Unlock()
		return nil, fmt.Errorf("unsupported driver")
	}
	if loaded, err := op.GetStorageByMountPath(row.MountPath); err == nil && loaded.GetStorage().EmbeddedWriter == a.binding {
		a.mu.Unlock()
		return loaded, nil
	}
	b := &binding{account: a, initializing: true, cacheID: uuid.NewString()}
	row.EmbeddedWriter = b
	a.binding = b
	a.mu.Unlock()
	err := op.LoadStorage(ctx, row)
	a.mu.Lock()
	b.initializing = false
	if a.pending {
		err = errs.AuthPersist
	}
	if err != nil {
		// Failed instances never own future saves. Keep a successfully
		// initialized driver if only its final disk receipt is missing.
		if _, loadErr := op.GetStorageByMountPath(row.MountPath); loadErr != nil {
			a.binding = nil
		}
	}
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return op.GetStorageByMountPath(row.MountPath)
}

// Direct links can outlive a directory listing, so tree eviction alone
// cannot prevent their reuse after a rebind at the same mount path.
func (b *binding) CacheID() string { return b.cacheID }

// A retired driver must not spend a grant while waiting to discover
// that its eventual write would be rejected.
func (b *binding) CheckGrant() error {
	a := b.account
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.binding != b || a.frozen {
		return errs.AuthConflict
	}
	if a.pending {
		return errs.AuthPersist
	}
	return a.currentError()
}

func (a *account) revision() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.record.Revision
}

func (a *account) result(retry bool) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.row.MountPath == "" {
		return nil
	}
	if retry {
		_ = a.flush(false)
	}
	var addition map[string]any
	_ = json.Unmarshal([]byte(a.row.Addition), &addition)
	// Until the terminal write commits, the last durable state for this
	// exchange is still the intent. Never export a speculative settlement.
	unsettled := a.pending && a.committedIntent != "" && a.committedIntent == a.record.ExchangeID
	unconfirmed := a.record.Unconfirmed || unsettled
	settled := a.record.ExchangeID != "" && a.record.ExchangeSettled && !unconfirmed
	code := a.record.Failure
	state := "unknown"
	status := a.row.Status
	if status != op.WORK && status != op.DISABLED && status != "" {
		status = "mount failed"
	}
	switch {
	case a.pending:
		state = "pending"
		code = "auth_persist_failed"
	case a.record.Unconfirmed:
		state = "unknown"
	case code == "invalid_grant" || code == "invalid_client":
		state = "invalid"
	case code == "" && status == op.WORK && !a.row.Disabled:
		state = "ready"
	}
	return map[string]any{"id": a.record.Account, "name": accountName(a.row), "driver": a.row.Driver,
		"addition": addition, "status": status, "disabled": a.row.Disabled, "auth_revision": a.record.Revision,
		"persisted": !a.pending, "auth_state": state, "refresh_error_code": code,
		"auth_unconfirmed": unconfirmed, "committed_auth_revision": a.committedRevision,
		"auth_exchange_id": a.record.ExchangeID, "auth_exchange_settled": settled,
		"committed_auth_version": a.committedVersion}
}

func (c *core) accounts() (any, error) {
	if !c.ready() {
		return nil, fmt.Errorf("OpenList core is not initialized")
	}
	rows := make([]map[string]any, 0)
	c.accountsByID.Range(func(_, v any) bool {
		if data := v.(*account).result(true); data != nil {
			rows = append(rows, data)
		}
		return true
	})
	sort.Slice(rows, func(i, j int) bool { return rows[i]["id"].(string) < rows[j]["id"].(string) })
	return map[string]any{"accounts": rows}, nil
}

// A changed access token or metadata alone cannot resolve a one-shot
// exchange whose response was lost.
func sameGrant(before, after string, uncertain bool) bool {
	var old, next map[string]any
	_ = json.Unmarshal([]byte(before), &old)
	_ = json.Unmarshal([]byte(after), &next)
	if uncertain {
		for _, k := range []string{"refresh_token", "RefreshToken"} {
			if value, ok := old[k].(string); ok && value != "" {
				candidate, _ := next[k].(string)
				return candidate == "" || candidate == value
			}
		}
	}
	return !grantChanged(old, next)
}

// Access tokens that live only in a driver (Google/OneDrive) never
// participate in lineage. Compare only grant fields persisted in addition.
func grantChanged(old, next map[string]any) bool {
	for _, k := range []string{"refresh_token", "access_token", "RefreshToken", "AccessToken", "client_id", "client_secret", "ClientID", "ClientSecret", "cookie"} {
		before, _ := old[k].(string)
		after, _ := next[k].(string)
		if before != after {
			return true
		}
	}
	return false
}

func mergeGrant(previous, raw string, manual bool) (string, bool, error) {
	var old, next map[string]any
	_ = json.Unmarshal([]byte(previous), &old)
	if json.Unmarshal([]byte(raw), &next) != nil || next == nil {
		return "", false, errs.AuthService
	}
	changed := grantChanged(old, next)
	prior, _ := old["auth_version"].(string)
	version, _ := next["auth_version"].(string)
	version = strings.TrimSpace(version)
	// An imported version is authoritative, even if the local account had
	// no common ancestor. A settings edit must not advance the grant.
	imported := manual && version != "" && version != prior
	source := old
	if imported {
		source = next
	} else {
		version = prior
	}
	stamp, _ := source["token_updated_at"].(float64)
	if manual && version == "" && prior == "" {
		if supplied, _ := next["token_updated_at"].(float64); supplied > 0 && (previous == "" || changed) {
			stamp = supplied
			version = uuid.NewString()
			imported = true
			source = next
		}
	}
	var ancestors []any
	if changed && !imported {
		version = uuid.NewString()
		stamp = float64(time.Now().UnixMilli())
		ancestors = append(ancestors, prior)
	}
	parents, _ := source["auth_parents"].([]any)
	ancestors = append(ancestors, parents...)
	seen := map[string]bool{"": true, version: true}
	kept := []string{}
	for _, p := range ancestors {
		v, _ := p.(string)
		v = strings.TrimSpace(v)
		if !seen[v] {
			kept = append(kept, v)
			seen[v] = true
		}
		if len(kept) == 8 {
			break
		}
	}
	delete(next, "auth_version")
	delete(next, "auth_parents")
	delete(next, "token_updated_at")
	if version != "" {
		next["auth_version"] = version
		next["auth_parents"] = kept
	}
	if stamp > 0 {
		next["token_updated_at"] = int64(stamp)
	}
	encoded, err := json.Marshal(next)
	return string(encoded), changed || version != prior, err
}
