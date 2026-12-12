// Copyright 2026 Truvity B.V.. All rights reserved.
// SPDX-License-Identifier: MIT

package lane_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/truvity/gemaal/pkg/lane"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name   string
		reason lane.Reason // "" = valid
		kind   lane.Kind
		id     string
	}{
		// valid employee lanes: slug 2-12 chars, [a-z][a-z0-9]*
		{"emp-jdoe", "", lane.KindEmployee, "jdoe"},
		{"emp-ab", "", lane.KindEmployee, "ab"},
		{"emp-a1", "", lane.KindEmployee, "a1"},
		{"emp-abcdefghijkl", "", lane.KindEmployee, "abcdefghijkl"}, // 12-char slug, 16 total
		{"emp-ci5", "", lane.KindEmployee, "ci5"},
		{"emp-dbx", "", lane.KindEmployee, "dbx"},
		{"emp-db", "", lane.KindEmployee, "db"}, // no hyphen, so no collision with a -db companion
		// valid CI lanes: 1-12 digits
		{"ci-1", "", lane.KindCI, "1"},
		{"ci-9876543210", "", lane.KindCI, "9876543210"},
		{"ci-123456789012", "", lane.KindCI, "123456789012"}, // 12 digits, 15 total

		// refused
		{"", lane.ReasonEmpty, "", ""},
		{"jdoe", lane.ReasonShape, "", ""},
		{"emp-", lane.ReasonShape, "", ""},
		{"emp-a", lane.ReasonShape, "", ""},               // slug of 1
		{"emp-1abc", lane.ReasonShape, "", ""},            // starts with a digit
		{"emp-JDoe", lane.ReasonShape, "", ""},            // uppercase
		{"emp-j-doe", lane.ReasonShape, "", ""},           // hyphen in slug
		{"emp-jdoe-", lane.ReasonShape, "", ""},           // trailing dash
		{"emp-abcde-db", lane.ReasonShape, "", ""},        // companion suffix cannot be a slug
		{"emp-ci-5", lane.ReasonShape, "", ""},            // reads as lane ci-5
		{"emp-j_doe", lane.ReasonShape, "", ""},           // underscore
		{"ci-", lane.ReasonShape, "", ""},                 // empty run id
		{"ci-12-a2", lane.ReasonShape, "", ""},            // attempt suffix, ever
		{"ci-pr12", lane.ReasonShape, "", ""},             // not digits
		{"ci-1234567890123", lane.ReasonShape, "", ""},    // 13 digits, 16 total: length fits, shape does not
		{"emp-abcdefghijklm", lane.ReasonTooLong, "", ""}, // 13-char slug, 17 total
		{"emp-" + strings.Repeat("a", 60), lane.ReasonTooLong, "", ""},
		{"ci-12345678901234", lane.ReasonTooLong, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l, err := lane.Parse(tt.name)
			if tt.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.name, l.Name)
				assert.Equal(t, tt.name, l.String())
				assert.Equal(t, tt.kind, l.Kind)
				assert.Equal(t, tt.id, l.ID)
				require.NoError(t, lane.Validate(tt.name))

				return
			}

			require.Error(t, err)

			var le *lane.Error
			require.True(t, errors.As(err, &le), "typed error")
			assert.Equal(t, tt.reason, le.Reason)
			assert.Equal(t, tt.name, le.Lane)
			assert.Contains(t, err.Error(), string(tt.reason))
			require.Error(t, lane.Validate(tt.name))
		})
	}
}

func TestLaneNeverExceedsMaxLen(t *testing.T) {
	assert.Equal(t, 16, lane.MaxLen)

	for _, name := range []string{"emp-abcdefghijkl", "ci-123456789012"} {
		l, err := lane.Parse(name)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(l.Name), lane.MaxLen)
	}
}

func TestTierForLane(t *testing.T) {
	assert.Equal(t, lane.TierEmployee, lane.TierForLane("emp-jdoe"))
	assert.Equal(t, lane.TierCI, lane.TierForLane("ci-123"))
	assert.Equal(t, lane.TierUnknown, lane.TierForLane("jdoe"))
	assert.Equal(t, lane.TierUnknown, lane.TierForLane(""))

	e, err := lane.Parse("emp-jdoe")
	require.NoError(t, err)
	assert.Equal(t, lane.TierEmployee, e.Tier())

	c, err := lane.Parse("ci-9")
	require.NoError(t, err)
	assert.Equal(t, lane.TierCI, c.Tier())
}

func TestSplitRelease(t *testing.T) {
	tests := []struct {
		release   string
		component string
		lane      string
		ok        bool
	}{
		{"wallet-emp-jdoe", "wallet", "emp-jdoe", true},
		{"my-wallet-ci-12", "my-wallet", "ci-12", true}, // a hyphenated component
		{"url-short-emp-abcde", "url-short", "emp-abcde", true},
		{"shop-ci-42", "shop", "ci-42", true},
		{"x-emp-ci-5", "x-emp", "ci-5", true}, // the lane is always the last two segments
		{"wallet-emp-ab12cd34ef56", "wallet", "emp-ab12cd34ef56", true},
		{"keycloak-primary", "", "", false},
		{"wallet-alpha", "", "", false},
		{"emp-jdoe", "", "", false},           // no component
		{"ci-42", "", "", false},              // no component
		{"wallet-emp-j-doe", "", "", false},   // hyphenated slug is outside the grammar
		{"wallet-ci-12-a2", "", "", false},    // attempt suffix
		{"wallet-emp-a", "", "", false},       // slug of 1
		{"1wallet-emp-jdoe", "", "", false},   // component starts with a digit
		{"wallet--emp-jdoe", "", "", false},   // empty segment: component ends with a hyphen
		{"wallet-emp-jdoe-db", "", "", false}, // a companion, not the tenant itself
		{"", "", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.release, func(t *testing.T) {
			c, l, ok := lane.SplitRelease(tt.release)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.component, c)
			assert.Equal(t, tt.lane, l.Name)
		})
	}
}

func TestSplitDBRelease(t *testing.T) {
	c, l, ok := lane.SplitDBRelease("url-short-emp-abcde-db")
	require.True(t, ok)
	assert.Equal(t, "url-short", c)
	assert.Equal(t, "emp-abcde", l.Name)

	c, l, ok = lane.SplitDBRelease("shop-ci-42-db")
	require.True(t, ok)
	assert.Equal(t, "shop", c)
	assert.Equal(t, "ci-42", l.Name)

	for _, r := range []string{
		"shop-ci-42",          // not a db release
		"keycloak-primary-db", // primary lane
		"wallet-alpha-db",     // preview lane
		"emp-abcde-db",        // no component
		"wallet-emp-j-doe-db", // slug outside the grammar
		"-db",
	} {
		_, _, ok := lane.SplitDBRelease(r)
		assert.False(t, ok, r)
	}
}

func TestFromRelease(t *testing.T) {
	tests := []struct {
		release string
		lane    string
		ok      bool
	}{
		{"us-emp-abcde", "emp-abcde", true},
		{"us-emp-abcde-infra", "emp-abcde", true},
		{"us-emp-abcde-db", "emp-abcde", true},
		{"atoom-emp-abcde-db", "emp-abcde", true}, // a second database of the lane
		{"shop-ci-42-infra", "ci-42", true},
		{"us-emp-abcde-atoom-db", "", false}, // the lane is not the last two segments of the base
		{"us-emp-abcde-atoom", "", false},
		{"keycloak-primary-db", "", false},
		{"emp-abcde-db", "", false}, // no component
		{"-db", "", false},
		{"", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.release, func(t *testing.T) {
			l, ok := lane.FromRelease(tt.release)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.lane, l.Name)
		})
	}
}

func TestValidateInstallsDomain(t *testing.T) {
	tests := []struct {
		domain string
		ok     bool
	}{
		{"shop.example.com", true},
		{"a-b.c1.example.org", true},
		{"example.com", true},
		{"", false},
		{"localhost", false}, // a lane host needs a parent domain of its own
		{"*.shop.example.com", false},
		{"https://shop.example.com", false},
		{"shop.example.com:8443", false},
		{"shop.example.com/path", false},
		{"Shop.Example.com", false},
		{"shop..example.com", false},
		{"-shop.example.com", false},
		{"shop.example.com.", false},
		{strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + ".example.com", false},
	}

	for _, tc := range tests {
		err := lane.ValidateInstallsDomain(tc.domain)
		if tc.ok {
			require.NoError(t, err, tc.domain)
		} else {
			require.Error(t, err, tc.domain)
		}
	}
}

func TestValidateComponent(t *testing.T) {
	for _, ok := range []string{"shop", "shop-api", "a1", "a"} {
		assert.NoError(t, lane.ValidateComponent(ok), ok)
	}

	for _, bad := range []string{"", "1shop", "Shop", "shop_api", "shop-", "-shop", "shop.api"} {
		assert.Error(t, lane.ValidateComponent(bad), bad)
	}
}
