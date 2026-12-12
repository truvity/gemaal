package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/identity"
)

const gateSecret = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0.c2VjcmV0"

// gateJWT is an unsigned JWT with the given claims (the client decodes, the
// gate verifies).
func gateJWT(claims string) string {
	enc := base64.RawURLEncoding.EncodeToString

	return enc([]byte(`{"alg":"none"}`)) + "." + enc([]byte(claims)) + ".c2lnbmF0dXJl"
}

// syncBuffer is a bytes.Buffer safe to read while the command writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// upstream is a TLS server standing in for the lane host; the proxy's
// transport dials it whatever name it is asked for.
type upstream struct {
	mu    sync.Mutex
	hosts []string
	gates []string
}

func startUpstream(t *testing.T) *upstream {
	t.Helper()

	u := &upstream{}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hosts = append(u.hosts, r.Host)
		u.gates = append(u.gates, r.Header.Get("X-Gate-Authorization")+"|"+r.Header.Get("Authorization"))
		u.mu.Unlock()

		_, _ = io.WriteString(w, "lane says hi")
	}))
	t.Cleanup(srv.Close)

	prev := gateTransport

	gateTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a test server's own certificate
	}

	t.Cleanup(func() { gateTransport = prev })

	return u
}

func (u *upstream) seen() (hosts, gates []string) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([]string(nil), u.hosts...), append([]string(nil), u.gates...)
}

// stubBrowser records what would have been opened.
func stubBrowser(t *testing.T) *[]string {
	t.Helper()

	var (
		mu     sync.Mutex
		opened []string
	)

	prev := browser

	browser = func(_ context.Context, target string) error {
		mu.Lock()
		defer mu.Unlock()

		opened = append(opened, target)

		return nil
	}

	t.Cleanup(func() { browser = prev })

	return &opened
}

// runOpen starts `gemaalctl open` and returns the loopback address it
// printed, plus a stop that interrupts it and returns its result.
func runOpen(t *testing.T, stdin string, args ...string) (local string, out *syncBuffer, stop func() error) {
	t.Helper()

	out = &syncBuffer{}

	cmd := newCommand()
	cmd.Writer = out
	cmd.Reader = strings.NewReader(stdin)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- cmd.Run(ctx, append([]string{"gemaalctl", "open"}, args...)) }()

	re := regexp.MustCompile(`at (http://127\.0\.0\.1:\d+/\S*) `)

	require.Eventually(t, func() bool {
		if m := re.FindStringSubmatch(out.String()); m != nil {
			local = m[1]

			return true
		}

		select {
		case err := <-done:
			t.Fatalf("open ended early: %v\n%s", err, out.String())
		default:
		}

		return false
	}, 5*time.Second, 10*time.Millisecond)

	stopped := false

	stop = func() error {
		stopped = true

		cancel()

		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("open did not stop")
		}
	}

	t.Cleanup(func() {
		if !stopped {
			_ = stop()
		}
	})

	return local, out, stop
}

func openEnv(t *testing.T) {
	t.Helper()

	clearTenantEnv(t)
	t.Setenv(identity.EnvEmail, "j.doe@example.com")
	t.Setenv("GEMAAL_INSTALLS_DOMAIN", "")
	t.Setenv(EnvGateToken, "")
}

func fetch(t *testing.T, target string) string {
	t.Helper()

	resp, err := http.Get(target) //nolint:noctx // a test against a local address
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return string(body)
}

func TestOpenProxiesWithTheGateHeaderAndKeepsTheTokenOutOfEverything(t *testing.T) {
	openEnv(t)
	t.Setenv(EnvGateToken, gateSecret)

	up := startUpstream(t)
	opened := stubBrowser(t)
	s := stubTheRunner(t)

	local, out, stop := runOpen(t, "", "--config", writeLanesYAML(t, ""), "--installs-domain", "shop.example.com", "--port", "0")

	assert.Equal(t, "lane says hi", fetch(t, local))

	hosts, gates := up.seen()
	require.Len(t, hosts, 1)
	assert.Equal(t, "emp-jdoe.shop.example.com", hosts[0], "the lane host")
	assert.Equal(t, "|Bearer "+gateSecret, gates[0], "the default gate header is Authorization, value bearer")

	require.NoError(t, stop())

	assert.Equal(t, []string{local}, *opened, "the browser is pointed at the loopback address")
	assert.NotContains(t, out.String(), gateSecret, "never printed")
	assert.NotContains(t, local, gateSecret, "never in the URL")
	assert.Contains(t, out.String(), "serving https://emp-jdoe.shop.example.com at "+local)

	for _, c := range s.joined() {
		assert.NotContains(t, c, gateSecret, "never in an argument")
	}
}

func TestOpenAsksTheInstallationForTheHeaderAudienceAndRole(t *testing.T) {
	openEnv(t)
	t.Setenv(EnvGateToken, gateSecret)

	up := startUpstream(t)
	stubBrowser(t)

	s := stubTheRunner(t)
	s.on("kubectl get configmap gemaal-lanes -n acme-shop-customer-test", `hosts:
  app: '{lane}.shop.example.com'
  admin: '{lane}.admin.shop.example.com'
gate:
  issuer: access.example.com
  audience: devel:shop
  header: X-Gate-Authorization
`)
	t.Setenv(EnvGateToken, gateJWT(`{"iss":"https://access.example.com","aud":["other","devel:shop"]}`))

	local, _, stop := runOpen(t, "", "--config", writeLanesYAML(t, ""), "--role", "admin", "--path", "/ui", "--no-browser")

	assert.True(t, strings.HasSuffix(local, "/ui"), local)
	fetch(t, local)

	hosts, gates := up.seen()
	require.Len(t, hosts, 1)
	assert.Equal(t, "emp-jdoe.admin.shop.example.com", hosts[0])
	assert.Equal(t, "Bearer "+os.Getenv(EnvGateToken)+"|", gates[0], "the installation's own header")

	require.NoError(t, stop())
}

func TestOpenTokenCommandIsRunWithTheAudienceAndWithoutAShell(t *testing.T) {
	openEnv(t)
	stubBrowser(t)

	up := startUpstream(t)
	s := stubTheRunner(t)
	minted := gateJWT(`{"aud":"devel:shop"}`)
	s.on("minttoken --audience devel:shop", "Bearer "+minted+"\n")

	local, out, stop := runOpen(t, "", "--config", writeLanesYAML(t, ""), "--installs-domain", "shop.example.com",
		"--gate-audience", "devel:shop", "--token-command", "minttoken --audience {audience}", "--no-browser")

	fetch(t, local)
	fetch(t, local)

	_, gates := up.seen()
	assert.Equal(t, []string{"|Bearer " + minted, "|Bearer " + minted}, gates)

	require.NoError(t, stop())

	n := 0

	for _, c := range s.joined() {
		if strings.HasPrefix(c, "minttoken") {
			n++

			assert.Equal(t, "minttoken --audience devel:shop", c)
		}
	}

	assert.Equal(t, 1, n, "the opaque token is kept for a few minutes, not minted per request")
	assert.NotContains(t, out.String(), minted)
}

func TestOpenRefusesATokenForAnotherIssuerOrAudienceBeforeListening(t *testing.T) {
	const published = `hosts:
  app: '{lane}.shop.example.com'
gate:
  issuer: access.example.com
  audience: devel:shop
`

	tests := []struct{ name, claims, want string }{
		{"another audience", `{"iss":"https://access.example.com","aud":"devel:other"}`, `audience (aud) does not include "devel:shop"`},
		{"another issuer", `{"iss":"https://elsewhere.example.com","aud":"devel:shop"}`, `the gate wants "https://access.example.com"`},
		{"no claims", `{"sub":"x"}`, "the gate wants"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openEnv(t)

			bad := gateJWT(tc.claims)
			t.Setenv(EnvGateToken, bad)
			stubBrowser(t)

			s := stubTheRunner(t)
			s.on("kubectl get configmap gemaal-lanes", published)

			var out bytes.Buffer

			cmd := newCommand()
			cmd.Writer = &out

			err := cmd.Run(context.Background(), []string{"gemaalctl", "open", "--config", writeLanesYAML(t, "")})
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), bad, "the token is not in the error")
			assert.NotContains(t, out.String(), "serving")
		})
	}
}

func TestOpenTokenFromStdin(t *testing.T) {
	openEnv(t)
	stubBrowser(t)

	up := startUpstream(t)
	stubTheRunner(t)

	local, _, stop := runOpen(t, gateSecret+"\nignored\n", "--config", writeLanesYAML(t, ""),
		"--installs-domain", "shop.example.com", "--token-stdin", "--gate-header", "X-Gate-Authorization", "--no-browser")

	fetch(t, local)

	_, gates := up.seen()
	assert.Equal(t, []string{"Bearer " + gateSecret + "|"}, gates)

	require.NoError(t, stop())
}

func TestOpenRefusals(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		stdin string
		args  []string
		want  string
	}{
		{"no token source", "", "", nil, "no gate token: give --token-command, --token-stdin, or set GEMAAL_GATE_TOKEN"},
		{"two sources", "", "", []string{"--token-command", "x", "--token-stdin"}, "two sources"},
		{"a token with whitespace in it", "two words", "", nil, "GEMAAL_GATE_TOKEN: the gate token is unusable"},
		{"audience wanted, none known", "", "", []string{"--token-command", "mint {audience}"}, "set --gate-audience"},
		{"a path that is not a path", gateSecret, "", []string{"--path", "ui"}, "must start with /"},
		{"stdin with no token", "", "\n", []string{"--token-stdin"}, "the gate token is unusable"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			openEnv(t)
			t.Setenv(EnvGateToken, tc.env)
			stubTheRunner(t)

			opened := stubBrowser(t)

			var out bytes.Buffer

			cmd := newCommand()
			cmd.Writer = &out
			cmd.Reader = strings.NewReader(tc.stdin)

			args := append([]string{"gemaalctl", "open", "--config", writeLanesYAML(t, ""),
				"--installs-domain", "shop.example.com", "--no-browser"}, tc.args...)

			err := cmd.Run(context.Background(), args)
			require.ErrorContains(t, err, tc.want)
			assert.NotContains(t, err.Error(), gateSecret)
			assert.NotContains(t, out.String(), "serving", "nothing listened")
			assert.Empty(t, *opened)
		})
	}
}

func TestOpenFailingTokenCommandStopsBeforeListening(t *testing.T) {
	openEnv(t)
	stubBrowser(t)

	s := stubTheRunner(t)
	s.failOn("minttoken", errors.New("not logged in"))

	var out bytes.Buffer

	cmd := newCommand()
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{"gemaalctl", "open", "--config", writeLanesYAML(t, ""),
		"--installs-domain", "shop.example.com", "--token-command", "minttoken"})
	require.ErrorContains(t, err, `token command "minttoken" failed: not logged in`)
	assert.NotContains(t, out.String(), "serving")
}

func TestOpenAnAnonymousRoleNeedsNoProxy(t *testing.T) {
	openEnv(t)

	opened := stubBrowser(t)

	s := stubTheRunner(t)
	s.on("kubectl get configmap gemaal-lanes", `hosts:
  app: '{lane}.shop.example.com'
  ssi: '{lane}.ssi.shop.example.com'
gate:
  anonymous_roles: [ssi]
`)

	out, err := runCLI(t, "open", "--config", writeLanesYAML(t, ""), "--role", "ssi")
	require.NoError(t, err)

	assert.Equal(t, []string{"https://emp-jdoe.ssi.shop.example.com/"}, *opened)
	assert.Contains(t, out, "is open without a gate token")

	_, err = runCLI(t, "open", "--config", writeLanesYAML(t, ""), "--role", "app", "--no-browser")
	require.ErrorContains(t, err, "no gate token", "the app role is gated")
}

func TestOpenNeedsLaneMode(t *testing.T) {
	openEnv(t)
	stubTheRunner(t)
	stubBrowser(t)

	_, err := runCLI(t, "open", "--config", writeGemaalYAML(t), "--installs-domain", "shop.example.com")
	require.ErrorContains(t, err, "open acts on a lane")
}

func TestOpenWritesNothingToDisk(t *testing.T) {
	openEnv(t)
	t.Setenv(EnvGateToken, gateSecret)

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("TMPDIR", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)

	startUpstream(t)
	stubBrowser(t)
	stubTheRunner(t)

	cfg := writeLanesYAML(t, "")

	local, _, stop := runOpen(t, "", "--config", cfg, "--installs-domain", "shop.example.com", "--no-browser")
	fetch(t, local)
	require.NoError(t, stop())

	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		require.NoError(t, err)

		if !d.IsDir() {
			b, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			assert.NotContains(t, string(b), gateSecret, path)
		}

		return nil
	}))
}
