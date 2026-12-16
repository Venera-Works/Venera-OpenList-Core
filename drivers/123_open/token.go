package _123_open

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

var (
	AccessToken = "https://open-api.123pan.com/api/v1/access_token"
)

func expiresInToExpiredAt(expiresIn int64) (time.Time, error) {
	if expiresIn <= 0 || expiresIn > int64((1<<63-1)/time.Second) {
		return time.Time{}, errors.New("invalid expires_in from official API")
	}
	return time.Now().UTC().Add(time.Duration(expiresIn) * time.Second), nil
}

type tokenManager struct{ op.AuthGate }

func (d *Open123) snapshot() (string, uint64, bool) {
	var token string
	var valid bool
	gen := d.tm.Snapshot(func() {
		token = d.AccessToken
		valid = token != "" && (d.AccessTokenExpiresAt <= 0 || time.Now().UnixMilli() < d.AccessTokenExpiresAt)
	})
	return token, gen, valid
}

func (d *Open123) accessToken(ctx context.Context, rejected string) (string, error) {
	token, gen, valid := d.snapshot()
	if valid && token != rejected {
		return token, nil
	}
	if err := d.refresh(ctx, gen); err != nil {
		return "", err
	}
	return d.tm.Access(&d.AccessToken), nil
}

func (d *Open123) flushAccessToken() error {
	ctx := context.Background()
	_, gen, _ := d.snapshot()
	return d.refresh(ctx, gen)
}

func (d *Open123) refresh(ctx context.Context, gen uint64) error {
	return d.tm.Refresh(d, gen, func() (func(), error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var access, refresh string
		var expires time.Time
		if d.UseOnlineAPI && d.RefreshToken != "" && d.APIAddress != "" {
			token, err := base.OnlineRenewContext(ctx, d.APIAddress, "123cloud_oa", d.RefreshToken)
			if err != nil {
				return nil, err
			}
			if token.Refresh == "" {
				return nil, errs.AuthService
			}
			expires, err = expiresInToExpiredAt(token.Expires)
			if err != nil {
				return nil, errs.AuthService
			}
			access, refresh = token.Access, token.Refresh
		} else if d.ClientID != "" && d.ClientSecret != "" {
			res, err := base.TokenRequest().SetContext(ctx).SetHeaders(map[string]string{
				"platform": "open_platform", "Content-Type": "application/json",
			}).SetBody(base.Json{"clientID": d.ClientID, "clientSecret": d.ClientSecret}).Post(AccessToken)
			if err != nil {
				return nil, errs.AuthService
			}
			if err = base.TokenError(res.StatusCode(), res.Header(), res.Body()); err != nil {
				return nil, err
			}
			var resp AccessTokenResp
			if json.Unmarshal(res.Body(), &resp) != nil || resp.Code != 0 || resp.Data.AccessToken == "" {
				return nil, errs.AuthService
			}
			expires, err = time.Parse(time.RFC3339, resp.Data.ExpiredAt)
			if err != nil || !expires.After(time.Now()) {
				return nil, errs.AuthService
			}
			access, refresh = resp.Data.AccessToken, d.RefreshToken
		} else {
			return nil, errs.Unauthorized
		}
		return func() {
			if access != d.AccessToken || refresh != d.RefreshToken {
				d.TokenUpdatedAt = time.Now().UnixMilli()
			}
			d.AccessToken, d.RefreshToken = access, refresh
			d.AccessTokenExpiresAt = expires.UnixMilli()
		}, nil
	})
}
