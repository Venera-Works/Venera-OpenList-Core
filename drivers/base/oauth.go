package base

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"

	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/go-resty/resty/v2"
)

// Keep the active proxy/TLS transport. A grant exchange (even a GET to a
// relay) is a one-shot operation. Never follow a redirect or retry it.
func TokenRequest() *resty.Request {
	client := *RestyClient.GetClient()
	client.Jar = nil
	// Avoid net/http replaying a GET on a stale pooled connection.
	if transport, ok := client.Transport.(*http.Transport); ok {
		once := transport.Clone()
		once.DisableKeepAlives = true
		client.Transport = once
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return resty.NewWithClient(&client).SetHeader("User-Agent", UserAgent).R()
}

func APIRequest(method string) *resty.Request {
	if method == http.MethodGet || method == http.MethodHead {
		return RestyClient.R()
	}
	return RestyClient.Clone().SetRetryCount(0).R()
}

type Renewal struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"-"`
}

// Only classify errors that prove no request was sent. A timeout while
// reading a response or an opaque transport error may follow consumption.
func ExchangeError(err error) error {
	var dns *net.DNSError
	var op *net.OpError
	if errors.As(err, &dns) || (errors.As(err, &op) && op.Op == "dial") || errors.Is(err, syscall.ECONNREFUSED) {
		return errs.ExchangeNotSent
	}
	return errs.RefreshUncertain
}

func ValidRelay(address string) bool {
	u, err := url.ParseRequestURI(address)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != ""
}

func OnlineRenew(address, driver, refresh string) (Renewal, error) {
	return OnlineRenewContext(context.Background(), address, driver, refresh)
}

func OnlineRenewContext(ctx context.Context, url, driver, refresh string) (Renewal, error) {
	if !ValidRelay(url) {
		return Renewal{}, errs.ExchangeNotSent
	}
	response, err := TokenRequest().SetContext(ctx).SetQueryParams(map[string]string{
		"refresh_ui": refresh, "server_use": "true", "driver_txt": driver,
	}).Get(url)
	if err != nil {
		return Renewal{}, ExchangeError(err)
	}
	if err := tokenError(response.StatusCode(), response.Header(), response.Body(), true); err != nil {
		return Renewal{}, err
	}
	return decodeToken(response.Body())
}

// APIPages pubRenew forwards a value in text, including on HTTP 500.
// Only exact codes count. Arbitrary prose and partial JSON are not proof
// that a grant was rejected.
func relayValue(header http.Header, value any) error {
	if raw, ok := value.(string); ok && strings.HasPrefix(strings.TrimSpace(raw), "{") {
		var nested map[string]any
		if json.Unmarshal([]byte(raw), &nested) != nil {
			return errs.AuthService
		}
		value = nested
	}
	if object, ok := value.(map[string]any); ok {
		value = object["error"]
		if value == nil {
			value = object["code"]
		} else if code := object["code"]; code != nil {
			text, ok := value.(string)
			if !ok || code != text {
				return errs.AuthService
			}
		}
	}
	if value == float64(429) {
		return errs.RateLimited(header)
	}
	code, _ := value.(string)
	switch strings.TrimSpace(code) {
	case "invalid_grant":
		return errs.InvalidGrant
	case "invalid_client":
		return errs.InvalidClient
	case "429", "rate_limited", "too_many_requests", "Too Many Requests", "429 Too Many Requests":
		return errs.RateLimited(header)
	default:
		return errs.AuthService
	}
}

func TokenError(status int, header http.Header, body []byte) error {
	return tokenError(status, header, body, false)
}

func tokenError(status int, header http.Header, body []byte, relay bool) error {
	if status == http.StatusTooManyRequests {
		return errs.RateLimited(header)
	}
	relayFailure := relay && status == http.StatusInternalServerError
	if !relayFailure && (status >= 500 || status < 200 || (status >= 300 && status < 400)) {
		return errs.AuthService
	}
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return errs.AuthService
	}
	if payload["code"] == float64(429) || payload["code"] == "429" {
		return errs.RateLimited(header)
	}
	if relayFailure {
		return relayValue(header, payload["text"])
	}
	if relay {
		for _, key := range []string{"error", "text", "error_description", "message"} {
			value := payload[key]
			if key == "error_description" && value == "invalid grant" {
				return errs.InvalidGrant
			}
			if rejection := relayValue(header, value); rejection != errs.AuthService {
				return rejection
			}
		}
		// APIPages only sends token fields on success. Never accept an error
		// envelope containing a token pair.
		for _, key := range []string{"text", "error_description", "message"} {
			if v := payload[key]; v != nil && v != "" {
				return errs.AuthService
			}
		}
	} else {
		for _, key := range []string{"error", "error_description", "text", "message"} {
			value, _ := payload[key].(string)
			if obj, ok := payload[key].(map[string]any); ok {
				value, _ = obj["code"].(string)
			}
			// Some relays forward an OAuth JSON document as their text field.
			if strings.HasPrefix(strings.TrimSpace(value), "{") {
				var forwarded struct {
					Error string `json:"error"`
				}
				if json.Unmarshal([]byte(value), &forwarded) == nil {
					value = forwarded.Error
				}
			}
			value = strings.ToLower(strings.TrimSpace(value))
			switch {
			case value == "invalid_grant", strings.HasPrefix(value, "invalid_grant "), value == "invalid grant", strings.HasPrefix(value, "invalid_grant:"), strings.HasPrefix(value, "the provided authorization grant is invalid"):
				return errs.InvalidGrant
			case value == "invalid_client", strings.HasPrefix(value, "invalid_client "), strings.HasPrefix(value, "invalid_client:"):
				return errs.InvalidClient
			}
		}
	}
	if code, ok := payload["code"].(float64); ok && code != 0 && code != 200 {
		return errs.AuthService
	}
	if relay {
		if code, ok := payload["code"]; ok && code != nil && code != "" && code != "0" && code != "200" && code != float64(0) && code != float64(200) {
			return errs.AuthService
		}
	}
	if status >= 400 || (payload["error"] != nil && payload["error"] != "") {
		return errs.AuthService
	}
	return nil
}

func DecodeRenewal(response *resty.Response, err error) (Renewal, error) {
	if err != nil {
		return Renewal{}, ExchangeError(err)
	}
	if err = TokenError(response.StatusCode(), response.Header(), response.Body()); err != nil {
		return Renewal{}, err
	}
	return decodeToken(response.Body())
}

func decodeToken(body []byte) (Renewal, error) {
	var token Renewal
	if json.Unmarshal(body, &token) != nil || strings.TrimSpace(token.Access) == "" || (token.Refresh != "" && strings.TrimSpace(token.Refresh) == "") {
		return Renewal{}, errs.AuthService
	}
	var expiry struct {
		Seconds json.Number `json:"expires_in"`
	}
	if json.Unmarshal(body, &expiry) == nil {
		token.Expires, _ = expiry.Seconds.Int64()
	}
	return token, nil
}
