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
// release Secret's "updated") and expires it past the tier TTL unless a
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
// OURS. The marker carries the very value of the keep-until it was written
// with — sleep's hold — or that value behind a "g" for a wake's grace. A
// hold is ours only while keep-until still EQUALS what the marker names:
// anyone who overwrote keep-until since (a person's checkout, the engine's
// StampKeepUntil) leaves a stale marker, which is dropped on sight and
// never lets us touch their value. Helm 4 carries release Secret labels
// into the next revision, so an upgrade does not drop either label.
const LabelSleepHold = "sleep-hold"

// markGrace prefixes the marker of a wake's grace hold.
const markGrace = "g"

type holdState int

const (
	holdNone  holdState = iota // no marker
	holdSleep                  // sleep's hold, intact
	holdGrace                  // wake's grace, intact
	holdStale                  // a marker whose keep-until was overwritten
)

// holdOf classifies the hold on one release Secret.
func (c *Cluster) holdOf(labels map[string]string) holdState {
	mark := labels[c.sleepHoldKey()]
	keep := labels[c.keepUntilKey()]

	switch {
	case mark == "":
		return holdNone
	case keep != "" && mark == keep:
		return holdSleep
	case keep != "" && mark == markGrace+keep:
		return holdGrace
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

	var remove []string

	switch c.holdOf(s.labels) {
	case holdNone:
		return
	case holdSleep, holdGrace:
		remove = []string{c.keepUntilKey(), c.sleepHoldKey()}
	case holdStale:
		remove = []string{c.sleepHoldKey()} // keep-until is somebody else's now
	}

	if err := c.writeLabels(ctx, namespace, s.name, nil, remove...); err != nil {
		fmt.Fprintf(os.Stderr, "harness: WARNING: could not end the sleep hold on %s/%s (%v); the lane stays held until it expires\n", namespace, s.name, err)
	}
}

func (c *Cluster) keepUntilKey() string { return c.labelDomain() + "/keep-until" }
func (c *Cluster) sleepHoldKey() string { return c.labelDomain() + "/" + LabelSleepHold }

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

// holdLane stamps keep-until = now + SleepHold on every release of the
// lane, never shortening a hold already there (a person's checkout, or
// an earlier sleep with most of its time left).
func (c *Cluster) holdLane(ctx context.Context, namespace, lane string, report *LaneReport) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	until := c.now().Add(c.sleepHold())

	var errs []error

	for _, s := range secrets {
		ref := "secret/" + s.name

		if existing, err := time.Parse(KeepUntilLayout, s.labels[c.keepUntilKey()]); err == nil {
			// Held already: by a person for longer, or by us with more
			// than half the hold still to run — leave it, write nothing.
			if existing.After(until) || (c.holdOf(s.labels) == holdSleep && existing.After(c.now().Add(c.sleepHold()/2))) {
				report.unchanged(ref)

				continue
			}
		}

		stamp := until.UTC().Format(KeepUntilLayout)

		err := c.writeLabels(ctx, namespace, s.name, map[string]string{c.keepUntilKey(): stamp, c.sleepHoldKey(): stamp})
		if err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}

// releaseHold replaces the hold sleep wrote (and only while keep-until is
// still what sleep wrote) with the short WakeHold, or clears it when the
// wake hold is zero. A stale marker is dropped, keep-until left alone.
func (c *Cluster) releaseHold(ctx context.Context, namespace, lane string, report *LaneReport) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	var errs []error

	for _, s := range secrets {
		ref := "secret/" + s.name

		var err error

		switch c.holdOf(s.labels) {
		case holdSleep:
			if hold := c.wakeHold(); hold > 0 {
				grace := c.now().Add(hold).UTC().Format(KeepUntilLayout)
				err = c.writeLabels(ctx, namespace, s.name,
					map[string]string{c.keepUntilKey(): grace, c.sleepHoldKey(): markGrace + grace})
			} else {
				err = c.writeLabels(ctx, namespace, s.name, nil, c.keepUntilKey(), c.sleepHoldKey())
			}
		case holdStale:
			// keep-until was overwritten since: it is not ours to touch.
			err = c.writeLabels(ctx, namespace, s.name, nil, c.sleepHoldKey())
		default: // no hold, or a grace already in place
			report.unchanged(ref)

			continue
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}
