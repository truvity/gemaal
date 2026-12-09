// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package lane

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Suffixes of the names a lane derives.
const (
	// InfraSuffix ends the infra (ring 2) release of a lane.
	InfraSuffix = "-infra"

	// DBSuffix ends the database release of a lane.
	DBSuffix = "-db"

	// ClusterSuffix ends the lane's CloudNativePG Cluster: <lane>-pg,
	// the same for every product.
	ClusterSuffix = "-pg"

	// IssuerSuffix ends the cnpg-database client Issuer: <cluster>-client.
	IssuerSuffix = "-client"

	// CASecretSuffix ends the cluster CA Secret: <cluster>-ca.
	CASecretSuffix = "-ca"

	// GrantsSuffix ends the cnpg-database grants Job:
	// <cluster>-<component>-<lane>-grants.
	GrantsSuffix = "-grants"
)

// Limits on a derived name.
const (
	// MaxRelease is Helm's cap on a release name; it holds for the
	// application release and its -infra and -db companions.
	MaxRelease = 53

	// MaxCluster is CloudNativePG's cap on a Cluster name (its admission
	// webhook).
	MaxCluster = 50

	// MaxDefault is the cap on every other derived name, and the default
	// of a product pattern: a Kubernetes label value, which a Job name
	// becomes on its Pod.
	MaxDefault = 63
)

// Role names for the derived names that Names always computes.
const (
	RoleRelease      = "release"
	RoleInfraRelease = "infra release"
	RoleDBRelease    = "db release"
	RoleCluster      = "Cluster"
	RoleGrantsJob    = "grants Job"
	RoleIssuer       = "Issuer"
	RoleCASecret     = "CA Secret"
)

// Pattern is a product-specific derived name from gemaal.yaml
// `names: [{pattern, max}]`, bounded like the built-in ones. The pattern
// may use {app}, {component}, {lane}, {release}, {infraRelease},
// {dbRelease} and {cluster}. Max defaults to MaxDefault.
type Pattern struct {
	Pattern string `yaml:"pattern"`
	Max     int    `yaml:"max"`
}

// placeholder is one {name} of a Pattern.
var placeholder = regexp.MustCompile(`\{([^{}]*)\}`)

var placeholders = map[string]struct{}{
	"app": {}, "component": {}, "lane": {}, "release": {},
	"infraRelease": {}, "dbRelease": {}, "cluster": {},
}

// Validate asserts a pattern: non-empty, only known placeholders, a
// non-negative max.
func (p Pattern) Validate() error {
	if p.Pattern == "" {
		return errors.New("names: empty pattern")
	}

	if p.Max < 0 {
		return fmt.Errorf("names: pattern %q: max %d is negative", p.Pattern, p.Max)
	}

	for _, m := range placeholder.FindAllStringSubmatch(p.Pattern, -1) {
		if _, ok := placeholders[m[1]]; !ok {
			return fmt.Errorf("names: pattern %q: unknown placeholder {%s} (want {app}, {component}, {lane}, {release}, {infraRelease}, {dbRelease}, {cluster})",
				p.Pattern, m[1])
		}
	}

	if rest := placeholder.ReplaceAllString(p.Pattern, ""); strings.ContainsAny(rest, "{}") {
		return fmt.Errorf("names: pattern %q: unbalanced brace", p.Pattern)
	}

	return nil
}

// ValidatePatterns validates every pattern of a gemaal.yaml `names` list.
func ValidatePatterns(patterns []Pattern) error {
	for _, p := range patterns {
		if err := p.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// Spec is what Names derives a lane's names from.
type Spec struct {
	// App is the release family prefix: the application's name.
	App string

	// Component is the short token the db slot and the grants Job carry.
	// Empty means App.
	Component string

	// Lane is the lane name; it is parsed, so it must be in the grammar.
	Lane string

	// Patterns are the product's own derived names (gemaal.yaml names).
	Patterns []Pattern
}

// Derived is one extra name from a Pattern.
type Derived struct {
	Pattern string
	Name    string
	Max     int
}

// Names is every name derived from one lane of one app. The release
// family is <app>-<lane>[-infra|-db]; the Cluster is <lane>-pg for every
// product.
type Names struct {
	Lane         Lane
	App          string
	Component    string
	Release      string
	InfraRelease string
	DBRelease    string
	Cluster      string
	GrantsJob    string
	Issuer       string
	CASecret     string

	// Extra are the names of Spec.Patterns, in order.
	Extra []Derived
}

// BudgetError is one derived name over its limit. Names joins them, so a
// caller can read every overflow at once with errors.As on each.
type BudgetError struct {
	// Role says what the name is: "grants Job", "release", a pattern.
	Role string

	// Name is the offending derived name.
	Name string

	// Max is its limit.
	Max int
}

// Error implements error.
func (e *BudgetError) Error() string {
	return fmt.Sprintf("derived %s name %q is %d characters, over the %d-character limit", e.Role, e.Name, len(e.Name), e.Max)
}

// Names derives and checks every name of a lane. The lane must be in the
// grammar and the app a valid name; any derived name over its limit is
// returned as a *BudgetError (all of them, joined) and the Names value is
// still filled in, so a caller can print what was derived.
func (s Spec) Names() (Names, error) {
	l, err := Parse(s.Lane)
	if err != nil {
		return Names{}, err
	}

	if s.App == "" {
		return Names{}, errors.New("lane: empty app")
	}

	if !componentShape.MatchString(s.App) {
		return Names{}, fmt.Errorf("lane: app %q is not a valid name (lowercase alphanumerics and -, starting with a letter, ending alphanumeric)", s.App)
	}

	component := s.Component
	if component == "" {
		component = s.App
	}

	if !componentShape.MatchString(component) {
		return Names{}, fmt.Errorf("lane: component %q is not a valid name (lowercase alphanumerics and -, starting with a letter, ending alphanumeric)", component)
	}

	if err := ValidatePatterns(s.Patterns); err != nil {
		return Names{}, err
	}

	release := s.App + "-" + l.Name
	cluster := l.Name + ClusterSuffix

	n := Names{
		Lane:         l,
		App:          s.App,
		Component:    component,
		Release:      release,
		InfraRelease: release + InfraSuffix,
		DBRelease:    release + DBSuffix,
		Cluster:      cluster,
		GrantsJob:    cluster + "-" + component + "-" + l.Name + GrantsSuffix,
		Issuer:       cluster + IssuerSuffix,
		CASecret:     cluster + CASecretSuffix,
	}

	var errs []error

	check := func(role, name string, limit int) {
		if len(name) > limit {
			errs = append(errs, &BudgetError{Role: role, Name: name, Max: limit})
		}
	}

	check(RoleRelease, n.Release, MaxRelease)
	check(RoleInfraRelease, n.InfraRelease, MaxRelease)
	check(RoleDBRelease, n.DBRelease, MaxRelease)
	check(RoleCluster, n.Cluster, MaxCluster)
	check(RoleGrantsJob, n.GrantsJob, MaxDefault)
	check(RoleIssuer, n.Issuer, MaxDefault)
	check(RoleCASecret, n.CASecret, MaxDefault)

	repl := strings.NewReplacer(
		"{app}", n.App, "{component}", n.Component, "{lane}", l.Name, "{release}", n.Release,
		"{infraRelease}", n.InfraRelease, "{dbRelease}", n.DBRelease, "{cluster}", n.Cluster,
	)

	for _, p := range s.Patterns {
		limit := p.Max
		if limit == 0 {
			limit = MaxDefault
		}

		d := Derived{Pattern: p.Pattern, Name: repl.Replace(p.Pattern), Max: limit}
		n.Extra = append(n.Extra, d)

		check("pattern "+p.Pattern, d.Name, limit)
	}

	return n, errors.Join(errs...)
}
