package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// semverLess orders two semantic versions by section 11 of semver.org
// (build metadata ignored): the test's own comparator, so the ordering the
// registry and helm will apply is proven without trusting MainVersion.
func semverLess(t *testing.T, a, b string) bool {
	t.Helper()

	split := func(v string) (core [3]int, pre []string) {
		v, _, _ = strings.Cut(v, "+")
		v, preRaw, hasPre := strings.Cut(v, "-")

		parts := strings.Split(v, ".")
		require.Len(t, parts, 3, v)

		for i, p := range parts {
			n, err := strconv.Atoi(p)
			require.NoError(t, err, v)

			core[i] = n
		}

		if hasPre {
			pre = strings.Split(preRaw, ".")
		}

		return core, pre
	}

	ac, ap := split(a)
	bc, bp := split(b)

	for i := range ac {
		if ac[i] != bc[i] {
			return ac[i] < bc[i]
		}
	}

	switch {
	case len(ap) == 0 && len(bp) == 0:
		return false
	case len(ap) == 0:
		return false // a release is above any prerelease of the same core
	case len(bp) == 0:
		return true
	}

	for i := 0; i < len(ap) && i < len(bp); i++ {
		an, aErr := strconv.Atoi(ap[i])
		bn, bErr := strconv.Atoi(bp[i])

		switch {
		case aErr == nil && bErr == nil:
			if an != bn {
				return an < bn
			}
		case aErr == nil:
			return true // numeric identifiers sort below alphanumeric ones
		case bErr == nil:
			return false
		case ap[i] != bp[i]:
			return ap[i] < bp[i]
		}
	}

	return len(ap) < len(bp)
}

// validSemver is the semver.org grammar's regular expression, verbatim:
// it rejects, for one, a numeric prerelease identifier with a leading zero.
var validSemver = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)` +
	`(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?` +
	`(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

func TestMainVersion(t *testing.T) {
	at := time.Date(2026, 12, 8, 13, 45, 1, 0, time.UTC)
	const sha = "abc1234def5678abc1234def5678abc1234def56"

	cases := []struct {
		name   string
		tags   []string
		prefix string
		commit time.Time
		sha    string
		want   string
	}{
		{
			name: "next patch after the newest stable tag", prefix: "", commit: at, sha: sha,
			tags: []string{"v1.4.1", "v1.4.2", "v1.3.9"},
			want: "1.4.3-main.20261208T134501Z.abc1234",
		},
		{
			name: "numeric, not lexical, order", prefix: "", commit: at, sha: sha,
			tags: []string{"v1.9.0", "v1.10.0", "v1.2.30"},
			want: "1.10.1-main.20261208T134501Z.abc1234",
		},
		{
			name: "release candidates are ignored, even above the newest stable", prefix: "", commit: at, sha: sha,
			tags: []string{"v1.4.2", "v1.5.0-rc.1", "v1.5.0-rc.2"},
			want: "1.4.3-main.20261208T134501Z.abc1234",
		},
		{
			name: "only release candidates is no release", prefix: "", commit: at, sha: sha,
			tags: []string{"v1.5.0-rc.1"},
			want: "0.1.0-main.20261208T134501Z.abc1234",
		},
		{
			name: "no tags", prefix: "", commit: at, sha: sha,
			tags: nil,
			want: "0.1.0-main.20261208T134501Z.abc1234",
		},
		{
			name: "empty git output", prefix: "", commit: at, sha: sha,
			tags: strings.Split("", "\n"),
			want: "0.1.0-main.20261208T134501Z.abc1234",
		},
		{
			name: "the configured tag prefix scopes the tags", prefix: "url-shortener/", commit: at, sha: sha,
			tags: []string{"url-shortener/v0.7.0", "eudi/v3.0.0", "v9.9.9", "url-shortener/v0.8.0-rc.1"},
			want: "0.7.1-main.20261208T134501Z.abc1234",
		},
		{
			name: "junk that merely starts like a tag", prefix: "", commit: at, sha: sha,
			tags: []string{"v1.2.3.4", "v1.2", "v01.2.3", "v1.2.3+build", "v1.2.3-nightly", "sdk-v8.0.0", " v1.0.0 "},
			want: "1.0.1-main.20261208T134501Z.abc1234",
		},
		{
			name: "the commit time is UTC whatever the zone it came in", prefix: "", commit: at.In(time.FixedZone("x", 5*3600)), sha: sha,
			tags: []string{"v1.0.0"},
			want: "1.0.1-main.20261208T134501Z.abc1234",
		},
		{
			name: "a sha of digits with a leading zero is not a legal numeric identifier", prefix: "", commit: at,
			sha:  "0123456789012345678901234567890123456789",
			tags: []string{"v1.0.0"},
			want: "1.0.1-main.20261208T134501Z.g0123456",
		},
		{
			name: "a sha of digits without a leading zero is fine", prefix: "", commit: at,
			sha:  "1234567890123456789012345678901234567890",
			tags: []string{"v1.0.0"},
			want: "1.0.1-main.20261208T134501Z.1234567",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MainVersion(tc.tags, tc.prefix, tc.commit, tc.sha)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Regexp(t, validSemver, got, "must be valid semver (helm and ECR take it as a tag)")
		})
	}
}

func TestMainVersionRefusesAnythingButASha(t *testing.T) {
	for _, sha := range []string{"", "abc", "zzzzzzzzzzzz", "main"} {
		_, err := MainVersion([]string{"v1.0.0"}, "", time.Now(), sha)
		require.Error(t, err, sha)
	}
}

// TestMainVersionOrdering is the point of the version: builds of one next
// version sort by COMMIT time and not by when they were published or by
// their sha; they sit above the previous release and below the next one.
func TestMainVersionOrdering(t *testing.T) {
	mk := func(tags []string, commit time.Time, sha string) string {
		t.Helper()

		v, err := MainVersion(tags, "", commit, sha)
		require.NoError(t, err)

		return v
	}

	base := time.Date(2026, 12, 8, 13, 45, 1, 0, time.UTC)
	tags := []string{"v1.4.2"}

	older := mk(tags, base, "fffffff000000000000000000000000000000000") // largest sha, earliest commit
	newer := mk(tags, base.Add(time.Second), "0000000fff000000000000000000000000000000")
	later := mk(tags, base.Add(24*time.Hour), "1111111000000000000000000000000000000000")
	nextYear := mk(tags, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "2222222000000000000000000000000000000000")

	// Ascending: the list is the ordering the registry must give.
	ascending := []string{
		"1.4.2",
		older, newer, later, nextYear,
		"1.4.3-rc.1", // a release candidate of the release the builds lead up to
		"1.4.3",
		mk([]string{"v1.4.3"}, base, "abc1234000000000000000000000000000000000"),
		"1.4.4",
	}

	for i := range ascending {
		for j := range ascending {
			if i == j {
				continue
			}

			assert.Equal(t, i < j, semverLess(t, ascending[i], ascending[j]),
				"%s should sort %s %s", ascending[i], map[bool]string{true: "below", false: "above"}[i < j], ascending[j])
		}
	}

	// The same commit time with a later publish time (a re-run) is the same version.
	assert.Equal(t, older, mk(tags, base, "fffffff000000000000000000000000000000000"))

	// The leading-zero guard must not break the order either.
	zero := mk(tags, base, "0123456000000000000000000000000000000000")
	assert.Regexp(t, validSemver, zero)
	assert.True(t, semverLess(t, "1.4.2", zero))
	assert.True(t, semverLess(t, zero, "1.4.3"))
}

func TestMainChartRepository(t *testing.T) {
	cfg := testConfig(t)

	assert.Equal(t, "-main", cfg.Charts.MainSuffix)
	assert.Equal(t, "url-shortener/charts/url-shortener-main", cfg.MainChartRepository("url-shortener"))
	assert.Equal(t, "url-shortener/charts/url-shortener-infra-main", cfg.MainChartRepository("url-shortener-infra"))

	custom, err := Parse([]byte(strings.Replace(testConfigYAML, "charts:\n", "charts:\n  mainSuffix: -edge\n", 1)))
	require.NoError(t, err)
	assert.Equal(t, "url-shortener/charts/url-shortener-edge", custom.MainChartRepository("url-shortener"))

	// A prefix of its own composes with the suffix.
	prefixed, err := Parse([]byte(strings.Replace(testConfigYAML, "charts:\n", "charts:\n  repositoryPrefix: dms/charts\n  mainSuffix: -master\n", 1)))
	require.NoError(t, err)
	assert.Equal(t, "dms/charts/url-shortener-master", prefixed.MainChartRepository("url-shortener"))
}

func TestMainSuffixIsValidated(t *testing.T) {
	for _, bad := range []string{"/x", "-Main", "-ma in", "-main/"} {
		_, err := Parse([]byte(strings.Replace(testConfigYAML, "charts:\n", "charts:\n  mainSuffix: \""+bad+"\"\n", 1)))
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "mainSuffix")
	}
}

func TestPushMainRefGuard(t *testing.T) {
	cases := []struct {
		name         string
		event, ref   string
		force, allow bool
	}{
		{name: "push to master", event: "push", ref: "refs/heads/master", allow: true},
		{name: "pull request", event: "pull_request", ref: "refs/pull/7/merge"},
		{name: "pull request from a branch named master", event: "pull_request", ref: "refs/heads/master"},
		{name: "push to another branch", event: "push", ref: "refs/heads/feature"},
		{name: "push of a tag", event: "push", ref: "refs/tags/v1.0.0"},
		{name: "push to a branch that merely starts with master", event: "push", ref: "refs/heads/master-2"},
		{name: "a workflow_dispatch on master", event: "workflow_dispatch", ref: "refs/heads/master"},
		{name: "a laptop", event: "", ref: ""},
		{name: "a laptop with --force-ref", event: "", ref: "", force: true, allow: true},
		{name: "a pull request with --force-ref", event: "pull_request", ref: "refs/pull/7/merge", force: true, allow: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, s, _, stderr := newTestPipeline(t)
			p.getenv = func(k string) string {
				return map[string]string{"GITHUB_EVENT_NAME": tc.event, "GITHUB_REF": tc.ref}[k]
			}
			scriptMainGit(s, "")

			// With the guard passed the flow goes on to find no charts: any
			// error that is NOT the guard's proves the guard let it through.
			err := p.PushMain(context.Background(), PushMainOptions{ForceRef: tc.force})
			require.Error(t, err)

			if tc.allow {
				assert.NotContains(t, err.Error(), "not a push to")
				assert.Contains(t, err.Error(), "does not exist")

				return
			}

			assert.Contains(t, err.Error(), "not a push to refs/heads/master")
			assert.Contains(t, stderr.String(), "--force-ref")
			assert.Empty(t, s.joinedCalls(), "a refused push-main must not run a single command, git included")
		})
	}
}

func TestPushMainRefGuardFollowsReleaseBranch(t *testing.T) {
	cfg, err := Parse([]byte(testConfigYAML + "releaseBranch: main\n"))
	require.NoError(t, err)

	p, s, _, _ := newPipelineFor(t, cfg)
	p.getenv = func(k string) string {
		return map[string]string{"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/master"}[k]
	}

	err = p.PushMain(context.Background(), PushMainOptions{})
	require.ErrorContains(t, err, "not a push to refs/heads/main")
	assert.Empty(t, s.joinedCalls())
}

// ciPushToMaster is the environment of the one run push-main exists for.
func ciPushToMaster(k string) string {
	return map[string]string{"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/master"}[k]
}

// seedMainBuild lays down what `snapshot` leaves behind: the charts, the
// preview stamp and the manifest, all at one version.
func seedMainBuild(t *testing.T, root string, cfg *Config, version string) {
	t.Helper()

	seedCharts(t, root, cfg, version, StampPreview)

	manifest := filepath.Join(root, filepath.FromSlash(cfg.ManifestPath()))
	require.NoError(t, os.WriteFile(manifest, []byte("version: "+version+"\nappVersion: "+version+"\n"), 0o644))
}

// scriptMainGit answers the three git reads of the version.
func scriptMainGit(s *stubRunner, tags string) {
	s.on("git tag --merged HEAD --list url-shortener/v*", stubResult{out: tags})
	s.on("git log -1 --format=%ct HEAD", stubResult{out: "1796737501\n"}) // 2026-12-08T13:45:01Z
	s.on("git rev-parse HEAD", stubResult{out: "abc1234def5678abc1234def5678abc1234def56\n"})
}

// scriptHelmctlPackage makes `helmctl package` write the tarball it would:
// <chart name>-<version>.tgz into --output, name and version in Chart.yaml.
func scriptHelmctlPackage(t *testing.T, s *stubRunner, manifestVersion string) {
	t.Helper()

	s.on("go tool helmctl package", stubResult{effect: func(c Command) error {
		version := argOf(c, "--version")
		if version == "" {
			version = manifestVersion
		}

		name := filepath.Base(argOf(c, "--chart"))
		writeChartTgz(t, filepath.Join(argOf(c, "--output"), name+"-"+version+".tgz"), name, version)

		return nil
	}})
}

const wantMainVersion = "0.7.1-main.20261208T134501Z.abc1234"

func TestPushMainPublishesBothChartsInfraFirst(t *testing.T) {
	p, s, root, _ := newTestPipeline(t)
	p.getenv = ciPushToMaster

	seedMainBuild(t, root, p.cfg, "0.7.0-SNAPSHOT-abc1234")
	scriptMainGit(s, "url-shortener/v0.6.0\nurl-shortener/v0.7.0\nurl-shortener/v0.8.0-rc.1\n")
	scriptHelmctlPackage(t, s, "0.7.0-SNAPSHOT-abc1234")
	s.on("aws ecr get-login-password --profile preview@power --region eu-central-1", stubResult{out: "sekret\n"})

	require.NoError(t, p.PushMain(context.Background(), PushMainOptions{}))

	// Pushes: the infra chart first, the application chart last, each to
	// <its repository>-main, the chart's own name and the one version.
	pushes := pushesOf(s)
	require.Len(t, pushes, 2)

	assert.Equal(t, "url-shortener/charts/url-shortener-infra-main", argOf(pushes[0], "--repository"))
	assert.Equal(t, "url-shortener-infra", argOf(pushes[0], "--name"))
	assert.Equal(t, "url-shortener/charts/url-shortener-main", argOf(pushes[1], "--repository"))
	assert.Equal(t, "url-shortener", argOf(pushes[1], "--name"))

	for _, push := range pushes {
		assert.Equal(t, wantMainVersion, argOf(push, "--version"))
		assert.Equal(t, "preview.example.com", argOf(push, "--registry"))
		assert.Equal(t, "preview@power", argOf(push, "--profile"))
		assert.Contains(t, push.Argv, "--allow-overwrite", "a re-run of one commit republishes the same version")
		assert.Contains(t, filepath.Base(argOf(push, "--tgz")), wantMainVersion)
	}

	// The ring2 dependencies are vendored before ring2 is packaged, the
	// charts are packaged at the main version, the pinned ones from the manifest.
	vendor := s.find("helm dependency update url-shortener/charts/url-shortener-infra")
	infraPkg := s.find("go tool helmctl package --chart url-shortener/charts/url-shortener-infra ")
	appPkg := s.find("go tool helmctl package --chart url-shortener/charts/url-shortener ")
	require.GreaterOrEqual(t, vendor, 0, "calls: %v", s.joinedCalls())
	assert.Less(t, vendor, infraPkg)
	assert.Less(t, infraPkg, appPkg)

	infraArgs := s.call(t, "go tool helmctl package --chart url-shortener/charts/url-shortener-infra ")
	assert.Equal(t, wantMainVersion, argOf(infraArgs, "--version"))

	appArgs := s.call(t, "go tool helmctl package --chart url-shortener/charts/url-shortener ")
	assert.Equal(t, wantMainVersion, argOf(appArgs, "--version"))
	assert.Equal(t, p.cfg.ManifestPath(), argOf(appArgs, "--manifest"))
	assert.Contains(t, appArgs.Argv, "--require-image-digests")

	// Nothing is packaged into the snapshot's own output: the build the
	// preview push publishes stays as it was.
	for _, c := range []Command{infraArgs, appArgs} {
		assert.NotEqual(t, p.cfg.ChartsOut(), argOf(c, "--output"))
		assert.NotContains(t, argOf(c, "--output"), root)
	}

	assert.FileExists(t, filepath.Join(root, "dist", "url-shortener", "charts", "url-shortener-0.7.0-SNAPSHOT-abc1234.tgz"))
	assert.NoFileExists(t, filepath.Join(root, "dist", "url-shortener", "charts", "url-shortener-"+wantMainVersion+".tgz"))

	// Checks and packaging come before the credential, the login before the pushes.
	login := s.find("helm registry login --username AWS --password-stdin preview.example.com")
	require.GreaterOrEqual(t, login, 0)
	assert.Less(t, appPkg, s.find("aws ecr get-login-password"))
	assert.Less(t, s.find("aws ecr get-login-password"), login)
	assert.Less(t, login, s.find("go tool helmctl push"))

	// The private output is gone.
	assert.NoDirExists(t, filepath.Dir(argOf(pushes[0], "--tgz")))
}

func TestPushMainPutsExtrasBetweenTheRings(t *testing.T) {
	p, s, root, _ := newExtraTestPipeline(t)
	p.getenv = ciPushToMaster

	seedMainBuild(t, root, p.cfg, "0.7.0-SNAPSHOT-abc1234")
	scriptMainGit(s, "url-shortener/v0.7.0\n")
	scriptHelmctlPackage(t, s, "0.7.0-SNAPSHOT-abc1234")

	require.NoError(t, p.PushMain(context.Background(), PushMainOptions{}))

	pushes := pushesOf(s)
	require.Len(t, pushes, 3)

	assert.Equal(t, "url-shortener/charts/url-shortener-infra-main", argOf(pushes[0], "--repository"))
	assert.Equal(t, "url-shortener/charts/url-shortener-broker-main", argOf(pushes[1], "--repository"))
	assert.Equal(t, "url-shortener/charts/url-shortener-main", argOf(pushes[2], "--repository"))

	// The extra is packaged pinned, like ring3.
	broker := s.call(t, "go tool helmctl package --chart url-shortener/charts/url-shortener-broker ")
	assert.Equal(t, wantMainVersion, argOf(broker, "--version"))
	assert.Contains(t, broker.Argv, "--require-image-digests")
}

func TestPushMainUsesTheConfiguredSuffix(t *testing.T) {
	cfg, err := Parse([]byte(strings.Replace(testConfigYAML, "charts:\n", "charts:\n  mainSuffix: -edge\n", 1)))
	require.NoError(t, err)

	p, s, root, _ := newPipelineFor(t, cfg)
	p.getenv = ciPushToMaster

	seedMainBuild(t, root, p.cfg, "0.7.0-SNAPSHOT-abc1234")
	scriptMainGit(s, "url-shortener/v0.7.0\n")
	scriptHelmctlPackage(t, s, "0.7.0-SNAPSHOT-abc1234")

	require.NoError(t, p.PushMain(context.Background(), PushMainOptions{}))

	pushes := pushesOf(s)
	require.Len(t, pushes, 2)
	assert.Equal(t, "url-shortener/charts/url-shortener-infra-edge", argOf(pushes[0], "--repository"))
	assert.Equal(t, "url-shortener/charts/url-shortener-edge", argOf(pushes[1], "--repository"))
}

func TestPushMainForceRefLocally(t *testing.T) {
	p, s, root, _ := newTestPipeline(t)
	p.getenv = func(string) string { return "" }

	seedMainBuild(t, root, p.cfg, "0.7.0-SNAPSHOT-abc1234")
	scriptMainGit(s, "")
	scriptHelmctlPackage(t, s, "0.7.0-SNAPSHOT-abc1234")

	require.NoError(t, p.PushMain(context.Background(), PushMainOptions{ForceRef: true}))
	require.Len(t, pushesOf(s), 2)
	assert.Equal(t, "0.1.0-main.20261208T134501Z.abc1234", argOf(pushesOf(s)[0], "--version"))
}

// TestPushMainRefusals: every refusal comes before the credential and
// before any push, and says what to do.
func TestPushMainRefusals(t *testing.T) {
	cases := []struct {
		name       string
		seed       func(t *testing.T, root string, cfg *Config)
		wantErr    string
		wantStderr string
	}{
		{
			name:       "no charts at all",
			seed:       func(*testing.T, string, *Config) {},
			wantErr:    "does not exist",
			wantStderr: "hint: build first with 'gemaalctl pipeline snapshot'",
		},
		{
			name: "unknown provenance",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedMainBuild(t, root, cfg, "1.2.3")
				require.NoError(t, os.Remove(filepath.Join(root, filepath.FromSlash(cfg.StampPath()))))
			},
			wantErr:    "unknown provenance",
			wantStderr: "have unknown provenance",
		},
		{
			name: "stable-stamped charts",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedCharts(t, root, cfg, "1.2.3", StampStable)
				require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(cfg.ManifestPath())), []byte("version: 1.2.3\n"), 0o644))
			},
			wantErr:    "stamped",
			wantStderr: "preview-only",
		},
		{
			name: "the ring pair disagrees on the version",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedMainBuild(t, root, cfg, "1.2.3")
				out := filepath.Join(root, filepath.FromSlash(cfg.ChartsOut()))
				require.NoError(t, os.Remove(filepath.Join(out, "url-shortener-infra-1.2.3.tgz")))
				writeChartTgz(t, filepath.Join(out, "url-shortener-infra-1.2.4.tgz"), "url-shortener-infra", "1.2.4")
			},
			wantErr:    "incoherent chart pair",
			wantStderr: "the rings disagree",
		},
		{
			name: "half a chart set",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedMainBuild(t, root, cfg, "1.2.3")
				require.NoError(t, os.Remove(filepath.Join(root, filepath.FromSlash(cfg.ChartsOut()), "url-shortener-infra-1.2.3.tgz")))
			},
			wantErr:    "incomplete chart set",
			wantStderr: "missing",
		},
		{
			name: "the manifest is not the one the charts came from",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedMainBuild(t, root, cfg, "1.2.3")
				require.NoError(t, os.WriteFile(filepath.Join(root, filepath.FromSlash(cfg.ManifestPath())), []byte("version: 9.9.9\n"), 0o644))
			},
			wantErr:    "manifest and packaged charts disagree",
			wantStderr: "not the output of one build",
		},
		{
			name: "no manifest",
			seed: func(t *testing.T, root string, cfg *Config) {
				seedCharts(t, root, cfg, "1.2.3", StampPreview)
			},
			wantErr: "read manifest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, s, root, stderr := newTestPipeline(t)
			p.getenv = ciPushToMaster

			scriptMainGit(s, "url-shortener/v0.7.0\n")
			tc.seed(t, root, p.cfg)

			err := p.PushMain(context.Background(), PushMainOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)

			if tc.wantStderr != "" {
				assert.Contains(t, stderr.String(), tc.wantStderr)
			}

			for _, c := range s.joinedCalls() {
				assert.True(t, strings.HasPrefix(c, "git "), "no tool but git may run before the checks pass: %s", c)
			}
		})
	}
}

func TestPushMainStopsAtTheFirstFailedPush(t *testing.T) {
	p, s, root, _ := newTestPipeline(t)
	p.getenv = ciPushToMaster

	seedMainBuild(t, root, p.cfg, "0.7.0-SNAPSHOT-abc1234")
	scriptMainGit(s, "url-shortener/v0.7.0\n")
	scriptHelmctlPackage(t, s, "0.7.0-SNAPSHOT-abc1234")
	s.on("go tool helmctl push", stubResult{err: fmt.Errorf("denied")})

	require.ErrorContains(t, p.PushMain(context.Background(), PushMainOptions{}), "denied")

	// The infra chart failed, so the application chart is never attempted:
	// a lone application chart would be the broken half.
	require.Len(t, pushesOf(s), 1)
	assert.Equal(t, "url-shortener-infra", argOf(pushesOf(s)[0], "--name"))
}

func TestPushMainReadsGitBeforeAnythingIsLocked(t *testing.T) {
	p, s, _, _ := newTestPipeline(t)
	p.getenv = ciPushToMaster

	scriptMainGit(s, "")
	s.on("git rev-parse HEAD", stubResult{err: fmt.Errorf("not a git repository")})

	require.ErrorContains(t, p.PushMain(context.Background(), PushMainOptions{}), "read HEAD")
	assertOnlyGitRan(t, s)
}
