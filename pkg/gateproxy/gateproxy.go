// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

// Package gateproxy is the loopback reverse proxy behind `gemaalctl open`.
//
// A lane's host sits behind a gate that wants a bearer token in a request
// header. A browser cannot be told to send one, and putting the token in a
// URL or on disk would leak it. So the proxy listens on the loopback
// interface only, adds the header to every request it forwards to the lane
// host, and the browser is pointed at the loopback address. The token lives
// in this process's memory: it is never written to a file, never part of a
// URL or query string, never logged, and never echoed in an error.
package gateproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// TokenFunc returns the token to send. It is called per request, so a
// source that refreshes (see Cached) keeps a long session going.
type TokenFunc func(ctx context.Context) (string, error)

// Proxy forwards loopback requests to one lane host, adding the gate
// header.
type Proxy struct {
	// Target is the lane's origin, https://<lane host>.
	Target *url.URL

	// Header is the gate's header name, e.g. X-Gate-Authorization or
	// Authorization. The value sent is "Bearer <token>". With a dedicated
	// header an inbound header of the same name is replaced, so the page
	// cannot supply its own. With Authorization the gate token takes the
	// app's own header, so a request that carries one is refused (400),
	// neither passed through nor silently dropped.
	Header string

	// Stderr gets the one-line reason a request was refused; discarded
	// when nil.
	Stderr io.Writer

	// Token supplies the token.
	Token TokenFunc

	// Transport carries the forwarded requests; http.DefaultTransport
	// when nil.
	Transport http.RoundTripper
}

// GateUsesAuthorizationMessage is why a request with its own Authorization
// header is refused when the gate's header is Authorization.
const GateUsesAuthorizationMessage = "this installation's gate uses the Authorization header, so the app's own bearer " +
	"cannot also pass through gemaalctl open; the installation needs a dedicated gate header (gate_token_header in its platform config)"

// ValidToken reports whether s can ride in a header value: non-empty, a
// single run of visible ASCII (a JWT is base64url and dots), bounded.
func ValidToken(s string) bool {
	if s == "" || len(s) > 8192 {
		return false
	}

	for i := range len(s) {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}

	return true
}

// CleanToken trims the space around a token a tool printed and drops a
// leading "Bearer ", which the proxy adds itself. It never returns an
// error that holds the token.
func CleanToken(raw string) (string, error) {
	s := strings.TrimSpace(raw)

	if len(s) > len("bearer ") && strings.EqualFold(s[:len("bearer ")], "bearer ") {
		s = strings.TrimSpace(s[len("bearer "):])
	}

	if !ValidToken(s) {
		return "", errors.New("the token is empty, has whitespace or control characters, or is too long (value not shown)")
	}

	return s, nil
}

// Handler is the proxy as an http.Handler for a listener at local (host:port).
// Requests whose Host header is not the listener's own are refused, which
// closes DNS rebinding: a page on another origin cannot reach the proxy by
// a name it controls.
func (p *Proxy) Handler(local string) http.Handler {
	localBase := "http://" + local
	remoteBase := p.Target.Scheme + "://" + p.Target.Host

	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(p.Target)
			r.Out.Host = p.Target.Host

			// The page was loaded from the loopback address; the lane host
			// expects its own origin.
			for _, h := range []string{"Origin", "Referer"} {
				if v := r.In.Header.Get(h); v != "" {
					r.Out.Header.Set(h, strings.Replace(v, localBase, remoteBase, 1))
				}
			}
		},
		Transport: p.Transport,
		ModifyResponse: func(resp *http.Response) error {
			if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, remoteBase) {
				resp.Header.Set("Location", localBase+strings.TrimPrefix(loc, remoteBase))
			}

			// A Domain attribute names the lane host, which the loopback
			// address is not: the browser would drop the cookie.
			cookies := resp.Header.Values("Set-Cookie")
			if len(cookies) > 0 {
				resp.Header.Del("Set-Cookie")

				for _, c := range cookies {
					resp.Header.Add("Set-Cookie", dropCookieDomain(c))
				}
			}

			return nil
		},
		// A generic answer: the default writes the error, which can name
		// the upstream. Nothing here has the token in it, but the proxy
		// says as little as it can.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "gemaalctl open: the lane host could not be reached", http.StatusBadGateway)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != local {
			http.Error(w, "gemaalctl open: unexpected Host", http.StatusMisdirectedRequest)

			return
		}

		if strings.EqualFold(p.Header, "Authorization") && r.Header.Get("Authorization") != "" {
			http.Error(w, GateUsesAuthorizationMessage, http.StatusBadRequest)

			if p.Stderr != nil {
				_, _ = fmt.Fprintf(p.Stderr, "gemaalctl open: refused %s %s: %s\n", r.Method, r.URL.Path, GateUsesAuthorizationMessage)
			}

			return
		}

		token, err := p.Token(r.Context())
		if err != nil {
			http.Error(w, "gemaalctl open: no gate token", http.StatusBadGateway)

			return
		}

		// Set on the inbound request, which Rewrite copies: the header the
		// page sent under this name is replaced, never kept.
		r.Header.Set(p.Header, "Bearer "+token)

		rp.ServeHTTP(w, r)
	})
}

// dropCookieDomain removes the Domain attribute of a Set-Cookie value.
func dropCookieDomain(c string) string {
	parts := strings.Split(c, ";")
	kept := parts[:1]

	for _, a := range parts[1:] {
		if name, _, _ := strings.Cut(strings.TrimSpace(a), "="); strings.EqualFold(name, "domain") {
			continue
		}

		kept = append(kept, a)
	}

	return strings.Join(kept, ";")
}

// Listen opens the loopback listener: 127.0.0.1, the given port or a free
// one when it is 0.
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
}

// Serve runs the proxy on ln until ctx ends. The listener must be a
// loopback one: a proxy that adds a bearer token for whoever connects is
// not to be exposed.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		_ = ln.Close()

		return errors.New("gateproxy: refusing to serve on a listener that is not on the loopback interface")
	}

	srv := &http.Server{
		Handler:           p.Handler(addr.String()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		<-ctx.Done()

		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = srv.Shutdown(shutdown)
	}()

	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	<-done

	return err
}
