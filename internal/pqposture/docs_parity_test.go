// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"crypto/fips140"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

const pageTable = "## Capability table"

// standardGroups is the page's list of hybrid groups, the standard build's three. The running build offers
// these, or under FIPS mode only the two P-curve groups (hoptls.HybridGroups), so the page is compared with
// this list and the running build's list is checked against it separately.
var standardGroups = []string{"X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024"}

// runningGroups is hoptls.HybridGroups as names.
func runningGroups() []string {
	var groups []string
	for _, g := range hoptls.HybridGroups() {
		groups = append(groups, hoptls.GroupName(g))
	}
	return groups
}

// The running build offers the standard list, or in FIPS mode the standard list without the X25519 hybrid, so
// the page's fixed list stays valid under GOFIPS140.
func TestPostQuantumPage_RunningGroupsAreTheStandardListOrItsFIPSSubset(t *testing.T) {
	want := standardGroups
	if fips140.Enabled() {
		want = standardGroups[1:]
	}
	if got := runningGroups(); !slices.Equal(got, want) {
		t.Errorf("the build offers %v, want %v (fips140.Enabled = %v)", got, want, fips140.Enabled())
	}
}

// pageRow is one row of the page's capability table: | `id` | link | configured | observed | classical |.
type pageRow struct{ id, link, configured, observed, classical string }

// tableRows reads the capability table of docs/POST-QUANTUM.md, keyed by link id.
func tableRows(t *testing.T) (map[string]pageRow, string) {
	t.Helper()
	raw, err := os.ReadFile("../../docs/POST-QUANTUM.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	_, after, ok := strings.Cut(page, pageTable+"\n")
	if !ok {
		t.Fatalf("docs/POST-QUANTUM.md has no %q heading", pageTable)
	}
	if body, _, more := strings.Cut(after, "\n## "); more {
		after = body
	}
	rows := map[string]pageRow{}
	for _, line := range strings.Split(after, "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "| "), " | ")
		if len(cells) != 5 {
			t.Fatalf("capability row has %d cells, want 5: %q", len(cells), line)
		}
		id := strings.Trim(cells[0], "`")
		if _, dup := rows[id]; dup {
			t.Errorf("the page lists link %q twice", id)
		}
		rows[id] = pageRow{id: id, link: cells[1], configured: cells[2], observed: cells[3], classical: cells[4]}
	}
	return rows, page
}

// The page and the posture source name the same links, with the same plain names, and the key-exchange
// names in the peers and SSH rows are the ones the code offers.
func TestPostQuantumPage_MatchesPosture(t *testing.T) {
	rows, page := tableRows(t)
	links := Links(Deployment{HybridGroups: standardGroups, SSHEnabled: true, Request: Request{TLS: true}})
	for _, l := range links {
		row, ok := rows[l.ID]
		if !ok {
			t.Errorf("posture link %q has no row on docs/POST-QUANTUM.md", l.ID)
			continue
		}
		if row.link != l.Link {
			t.Errorf("link %q: the page names it %q, the code %q", l.ID, row.link, l.Link)
		}
		delete(rows, l.ID)
	}
	for id := range rows {
		t.Errorf("docs/POST-QUANTUM.md names link %q, which the posture source lacks", id)
	}

	all, _ := tableRows(t)
	hybrid := regexp.MustCompile(`[A-Za-z0-9]+MLKEM[0-9]+`)
	// The page names the standard build's three groups, in order, on the peers row.
	if got := hybrid.FindAllString(all["wardyn-peers"].configured, -1); !slices.Equal(got, standardGroups) {
		t.Errorf("the peers row names %v, want the standard list %v", got, standardGroups)
	}
	var onPage []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(all["ssh-gateway"].configured, -1) {
		onPage = append(onPage, m[1])
	}
	if want := SSHKeyExchanges(false, false); !slices.Equal(onPage, want) {
		t.Errorf("the SSH row names %v, the code offers %v", onPage, want)
	}
	if bad := regexp.MustCompile(`(?i)quantum[- ](safe|secure|resistant|proof)`).FindString(page); bad != "" {
		t.Errorf("docs/POST-QUANTUM.md says %q: use the exact algorithm names", bad)
	}
}

// norm makes a cell and a code string comparable: no backticks, lower case, single spaces, no final full stop.
func norm(s string) string {
	s = strings.ReplaceAll(s, "`", "")
	return strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(s)), " "), ".")
}

// Each claim-bearing cell of the page holds the posture source's own text, for every variant of the
// links (report and require egress, standard and FIPS audit checkpoints), so a
// reworded or changed field in the code fails here until the page says the same. A link whose algorithm
// Wardyn cannot see is "not visible to Wardyn" on the page and is never called classical there.
func TestPostQuantumPage_CellsCarryPostureText(t *testing.T) {
	rows, _ := tableRows(t)
	type variant struct{ require, fips bool }
	for _, v := range []variant{{}, {require: true}, {fips: true}} {
		d := Deployment{HybridGroups: standardGroups, EgressRequire: v.require, SSHEnabled: true, FIPSEnforced: v.fips, AuditHybridCapable: !v.fips, Request: Request{TLS: true}}
		for _, l := range Links(d) {
			row, ok := rows[l.ID]
			if !ok {
				continue // TestPostQuantumPage_MatchesPosture names it
			}
			if v.fips && l.ID != "audit-checkpoints" {
				continue // the FIPS group and exchange lists are checked by the peers and SSH rows' own tests
			}
			for col, pair := range map[string][2]string{"configured": {row.configured, l.Configured}, "observed": {row.observed, l.Observed}, "classical": {row.classical, l.CertAuth}} {
				if !strings.Contains(norm(pair[0]), norm(pair[1])) {
					t.Errorf("%s %s cell (%+v): the page says %q, the code says %q", l.ID, col, v, pair[0], pair[1])
				}
			}
			if l.Classical == nil && !l.HybridCapable {
				c := norm(row.classical)
				if !strings.Contains(c, "not visible to wardyn") || strings.Contains(strings.ReplaceAll(c, "no algorithm can be inferred", ""), "classical") {
					t.Errorf("%s: Wardyn cannot see this link's algorithm; the page says %q instead of \"not visible to Wardyn\"", l.ID, row.classical)
				}
			}
		}
	}
}
