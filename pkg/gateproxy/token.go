// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package gateproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
