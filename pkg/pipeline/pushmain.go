package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MainTimeLayout is the sortable UTC stamp in a push-main version: the
// COMMITTER time of HEAD, so builds sort by when the commit landed and not
// by when CI got round to publishing it.
const MainTimeLayout = "20060102T150405Z"

// mainPrerelease is the leading identifier of every push-main version.
const mainPrerelease = "main"

// PushMainOptions are the knobs of PushMain. There is deliberately just one.
type PushMainOptions struct {
	// ForceRef skips the "this is a push to refs/heads/<release branch>"
	// guard, for trying the flow locally. It is never needed in CI.
	ForceRef bool
}

// PushMain publishes the build of master that `snapshot` just produced
// under fixed repositories, <chart repository>-main (the suffix is
// charts.mainSuffix): dms/charts/dms-main and dms/charts/dms-main-infra.
// A devel "master lane" installs from those names and so always gets the
// newest master build, with no version to look up.
//
// It reuses the packaging path of the other flows — nothing here is a
// second implementation of "what a coherent chart set is":
//
//   - the chart lock spans everything that reads or writes dist;
//   - the snapshot's ring set must be coherent (selectRingCharts: one
//     tarball per configured chart, one version) and stamped `preview`,
//     and the manifest must be the one those charts came from;
//   - the charts are then re-packaged (ring2 dependencies vendored first,
//     the rest pinned from the manifest, exactly as packageCharts does)
//     into a private directory under the version below, and that output
//     passes the same coherence selection before anything is pushed;
//   - login only after every check, ring2 first, extras, ring3 last.
//
// Version: <next>-main.<commit time>.<sha7>, e.g. 1.4.3-main.20261208T134501Z.abc1234
// (MainVersion). It sorts above the last release and below the next one,
// and builds order by commit time.
//
// The flow refuses anything but a push to the release branch, so a pull
// request or a branch build can never move the stable-named charts a lane
// installs; --force-ref (PushMainOptions.ForceRef) is the local escape.
// The repositories must already exist (an OCI push cannot create an ECR
// repository). Pushes pass --allow-overwrite: a CI re-run of one commit
// publishes the same version again.
func (p *Pipeline) PushMain(ctx context.Context, opts PushMainOptions) error {
	if !opts.ForceRef {
		if err := p.checkMainRef(); err != nil {
			return err
		}
	}

	if err := p.resolveRoot(ctx); err != nil {
		return err
	}

	dest := p.cfg.Registries.Preview
	env := p.destinationEnv(dest, false)
	chartsOut := p.cfg.ChartsOut()
	rebuildHint := p.cfg.Hints.Snapshot

	version, err := p.mainVersion(ctx)
	if err != nil {
		return err
	}

	release, err := p.acquireChartLock(ctx)
	if err != nil {
		return err
	}
	defer release()

	if _, err := os.Stat(p.abs(chartsOut)); err != nil {
		p.errf("error: %s does not exist — no packaged charts to publish\n", chartsOut)
		p.errf("hint: build first with '%s'\n", rebuildHint)

		return fmt.Errorf("%s does not exist", chartsOut)
	}

	// The snapshot's set must be coherent and packaged for preview, and
	// the manifest we re-package from must be the one it came from: a
	// manifest left over from another build would publish its images under
	// this commit's name. The lock is held, so none of it can change.
	built, err := p.selectRingCharts(p.abs(chartsOut), rebuildHint, chartsOut)
	if err != nil {
		return err
	}

	if err := p.requirePreviewStamp(p.abs(p.cfg.StampPath()), chartsOut, rebuildHint); err != nil {
		return err
	}

	manifest, err := p.manifestVersion()
	if err != nil {
		return err
	}

	if manifest != built.Version {
		p.errf("error: %s is version %s, but the packaged charts in %s are version %s —\n",
			p.cfg.ManifestPath(), manifest, chartsOut, built.Version)
		p.errf("       they are not the output of one build.\n")
		p.errf("hint: rebuild with '%s'\n", rebuildHint)

		return errors.New("manifest and packaged charts disagree")
	}

	out, err := os.MkdirTemp("", "gemaal-main-charts-")
	if err != nil {
		return fmt.Errorf("create main charts dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(out) }()

	// helmctl is told this version for every chart, the pinned ones
	// included: the manifest keeps supplying their values.
	if err := p.packageChartSet(ctx, env, version, version, out); err != nil {
		return err
	}

	sel, err := p.selectRingCharts(out, rebuildHint, out)
	if err != nil {
		return err
	}

	if sel.Version != version {
		return fmt.Errorf("packaged charts carry version %s, not %s", sel.Version, version)
	}

	// Everything is checked and packaged; the pushes read only `out`.
	release()

	if err := p.ecrLogin(ctx, env, dest); err != nil {
		return err
	}

	// ring2 (the infra chart) first, the extras, ring3 (the application
	// chart) last: a lone application chart is the broken half, a lone
	// infra chart is merely unreferenced. If a later push fails the earlier
	// ones stay published at this version; re-running republishes the set.
	if err := p.pushMain(ctx, env, dest, p.cfg.Charts.Ring2.Name, sel.InfraTgz, version); err != nil {
		return err
	}

	for _, ch := range sel.Extra {
		if err := p.pushMain(ctx, env, dest, ch.Name, ch.Tgz, version); err != nil {
			return err
		}
	}

	if err := p.pushMain(ctx, env, dest, p.cfg.Charts.Ring3.Name, sel.AppTgz, version); err != nil {
		return err
	}

	p.log.Info("main charts pushed",
		slog.String("version", version),
		slog.Int("charts", len(sel.Extra)+2),
		slog.String("registry", dest.Registry))

	return nil
}

func (p *Pipeline) pushMain(ctx context.Context, env []string, dest Destination, name, tgz, version string) error {
	return p.pushChartTo(ctx, env, dest, p.cfg.MainChartRepository(name), name, tgz, version, true)
}

// checkMainRef refuses everything but a push event on the release branch.
func (p *Pipeline) checkMainRef() error {
	event, ref := p.getenv("GITHUB_EVENT_NAME"), p.getenv("GITHUB_REF")
	want := "refs/heads/" + p.cfg.ReleaseBranch

	if event == "push" && ref == want {
		return nil
	}

	p.errf("error: push-main publishes only from a push to %s (GITHUB_EVENT_NAME=push, GITHUB_REF=%s),\n", p.cfg.ReleaseBranch, want)
	p.errf("       but this is event %q on ref %q.\n", event, ref)
	p.errf("       The -main charts are what a master lane installs; a pull request or a branch\n")
	p.errf("       must not move them. For a local try, pass --force-ref.\n")

	return fmt.Errorf("not a push to %s (event %q, ref %q)", want, event, ref)
}

// mainVersion reads HEAD's tags, committer time and sha out of git.
func (p *Pipeline) mainVersion(ctx context.Context) (string, error) {
	tags, err := p.output(ctx, nil, []string{"git"}, "tag", "--merged", "HEAD", "--list", p.cfg.ReleaseTagPrefix()+"v*")
	if err != nil {
		return "", fmt.Errorf("list release tags: %w", err)
	}

	stamp, err := p.output(ctx, nil, []string{"git"}, "log", "-1", "--format=%ct", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read the commit time of HEAD: %w", err)
	}

	secs, err := strconv.ParseInt(strings.TrimSpace(stamp), 10, 64)
	if err != nil {
		return "", fmt.Errorf("commit time of HEAD %q: %w", strings.TrimSpace(stamp), err)
	}

	sha, err := p.output(ctx, nil, []string{"git"}, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read HEAD: %w", err)
	}

	return MainVersion(strings.Split(tags, "\n"), p.cfg.ReleaseTagPrefix(), time.Unix(secs, 0), strings.TrimSpace(sha))
}

var (
	stableTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	hexSha    = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	allDigits = regexp.MustCompile(`^[0-9]+$`)
)

// MainVersion is the version of a master build: the next patch after the
// newest stable <tagPrefix>vX.Y.Z tag in tags (release candidates and
// anything else that is not exactly vX.Y.Z are ignored; no tag at all
// means 0.1.0), then the prerelease main.<committer time UTC>.<sha7>:
//
//	1.4.3-main.20261208T134501Z.abc1234
//
// By semver precedence that is above 1.4.2 and below 1.4.3, and two
// builds of one next version order by commit time (the stamp is fixed
// width and zero-padded, so a string comparison is the time comparison).
//
// sha is the full commit id. A sha7 of only digits is a numeric
// prerelease identifier, which semver forbids leading zeros in, so that
// rare shape gets a "g" in front.
func MainVersion(tags []string, tagPrefix string, commit time.Time, sha string) (string, error) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !hexSha.MatchString(sha) {
		return "", fmt.Errorf("commit %q is not a hex sha", sha)
	}

	short := sha[:7]
	if allDigits.MatchString(short) && strings.HasPrefix(short, "0") {
		short = "g" + short
	}

	next := [3]uint64{0, 1, 0}
	found := false

	for _, tag := range tags {
		rest, ok := strings.CutPrefix(strings.TrimSpace(tag), tagPrefix)
		if !ok {
			continue
		}

		v, ok := parseStableTag(rest)
		if !ok {
			continue
		}

		if !found || greater(v, next) {
			next, found = v, true
		}
	}

	if found {
		next[2]++ // the newest release's patch plus one
	}

	return fmt.Sprintf("%d.%d.%d-%s.%s.%s", next[0], next[1], next[2],
		mainPrerelease, commit.UTC().Format(MainTimeLayout), short), nil
}

func greater(a, b [3]uint64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}

	return false
}

// parseStableTag reads vX.Y.Z; anything else (-rc.N, a build suffix, a
// number too large to hold) is not a stable release.
func parseStableTag(tag string) (v [3]uint64, ok bool) {
	m := stableTag.FindStringSubmatch(tag)
	if m == nil {
		return v, false
	}

	for i := range v {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return v, false
		}

		v[i] = n
	}

	return v, true
}
