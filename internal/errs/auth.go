package errs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UnconfirmedRenewal is still a service error for the host. A relay
// failure cannot prove that the upstream single-use grant was not spent.
type UnconfirmedRenewal struct{}

func (*UnconfirmedRenewal) Error() string { return AuthService.Error() }
func (*UnconfirmedRenewal) Unwrap() error { return AuthService }

func UncertainExchange(err error) bool {
	var unconfirmed *UnconfirmedRenewal
	return errors.Is(err, RefreshUncertain) || errors.As(err, &unconfirmed)
}

var (
	InvalidClient    = errors.New("invalid_client")
	AuthService      = errors.New("auth_service_error")
	ExchangeNotSent  = fmt.Errorf("%w", AuthService)
	RefreshUncertain = errors.New("auth_refresh_uncertain")
	AuthPersist      = errors.New("auth_persist_failed")
	AuthConflict     = errors.New("auth_conflict")
	RefreshRequired  = errors.New("auth_refresh_required")
	Unauthorized     = errors.New("unauthorized")
)

func AuthCode(err error) string {
	var limit *RateLimitError
	if errors.As(err, &limit) {
		return "rate_limited"
	}
	for _, target := range []error{InvalidGrant, InvalidClient, AuthService, RefreshUncertain, AuthPersist, AuthConflict, RefreshRequired, Unauthorized} {
		if errors.Is(err, target) {
			return target.Error()
		}
	}
	return ""
}

func SafeRetryAfter(value string) string {
	value = strings.TrimSpace(value)
	if _, err := strconv.ParseUint(value, 10, 31); err == nil {
		return value
	}
	if _, err := http.ParseTime(value); err == nil {
		return value
	}
	return ""
}

func RetryDelay(err error) time.Duration {
	var limit *RateLimitError
	if errors.As(err, &limit) {
		if seconds, e := strconv.ParseUint(limit.RetryAfter, 10, 31); e == nil {
			return max(time.Second, time.Duration(seconds)*time.Second)
		}
		if date, e := http.ParseTime(limit.RetryAfter); e == nil {
			return max(time.Second, time.Until(date))
		}
	}
	return 2 * time.Second
}

type deferRefreshKey struct{}

func WithDeferredBaiduRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferRefreshKey{}, true)
}
func DeferredBaiduRefresh(ctx context.Context) bool { return ctx.Value(deferRefreshKey{}) == true }
