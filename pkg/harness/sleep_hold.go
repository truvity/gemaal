package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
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

// DefaultWakeHold is how long a wake keeps holding the lane when
// Cluster.WakeHold is unset: the engine's age is the last HELM activity,
// which a wake is not, so a woken lane idle past the TTL would otherwise
// be the next tick's deletion.
const DefaultWakeHold = 24 * time.Hour

// LabelSleepHold marks (under the label domain) a keep-until that sleep
// wrote, so wake replaces only its own hold — never one a person set.
const LabelSleepHold = "sleep-hold"

func (c *Cluster) sleepHold() time.Duration {
	if c.SleepHold > 0 {
		return c.SleepHold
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
		return c.WakeHold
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
// lane — the objects the engine reads the ledger from.
func (c *Cluster) laneSecrets(ctx context.Context, namespace, lane string) ([]releaseSecret, error) {
	out, err := c.runner().Output(ctx,
		c.kubectlArgs("get", "secrets", "-n", namespace, "-l", "owner=helm", "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("list release secrets in %s: %w", namespace, err)
	}

	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}

	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("parse release secret list: %w", err)
	}

	newest := map[string]releaseSecret{}

	for i := range list.Items {
		m := &list.Items[i].Metadata

		release := m.Labels["name"]
		if !ReleaseInLane(release, lane) {
			continue
		}

		version, _ := strconv.Atoi(m.Labels["version"])
		if cur, seen := newest[release]; !seen || version > cur.version {
			newest[release] = releaseSecret{name: m.Name, release: release, version: version, labels: m.Labels}
		}
	}

	secrets := make([]releaseSecret, 0, len(newest))
	for _, s := range newest {
		secrets = append(secrets, s)
	}

	sort.Slice(secrets, func(i, j int) bool { return secrets[i].release < secrets[j].release })

	return secrets, nil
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
			if existing.After(until) || (s.labels[c.sleepHoldKey()] == "true" && existing.After(c.now().Add(c.sleepHold()/2))) {
				report.unchanged(ref)

				continue
			}
		}

		err := c.writeLabels(ctx, namespace, s.name, map[string]string{
			c.keepUntilKey(): until.UTC().Format(KeepUntilLayout),
			c.sleepHoldKey(): "true",
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}

// releaseHold replaces the hold sleep wrote (and only that one) with the
// short WakeHold, or clears it when the wake hold is zero.
func (c *Cluster) releaseHold(ctx context.Context, namespace, lane string, report *LaneReport) error {
	secrets, err := c.laneSecrets(ctx, namespace, lane)
	if err != nil {
		return err
	}

	var errs []error

	for _, s := range secrets {
		ref := "secret/" + s.name

		if s.labels[c.sleepHoldKey()] != "true" {
			report.unchanged(ref)

			continue
		}

		var err error
		if hold := c.wakeHold(); hold > 0 {
			err = c.writeLabels(ctx, namespace, s.name,
				map[string]string{c.keepUntilKey(): c.now().Add(hold).UTC().Format(KeepUntilLayout)}, c.sleepHoldKey())
		} else {
			err = c.writeLabels(ctx, namespace, s.name, nil, c.keepUntilKey(), c.sleepHoldKey())
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("label %s/%s: %w", namespace, ref, err))

			continue
		}

		report.changed(ref)
	}

	return errors.Join(errs...)
}
