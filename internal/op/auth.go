package op

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
)

// AuthGate is per driver. Only grant exchanges wait on exchange. The
// ordinary request takes a short snapshot before touching the network.
type AuthGate struct {
	exchange   sync.Mutex
	mu         sync.RWMutex
	generation uint64
	failure    error
	retryAt    time.Time
}

func (g *AuthGate) Snapshot(read func()) uint64 {
	g.mu.RLock()
	defer g.mu.RUnlock()
	read()
	return g.generation
}

func (g *AuthGate) Token(value *string) (string, uint64) {
	var token string
	generation := g.Snapshot(func() { token = *value })
	return token, generation
}

func (g *AuthGate) Access(value *string) string {
	token, _ := g.Token(value)
	return token
}

// BeginExchange is called under the driver's exchange lock, after all
// preflight/configuration checks and only for rotating single-use grants.
func BeginExchange(ctx context.Context, d driver.Driver) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if writer, ok := d.GetStorage().EmbeddedWriter.(interface{ BeginExchange() error }); ok {
		return writer.BeginExchange()
	}
	return nil
}

// A newer generation wins even if the service returned identical token
// strings. Unknown outcomes and explicit rejection require a new grant.
func (g *AuthGate) Refresh(d driver.Driver, rejected uint64, exchange func() (func(), error)) error {
	g.exchange.Lock()
	defer g.exchange.Unlock()
	if guard, ok := d.GetStorage().EmbeddedWriter.(interface{ CheckGrant() error }); ok {
		if err := guard.CheckGrant(); err != nil {
			return err
		}
	}
	if rejected != g.generation {
		// A late rejection also shares a failed exchange, even after backoff.
		// Only a new request can retry a transient failure.
		return g.failure
	}
	if g.failure != nil && (g.retryAt.IsZero() || time.Now().Before(g.retryAt)) {
		return g.failure
	}
	// If a transport panics, the durable intent must remain blocking even
	// within this process. The caller still receives the original panic.
	defer func() {
		if recovered := recover(); recovered != nil {
			if writer, ok := d.GetStorage().EmbeddedWriter.(interface{ InterruptExchange() }); ok {
				writer.InterruptExchange()
			}
			panic(recovered)
		}
	}()
	apply, err := exchange()
	if err != nil {
		if errors.Is(err, errs.RefreshRequired) || errors.Is(err, errs.AuthConflict) || errors.Is(err, errs.AuthPersist) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		g.failure = err
		g.mu.Lock()
		g.generation++
		g.mu.Unlock()
		g.retryAt = time.Time{}
		if !errors.Is(err, errs.InvalidGrant) && !errors.Is(err, errs.InvalidClient) && !errs.UncertainExchange(err) {
			g.retryAt = time.Now().Add(errs.RetryDelay(err))
		}
		if d.GetStorage().EmbeddedWriter != nil {
			if persist := saveEmbedded(d, true, err); persist != nil {
				return persist
			}
		}
		return err
	}
	if apply == nil {
		return nil
	}
	g.mu.Lock()
	apply()
	g.generation++
	g.mu.Unlock()
	g.failure = nil
	return SaveDriverStorage(d)
}

func readFlightKey(ctx context.Context, key string) string {
	if errs.DeferredBaiduRefresh(ctx) {
		return "\x00baidu-preflight:" + key
	}
	return key
}
