package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/truvity/gemaal/pkg/lane"
)

// activitySkew is how far ahead of the engine's clock a last-activity
// stamp may read before it is refused as garbage (clock skew between the
// client that wrote it and this service).
const activitySkew = 5 * time.Minute

// KeepUntilLayout is the label-safe timestamp encoding for keep-until —
// the same layout pkg/harness stamps (label values forbid ':', so
// RFC3339 cannot ride a label).
const KeepUntilLayout = "20060102T150405Z"

// namespaceListTimeout bounds one namespace's release enumeration.
// Generous next to a healthy `helm list` (tens of ms) and well inside
// the 60s housekeeping tick, so a stuck namespace is reported as stuck
// rather than silently pushing the whole loop past its interval.
const namespaceListTimeout = 20 * time.Second

// View is the level-triggered world: everything re-derived from what
// exists, every tick. There is no state but the cluster.
type View struct {
	At         time.Time
	Namespaces []Namespace
	Tenants    []TenantState

	// Unreadable records namespaces whose release enumeration failed.
	//
	// One namespace must not cost the whole view. `helm list` is a
	// subprocess, and a single slow or killed one used to abort View
	// entirely — observed on devel as
	//   list helm releases in emp-ijovi: ...: signal: killed
	// which surfaced to the operator as "could not build the tenant
	// view" for all 28 namespaces at once.
	//
	// A partial view is fine to LOOK at and dangerous to DELETE from:
	// the tenants of an unreadable namespace are unknown, so they are
	// missing from Live() and their artifacts would look orphaned. The
	// artifact sweeps therefore refuse to run while this is non-empty —
	// the same rule the narrowing already follows.
	Unreadable []NamespaceProblem
}

// NamespaceProblem is one namespace the view could not enumerate.
type NamespaceProblem struct {
	Namespace string `json:"namespace" yaml:"namespace"`
	Reason    string `json:"reason"    yaml:"reason"`
}

// Complete reports whether every in-reach namespace was enumerated.
// Destructive artifact decisions require it.
func (v *View) Complete() bool { return len(v.Unreadable) == 0 }

// View builds the tenant view: tier-labeled namespaces, their releases
// grouped into rings (app, -infra, -db), and the ledger read off the
// release Secrets.
//
// Failure policy (a safety property, not an ergonomic one): namespace,
// release and ledger listing failures are all FATAL. Orphanhood and
// expiry are decided by this view, so an incomplete one would turn live
// or held tenants into deletion candidates. Per-release parse failures
// (a timestamp helm wrote in a layout we do not know) are NOT listing
// failures: the release is present and attributable, so its tenant is
// held with the problem recorded and the view carries on — one broken
// stamp must not stall housekeeping for the whole estate.
func (e *Engine) View(ctx context.Context) (*View, error) {
	if e.Kube == nil || e.Helm == nil {
		return nil, errors.New("engine: kube and helm clients are required — release truth is not optional")
	}

	at := e.now()

	tiers := e.Config.TierValues()

	namespaces, err := e.Kube.ListTierNamespaces(ctx, e.Config.TierLabel, tiers)
	if err != nil {
		return nil, fmt.Errorf("list tier namespaces: %w", err)
	}

	sort.Slice(namespaces, func(i, j int) bool { return namespaces[i].Name < namespaces[j].Name })

	view := &View{At: at}

	for _, ns := range namespaces {
		// Belt and braces on top of the label selector: a namespace whose
		// tier is not configured is out of reach even if the client
		// returned it. Expansion can only narrow the reach, never widen it.
		if _, ok := e.Config.TierTTL(ns.Tier); !ok {
			continue
		}

		view.Namespaces = append(view.Namespaces, ns)

		// Bound each namespace on its own clock. `helm list` is a
		// subprocess and the slow ones are slow for their own reasons; a
		// shared budget lets the first of them starve all 27 that follow.
		nsCtx, cancel := context.WithTimeout(ctx, namespaceListTimeout)
		tenants, err := e.namespaceTenants(nsCtx, ns)

		cancel()

		if err != nil {
			// A dead PARENT is not a namespace problem. exec kills the
			// child on cancellation, so a caller that walked away (a
			// closed browser tab, a shed request) produces the very same
			// "signal: killed" for every remaining namespace. Reporting
			// 28 unreadable namespaces would be inventing evidence, and
			// worse, it is exactly the shape a real outage takes.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("view abandoned at namespace %s: %w", ns.Name, ctx.Err())
			}

			// Record and carry on. Aborting here would hide every OTHER
			// namespace behind one slow subprocess, which is both worse
			// for the operator and no safer: the sweeps below decline to
			// act on an incomplete view.
			view.Unreadable = append(view.Unreadable, NamespaceProblem{
				Namespace: ns.Name,
				Reason:    err.Error(),
			})

			continue
		}

		view.Tenants = append(view.Tenants, tenants...)
	}

	sort.Slice(view.Tenants, func(i, j int) bool {
		a, b := view.Tenants[i], view.Tenants[j]
		if a.Tenant.Namespace != b.Tenant.Namespace {
			return a.Tenant.Namespace < b.Tenant.Namespace
		}

		return a.Tenant.Release < b.Tenant.Release
	})

	return view, nil
}

// Find returns the tenant state for one identity, when the view holds it.
func (v *View) Find(namespace, release string) (TenantState, bool) {
	for i := range v.Tenants {
		if v.Tenants[i].Tenant.Namespace == namespace && v.Tenants[i].Tenant.Release == release {
			return v.Tenants[i], true
		}
	}

	return TenantState{}, false
}

// Live returns the live tenant set, keyed by identity — what artifact
// orphanhood is decided against.
func (v *View) Live() map[Tenant]bool {
	live := make(map[Tenant]bool, len(v.Tenants))
	for i := range v.Tenants {
		live[v.Tenants[i].Tenant] = true
	}

	return live
}

// namespaceTenants lists one namespace's releases, groups the rings,
// and merges in the ledger labels.
func (e *Engine) namespaceTenants(ctx context.Context, ns Namespace) ([]TenantState, error) {
	releases, err := e.Helm.ListReleases(ctx, ns.Name)
	if err != nil {
		return nil, fmt.Errorf("list helm releases in %s: %w", ns.Name, err)
	}

	if len(releases) == 0 {
		return nil, nil
	}

	secrets, err := e.Kube.ReleaseSecrets(ctx, ns.Name)
	if err != nil {
		return nil, fmt.Errorf("list release secrets in %s: %w", ns.Name, err)
	}

	byRelease := make(map[string]ReleaseSecret, len(secrets))
	for _, s := range secrets {
		byRelease[s.Release] = s
	}

	groups := map[string][]Release{}

	for _, rel := range releases {
		install := installOf(rel.Name)
		groups[install] = append(groups[install], rel)
	}

	tenants := make([]TenantState, 0, len(groups))

	for install, members := range groups {
		// App, then infra, then db, deterministically.
		sort.Slice(members, func(i, j int) bool {
			if o1, o2 := ringOrder(members[i].Name), ringOrder(members[j].Name); o1 != o2 {
				return o1 < o2
			}

			return members[i].Name < members[j].Name
		})

		state := TenantState{
			Tenant:   Tenant{Namespace: ns.Name, Release: install},
			Tier:     ns.Tier,
			Releases: members,
		}

		for _, rel := range members {
			if rel.Updated.After(state.LastActivity) {
				state.LastActivity = rel.Updated
			}

			// A release whose "updated" stamp refused to parse holds the
			// tenant the same way a broken ledger label does: unreadable
			// age, no deletion, problem surfaced.
			if rel.UpdatedProblem != "" {
				state.LedgerProblems = append(state.LedgerProblems,
					fmt.Sprintf("release %s: %s", rel.Name, rel.UpdatedProblem))
			}
		}

		e.mergeActivity(&state, byRelease)
		e.mergeLedger(&state, byRelease)

		// The claim Lease, read fail-OPEN: one kubectl get per tenant
		// per tick — tenant counts are small, and batching would buy
		// nothing but a second parsing path.
		if lease, err := e.Kube.Lease(ctx, ns.Name, "gemaal-claim-"+install); err == nil {
			state.Claim = lease
		}

		// Effective TTL: the ledger's own when present, the tier default
		// otherwise. The tier is configured — View only admits
		// configured tiers — so the default exists, except in a by-lane
		// tier, whose TTL is the one of the tenant's lane's tier.
		tierTTL, _ := e.Config.TierTTL(ns.Tier)

		if e.Config.TierByLane(ns.Tier) {
			tierTTL = e.laneTierTTL(&state)
		}

		switch {
		case state.NoTTL():
			// No TTL at all, not even a ledger label's: a tenant that is
			// nobody's lane is never deleted.
			state.TTLSource = "none"
		case state.Ledger.TTL > 0:
			state.TTL = state.Ledger.TTL
			state.TTLSource = "label"
		case e.Config.TierByLane(ns.Tier):
			state.TTL = tierTTL
			state.TTLSource = "lane-tier"
		default:
			state.TTL = tierTTL
			state.TTLSource = "tier-default"
		}

		tenants = append(tenants, state)
	}

	return tenants, nil
}

// laneTierTTL resolves a by-lane tenant's TTL: the lane is read off the
// release family (pkg/lane: <app>-<lane>, -infra, -db), its tier is the
// lane's (emp- → employee, ci- → ci), and that tier's TTL is the
// tenant's. A tenant with no lane is Unattributed; a lane whose tier is
// not configured, or is itself by-lane, is a LaneTierProblem. Neither
// has a TTL and neither is ever deleted.
func (e *Engine) laneTierTTL(state *TenantState) time.Duration {
	_, l, ok := lane.SplitRelease(state.Tenant.Release)
	if !ok {
		state.Unattributed = true

		return 0
	}

	state.Lane = l.Name

	tier := l.Tier()

	ttl, known := e.Config.TierTTL(tier)

	switch {
	case !known:
		state.LaneTierProblem = fmt.Sprintf("lane %s is tier %q, which the configuration has no tier for", l.Name, tier)
	case e.Config.TierByLane(tier):
		state.LaneTierProblem = fmt.Sprintf("lane %s is tier %q, which is itself by-lane and has no TTL", l.Name, tier)
	default:
		return ttl
	}

	return 0
}

// mergeActivity folds the lane's last-activity stamp into the tenant's
// age: age is now minus the newer of the helm last-updated time (already
// in LastActivity) and the newest stamp on the ring's release Secrets. A
// wake touches no helm release, so the stamp is what tells the engine a
// slept lane was in use. An unreadable stamp holds the tenant, like any
// broken ledger value; a stamp from the future is the same.
func (e *Engine) mergeActivity(state *TenantState, secrets map[string]ReleaseSecret) {
	key := e.Config.LastActivityKey()

	for _, rel := range state.Releases {
		raw := secrets[rel.Name].Annotations[key]
		if raw == "" {
			continue
		}

		stamp, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			state.LedgerProblems = append(state.LedgerProblems,
				fmt.Sprintf("last-activity annotation %q on release %s does not parse (want RFC 3339)", raw, rel.Name))

			continue
		}

		if stamp.After(e.now().Add(activitySkew)) {
			state.LedgerProblems = append(state.LedgerProblems,
				fmt.Sprintf("last-activity annotation %q on release %s is in the future", raw, rel.Name))

			continue
		}

		if stamp.After(state.ActivityStamp) {
			state.ActivityStamp = stamp
		}
	}

	if state.ActivityStamp.After(state.LastActivity) {
		state.LastActivity = state.ActivityStamp
	}
}

// mergeLedger reads the ledger off the ring's release Secrets. Per label,
// the app release's stamp wins over the infra release's, and the infra
// release's over the database release's — one deterministic rule (ring
// order), documented rather than discovered.
func (e *Engine) mergeLedger(state *TenantState, secrets map[string]ReleaseSecret) {
	ttlKey, keepKey, execKey := e.Config.Labels()

	value := func(key string) string {
		for _, rel := range state.Releases { // app first (sorted by ring order)
			if s, ok := secrets[rel.Name]; ok {
				if v, ok := s.Labels[key]; ok && v != "" {
					return v
				}
			}
		}

		return ""
	}

	if raw := value(ttlKey); raw != "" {
		ttl, err := time.ParseDuration(raw)
		if err != nil || ttl <= 0 {
			state.LedgerProblems = append(state.LedgerProblems,
				fmt.Sprintf("ttl label %q does not parse as a positive duration", raw))
		} else {
			state.Ledger.TTL = ttl
		}
	}

	if raw := value(keepKey); raw != "" {
		keep, err := parseKeepUntil(raw)
		if err != nil {
			state.LedgerProblems = append(state.LedgerProblems,
				fmt.Sprintf("keep-until label %q does not parse (want %s)", raw, KeepUntilLayout))
		} else {
			state.Ledger.KeepUntil = keep
			e.readSleepHold(state, secrets, keepKey, raw)
		}
	}

	state.Ledger.ExecutionID = value(execKey)
}

// readSleepHold reads the sleep-hold marker off the Secret that supplied
// the keep-until in force. The hold is the harness's own (a sleep, or the
// short hold a wake leaves) only while the marker still EQUALS the
// keep-until: a person's checkout, or the engine's own StampKeepUntil,
// overwrites the value and leaves a stale marker, which says nothing.
//
// A hold of that kind expires the slept lane at its keep-until — never by
// age while it holds — and is capped: it counts for at most hold.max past
// the lane's last-activity stamp, which sleep writes just after the hold.
//
// A hold with no stamp (written by a client that does not stamp) is capped
// only in a by-lane namespace, from helm's last-updated time, so the cap is
// max(helm updated, last-activity) + hold.max there and the plan says
// "legacy hold, capped from helm updated". In every other tier such a hold
// has no anchor to cap against and stands as written: those namespaces
// already carry sleep holds today, and capping them from helm updated
// would expire a hold written after a long-idle upgrade earlier than it
// does now.
func (e *Engine) readSleepHold(state *TenantState, secrets map[string]ReleaseSecret, keepKey, raw string) {
	markKey := e.Config.SleepHoldKey()

	for _, rel := range state.Releases { // the same order value() reads in
		s, ok := secrets[rel.Name]
		if !ok || s.Labels[keepKey] != raw {
			continue
		}

		if s.Labels[markKey] != raw {
			return
		}

		state.SleepHeld = true

		anchor := state.ActivityStamp

		if anchor.IsZero() && e.Config.TierByLane(state.Tier) {
			// state.LastActivity is helm's newest last-updated time here:
			// mergeActivity only raises it with a stamp, and there is none.
			anchor = state.LastActivity
			state.SleepHoldNote = LegacyHoldNote
		}

		if !anchor.IsZero() {
			if limit := anchor.Add(e.Config.Hold.Max.Std()); state.Ledger.KeepUntil.After(limit) {
				state.Ledger.KeepUntil = limit
			}
		}

		return
	}
}

// parseKeepUntil accepts the label-safe layout.
func parseKeepUntil(raw string) (time.Time, error) {
	return time.Parse(KeepUntilLayout, raw)
}

// FormatKeepUntil renders a keep-until stamp in the label-safe layout.
func FormatKeepUntil(t time.Time) string {
	return t.UTC().Format(KeepUntilLayout)
}

// StampKeepUntil writes the keep-until label onto every ring member's
// newest release Secret — any member surviving alone still carries the
// hold. A tenant with no releases cannot be stamped.
func (e *Engine) StampKeepUntil(ctx context.Context, tenant Tenant, until time.Time) error {
	secrets, err := e.Kube.ReleaseSecrets(ctx, tenant.Namespace)
	if err != nil {
		return fmt.Errorf("list release secrets in %s: %w", tenant.Namespace, err)
	}

	_, keepKey, _ := e.Config.Labels()
	stamp := map[string]string{keepKey: FormatKeepUntil(until)}

	stamped := 0

	for _, s := range secrets {
		if installOf(s.Release) != tenant.Release {
			continue
		}

		if err := e.Kube.LabelSecret(ctx, tenant.Namespace, s.Name, stamp); err != nil {
			return fmt.Errorf("label secret %s/%s: %w", tenant.Namespace, s.Name, err)
		}

		stamped++
	}

	if stamped == 0 {
		return fmt.Errorf("tenant %s has no release secrets to stamp", tenant)
	}

	e.log().InfoContext(ctx, "keep-until stamped",
		"namespace", tenant.Namespace,
		"release", tenant.Release,
		"keep_until", FormatKeepUntil(until),
		"secrets", stamped,
	)

	return nil
}
