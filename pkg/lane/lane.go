// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

// Package lane is the one source of truth for the lane grammar and for
// every name derived from a lane.
//
// A lane is one party's slice of a shared installation namespace: a
// person (emp-<slug>) or one CI run (ci-<run id>). The harness (client),
// the engine's sweeps and the name budget all read the same rules from
// here, so they cannot drift apart:
//
//	slug      = [a-z][a-z0-9]{1,11}        2-12 characters, NO hyphen
//	emp lane  = emp-<slug>                 at most 16 characters
//	ci lane   = ci-<run id>                run id = 1-12 digits, no attempt
//
// The slug has no hyphen. That makes a lane the last two hyphen-separated
// segments of a release named <component>-<lane>, so SplitRelease needs no
// guessing, and it rules out by construction a slug that ends in the
// "-db" or "-infra" of a companion release, or that reads as another lane
// ("wallet-emp-ci-5").
package lane

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// PrefixEmployee starts the lane of a person.
	PrefixEmployee = "emp-"

	// PrefixCI starts the lane of a CI run.
	PrefixCI = "ci-"

	// MaxLen is the longest lane. It is the Wallet's budget: its grants
	// Job, "<lane>-pg-wallet-<lane>-grants", is then 50 characters, well
	// inside the 63 a Pod label allows.
	MaxLen = 16
)

// Tier names, as TierForLane returns them. They are the same strings as
// the harness's TierEmployee / TierCI / TierUnknown.
const (
	// TierEmployee is the tier of an emp-<slug> lane.
	TierEmployee = "employee"

	// TierCI is the tier of a ci-<run id> lane.
	TierCI = "ci"

	// TierUnknown is the tier of anything that is not a lane.
	TierUnknown = "unknown"
)

var (
	// employeeShape is an employee lane: emp-, then a slug.
	employeeShape = regexp.MustCompile(`^emp-[a-z][a-z0-9]{1,11}$`)

	// ciShape is a CI lane: ci-, then the run id (no attempt, so a re-run
	// of the same run reuses its lane).
	ciShape = regexp.MustCompile(`^ci-[0-9]{1,12}$`)

	// componentShape is a component or app name: an RFC 1123 label that
	// starts with a letter (a CloudNativePG Cluster name is a DNS-1035
	// label, and the release family prefixes the app).
	componentShape = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
)

// Kind is the sort of lane.
type Kind string

const (
	// KindEmployee is an emp-<slug> lane.
	KindEmployee Kind = "employee"

	// KindCI is a ci-<run id> lane.
	KindCI Kind = "ci"
)

// Lane is a parsed, valid lane.
type Lane struct {
	// Name is the whole lane, "emp-jdoe" or "ci-123".
	Name string

	// Kind says which of the two forms Name is.
	Kind Kind

	// ID is the slug (employee) or the run id (CI).
	ID string
}

// String is the lane's name.
func (l Lane) String() string { return l.Name }

// Tier is the lane's tier: employee for emp-, ci for ci-.
func (l Lane) Tier() string {
	if l.Kind == KindEmployee {
		return TierEmployee
	}

	return TierCI
}

// Reason says why a lane was refused.
type Reason string

const (
	// ReasonEmpty is the empty string.
	ReasonEmpty Reason = "empty"

	// ReasonShape is a lane outside the grammar.
	ReasonShape Reason = "bad shape"

	// ReasonTooLong is a lane longer than MaxLen.
	ReasonTooLong Reason = "too long"
)

// Error is the typed refusal of Parse and Validate. Test it with
// errors.As and read Reason.
type Error struct {
	// Lane is the refused input.
	Lane string

	// Reason is the class of the refusal.
	Reason Reason

	// Detail says what the grammar wants instead.
	Detail string
}

// Error implements error.
func (e *Error) Error() string {
	if e.Reason == ReasonEmpty {
		return "lane: empty lane: " + e.Detail
	}

	return fmt.Sprintf("lane %q: %s: %s", e.Lane, e.Reason, e.Detail)
}

// Parse parses a lane name, returning an *Error that names the reason
// when it is outside the grammar.
func Parse(name string) (Lane, error) {
	if name == "" {
		return Lane{}, &Error{Reason: ReasonEmpty, Detail: "want emp-<slug> or ci-<run id>"}
	}

	var kind Kind

	switch {
	case strings.HasPrefix(name, PrefixEmployee):
		kind = KindEmployee
	case strings.HasPrefix(name, PrefixCI):
		kind = KindCI
	default:
		return Lane{}, &Error{Lane: name, Reason: ReasonShape,
			Detail: fmt.Sprintf("must start with %q or %q", PrefixEmployee, PrefixCI)}
	}

	if len(name) > MaxLen {
		return Lane{}, &Error{Lane: name, Reason: ReasonTooLong,
			Detail: fmt.Sprintf("%d characters, over the %d-character bound", len(name), MaxLen)}
	}

	switch kind {
	case KindEmployee:
		if !employeeShape.MatchString(name) {
			return Lane{}, &Error{Lane: name, Reason: ReasonShape,
				Detail: "an employee lane is emp-<slug>, the slug 2-12 characters of [a-z0-9] starting with a letter, no hyphen"}
		}

		return Lane{Name: name, Kind: kind, ID: strings.TrimPrefix(name, PrefixEmployee)}, nil
	default:
		if !ciShape.MatchString(name) {
			return Lane{}, &Error{Lane: name, Reason: ReasonShape,
				Detail: "a CI lane is ci-<run id>, 1-12 digits, no attempt"}
		}

		return Lane{Name: name, Kind: kind, ID: strings.TrimPrefix(name, PrefixCI)}, nil
	}
}

// Validate reports whether name is a lane; the error is an *Error.
func Validate(name string) error {
	_, err := Parse(name)

	return err
}

// ValidateComponent reports whether name is an app or component name: a
// lowercase RFC 1123 label that starts with a letter.
func ValidateComponent(name string) error {
	if !componentShape.MatchString(name) {
		return fmt.Errorf("%q is not a valid name (lowercase alphanumerics and -, starting with a letter, ending alphanumeric)", name)
	}

	return nil
}

// TierForLane derives the tier from a lane name by its prefix: emp- →
// employee, ci- → ci, anything else (the empty string included) →
// unknown. It does not validate: it is the cheap form for a name that
// was validated where it came in.
func TierForLane(name string) string {
	switch {
	case strings.HasPrefix(name, PrefixEmployee):
		return TierEmployee
	case strings.HasPrefix(name, PrefixCI):
		return TierCI
	default:
		return TierUnknown
	}
}

// SplitRelease splits a helm release named <component>-<lane> into its
// component and lane. A lane is always the last two hyphen-separated
// segments (a slug has no hyphen), so the split is unambiguous. ok is
// false for a release outside the grammar: a primary or preview release,
// a lane the grammar refuses, or one with no valid component in front.
func SplitRelease(release string) (component string, l Lane, ok bool) {
	segs := strings.Split(release, "-")
	if len(segs) < 3 {
		return "", Lane{}, false
	}

	n := len(segs)

	l, err := Parse(segs[n-2] + "-" + segs[n-1])
	if err != nil {
		return "", Lane{}, false
	}

	component = strings.Join(segs[:n-2], "-")
	if !componentShape.MatchString(component) {
		return "", Lane{}, false
	}

	return component, l, true
}

// SplitDBRelease is SplitRelease for a lane's database release,
// <component>-<lane>-db.
func SplitDBRelease(release string) (component string, l Lane, ok bool) {
	base, found := strings.CutSuffix(release, DBSuffix)
	if !found {
		return "", Lane{}, false
	}

	return SplitRelease(base)
}

// FromRelease returns the lane of any helm release of a lane's family:
// the application release <component>-<lane>, its infra release
// <component>-<lane>-infra, or a database release <slot>-<lane>-db. The
// companion suffix is stripped first, then the name must split by
// SplitRelease; a release outside the grammar (a primary or preview
// release, a name like <component>-<lane>-<word>-db whose base does not
// end in a lane) has no lane and ok is false.
func FromRelease(release string) (l Lane, ok bool) {
	base, found := strings.CutSuffix(release, InfraSuffix)
	if !found {
		base = strings.TrimSuffix(release, DBSuffix)
	}

	_, l, ok = SplitRelease(base)

	return l, ok
}
