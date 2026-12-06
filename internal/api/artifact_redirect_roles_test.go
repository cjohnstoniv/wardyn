// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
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
