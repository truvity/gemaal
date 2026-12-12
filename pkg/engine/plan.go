package engine

import (
	"sort"
	"strings"
	"time"

	"github.com/truvity/gemaal/pkg/lane"
)

const (
	// KindHelmRelease is one Helm release (one member of a ring).
	KindHelmRelease Kind = "helm-release"
	// KindS3Prefix is a tenant's "<ns>/<rel>/" prefix in a test bucket.
	KindS3Prefix Kind = "s3-prefix"
	// KindSSMPrefix is a tenant's "/test/<ns>/<rel>/" parameter subtree.
	KindSSMPrefix Kind = "ssm-prefix"
	// KindCNPGDatabase is a CloudNativePG Database object an ephemeral
	// database release left behind (postgresql.cnpg.io databases).
	KindCNPGDatabase Kind = "cnpg-database"
	// KindCNPGDatabaseRole is a CloudNativePG DatabaseRole object an
	// ephemeral database release left behind (postgresql.cnpg.io
	// databaseroles).
	KindCNPGDatabaseRole Kind = "cnpg-database-role"

	// RuleTTLExpired — the tenant's TTL (from last activity) has passed
	// and no keep-until holds it.
	RuleTTLExpired Rule = "ttl-expired"
	// RuleOrphanGrace — the artifact's tenant has no Helm release and the
	// artifact has been idle longer than the grace period.
	RuleOrphanGrace Rule = "orphaned-past-grace"

	// KeepReleaseLive — the artifact's tenant still has a Helm release.
	KeepReleaseLive KeepReason = "release-live"
	// KeepWithinTTL — a tenant that has not yet outlived its TTL.
	KeepWithinTTL KeepReason = "within-ttl"
	// KeepClaimLive — a live harness claim Lease holds the tenant: a
	// suite is running against it RIGHT NOW, and TTL age is measured
	// from helm activity, which a SKIP_DEPLOY run against an old
	// standing install never refreshes. Without this, the sweeper was
	// the one actor the claim did not bind.
	KeepClaimLive KeepReason = "claim-live"

	// KeepUntilHolds — a keep-until label in the future holds the tenant,
	// whatever its TTL says.
	KeepUntilHolds KeepReason = "keep-until-holds"
	// KeepSleepHold — the keep-until that holds the tenant is the
	// harness's own sleep (or wake) hold, marked with the sleep-hold
	// label. Age does not expire a slept lane: its hold does, capped at
	// hold.max from its last-activity stamp.
	KeepSleepHold KeepReason = "sleep-hold"
	// KeepUnattributed — a tenant (or artifact) in a by-lane tier whose
	// name carries no lane (pkg/lane): nobody's lane, so nobody's TTL.
	// Reported, never deleted.
	KeepUnattributed KeepReason = "unattributed"
	// KeepLaneTierUnconfigured — a by-lane tenant whose lane names a tier
	// (employee, ci) the configuration has no TTL for. Reported, never
	// deleted.
	KeepLaneTierUnconfigured KeepReason = "lane-tier-unconfigured"
	// KeepWithinGrace — an orphan that has not yet been idle long enough.
	KeepWithinGrace KeepReason = "within-grace"
	// KeepLedgerUnparseable — a ledger label or a release's "updated"
	// timestamp refused to parse. The safe direction is a hold — never
	// "assume it is old" — and the problem is recorded so an operator
	// sees the broken stamp.
	KeepLedgerUnparseable KeepReason = "ledger-unparseable"
	// KeepOutOfReach — an artifact whose tenant namespace is not selected
	// by the tier configuration. Reported, never deleted, so the
	// operator can see the root has occupants the engine is not
	// responsible for.
	KeepOutOfReach KeepReason = "out-of-reach"
	// KeepUnknownTenantShape — an object in an allow-listed root that
	// does not decompose into (namespace, release). Never deleted: the
	// engine only collects things it can attribute to a tenant.
	KeepUnknownTenantShape KeepReason = "unknown-tenant-shape"
	// KeepNotEphemeral — a CloudNativePG object that no ephemeral
	// database release owns: no helm release annotation, or a release
	// name outside the ephemeral grammar (a primary or preview lane's).
	// Never deleted, whatever its age.
	KeepNotEphemeral KeepReason = "not-ephemeral"
	// KeepDeleting — the object already carries a deletion timestamp:
	// its finalizer is the operator's to finish, not the sweep's.
	KeepDeleting KeepReason = "deleting"

	// LegacyHoldNote is TenantState.SleepHoldNote of a sleep hold with no
	// last-activity stamp in a by-lane namespace: it is capped from helm's
	// last-updated time instead.
	LegacyHoldNote = "legacy hold, capped from helm updated"

	// infraSuffix is the ring2 release suffix. Components on this model
	// install as a RING of Helm releases: "<rel>-db" (the platform
	// database release: a database and its roles in a cluster the
	// namespace shares), "<rel>-infra" (ring2: queues, claims, buckets)
	// and "<rel>" (ring3: the application). All belong to one tenant;
	// ring3 is uninstalled before ring2, and ring2 before the database
	// release, or each one's finalizers block on what is still running
	// above it.
	infraSuffix = "-infra"

	// dbSuffix is the platform database release suffix: the last ring
	// member to go, after the application and its infrastructure have
	// stopped connecting to the database.
	dbSuffix = "-db"
)

type (
	// Kind is the type of artifact an Item describes.
	Kind string

	// Rule names the garbage rule that matched.
	Rule string

	// KeepReason names why an item was left alone.
	KeepReason string

	// Tenant is the tenancy identity: everything else derives from it.
	Tenant struct {
		Namespace string `json:"namespace" yaml:"namespace"`
		Release   string `json:"release"   yaml:"release"`
	}

	// Ledger is the parsed label state of one tenant: what the install
	// stamped on its release Secrets.
	Ledger struct {
		// TTL is the tenant's own ttl label; zero means absent (the
		// tier default applies).
		TTL time.Duration `json:"ttl" yaml:"ttl"`

		// KeepUntil holds the tenant until an absolute time; zero means
		// absent.
		KeepUntil time.Time `json:"keep_until" yaml:"keepUntil"`

		// ExecutionID tags the test run that last touched the tenant.
		ExecutionID string `json:"execution_id" yaml:"executionID"`
	}

	// TenantState is one watched installation with its derived state:
	// the console's row and the plan's input.
	TenantState struct {
		Tenant Tenant `json:"tenant" yaml:"tenant"`

		// Tier is the namespace's tier label value.
		Tier string `json:"tier" yaml:"tier"`

		// Releases are the ring members in ring order: app, infra, db. A
		// lane tenant of a by-lane tier holds every release of the lane:
		// all its apps, then all its infra releases, then all its databases.
		Releases []Release `json:"releases" yaml:"releases"`

		// Ledger is the merged label state (app wins over infra, infra
		// over db).
		Ledger Ledger `json:"ledger" yaml:"ledger"`

		// LedgerProblems records unparseable tenant state: ledger labels
		// or a release's "updated" timestamp. A tenant with any is HELD,
		// never deleted.
		LedgerProblems []string `json:"ledger_problems,omitempty" yaml:"ledgerProblems,omitempty"`

		// LastActivity is the tenant's last activity: the newer of the
		// newest last-deployed time across the ring (an upgrade of any
		// member is activity on the tenant) and the lane's last-activity
		// stamp (ActivityStamp), which a wake leaves without touching helm.
		LastActivity time.Time `json:"last_activity" yaml:"lastActivity"`

		// ActivityStamp is the newest <labelDomain>/last-activity
		// annotation across the ring's newest release Secrets; zero when
		// none is stamped.
		ActivityStamp time.Time `json:"activity_stamp,omitempty" yaml:"activityStamp,omitempty"`

		// SleepHeld says the keep-until that is in force is the harness's
		// own sleep or wake hold (the sleep-hold label names it). Such a
		// hold is capped at hold.max past ActivityStamp.
		SleepHeld bool `json:"sleep_held,omitempty" yaml:"sleepHeld,omitempty"`

		// SleepHoldNote says how the sleep hold was capped when it is not
		// by a last-activity stamp: LegacyHoldNote.
		SleepHoldNote string `json:"sleep_hold_note,omitempty" yaml:"sleepHoldNote,omitempty"`

		// Lane is the lane (emp-<slug> or ci-<run id>) the tenant IS, set
		// in by-lane tiers only. A tenant with a Lane is named by it
		// (Tenant.Release == Lane); a tenant of a by-lane tier with no
		// Lane is unattributed.
		Lane string `json:"lane,omitempty" yaml:"lane,omitempty"`

		// Unattributed is true for a tenant of a by-lane tier whose name
		// carries no lane. It has no TTL and is never expired.
		Unattributed bool `json:"unattributed,omitempty" yaml:"unattributed,omitempty"`

		// LaneTierProblem is set when the lane's tier has no TTL in the
		// configuration (or is itself by-lane). The tenant has no TTL and
		// is never expired.
		LaneTierProblem string `json:"lane_tier_problem,omitempty" yaml:"laneTierProblem,omitempty"`

		// TTL is the effective time-to-live: the ledger's when present,
		// else the tier default — for a by-lane tier, the tier of the
		// tenant's lane. Zero when there is none (Unattributed,
		// LaneTierProblem).
		TTL time.Duration `json:"effective_ttl" yaml:"effectiveTTL"`

		// TTLSource says which: "label", "tier-default" or "lane-tier".
		TTLSource string `json:"ttl_source" yaml:"ttlSource"`

		// Claim is the tenant's harness claim Lease, zero when absent
		// or unreadable — the lease read fails OPEN, like everywhere
		// else claims are consulted: they protect a running suite, and
		// an unreadable lease must degrade to pre-claim behavior.
		Claim Lease `json:"claim,omitempty" yaml:"claim,omitempty"`
	}

	// Item is one addressable unit the plan speaks about.
	Item struct {
		Kind   Kind   `json:"kind"   yaml:"kind"`
		Tenant Tenant `json:"tenant" yaml:"tenant"`

		// ID is the fully qualified address, for logs and for humans:
		// "emp-jdoe/myapp" for a release, "s3://devel-test/emp-jdoe/myapp/"
		// for a prefix, "/test/emp-jdoe/myapp/" for an SSM subtree.
		ID string `json:"id" yaml:"id"`

		// LastActivity is the newest timestamp observable for the item.
		LastActivity time.Time `json:"last_activity" yaml:"lastActivity"`

		// Age is now-LastActivity at plan time.
		Age time.Duration `json:"age" yaml:"age"`

		// Members counts the underlying objects (S3 keys, SSM
		// parameters). One for a Helm release.
		Members int `json:"members" yaml:"members"`

		// Names carries the underlying object names when they are few
		// enough to be worth naming (SSM parameters).
		Names []string `json:"names,omitempty" yaml:"names,omitempty"`

		// ReclaimPolicy is a CloudNativePG object's reclaim policy as
		// observed at plan time. Anything but "delete" is patched to
		// "delete" before the object goes, so PostgreSQL drops the
		// database or role too.
		ReclaimPolicy string `json:"reclaim_policy,omitempty" yaml:"reclaimPolicy,omitempty"`
	}

	// Action is a deletion the plan proposes, with the rule that
	// produced it. Order sequences deletions that must not race: ring3
	// (order 0) goes before ring2 (order 1), and ring2 before the
	// database release (order 2), so app pods drain before the infra
	// finalizers run and nothing connects when the database goes. A
	// failed member stops the tenant's later orders (Apply).
	Action struct {
		Item   Item   `json:"item"   yaml:"item"`
		Rule   Rule   `json:"rule"   yaml:"rule"`
		Reason string `json:"reason" yaml:"reason"`
		Order  int    `json:"order"  yaml:"order"`
	}

	// Kept is an item the plan looked at and left alone, with the
	// reason. A plan that only lists deletions is not auditable — the
	// operator needs to see that the held tenant WAS considered and
	// spared.
	Kept struct {
		Item   Item       `json:"item"   yaml:"item"`
		Reason KeepReason `json:"reason" yaml:"reason"`
	}

	// TargetProblem records a root the plan could not fully enumerate.
	// Artifact enumeration failures are non-fatal because they can only
	// ever REMOVE candidates: orphanhood is decided by the Helm release
	// set, which is enumerated completely or the plan fails outright.
	TargetProblem struct {
		Target string `json:"target" yaml:"target"`
		Err    string `json:"error"  yaml:"error"`
	}

	// Plan is what housekeeping would do. It is inert: producing one
	// mutates nothing, and Apply is the only thing that acts on it.
	Plan struct {
		GeneratedAt time.Time       `json:"generated_at"       yaml:"generatedAt"`
		Grace       time.Duration   `json:"grace"              yaml:"grace"`
		Namespaces  []string        `json:"namespaces"         yaml:"namespaces"`
		Tenants     []TenantState   `json:"tenants"            yaml:"tenants"`
		Delete      []Action        `json:"delete"             yaml:"delete"`
		Keep        []Kept          `json:"keep"               yaml:"keep"`
		Problems    []TargetProblem `json:"problems,omitempty" yaml:"problems,omitempty"`

		// byLane is the set of by-lane namespaces of this run, so the
		// artifact sweeps can tell a lane's artifact from a stranger's.
		byLane map[string]bool
	}
)

// String renders the tenant as namespace/release.
func (t Tenant) String() string { return t.Namespace + "/" + t.Release }

// Age is now minus last activity.
func (s TenantState) Age(at time.Time) time.Duration { return at.Sub(s.LastActivity) }

// ClaimLive reports whether the tenant's harness claim Lease is live at
// the given instant: a holder is named and the renewal has not aged out.
func (s TenantState) ClaimLive(at time.Time) bool {
	if s.Claim.Holder == "" {
		return false
	}

	return at.Before(s.Claim.RenewTime.Add(time.Duration(s.Claim.DurationSeconds) * time.Second))
}

// Held reports whether a keep-until (or an unparseable ledger, which is
// held on principle) protects the tenant at the given instant.
func (s TenantState) Held(at time.Time) bool {
	return len(s.LedgerProblems) > 0 || (!s.Ledger.KeepUntil.IsZero() && at.Before(s.Ledger.KeepUntil))
}

// NoTTL reports whether the tenant has no TTL to expire by: a tenant of
// a by-lane tier that is no lane's, or whose lane's tier is not
// configured. It is never expired.
func (s TenantState) NoTTL() bool {
	return s.Unattributed || s.LaneTierProblem != ""
}

// Expired reports whether the uniform TTL rule fires: TTL from last
// activity has passed and no keep-until holds. Keep-until takes
// precedence over TTL — that is the human override's whole point. A
// tenant with no TTL never expires.
func (s TenantState) Expired(at time.Time) bool {
	return !s.NoTTL() && !s.Held(at) && s.Age(at) > s.TTL
}

// Empty reports whether the plan would delete nothing.
func (p *Plan) Empty() bool { return len(p.Delete) == 0 }

// installOf strips a ring member's suffix: releases "<rel>",
// "<rel>-infra" and "<rel>-db" are the members of one tenant install.
// The suffix is the only source of membership and order — a label could
// be dropped by a later `helm upgrade`, a release name cannot.
func installOf(release string) string {
	if rel, ok := strings.CutSuffix(release, infraSuffix); ok {
		return rel
	}

	return strings.TrimSuffix(release, dbSuffix)
}

// tenantFor is the tenant a helm release belongs to.
//
// Outside a by-lane namespace it is the release's install (installOf), as
// it always was. In a by-lane namespace the tenant is the LANE: every
// release of the lane's family (<component>-<lane>, its -infra, and any
// <slot>-<lane>-db) belongs to one tenant, named by the lane, so one
// lane has one age, one TTL, one hold, one claim and one expiry. A
// release that does not read as <component>-<lane> keeps its install as
// its own tenant, which is unattributed and never deleted.
func tenantFor(namespace string, byLane bool, release string) Tenant {
	if byLane {
		if l, ok := lane.FromRelease(release); ok {
			return Tenant{Namespace: namespace, Release: l.Name}
		}
	}

	return Tenant{Namespace: namespace, Release: installOf(release)}
}

// hasInstall reports whether a lane tenant has a member installed under
// the given install name (<component>-<lane>): the name a harness claims,
// holds and decommissions by. A tenant that is not a lane's has none.
func (s TenantState) hasInstall(install string) bool {
	if s.Lane == "" {
		return false
	}

	for _, rel := range s.Releases {
		if installOf(rel.Name) == install {
			return true
		}
	}

	return false
}

// ringOrder sequences a ring's uninstall: ring3 ("<rel>") first so app
// pods drain, then ring2 ("<rel>-infra") whose finalizers would
// otherwise block on live workloads, then the database release
// ("<rel>-db"), once nothing above it still connects.
func ringOrder(release string) int {
	switch {
	case strings.HasSuffix(release, infraSuffix):
		return 1
	case strings.HasSuffix(release, dbSuffix):
		return 2
	default:
		return 0
	}
}

// sortActions orders deletions deterministically: by Order first (ring3
// before ring2), then by kind, namespace, release and ID so two plans of
// the same cluster are byte-identical.
func sortActions(actions []Action) {
	sort.SliceStable(actions, func(i, j int) bool {
		a, b := actions[i], actions[j]
		if a.Order != b.Order {
			return a.Order < b.Order
		}

		if a.Item.Kind != b.Item.Kind {
			return a.Item.Kind < b.Item.Kind
		}

		if a.Item.Tenant.Namespace != b.Item.Tenant.Namespace {
			return a.Item.Tenant.Namespace < b.Item.Tenant.Namespace
		}

		if a.Item.Tenant.Release != b.Item.Tenant.Release {
			return a.Item.Tenant.Release < b.Item.Tenant.Release
		}

		return a.Item.ID < b.Item.ID
	})
}

func sortKept(kept []Kept) {
	sort.SliceStable(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if a.Item.Kind != b.Item.Kind {
			return a.Item.Kind < b.Item.Kind
		}

		return a.Item.ID < b.Item.ID
	})
}

// splitTenantPath decomposes "<ns>/<rel>/rest..." into its tenant
// halves. It requires at least three segments: "<ns>/<rel>/" must be a
// container, never a record — a two-segment key is an object named
// "<ns>/<rel>", which is not a tenant prefix and is left alone.
func splitTenantPath(key string) (namespace, release string, ok bool) {
	parts := strings.SplitN(strings.TrimPrefix(key, "/"), "/", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}

	return parts[0], parts[1], true
}

func topSegment(key string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(key, "/"), "/")

	return seg
}

func roundAge(d time.Duration) time.Duration {
	return d.Round(time.Minute)
}
