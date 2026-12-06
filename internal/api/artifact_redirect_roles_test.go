// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Cargo's sparse index is index.crates.io. The hosts redirected to different mirrors, in either order, the
// index host's To names the mirror in .cargo/config.toml; a cargo redirect for crates.io alone still does.
func TestArtifactBaseURLs_CargoIndexRoleWins(t *testing.T) {
	api := types.EgressRedirect{From: "https://crates.io", To: "https://art.corp/api/cargo/api-mirror", Ecosystem: "cargo"}
	dl := types.EgressRedirect{From: "https://static.crates.io", To: "https://art.corp/api/cargo/dl-mirror", Ecosystem: "cargo"}
	idx := types.EgressRedirect{From: "https://index.crates.io", To: "https://art.corp/api/cargo/index-mirror", Ecosystem: "cargo"}
	for name, tc := range map[string]struct {
		rows []types.EgressRedirect
		want string
	}{
		"console order":           {[]types.EgressRedirect{api, dl, idx}, idx.To},
		"reversed order":          {[]types.EgressRedirect{idx, dl, api}, idx.To},
		"api host and index host": {[]types.EgressRedirect{api, idx}, idx.To},
		"migrated row alone":      {[]types.EgressRedirect{idx}, idx.To},
		"api host alone":          {[]types.EgressRedirect{api}, api.To},
		"no index row: as before": {[]types.EgressRedirect{dl, api}, api.To},
	} {
		got := artifactBaseURLs(types.SiteConfig{EgressRedirects: tc.rows})
		if got["cargo"] != tc.want {
			t.Errorf("%s: cargo mirror = %q, want %q", name, got["cargo"], tc.want)
		}
	}
}

// Two feeds on one origin with different configured credentials: the later is refused, with its ecosystem
// left without a mirror; identical credentials, and feeds on other origins, are untouched.
func TestConflictingCredentialRedirects(t *testing.T) {
	npm := types.EgressRedirect{From: "https://registry.npmjs.org/", To: "https://art.corp/api/npm/npm-remote/", TokenSecretRef: "tok-a", Ecosystem: "npm"}
	pipSame := types.EgressRedirect{From: "https://pypi.org/simple/", To: "https://art.corp/api/pypi/pypi-remote/simple", TokenSecretRef: "tok-a", Ecosystem: "pip"}
	pipOther := pipSame
	pipOther.TokenSecretRef = "tok-b"
	pipIntegration := pipSame
	pipIntegration.TokenSecretRef, pipIntegration.TokenIntegrationRef = "", "artifactory"
	pipOtherHost := pipOther
	pipOtherHost.To = "https://art2.corp/api/pypi/pypi-remote/simple"
	pipOtherPort := pipOther
	pipOtherPort.To = "https://art.corp:8443/api/pypi/pypi-remote/simple"
	pipNoToken := pipSame
	pipNoToken.TokenSecretRef = ""
	for name, tc := range map[string]struct {
		rows []types.EgressRedirect
		want map[int]int
		pip  bool // pip keeps a mirror
	}{
		"same credential":               {[]types.EgressRedirect{npm, pipSame}, nil, true},
		"different secret":              {[]types.EgressRedirect{npm, pipOther}, map[int]int{1: 0}, false},
		"secret then integration":       {[]types.EgressRedirect{npm, pipIntegration}, map[int]int{1: 0}, false},
		"other host":                    {[]types.EgressRedirect{npm, pipOtherHost}, nil, true},
		"other port":                    {[]types.EgressRedirect{npm, pipOtherPort}, nil, true},
		"later one has no token":        {[]types.EgressRedirect{npm, pipNoToken}, nil, true},
		"the earlier row keeps working": {[]types.EgressRedirect{pipOther, npm}, map[int]int{1: 0}, true},
	} {
		sc := types.SiteConfig{EgressRedirects: tc.rows}
		if got := conflictingCredentialRedirects(sc); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: refused = %v, want %v", name, got, tc.want)
		}
		_, hasPip := artifactBaseURLs(sc)["pip"]
		if hasPip != tc.pip {
			t.Errorf("%s: pip has a mirror = %v, want %v", name, hasPip, tc.pip)
		}
	}
}
