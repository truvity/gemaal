// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package lane_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/lane"
)

func TestNamesWalletLongestLane(t *testing.T) {
	// The Wallet: component "wallet", the longest lane (16). The Cluster
	// is <lane>-pg for every product, so the grants Job is
	// <lane>-pg-wallet-<lane>-grants = 50 characters.
	const l = "emp-abcdefghijkl"

	require.Len(t, l, 16)

	n, err := lane.Spec{App: "wallet", Lane: l}.Names()
	require.NoError(t, err)

	assert.Equal(t, "wallet-"+l, n.Release)
	assert.Equal(t, "wallet-"+l+"-infra", n.InfraRelease)
	assert.Equal(t, "wallet-"+l+"-db", n.DBRelease)
	assert.Equal(t, l+"-pg", n.Cluster)
	assert.Equal(t, l+"-pg-wallet-"+l+"-grants", n.GrantsJob)
	assert.Len(t, n.GrantsJob, 50)
	assert.Equal(t, l+"-pg-client", n.Issuer)
	assert.Equal(t, l+"-pg-ca", n.CASecret)
	assert.Equal(t, l, n.Lane.Name)
	assert.Equal(t, "wallet", n.Component)
}

func TestNamesForAnEmployeeAndCI(t *testing.T) {
	n, err := lane.Spec{App: "url-shortener", Component: "us", Lane: "ci-9876543210"}.Names()
	require.NoError(t, err)

	assert.Equal(t, "url-shortener-ci-9876543210", n.Release)
	assert.Equal(t, "url-shortener-ci-9876543210-infra", n.InfraRelease)
	assert.Equal(t, "url-shortener-ci-9876543210-db", n.DBRelease)
	assert.Equal(t, "ci-9876543210-pg", n.Cluster)
	assert.Equal(t, "ci-9876543210-pg-us-ci-9876543210-grants", n.GrantsJob, "the component token, not the app")
	assert.Equal(t, "us", n.Component)
}

func TestNamesOverflow(t *testing.T) {
	const l = "emp-abcdefghijkl" // 16

	tests := []struct {
		name     string
		spec     lane.Spec
		wantRole string // "" = fits
		wantName string
	}{
		// grants Job = 2*16 + len(component) + 12 = 44 + c: 63 allows c = 19.
		{"component at the grants limit", lane.Spec{App: "a", Component: strings.Repeat("c", 19), Lane: l}, "", ""},
		{"component one over the grants limit",
			lane.Spec{App: "a", Component: strings.Repeat("c", 20), Lane: l},
			lane.RoleGrantsJob, l + "-pg-" + strings.Repeat("c", 20) + "-" + l + "-grants"},
		// infra release = app + 1 + 16 + 6 = 23 + a: 53 allows a = 30.
		{"app at the Helm limit", lane.Spec{App: strings.Repeat("a", 30), Component: "w", Lane: l}, "", ""},
		{"app one over the Helm limit",
			lane.Spec{App: strings.Repeat("a", 31), Component: "w", Lane: l},
			lane.RoleInfraRelease, strings.Repeat("a", 31) + "-" + l + "-infra"},
		{"product pattern over its max",
			lane.Spec{App: "wallet", Lane: l, Patterns: []lane.Pattern{{Pattern: "{release}-statistics-exporter", Max: 40}}},
			"pattern {release}-statistics-exporter", "wallet-" + l + "-statistics-exporter"},
		{"product pattern within its default",
			lane.Spec{App: "wallet", Lane: l, Patterns: []lane.Pattern{{Pattern: "{release}-stat"}}}, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, err := tt.spec.Names()
			if tt.wantRole == "" {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.NotEmpty(t, n.Release, "the derived names are still returned")

			var be *lane.BudgetError
			require.True(t, errors.As(err, &be))
			assert.Equal(t, tt.wantRole, be.Role)
			assert.Equal(t, tt.wantName, be.Name)
			assert.Contains(t, err.Error(), `"`+tt.wantName+`"`, "the error names the offending name")
			assert.Contains(t, err.Error(), " is "+strconv.Itoa(len(tt.wantName))+" characters", "... and its length")
		})
	}
}

func TestNamesJoinsEveryOverflow(t *testing.T) {
	_, err := lane.Spec{App: strings.Repeat("a", 40), Lane: "emp-abcdefghijkl"}.Names()
	require.Error(t, err)

	msg := err.Error()
	assert.Contains(t, msg, "derived release name")
	assert.Contains(t, msg, "derived infra release name")
	assert.Contains(t, msg, "derived db release name")
	assert.Contains(t, msg, "derived grants Job name")
}

func TestNamesPatterns(t *testing.T) {
	n, err := lane.Spec{
		App: "wallet", Lane: "emp-jdoe",
		Patterns: []lane.Pattern{
			{Pattern: "{release}-stat", Max: 63},
			{Pattern: "{cluster}-{component}-cache"},
			{Pattern: "{app}-{lane}-{infraRelease}-{dbRelease}"},
		},
	}.Names()
	require.NoError(t, err)

	require.Len(t, n.Extra, 3)
	assert.Equal(t, "wallet-emp-jdoe-stat", n.Extra[0].Name)
	assert.Equal(t, 63, n.Extra[0].Max)
	assert.Equal(t, "emp-jdoe-pg-wallet-cache", n.Extra[1].Name)
	assert.Equal(t, lane.MaxDefault, n.Extra[1].Max)
	assert.Equal(t, "wallet-emp-jdoe-wallet-emp-jdoe-infra-wallet-emp-jdoe-db", n.Extra[2].Name)
}

func TestNamesRefuse(t *testing.T) {
	tests := []struct {
		name string
		spec lane.Spec
		want string
	}{
		{"bad lane", lane.Spec{App: "wallet", Lane: "emp-j-doe"}, "bad shape"},
		{"long lane", lane.Spec{App: "wallet", Lane: "emp-abcdefghijklm"}, "too long"},
		{"empty lane", lane.Spec{App: "wallet"}, "empty"},
		{"no app", lane.Spec{Lane: "emp-jdoe"}, "empty app"},
		{"uppercase app", lane.Spec{App: "Wallet", Lane: "emp-jdoe"}, `app "Wallet"`},
		{"digit-first app", lane.Spec{App: "1wallet", Lane: "emp-jdoe"}, `app "1wallet"`},
		{"bad component", lane.Spec{App: "wallet", Component: "W", Lane: "emp-jdoe"}, `component "W"`},
		{"unknown placeholder", lane.Spec{App: "wallet", Lane: "emp-jdoe", Patterns: []lane.Pattern{{Pattern: "{nope}-x"}}}, "unknown placeholder {nope}"},
		{"negative max", lane.Spec{App: "wallet", Lane: "emp-jdoe", Patterns: []lane.Pattern{{Pattern: "{release}-x", Max: -1}}}, "negative"},
		{"empty pattern", lane.Spec{App: "wallet", Lane: "emp-jdoe", Patterns: []lane.Pattern{{}}}, "empty pattern"},
		{"unbalanced brace", lane.Spec{App: "wallet", Lane: "emp-jdoe", Patterns: []lane.Pattern{{Pattern: "{release-x"}}}, "unbalanced"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.spec.Names()
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidatePatterns(t *testing.T) {
	require.NoError(t, lane.ValidatePatterns(nil))
	require.NoError(t, lane.ValidatePatterns([]lane.Pattern{{Pattern: "{release}-stat", Max: 63}}))
	require.Error(t, lane.ValidatePatterns([]lane.Pattern{{Pattern: "{release}-stat"}, {Pattern: "{x}"}}))
}
