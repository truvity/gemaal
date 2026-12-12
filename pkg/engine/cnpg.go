// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/truvity/gemaal/pkg/lane"
)

// The CloudNativePG orphan sweep.
//
// An ephemeral installation's database release ("<rel>-db", the platform
// database chart) installs a Database and its DatabaseRoles into a
// cluster the namespace shares. `helm uninstall` removes them with the
// release; what this sweep collects is what an uninstall left behind (a
// failed or interrupted teardown, objects detached from their release).
//
// It is deliberately narrow:
//
//   - only in tier-selected namespaces, like every other sweep;
//   - only objects whose helm release annotation names an EPHEMERAL
//     database release — "<component>-ci-<digits>-db" or
//     "<component>-emp-<slug>-db" (the lane grammar of pkg/lane: a slug
//     is 2-12 characters of [a-z0-9], no hyphen). An object without the
//     annotation, or one a primary or preview lane owns
//     ("keycloak-primary-db", "wallet-alpha-db"), is never in reach,
//     whatever its age;
//   - only when the owning tenant has no helm release left, and the
//     object is older than the grace period;
//   - never an object already being deleted: its finalizer is the
//     operator's.
//
// Before a Database or DatabaseRole goes, its reclaim policy is patched
// to "delete" when it is anything else, so PostgreSQL drops the database
// or role too instead of leaving it behind in the shared cluster.

// releaseAnnotation names the helm release that installed an object.
const releaseAnnotation = "meta.helm.sh/release-name"

// ephemeralDBRelease reports whether a helm release name is the only
// database release name the sweep attributes: a component, then a lane
// in the one lane grammar (pkg/lane), then "-db".
func ephemeralDBRelease(release string) bool {
	_, _, ok := lane.SplitDBRelease(release)

	return ok
}

// ephemeralTenant is the same grammar for the tenant (the release
// without its "-db"): what authorization re-checks.
func ephemeralTenant(release string) bool {
	_, _, ok := lane.SplitRelease(release)

	return ok
}

// liveTenantOfDB is the tenant whose liveness keeps an ephemeral database
// release's objects. In a by-lane namespace it is the lane tenant: the
// objects of any database release of a lane (the lane's own <component>-
// <lane>-db or an extra <slot>-<lane>-db) are live while ANY release of
// that lane exists, because the lane lives and dies as one. Elsewhere it
// is the release's own install.
func liveTenantOfDB(tenant Tenant, release string, plan *Plan) Tenant {
	if plan.byLane[tenant.Namespace] {
		if l, ok := lane.FromRelease(release); ok {
			return Tenant{Namespace: tenant.Namespace, Release: l.Name}
		}
	}

	return tenant
}

// cnpgResource is the kubectl resource of a CloudNativePG kind.
func cnpgResource(kind Kind) (string, bool) {
	switch kind {
	case KindCNPGDatabase:
		return "databases.postgresql.cnpg.io", true
	case KindCNPGDatabaseRole:
		return "databaseroles.postgresql.cnpg.io", true
	default:
		return "", false
	}
}

// cnpgID is the address of one object, for logs, plans and authorization.
func cnpgID(kind Kind, namespace, name string) string {
	res, _ := cnpgResource(kind)

	return fmt.Sprintf("cnpg://%s/%s/%s", namespace, res, name)
}

// cnpgOrder drops the Database before its roles: PostgreSQL refuses to
// drop a role that still owns a database.
func cnpgOrder(kind Kind) int {
	if kind == KindCNPGDatabaseRole {
		return 1
	}

	return 0
}

// sweepCNPG classifies the CloudNativePG objects of every tier-selected
// namespace against the live tenant set.
func (e *Engine) sweepCNPG(ctx context.Context, at time.Time, view *View, live map[Tenant]bool, narrow Narrow, plan *Plan) {
	if !e.Config.AllowList.CNPG {
		return
	}

	if e.CNPG == nil {
		plan.Problems = append(plan.Problems, TargetProblem{Target: "cnpg", Err: "no cnpg client configured"})

		return
	}

	grace := e.Config.Grace.Std()

	for _, ns := range view.Namespaces {
		objects, err := e.CNPG.ListCNPG(ctx, ns.Name)
		if err != nil {
			// Non-fatal, like every artifact listing: a failure can only
			// remove candidates.
			plan.Problems = append(plan.Problems, TargetProblem{Target: "cnpg://" + ns.Name, Err: err.Error()})

			continue
		}

		sort.Slice(objects, func(i, j int) bool {
			if objects[i].Kind != objects[j].Kind {
				return objects[i].Kind < objects[j].Kind
			}

			return objects[i].Name < objects[j].Name
		})

		for _, obj := range objects {
			e.classifyCNPG(at, grace, obj, live, narrow, plan)
		}
	}
}

func (e *Engine) classifyCNPG(at time.Time, grace time.Duration, obj CNPGObject, live map[Tenant]bool, narrow Narrow, plan *Plan) {
	ephemeral := ephemeralDBRelease(obj.Release)

	tenant := Tenant{Namespace: obj.Namespace}
	if ephemeral {
		tenant.Release = installOf(obj.Release)

		if !narrow.matches(tenant) {
			return
		}
	}

	item := Item{
		Kind:          obj.Kind,
		Tenant:        tenant,
		ID:            cnpgID(obj.Kind, obj.Namespace, obj.Name),
		LastActivity:  obj.Created,
		Age:           at.Sub(obj.Created),
		Members:       1,
		ReclaimPolicy: obj.ReclaimPolicy,
	}

	switch {
	case !ephemeral:
		plan.Keep = append(plan.Keep, Kept{Item: item, Reason: KeepNotEphemeral})
	case obj.Deleting:
		plan.Keep = append(plan.Keep, Kept{Item: item, Reason: KeepDeleting})
	case !e.tierSelected(obj.Namespace, plan):
		plan.Keep = append(plan.Keep, Kept{Item: item, Reason: KeepOutOfReach})
	case live[liveTenantOfDB(tenant, obj.Release, plan)]:
		plan.Keep = append(plan.Keep, Kept{Item: item, Reason: KeepReleaseLive})
	case item.Age <= grace:
		plan.Keep = append(plan.Keep, Kept{Item: item, Reason: KeepWithinGrace})
	default:
		plan.Delete = append(plan.Delete, Action{
			Item:  item,
			Rule:  RuleOrphanGrace,
			Order: cnpgOrder(obj.Kind),
			Reason: fmt.Sprintf("database release %s of tenant %s is gone; object idle %s exceeds grace %s",
				obj.Release, tenant, roundAge(item.Age), grace),
		})
	}
}

// authorizeCNPG re-derives the reach of a CloudNativePG deletion.
func (e *Engine) authorizeCNPG(action Action, plan *Plan) error {
	if !e.Config.AllowList.CNPG {
		return fmt.Errorf("%w: the cnpg sweep is not allow-listed (allowList.cnpg)", ErrOutOfReach)
	}

	t := action.Item.Tenant

	if !e.tierSelected(t.Namespace, plan) {
		return fmt.Errorf("%w: namespace %q is not tier-selected", ErrOutOfReach, t.Namespace)
	}

	if !ephemeralTenant(t.Release) {
		return fmt.Errorf("%w: tenant %s is not an ephemeral lane", ErrOutOfReach, t)
	}

	res, _ := cnpgResource(action.Item.Kind)

	name, ok := strings.CutPrefix(action.Item.ID, fmt.Sprintf("cnpg://%s/%s/", t.Namespace, res))
	if !ok || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("%w: %q is not a %s in namespace %s", ErrOutOfReach, action.Item.ID, res, t.Namespace)
	}

	return nil
}

// executeCNPG patches the reclaim policy to delete when needed, then
// deletes the object.
func (e *Engine) executeCNPG(ctx context.Context, action Action) (int, error) {
	if e.CNPG == nil {
		return 0, fmt.Errorf("no cnpg client configured")
	}

	res, _ := cnpgResource(action.Item.Kind)

	name, ok := strings.CutPrefix(action.Item.ID, fmt.Sprintf("cnpg://%s/%s/", action.Item.Tenant.Namespace, res))
	if !ok {
		return 0, fmt.Errorf("cannot derive object name from %q", action.Item.ID)
	}

	if action.Item.ReclaimPolicy != "delete" {
		if err := e.CNPG.SetReclaimDelete(ctx, action.Item.Kind, action.Item.Tenant.Namespace, name); err != nil {
			return 0, fmt.Errorf("set reclaim policy to delete: %w", err)
		}

		e.log().InfoContext(ctx, "reclaim policy set to delete before removal",
			"kind", string(action.Item.Kind),
			"id", action.Item.ID,
			"was", action.Item.ReclaimPolicy,
		)
	}

	if err := e.CNPG.DeleteCNPG(ctx, action.Item.Kind, action.Item.Tenant.Namespace, name); err != nil {
		return 0, err
	}

	return 1, nil
}
