// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"errors"
	"fmt"
)

// RuleDecommission names the explicit end-of-life rule: a caller said
// "done", not a TTL firing.
const RuleDecommission Rule = "decommission"

// ErrNoSuchTenant reports a Decommission target with no releases in the
// live view — already gone, or never there. Distinct from an execution
// failure: there is nothing to do, and the caller should know which.
var ErrNoSuchTenant = errors.New("no such tenant")

// ErrTenantClaimed refuses a Decommission while a harness claim Lease is
// LIVE: someone's suite is running against the tenant right now, and
// yanking the releases mid-run hands them exactly the race the claim
// exists to prevent. The holder is named so "refused" is actionable.
type ErrTenantClaimed struct {
	Tenant Tenant
	Holder string
}

func (e ErrTenantClaimed) Error() string {
	return fmt.Sprintf(
		"tenant %s is claimed by %q — a suite is running against it; decommission after it finishes (an abandoned claim frees itself within its lease duration)",
		e.Tenant, e.Holder)
}

// Decommission plans and applies the deletion of ONE tenant's release
// ring, now. In a by-lane namespace the tenant is the lane: naming the
// lane (emp-<slug>, ci-<run id>) takes every release of it, in ring order
// (every app, then every infra release, then every database release); naming
// one install (<component>-<lane>, what a harness knows) takes only that
// install's own ring, as it always did.
//
// It is the explicit end-of-life path, so the tenant's own keep-until
// does NOT hold it — a keep-until exists to stop the TTL janitor, and
// the caller decommissioning their tenant is the opposite of wanting it
// kept. Everything else that guards a sweep guards this too:
//
//   - the view is enumerated live, so only releases that exist are
//     acted on (an absent half of the ring is skipped, not an error);
//   - Apply re-authorizes every action against the configured reach —
//     a namespace outside the tier selection refuses, whatever the
//     caller asked;
//   - ring3 still drains before ring2, and ring2 before the database
//     release (ringOrder); a failed member stops the later ones; and
//     confirm=false dry-runs exactly like a sweep.
func (e *Engine) Decommission(ctx context.Context, namespace, release string, confirm bool) (*SweepRecord, error) {
	view, err := e.View(ctx)
	if err != nil {
		return nil, err
	}

	plan := &Plan{GeneratedAt: view.At}
	for i := range view.Namespaces {
		plan.Namespaces = append(plan.Namespaces, view.Namespaces[i].Name)
	}

	var (
		target *TenantState
		// install narrows a lane tenant to one install's ring; "" is all.
		install string
	)

	for i := range view.Tenants {
		t := &view.Tenants[i]
		if t.Tenant.Namespace == namespace && t.Tenant.Release == release {
			target = t

			break
		}
	}

	if target == nil {
		for i := range view.Tenants {
			t := &view.Tenants[i]
			if t.Tenant.Namespace == namespace && t.hasInstall(release) {
				target, install = t, release

				break
			}
		}
	}

	if target == nil {
		return nil, fmt.Errorf("%w: %s/%s has no releases in the live view", ErrNoSuchTenant, namespace, release)
	}

	// A LIVE harness claim protects the tenant — the same arbitration
	// the suites give each other, and now the same rule the TTL sweep
	// applies (KeepClaimLive). The view already carries the lease,
	// read fail-open there.
	if target.ClaimLive(view.At) {
		return nil, ErrTenantClaimed{Tenant: target.Tenant, Holder: target.Claim.Holder}
	}

	plan.Tenants = []TenantState{*target}

	if e.Config.TierByLane(target.Tier) {
		plan.byLane = map[string]bool{namespace: true}
	}

	for _, rel := range target.Releases {
		if install != "" && installOf(rel.Name) != install {
			continue
		}

		plan.Delete = append(plan.Delete, Action{
			Item: Item{
				Kind:         KindHelmRelease,
				Tenant:       target.Tenant,
				ID:           rel.Namespace + "/" + rel.Name,
				LastActivity: rel.Updated,
				Age:          view.At.Sub(rel.Updated),
				Members:      1,
			},
			Rule:   RuleDecommission,
			Order:  ringOrder(rel.Name),
			Reason: "explicit decommission — the caller declared the tenant end-of-life; its own keep-until does not hold it",
		})
	}

	return e.Apply(ctx, plan, confirm, "decommission")
}
