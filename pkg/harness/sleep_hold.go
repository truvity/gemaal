package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The keep-until hold of a slept lane.
//
// The engine decides a tenant's age from its helm releases (the newest
// release Secret's "updated", or the later last-activity annotation a wake
// or a sleep stamps) and expires it past the tier TTL unless a
// keep-until LABEL on the newest Secret of the tenant's ring members, or a
// live claim Lease, holds it (pkg/engine/view.go mergeLedger,
// StampKeepUntil; plan.go Held). Nothing in the engine reads the replicas
// annotation or CNPG hibernation. So a slept lane is protected from the
// TTL sweep by this label alone — written the way the engine writes it
// (`kubectl label secret --overwrite`, key <labelDomain>/keep-until, value
// in KeepUntilLayout) — until the engine itself learns to sleep idle
// employee lanes instead of deleting them (a platform follow-up).

// DefaultSleepHold is how long a sleep holds its lane against the TTL
// sweep when Cluster.SleepHold is unset.
const DefaultSleepHold = 7 * 24 * time.Hour

// MaxHold caps both holds, as the engine's own Hold.Max caps a checkout
// (pkg/config DefaultHoldMax): a hold longer than that is a decision for
// a person, not for a sleep.
const MaxHold = 7 * 24 * time.Hour

// DefaultWakeHold is how long a wake keeps holding the lane when
// Cluster.WakeHold is unset: the engine's age is the last HELM activity,
// which a wake is not, so a woken lane idle past the TTL would otherwise
// be the next tick's deletion.
const DefaultWakeHold = 14 * time.Hour

// LabelSleepHold marks (under the label domain) a keep-until that is
// OURS: its value is the exact keep-until value written, nothing else. A
// hold is ours only while keep-until still EQUALS the marker; a value
// overwritten since (a person's checkout, the engine's StampKeepUntil)
// leaves a stale marker, which is dropped on sight and never lets us touch
// their value. Helm 4 carries release Secret labels into the next
// revision, so an upgrade does not drop either label.
const LabelSleepHold = "sleep-hold"

// AnnotationLastActivity (under the label domain) is stamped, RFC 3339 in
// UTC, on every release Secret of a lane that a wake (and so every lane
// install) or the hold of a sleep touches. The engine's age is the newer
// of helm's last-updated time and this stamp: a wake does not touch helm,
// so without it a woken lane would age from the last upgrade, and a slept
// lane's hold is capped from the stamp sleep leaves.
const AnnotationLastActivity = "last-activity"

// LabelSleepHoldPrev (under the label domain) saves the foreign keep-until
// our hold extended, so ending the hold gives it back while it is still in
// the future instead of dropping a person's hold along with ours.
const LabelSleepHoldPrev = "sleep-hold-prev"

type holdState int

const (
	holdNone  holdState = iota // no marker
	holdOurs                   // marker == keep-until
	holdStale                  // a marker whose keep-until was overwritten or removed
)

// holdOf classifies the hold on one release Secret.
func (c *Cluster) holdOf(labels map[string]string) holdState {
	mark := labels[c.sleepHoldKey()]

	switch {
	case mark == "":
		return holdNone
	case mark == labels[c.keepUntilKey()]:
		return holdOurs
	default:
		return holdStale
	}
}

func (c *Cluster) sleepHold() time.Duration {
	if c.SleepHold > 0 {
		return min(c.SleepHold, MaxHold)
	}

	return DefaultSleepHold
}

// wakeHold is the hold a wake leaves: WakeHold, DefaultWakeHold when
// unset; zero means "clear the hold outright" (WakeHold < 0).
func (c *Cluster) wakeHold() time.Duration {
	switch {
	case c.WakeHold < 0:
		return 0
	case c.WakeHold == 0:
		return DefaultWakeHold
	default:
		return min(c.WakeHold, MaxHold)
	}
}

func (c *Cluster) now() time.Time {
	if c.clock != nil {
		return c.clock()
	}

	return time.Now()
}

// releaseSecret is the newest helm release Secret of one release.
type releaseSecret struct {
	name    string
	release string
	version int
	labels  map[string]string
}

// laneSecrets lists the newest release Secret of every release of the
// lane — the objects the engine reads the ledger from. It reads metadata
// only: the table output (--show-labels) is printed from the server's
// metadata rows, so the release payload (a Secret's data) is never
// fetched. The releases of a lane are not enumerable by name here (the
// component part is unknown), so the namespace's helm Secrets are listed
// and filtered by ReleaseInLane.
func (c *Cluster) laneSecrets(ctx context.Context, namespace, lane string) ([]releaseSecret, error) {
	return c.releaseSecrets(ctx, namespace, "owner=helm", func(release string) bool { return ReleaseInLane(release, lane) })
}

// releaseSecrets returns the newest Secret per release among those the
// selector picks and keep accepts. Metadata only, see laneSecrets.
func (c *Cluster) releaseSecrets(ctx context.Context, namespace, selector string, keep func(release string) bool) ([]releaseSecret, error) {
	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", "secrets", "-n", namespace, "-l", selector, "--show-labels", "--no-headers")...)
	if err != nil {
		return nil, fmt.Errorf("list release secrets in %s: %w", namespace, err)
	}

	newest := map[string]releaseSecret{}

	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		// NAME TYPE DATA AGE LABELS: the labels are the last column, a
		// comma-joined list that never contains a space.
		labels := map[string]string{}

		for _, kv := range strings.Split(fields[len(fields)-1], ",") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				labels[k] = v
			}
		}

		release := labels["name"]
		if release == "" || !keep(release) {
			continue
		}

		version, _ := strconv.Atoi(labels["version"])
		if cur, seen := newest[release]; !seen || version > cur.version {
			newest[release] = releaseSecret{name: fields[0], release: release, version: version, labels: labels}
		}
	}

	secrets := make([]releaseSecret, 0, len(newest))
	for _, s := range newest {
		secrets = append(secrets, s)
	}

	sort.Slice(secrets, func(i, j int) bool { return secrets[i].release < secrets[j].release })

	return secrets, nil
}

// endHold removes a hold of ours from the release's newest Secret after a
// successful install. Helm carries release Secret labels into the next
// revision, so the upgrade does not drop keep-until by itself; and
// `--labels keep-until=null` is no way to clear it, because Helm deletes
// "null" only on the upgrade path — a first `upgrade --install` stores the
// literal, which the engine reads as an unparsable hold, forever. So the
// labels are removed afterwards, by name, reading metadata only. A hold a
// person set (no marker) is left alone. Nothing here fails the install: a
// missing Secret or a failed write is a warning.
func (c *Cluster) endHold(ctx context.Context, namespace, release string) {
	secrets, err := c.releaseSecrets(ctx, namespace, "owner=helm,name in ("+release+")",
		func(r string) bool { return r == release })
	if err != nil {
		fmt.Fprintf(os.Stderr, "harness: WARNING: cannot read the release Secret of %s to end its sleep hold (%v)\n", release, err)

		return
	}

	if len(secrets) == 0 {
		fmt.Fprintf(os.Stderr, "harness: WARNING: no release Secret found for %s after the install; no sleep hold to end\n", release)

		return
	}

	s := secrets[0]

	set, remove, _ := c.endHoldLabels(s.labels)
	if len(set) == 0 && len(remove) == 0 {
		return
	}

	if err := c.writeLabels(ctx, namespace, s.name, set, remove...); err != nil {
		fmt.Fprintf(os.Stderr, "harness: WARNING: could not end the sleep hold on %s/%s (%v); the lane stays held until it expires\n", namespace, s.name, err)
	}
}

func (c *Cluster) lastActivityKey() string { return c.labelDomain() + "/" + AnnotationLastActivity }

// stampActivity writes the last-activity annotation, now, on the newest
// release Secret of every release of the lane. A lane with no release
// Secret has nothing to age and is not an error. Only metadata is read.
func (c *Cluster) stampActivity(ctx context.Context, namespace, lane string) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	stamp := c.now().UTC().Format(time.RFC3339)

	var errs []error

	for _, s := range secrets {
		err := c.runner().Run(ctx, c.kubectlArgs("annotate", "secret", s.name, "-n", namespace,
			c.lastActivityKey()+"="+stamp, "--overwrite", "--field-manager="+FieldManager)...)
		if err != nil {
			errs = append(errs, fmt.Errorf("annotate %s/secret/%s: %w", namespace, s.name, err))
		}
	}

	return errors.Join(errs...)
}

func (c *Cluster) keepUntilKey() string { return c.labelDomain() + "/keep-until" }
func (c *Cluster) sleepHoldKey() string { return c.labelDomain() + "/" + LabelSleepHold }
func (c *Cluster) prevHoldKey() string  { return c.labelDomain() + "/" + LabelSleepHoldPrev }

// endHoldLabels is what ends a hold of ours on one Secret: set (the foreign
// hold we extended, restored when it is still in the future) and remove.
// On a marker match keep-until goes back to the saved value if that is
// still ahead, else it is removed; the marker and the saved value always
// go. On a mismatch keep-until is somebody else's: only our labels go.
func (c *Cluster) endHoldLabels(labels map[string]string) (set map[string]string, remove []string, ours bool) {
	switch c.holdOf(labels) {
	case holdNone:
		return nil, nil, false
	case holdStale:
		return nil, []string{c.sleepHoldKey(), c.prevHoldKey()}, false
	}

	if prev, err := time.Parse(KeepUntilLayout, labels[c.prevHoldKey()]); err == nil && prev.After(c.now()) {
		return map[string]string{c.keepUntilKey(): prev.UTC().Format(KeepUntilLayout)}, []string{c.sleepHoldKey(), c.prevHoldKey()}, true
	}

	return nil, []string{c.keepUntilKey(), c.sleepHoldKey(), c.prevHoldKey()}, true
}

// writeLabels sets and removes labels on one release Secret.
func (c *Cluster) writeLabels(ctx context.Context, namespace, secret string, set map[string]string, remove ...string) error {
	args := []string{"label", "secret", secret, "-n", namespace}

	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		args = append(args, k+"="+set[k])
	}

	for _, k := range remove {
		args = append(args, k+"-")
	}

	args = append(args, "--overwrite", "--field-manager="+FieldManager)

	return c.runner().Run(ctx, c.kubectlArgs(args...)...)
}

// errNoReleaseSecrets says a lane has no release Secret to carry a hold:
// the engine would see no age to hold, so a sleep that stops workloads
// there has nothing protecting them.
var errNoReleaseSecrets = errors.New("no helm release Secret of the lane to carry a keep-until hold")

// holdLane stamps keep-until = now + SleepHold on the newest Secret of every
// release of the lane. It never shortens a person's hold. A lane with no
// release Secret at all gets errNoReleaseSecrets: no hold was written or
// found.
func (c *Cluster) holdLane(ctx context.Context, namespace, lane string, report *LaneReport) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	if len(secrets) == 0 {
		return errNoReleaseSecrets
	}

	return c.writeHolds(ctx, namespace, secrets, c.now().Add(c.sleepHold()), c.sleepHold()/2, report)
}

// writeHolds writes keep-until = until, marked ours, on each Secret where
// keep-until is absent or ours; a foreign hold that is longer or equal, or
// does not parse, is left alone, and an earlier (or expired) foreign hold
// is extended and becomes ours. Nothing it writes shortens a hold that is
// not ours. Ours with more than `fresh` still to run is left as it is (a
// repeated sleep). A stale marker on a hold we leave is dropped.
func (c *Cluster) writeHolds(
	ctx context.Context, namespace string, secrets []releaseSecret, until time.Time, fresh time.Duration, report *LaneReport,
) error {
	var errs []error

	stamp := until.UTC().Format(KeepUntilLayout)

	for _, s := range secrets {
		ref := "secret/" + s.name
		raw := s.labels[c.keepUntilKey()]
		state := c.holdOf(s.labels)

		if raw != "" {
			existing, perr := time.Parse(KeepUntilLayout, raw)

			foreign := state != holdOurs
			skip := perr != nil || // unparsable: not ours to rewrite
				(foreign && !existing.Before(until)) || // longer or equal
				(!foreign && fresh > 0 && existing.After(c.now().Add(fresh))) // ours, plenty left

			if skip {
				if state == holdStale {
					if err := c.writeLabels(ctx, namespace, s.name, nil, c.sleepHoldKey(), c.prevHoldKey()); err != nil {
						errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

						continue
					}

					report.changed(ref)

					continue
				}

				report.unchanged(ref)

				continue
			}
		}

		set := map[string]string{c.keepUntilKey(): stamp, c.sleepHoldKey(): stamp}

		var remove []string

		switch {
		case raw == "":
			remove = []string{c.prevHoldKey()}
		case c.holdOf(s.labels) != holdOurs:
			set[c.prevHoldKey()] = raw // the foreign hold we extend: given back when ours ends
		}

		if err := c.writeLabels(ctx, namespace, s.name, set, remove...); err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}

// extendedHold is the person's keep-until that a hold of ours extended: the
// saved sleep-hold-prev of a Secret whose hold is ours, while still in the
// future.
func (c *Cluster) extendedHold(labels map[string]string) (time.Time, bool) {
	if c.holdOf(labels) != holdOurs {
		return time.Time{}, false
	}

	prev, err := time.Parse(KeepUntilLayout, labels[c.prevHoldKey()])
	if err != nil || !prev.After(c.now()) {
		return time.Time{}, false
	}

	return prev, true
}

// releaseHold is wake's end of the hold, for a lane that WAS asleep: sleep's
// hold becomes the short WakeHold grace (the engine's clock is helm
// activity, which a wake is not), written by the same rule as sleep's —
// never shortening a person's hold: a person's hold that sleep extended
// goes back to its saved value when that outlasts the WakeHold. With a zero wake hold ours is removed
// (a stale marker alone is dropped) and a person's is left alone.
func (c *Cluster) releaseHold(ctx context.Context, namespace, lane string, report *LaneReport) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	var errs []error

	if hold := c.wakeHold(); hold > 0 {
		until := c.now().Add(hold)
		rest := make([]releaseSecret, 0, len(secrets))

		for _, s := range secrets {
			prev, ok := c.extendedHold(s.labels)
			if !ok || prev.Before(until) {
				rest = append(rest, s)

				continue
			}

			// Sleep extended a person's hold that outlasts the wake hold:
			// give it back whole, as ending the hold would.
			ref := "secret/" + s.name
			set := map[string]string{c.keepUntilKey(): prev.UTC().Format(KeepUntilLayout)}

			if err := c.writeLabels(ctx, namespace, s.name, set, c.sleepHoldKey(), c.prevHoldKey()); err != nil {
				errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

				continue
			}

			report.changed(ref)
		}

		// fresh = 0: ours is replaced whole, even when sleep's hold has
		// plenty left.
		return errors.Join(append(errs, c.writeHolds(ctx, namespace, rest, until, 0, report))...)
	}

	for _, s := range secrets {
		ref := "secret/" + s.name

		set, remove, _ := c.endHoldLabels(s.labels)
		if len(set) == 0 && len(remove) == 0 {
			report.unchanged(ref)

			continue
		}

		if err := c.writeLabels(ctx, namespace, s.name, set, remove...); err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}
