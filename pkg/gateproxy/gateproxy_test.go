// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package gateproxy_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/gateproxy"
)

const secret = "s3cr3t.tok.en"

// seen is what the upstream received.
type seen struct {
	host, path, gate, origin, referer, other string
}

// start runs an upstream TLS server and a proxy in front of it, and
// returns the proxy's loopback host:port.
func start(t *testing.T, handler http.HandlerFunc, token gateproxy.TokenFunc) (local string, got *atomic.Pointer[seen]) {
	t.Helper()

	got = &atomic.Pointer[seen]{}

	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(&seen{
			host: r.Host, path: r.URL.RequestURI(), gate: r.Header.Get("X-Gate-Authorization"),
			origin: r.Header.Get("Origin"), referer: r.Header.Get("Referer"), other: r.Header.Get("X-Other"),
		})
		handler(w, r)
	}))
	t.Cleanup(up.Close)

	target, err := url.Parse(up.URL)
	require.NoError(t, err)

	ln, err := gateproxy.Listen(0)
	require.NoError(t, err)

	p := &gateproxy.Proxy{Target: target, Header: "X-Gate-Authorization", Token: token, Transport: up.Client().Transport}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- p.Serve(ctx, ln) }()

	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	return ln.Addr().String(), got
}

func get(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp, string(body)
}

func TestTheGateHeaderIsAddedAndTheOnesTheBrowserSentAreNot(t *testing.T) {
	local, got := start(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") },
		gateproxy.Static(secret))

	req, err := http.NewRequest(http.MethodGet, "http://"+local+"/a/b?x=1", nil)
	require.NoError(t, err)
	req.Header.Set("X-Gate-Authorization", "Bearer from-the-page")
	req.Header.Set("Origin", "http://"+local)
	req.Header.Set("Referer", "http://"+local+"/prev")
	req.Header.Set("X-Other", "kept")

	resp, body := get(t, req)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "hello", body)

	s := got.Load()
	require.NotNil(t, s)
	assert.Equal(t, "Bearer "+secret, s.gate, "the proxy's token replaces whatever the page sent")
	assert.Equal(t, "/a/b?x=1", s.path)
	assert.NotContains(t, s.path, secret, "the token is never in the URL")
	assert.NotEqual(t, local, s.host, "the lane host's own Host, not the loopback one")
	assert.True(t, strings.HasPrefix(s.origin, "https://127.0.0.1:"), "origin rewritten to the lane host: %s", s.origin)
	assert.True(t, strings.HasPrefix(s.referer, "https://127.0.0.1:") && strings.HasSuffix(s.referer, "/prev"), s.referer)
	assert.Equal(t, "kept", s.other)
}

func TestRedirectsAndCookiesPointBackAtTheLoopbackAddress(t *testing.T) {
	var upstream string

	local, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		upstream = "https://" + r.Host

		w.Header().Set("Location", upstream+"/next")
		w.Header().Add("Set-Cookie", "sid=1; Domain=shop.example.com; Path=/; Secure; HttpOnly")
		w.Header().Add("Set-Cookie", "plain=2")
		w.WriteHeader(http.StatusFound)
	}, gateproxy.Static(secret))

	req, err := http.NewRequest(http.MethodGet, "http://"+local+"/", nil)
	require.NoError(t, err)

	resp, _ := get(t, req)
	assert.Equal(t, "http://"+local+"/next", resp.Header.Get("Location"))
	assert.Equal(t, []string{"sid=1; Path=/; Secure; HttpOnly", "plain=2"}, resp.Header.Values("Set-Cookie"))
}

func TestARequestWithAnotherHostIsRefused(t *testing.T) {
	local, got := start(t, func(http.ResponseWriter, *http.Request) {}, gateproxy.Static(secret))

	// DNS rebinding: a page on another origin reaches the loopback port by
	// a name it controls, so the Host is not the listener's.
	req, err := http.NewRequest(http.MethodGet, "http://"+local+"/", nil)
	require.NoError(t, err)

	req.Host = "evil.example.com"

	resp, _ := get(t, req)
	assert.Equal(t, http.StatusMisdirectedRequest, resp.StatusCode)
	assert.Nil(t, got.Load(), "nothing was forwarded, so no token left")
}

func TestATokenThatFailsStopsTheRequestAndSaysNothingOfIt(t *testing.T) {
	local, got := start(t, func(http.ResponseWriter, *http.Request) {},
		func(context.Context) (string, error) { return "", errors.New("login required: " + secret) })

	req, err := http.NewRequest(http.MethodGet, "http://"+local+"/", nil)
	require.NoError(t, err)

	resp, body := get(t, req)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.NotContains(t, body, secret, "the error text is not sent to the page")
	assert.Nil(t, got.Load())
}

func TestAnUnreachableLaneHostIsAGenericBadGateway(t *testing.T) {
	ln, err := gateproxy.Listen(0)
	require.NoError(t, err)

	closed := httptest.NewTLSServer(http.NotFoundHandler())
	target, _ := url.Parse(closed.URL)
	closed.Close()

	p := &gateproxy.Proxy{Target: target, Header: "X-Gate-Authorization", Token: gateproxy.Static(secret)}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- p.Serve(ctx, ln) }()

	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)

	resp, body := get(t, req)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.NotContains(t, body, target.Host, "the upstream is not named in the error")
	assert.NotContains(t, body, secret)
}

func TestServeRefusesAListenerThatIsNotLoopback(t *testing.T) {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	require.NoError(t, err)

	target, _ := url.Parse("https://x.example.com")
	err = (&gateproxy.Proxy{Target: target, Header: "H", Token: gateproxy.Static(secret)}).Serve(context.Background(), ln)
	require.ErrorContains(t, err, "loopback")

	_, err = ln.Accept()
	require.Error(t, err, "the refused listener was closed")
}

func TestCleanToken(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"abc.def.ghi\n", "abc.def.ghi", true},
		{"  abc.def.ghi  ", "abc.def.ghi", true},
		{"Bearer abc.def.ghi", "abc.def.ghi", true},
		{"bearer   abc.def.ghi\n", "abc.def.ghi", true},
		{"", "", false},
		{"   \n", "", false},
		{"two words", "", false},
		{"a\r\nX-Injected: 1", "", false},
		{"café", "", false},
		{strings.Repeat("a", 9000), "", false},
	}

	for _, tc := range tests {
		got, err := gateproxy.CleanToken(tc.in)
		if !tc.ok {
			require.Error(t, err, tc.in)
			assert.NotContains(t, err.Error(), "X-Injected", "an error never holds the token")

			continue
		}

		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.want, got)
	}
}

func jwt(exp int64) string {
	enc := base64.RawURLEncoding.EncodeToString

	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(fmt.Sprintf(`{"exp":%d}`, exp))) + ".sig"
}

func TestCachedFetchesAgainOnlyNearExpiry(t *testing.T) {
	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }

	var n int

	tok := gateproxy.Cached(func(context.Context) (string, error) {
		n++

		return jwt(clock.Add(10 * time.Minute).Unix()), nil
	}, now)

	for range 3 {
		_, err := tok(context.Background())
		require.NoError(t, err)
	}

	assert.Equal(t, 1, n, "reused while valid")

	clock = clock.Add(9*time.Minute + 45*time.Second) // inside the 30s before exp
	_, err := tok(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n, "fetched again shortly before exp")
}

func TestCachedWithNoExpiryKeepsAFewMinutesAndErrorsKeepNothing(t *testing.T) {
	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }

	var (
		n    int
		fail bool
	)

	tok := gateproxy.Cached(func(context.Context) (string, error) {
		n++

		if fail {
			return "", errors.New("no")
		}

		return "opaque-token", nil
	}, now)

	_, _ = tok(context.Background())
	_, _ = tok(context.Background())
	assert.Equal(t, 1, n)

	clock = clock.Add(6 * time.Minute)
	fail = true

	_, err := tok(context.Background())
	require.Error(t, err)

	fail = false

	_, err = tok(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, n, "a failed refresh left nothing cached")
}

func TestExpiry(t *testing.T) {
	exp, ok := gateproxy.Expiry(jwt(1800000000))
	require.True(t, ok)
	assert.Equal(t, int64(1800000000), exp.Unix())

	for _, bad := range []string{"", "opaque", "a.b.c", "a.!!.c", jwt(0)} {
		_, ok := gateproxy.Expiry(bad)
		assert.False(t, ok, bad)
	}
}

func TestWhenTheGateHeaderIsAuthorizationAPageBearerIsRefusedNotStripped(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("Authorization"))
	}))
	t.Cleanup(up.Close)

	target, err := url.Parse(up.URL)
	require.NoError(t, err)

	ln, err := gateproxy.Listen(0)
	require.NoError(t, err)

	var stderr strings.Builder

	p := &gateproxy.Proxy{
		Target: target, Header: "Authorization", Token: gateproxy.Static(secret),
		Transport: up.Client().Transport, Stderr: &stderr,
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- p.Serve(ctx, ln) }()

	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	local := ln.Addr().String()

	// A request with no Authorization of its own gets the gate token.
	req, err := http.NewRequest(http.MethodGet, "http://"+local+"/", nil)
	require.NoError(t, err)

	resp, body := get(t, req)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "Bearer "+secret, body)
	assert.Empty(t, stderr.String())

	// One that carries the app's own is refused, with the reason: neither
	// passed through nor silently replaced.
	req, err = http.NewRequest(http.MethodPost, "http://"+local+"/api", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer the-apps-own")

	resp, body = get(t, req)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, "gate uses the Authorization header")
	assert.Contains(t, body, "gate_token_header")
	assert.NotContains(t, body, "the-apps-own")
	assert.NotContains(t, body, secret)
	assert.Contains(t, stderr.String(), "gemaalctl open: refused POST /api")
	assert.Contains(t, stderr.String(), "gate_token_header")
	assert.NotContains(t, stderr.String(), secret)
	assert.NotContains(t, stderr.String(), "the-apps-own")
}

func TestCheckClaims(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString
	mk := func(claims string) string { return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(claims)) + ".sig" }

	const issuer, aud = "access.example.com", "devel:shop"

	tests := []struct {
		name, token, issuer, aud, wantErr string
	}{
		{"matches", mk(`{"iss":"https://access.example.com","aud":"devel:shop"}`), issuer, aud, ""},
		{"audience in a list", mk(`{"iss":"https://access.example.com","aud":["x","devel:shop"]}`), issuer, aud, ""},
		{"issuer with a trailing slash", mk(`{"iss":"https://access.example.com/","aud":"devel:shop"}`), issuer, aud, ""},
		{"issuer already a URL", mk(`{"iss":"https://access.example.com","aud":"devel:shop"}`), "https://access.example.com", aud, ""},
		{"wrong issuer", mk(`{"iss":"https://other.example.com","aud":"devel:shop"}`), issuer, aud, "the gate wants"},
		{"bare issuer host is not the URL", mk(`{"iss":"access.example.com","aud":"devel:shop"}`), issuer, aud, "the gate wants"},
		{"wrong audience", mk(`{"iss":"https://access.example.com","aud":"devel:x"}`), issuer, aud, "does not include"},
		{"no audience", mk(`{"iss":"https://access.example.com"}`), issuer, aud, "does not include"},
		{"audience only expected", mk(`{"aud":"devel:shop"}`), "", aud, ""},
		{"nothing expected", mk(`{}`), "", "", ""},
		{"not a JWT is the gate's to judge", "opaque-token", issuer, aud, ""},
	}

	for _, tc := range tests {
		err := gateproxy.CheckClaims(tc.token, tc.issuer, tc.aud)
		if tc.wantErr == "" {
			require.NoError(t, err, tc.name)

			continue
		}

		require.ErrorContains(t, err, tc.wantErr, tc.name)
		assert.NotContains(t, err.Error(), tc.token, tc.name)
	}
}
