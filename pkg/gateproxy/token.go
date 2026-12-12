// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package gateproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// refreshBefore is how long before its exp a token is fetched again.
const refreshBefore = 30 * time.Second

// fallbackTTL is how long a token with no readable exp is reused.
const fallbackTTL = 5 * time.Minute

// Static is a token that never changes: one that was read once.
func Static(token string) TokenFunc {
	return func(context.Context) (string, error) { return token, nil }
}

// Cached wraps a source that is expensive or interactive (a command that
// mints a token): the token is kept in memory until shortly before its exp
// claim (read without verifying; the gate verifies), or a few minutes when
// it has none, then fetched again. A failed refresh returns the error and
// keeps nothing.
func Cached(fetch TokenFunc, now func() time.Time) TokenFunc {
	var (
		mu      sync.Mutex
		token   string
		expires time.Time
	)

	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()

		if token != "" && now().Before(expires) {
			return token, nil
		}

		t, err := fetch(ctx)
		if err != nil {
			token = ""

			return "", err
		}

		token, expires = t, now().Add(fallbackTTL)

		if exp, ok := Expiry(t); ok {
			expires = exp.Add(-refreshBefore)
		}

		return token, nil
	}
}

// CheckClaims compares, without verifying the signature, the iss and aud
// claims of a JWT with what the gate expects: the issuer as the gate file
// names it ("access.example.com" means "https://access.example.com") and
// the audience. An empty expectation is not checked, and a token that is
// not a JWT is not checked either (the gate decides). The error names the
// claims, never the token.
func CheckClaims(token, issuer, audience string) error {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || (issuer == "" && audience == "") {
		return nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}

	var claims struct {
		Iss string `json:"iss"`
		Aud any    `json:"aud"`
	}

	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}

	if issuer != "" {
		want := issuer
		if !strings.Contains(want, "://") {
			want = "https://" + want
		}

		if strings.TrimRight(claims.Iss, "/") != strings.TrimRight(want, "/") {
			return fmt.Errorf("the gate token's issuer is %q, the gate wants %q", claims.Iss, want)
		}
	}

	if audience != "" && !hasAudience(claims.Aud, audience) {
		return fmt.Errorf("the gate token's audience (aud) does not include %q", audience)
	}

	return nil
}

func hasAudience(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, a := range v {
			if s, ok := a.(string); ok && s == want {
				return true
			}
		}
	}

	return false
}

// Checked wraps a source so that every token it returns passes
// CheckClaims.
func Checked(src TokenFunc, issuer, audience string) TokenFunc {
	return func(ctx context.Context) (string, error) {
		t, err := src(ctx)
		if err != nil {
			return "", err
		}

		if err := CheckClaims(t, issuer, audience); err != nil {
			return "", err
		}

		return t, nil
	}
}

// Expiry reads the exp claim of a JWT without verifying it.
func Expiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}

	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, false
	}

	var claims struct {
		Exp float64 `json:"exp"`
	}

	if err := json.Unmarshal(raw, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}

	return time.Unix(int64(claims.Exp), 0), true
}
