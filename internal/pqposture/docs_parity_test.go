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
	standardSSH, _, _ := strings.Cut(all["ssh-gateway"].configured, "Under GODEBUG=fips140=on") // the FIPS modes' lists follow
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(standardSSH, -1) {
		onPage = append(onPage, m[1])
	}
	if want := standardSSHKeyExchanges; !slices.Equal(onPage, want) {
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

// variant is one deployment the page's cells are compared with. fips is crypto/fips140.Enforced, which also
// narrows the peer and SSH lists (their own tests check those); incapable is auditsign.HybridCapable false
// without FIPS being enforced, such as FIPS mode on or a build without ML-DSA.
type variant struct {
	name                                     string
	require, fips, incapable, sshOff, sshReq bool
	req                                      Request
}

func (v variant) deployment() Deployment {
	mode := SSHReport
	if v.sshReq {
		mode = SSHRequire
	}
	return Deployment{HybridGroups: standardGroups, EgressRequire: v.require, SSHMode: mode, SSHEnabled: !v.sshOff, FIPSEnforced: v.fips, AuditHybridCapable: !v.fips && !v.incapable, Request: v.req}
}

// Each claim-bearing cell of the page holds the posture source's own text, for every variant of the links
// that changes a row, so a reworded or changed field in the code fails here until the page says the same.
// The variants are: report and require egress; a standard, an enforced-FIPS and a merely ML-DSA-incapable
// audit signer; the SSH gateway off and on, in report and require; and the posture request seen with no TLS,
// with TLS and no group, and with a group (the immediate hop, never the client). The Azure row is the same in
// every deployment, so every variant compares it too. A link whose algorithm Wardyn cannot see is "not
// visible to Wardyn" on the page and is never called classical there.
func TestPostQuantumPage_CellsCarryPostureText(t *testing.T) {
	rows, _ := tableRows(t)
	tls := Request{TLS: true, Group: "X25519MLKEM768"}
	for _, v := range []variant{
		{name: "default", req: tls},
		{name: "require", require: true, req: tls},
		{name: "fips enforced", fips: true, req: tls},
		{name: "audit cannot sign ML-DSA, FIPS not enforced", incapable: true, req: tls},
		{name: "ssh off", sshOff: true, req: tls},
		{name: "ssh require", sshReq: true, req: tls},
		{name: "request without TLS", req: Request{}},
		{name: "request with TLS and no group", req: Request{TLS: true}},
		{name: "request with a group", req: Request{TLS: true, Group: "SecP256r1MLKEM768"}},
	} {
		for _, l := range Links(v.deployment()) {
			row, ok := rows[l.ID]
			if !ok {
				continue // TestPostQuantumPage_MatchesPosture names it
			}
			if v.fips && l.ID != "audit-checkpoints" {
				continue // the FIPS group and exchange lists are checked by the peers and SSH rows' own tests
			}
			if l.ID == "ssh-gateway" && fips140.Enabled() && !v.sshOff && !(v.sshReq && !fips140.Enforced()) {
				continue // x/crypto filters the list by this process's own FIPS mode; TestSSHKeyExchanges_PerFIPSMode checks each mode; the off row does not depend on it, and require's one exchange survives fips140=on
			}
			for col, pair := range map[string][2]string{"configured": {row.configured, l.Configured}, "observed": {row.observed, l.Observed}, "classical": {row.classical, l.CertAuth}} {
				if !strings.Contains(norm(pair[0]), norm(pair[1])) {
					t.Errorf("%s %s cell (%s): the page says %q, the code says %q", l.ID, col, v.name, pair[0], pair[1])
				}
			}
			if l.Classical == nil && !l.HybridCapable && !l.Disabled {
				c := norm(row.classical)
				if !strings.Contains(c, "not visible to wardyn") || strings.Contains(strings.ReplaceAll(c, "no algorithm can be inferred", ""), "classical") {
					t.Errorf("%s (%s): Wardyn cannot see this link's algorithm; the page says %q instead of \"not visible to Wardyn\"", l.ID, v.name, row.classical)
				}
			}
			if l.HybridCapable != (l.ID == "audit-checkpoints" && !v.fips && !v.incapable) || (l.Disabled != (l.ID == "ssh-gateway" && v.sshOff)) {
				t.Errorf("%s (%s): hybrid_capable = %v, disabled = %v", l.ID, v.name, l.HybridCapable, l.Disabled)
			}
		}
	}
}

// The group wardynd saw is reported on the "wardynd-connection" row and nowhere else, and the page says what
// that row reads when TLS does not end at wardynd, when the connection reported no group, and when it did.
func TestPostQuantumPage_ObservedGroupIsTheImmediateConnection(t *testing.T) {
	rows, _ := tableRows(t)
	observed := norm(rows["wardynd-connection"].observed)
	for _, c := range []struct {
		req       Request
		group     string
		pageSays  string
		linkGroup string
	}{
		{Request{}, ObservedUnknown, "does not end at wardynd", "wardynd-connection"},
		{Request{TLS: true}, ObservedUnknown, "reported no group", "wardynd-connection"},
		{Request{TLS: true, Group: "X25519MLKEM768"}, "X25519MLKEM768", "the group of the connection that asks", "wardynd-connection"},
	} {
		got := NewPosture(Links(Deployment{HybridGroups: standardGroups, SSHEnabled: true, Request: c.req}), c.req)
		if len(got.Observed) != 1 || got.Observed[0].Link != c.linkGroup || got.Observed[0].Group != c.group {
			t.Errorf("%+v: observed = %+v, want %s on %s", c.req, got.Observed, c.group, c.linkGroup)
		}
		if _, ok := rows[got.Observed[0].Link]; !ok {
			t.Errorf("%+v: observed group names link %q, which has no row on the page", c.req, got.Observed[0].Link)
		}
		if !strings.Contains(observed, c.pageSays) {
			t.Errorf("%+v: the wardynd-connection observed cell lacks %q: %q", c.req, c.pageSays, rows["wardynd-connection"].observed)
		}
	}
}

// The page's FIPS-mode and hop wording follows the code: the peers row narrows its groups under both
// fips140=on and only; the SSH row gives each FIPS mode its own list; the connection row says the observed
// group may be an ingress's hop, as the posture's own source for that group does; and the knob table's require
// cell offers exactly the one exchange require configures.
func TestPostQuantumPage_FIPSModesHopQualifierAndRequireCell(t *testing.T) {
	rows, page := tableRows(t)

	if peers := norm(rows["wardyn-peers"].configured); !strings.Contains(peers, "fips mode (fips140=on or only) only the two secp groups") {
		t.Errorf("the peers row does not narrow its groups under fips140=on or only: %q", rows["wardyn-peers"].configured)
	}

	ssh := rows["ssh-gateway"].configured
	_, onOnly, ok := strings.Cut(ssh, "Under GODEBUG=fips140=on:")
	if !ok {
		t.Fatalf("the SSH row has no fips140=on list: %q", ssh)
	}
	on, only, ok := strings.Cut(onOnly, "Under GODEBUG=fips140=only:")
	if !ok {
		t.Fatalf("the SSH row has no fips140=only list: %q", ssh)
	}
	only, _, _ = strings.Cut(only, ". ")
	fipsKex := SSHKeyExchanges(true, false)
	if len(fipsKex) != 3 {
		t.Fatalf("SSHKeyExchanges(true, false) = %v, want the three ecdh-sha2 exchanges", fipsKex)
	}
	for _, k := range fipsKex {
		if !strings.HasPrefix(k, "ecdh-sha2-") {
			t.Errorf("SSHKeyExchanges(true, false) offers %s, not an ecdh-sha2 exchange", k)
		}
	}
	for name, seg := range map[string]string{"on": on, "only": only} {
		if !strings.Contains(seg, "three ecdh-sha2 exchanges") {
			t.Errorf("the fips140=%s SSH list does not name the three ecdh-sha2 exchanges: %q", name, seg)
		}
	}
	if strings.Contains(only, "mlkem768x25519-sha256") {
		t.Errorf("the fips140=only SSH list offers the X25519 hybrid: %q", only)
	}
	if !strings.Contains(on, "mlkem768x25519-sha256") {
		t.Errorf("the fips140=on SSH list does not offer the hybrid: %q", on)
	}

	const hop = "may be an ingress's hop"
	posture := NewPosture(Links(Deployment{HybridGroups: standardGroups, SSHEnabled: true, Request: Request{TLS: true, Group: "X25519MLKEM768"}}),
		Request{TLS: true, Group: "X25519MLKEM768"})
	if len(posture.Observed) != 1 || !strings.Contains(posture.Observed[0].Source, hop) {
		t.Errorf("the observed group's source lacks %q: %+v", hop, posture.Observed)
	}
	if !strings.Contains(norm(rows["wardynd-connection"].observed), hop) {
		t.Errorf("the wardynd-connection observed cell lacks %q: %q", hop, rows["wardynd-connection"].observed)
	}

	var knob string
	for _, line := range strings.Split(page, "\n") {
		if strings.HasPrefix(line, "| `WARDYN_SSH_POST_QUANTUM`") {
			cells := strings.Split(strings.Trim(line, "| "), " | ")
			_, knob, _ = strings.Cut(cells[len(cells)-1], "offers")
		}
	}
	var onPage []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(knob, -1) {
		onPage = append(onPage, m[1])
	}
	if want := SSHKeyExchanges(false, true); !slices.Equal(onPage, want) {
		t.Errorf("the require knob cell names %v, require offers %v", onPage, want)
	}
}
