// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hostrules

import (
	"strings"
	"testing"
)

// legacyMirrorRow is the choice made before registry roles were explicit: the row whose From host is the
// ecosystem's first public host wins, the last such row if there are several; with none, the last row.
func legacyMirrorRow(ecosystem string, froms []string) int {
	win, indexed := -1, false
	for i, f := range froms {
		isIndex := false
		if hosts := PublicRegistryHosts(ecosystem); len(hosts) > 0 {
			isIndex = strings.EqualFold(HostOf(f), hosts[0])
		}
		if indexed && !isIndex {
			continue
		}
		win, indexed = i, isIndex || indexed
	}
	return win
}

// Stored rows carry no role, so a row's From host must give every existing row the choice it always had. The
// table is every ecosystem's rows as the console suggests them and as the 0030 migration wrote them, in every
// order and every subset.
func TestMirrorRowIndexKeepsEveryExistingChoice(t *testing.T) {
	froms := map[string][]string{
		"npm":   {"https://registry.npmjs.org/", "registry.npmjs.org"},
		"pip":   {"https://pypi.org/simple/", "https://pypi.org", "https://files.pythonhosted.org"},
		"go":    {"https://proxy.golang.org", "https://sum.golang.org"},
		"maven": {"https://repo.maven.apache.org/maven2/", "https://repo1.maven.org/maven2"},
		"nuget": {"https://api.nuget.org/v3/index.json"},
		"cargo": {"https://crates.io", "https://static.crates.io", "https://index.crates.io/"},
	}
	// The one change roles make: where cargo's index.crates.io row sits with another cargo row, it names the
	// mirror. Every other combination, for every ecosystem, is what it was.
	changed := 0
	for eco, all := range froms {
		for mask := 1; mask < 1<<len(all); mask++ {
			var subset []string
			for i, f := range all {
				if mask&(1<<i) != 0 {
					subset = append(subset, f)
				}
			}
			for _, order := range permutations(subset) {
				want, got := legacyMirrorRow(eco, order), MirrorRowIndex(eco, order)
				if want == got {
					continue
				}
				changed++
				if eco != "cargo" || !hasHost(order, "index.crates.io") || len(order) < 2 {
					t.Errorf("%s %v: chose row %d, was row %d", eco, order, got, want)
				}
				if h := HostOf(order[got]); h != "index.crates.io" {
					t.Errorf("%s %v: chose %s, want index.crates.io", eco, order, h)
				}
			}
		}
	}
	if changed == 0 {
		t.Fatal("no cargo shape changed: the index role was not applied")
	}
}

func hasHost(froms []string, host string) bool {
	for _, f := range froms {
		if HostOf(f) == host {
			return true
		}
	}
	return false
}

func permutations(in []string) [][]string {
	if len(in) <= 1 {
		return [][]string{append([]string(nil), in...)}
	}
	var out [][]string
	for i := range in {
		rest := append(append([]string(nil), in[:i]...), in[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]string{in[i]}, p...))
		}
	}
	return out
}

// The cargo case of the issue: the hosts in either order, each redirected somewhere else.
func TestMirrorRowIndexCargoNamesTheSparseIndexHost(t *testing.T) {
	for _, tc := range []struct {
		name  string
		froms []string
		want  string
	}{
		{"api host first", []string{"https://crates.io", "https://index.crates.io/"}, "index.crates.io"},
		{"index host first", []string{"https://index.crates.io/", "https://crates.io"}, "index.crates.io"},
		{"all three, reversed", []string{"https://index.crates.io", "https://static.crates.io", "https://crates.io"}, "index.crates.io"},
		{"all three, console order", []string{"https://crates.io", "https://static.crates.io", "https://index.crates.io"}, "index.crates.io"},
		{"index host with a download host", []string{"https://index.crates.io", "https://static.crates.io"}, "index.crates.io"},
		{"api host alone keeps naming the mirror", []string{"https://crates.io"}, "crates.io"},
		{"api and download hosts: api host as before", []string{"https://static.crates.io", "https://crates.io"}, "crates.io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := MirrorRowIndex("cargo", tc.froms)
			if got := HostOf(tc.froms[i]); got != tc.want {
				t.Errorf("chose %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRoleOfRegistryHost(t *testing.T) {
	for eco, hosts := range ecosystemPublicHosts {
		for i, h := range hosts {
			got := RoleOfRegistryHost(eco, "https://"+h+"/")
			want := RoleCompanion
			if i == 0 {
				want = RoleIndex
			}
			if eco == "cargo" {
				want = map[string]RegistryRole{"crates.io": RoleFallbackIndex, "static.crates.io": RoleCompanion, "index.crates.io": RoleIndex}[h]
			}
			if got != want {
				t.Errorf("%s %s: role %d, want %d", eco, h, got, want)
			}
		}
	}
	for _, from := range []string{"", "not a host", "https://example.com"} {
		if got := RoleOfRegistryHost("npm", from); got != RoleCompanion {
			t.Errorf("From %q has role %d, want companion", from, got)
		}
	}
	if got := MirrorRowIndex("npm", nil); got != -1 {
		t.Errorf("no rows chose %d", got)
	}
}
