// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// The posture keeps configured, observed and certificate authentication apart, and opaque and ingress links
// report unknown.
func TestLinks_SeparatesConfiguredObservedAndCertAuth(t *testing.T) {
	groups := []string{"X25519MLKEM768", "SecP256r1MLKEM768", "SecP384r1MLKEM1024"}
	by := func(ls []Link) map[string]Link {
		m := map[string]Link{}
		for _, l := range ls {
			if l.ID == "" || l.Link == "" || l.Configured == "" || l.Observed == "" || l.CertAuth == "" {
				t.Fatalf("link %s leaves a column empty: %+v", l.ID, l)
			}
			m[l.ID] = l
		}
		return m
	}
	report := by(Links(Deployment{HybridGroups: groups, SSHEnabled: true}))
	if report["egress-opaque-connect"].Observed != ObservedUnknown || report["public-api"].Observed != ObservedUnknown {
		t.Fatalf("opaque and ingress links must report unknown: %+v %+v", report["egress-opaque-connect"], report["public-api"])
	}
	if !strings.Contains(report["wardyn-peers"].Configured, "X25519MLKEM768") || report["egress-origin-leg"].Observed != "origin_tls_group, per connection" {
		t.Fatalf("peers/origin: %+v %+v", report["wardyn-peers"], report["egress-origin-leg"])
	}
	for _, l := range report {
		if l.Classical != nil && *l.Classical && strings.Contains(l.CertAuth, "ML-DSA") {
			t.Errorf("%s names a post-quantum signature but is flagged classical: %q", l.ID, l.CertAuth)
		}
	}
	require := by(Links(Deployment{HybridGroups: groups[1:], EgressRequire: true, SSHMode: SSHRequire, SSHEnabled: true, Request: Request{TLS: true}}))
	if !strings.Contains(require["egress-opaque-connect"].Configured, "refused") || require["ssh-gateway"].Configured != "mlkem768x25519-sha256" {
		t.Fatalf("require: %+v %+v", require["egress-opaque-connect"], require["ssh-gateway"])
	}
	if strings.Contains(require["wardyn-peers"].Configured, "X25519MLKEM768") {
		t.Fatal("a FIPS group list was not used")
	}
}

// The list is ordered and stable: the eight links in the order the docs table reads them, each id kebab-case
// and unique, with the audit and Azure rows present as static facts.
func TestLinks_OrderedStableIDs(t *testing.T) {
	want := []string{"wardyn-peers", "egress-agent-leg", "egress-origin-leg", "egress-opaque-connect", "public-api", "ingress-backend-hop", "ssh-gateway", "audit-checkpoints", "azure-kek-wrap"}
	kebab := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	for _, fips := range []bool{false, true} {
		got := Links(Deployment{HybridGroups: []string{"X25519MLKEM768"}, SSHEnabled: true, FIPSEnforced: fips, FIPSEnabled: fips, Request: Request{TLS: true}})
		if len(got) != len(want) {
			t.Fatalf("fips=%v: %d links, want %d", fips, len(got), len(want))
		}
		for i, l := range got {
			if l.ID != want[i] || !kebab.MatchString(l.ID) {
				t.Errorf("fips=%v: link %d id = %q, want %q", fips, i, l.ID, want[i])
			}
		}
	}
}

// Classical is true for a known classical algorithm, nil where Wardyn cannot see it, and false only for the
// hybrid audit checkpoints, which a FIPS build signs classically.
func TestLinks_ClassicalFlag(t *testing.T) {
	by := func(fips bool) map[string]Link {
		m := map[string]Link{}
		for _, l := range Links(Deployment{HybridGroups: []string{"X25519MLKEM768"}, SSHEnabled: true, FIPSEnforced: fips, FIPSEnabled: fips, Request: Request{TLS: true}}) {
			m[l.ID] = l
		}
		return m
	}
	std, fips := by(false), by(true)
	for _, id := range []string{"wardyn-peers", "egress-agent-leg", "egress-origin-leg", "ssh-gateway", "azure-kek-wrap"} {
		if c := std[id].Classical; c == nil || !*c {
			t.Errorf("%s: classical = %v, want true", id, c)
		}
	}
	for _, id := range []string{"egress-opaque-connect", "public-api", "ingress-backend-hop", "audit-checkpoints"} {
		if std[id].Classical != nil {
			t.Errorf("%s: classical = %v, want nil (unseen)", id, *std[id].Classical)
		}
	}
	if a := std["audit-checkpoints"]; !a.HybridCapable || a.Classical != nil {
		t.Errorf("audit checkpoints on a standard build: %+v, want hybrid-capable and no claim about the algorithm", a)
	}
	if a := fips["audit-checkpoints"]; a.HybridCapable || a.Classical == nil || !*a.Classical {
		t.Errorf("audit checkpoints on a FIPS build: %+v, want Ed25519 and classical", a)
	}
	if !strings.Contains(std["azure-kek-wrap"].Configured, "operator qualifies") {
		t.Errorf("azure row must say the operator qualifies it: %q", std["azure-kek-wrap"].Configured)
	}
}

// The response carries the one group this replica observes itself, and unknown when TLS ends elsewhere.
func TestNewPosture_ObservedGroups(t *testing.T) {
	links := Links(Deployment{HybridGroups: []string{"X25519MLKEM768"}, SSHEnabled: true, Request: Request{TLS: true}})
	got := NewPosture(links, Request{TLS: true, Group: "X25519MLKEM768"})
	if len(got.Observed) != 1 || got.Observed[0].Link != "public-api" || got.Observed[0].Group != "X25519MLKEM768" {
		t.Fatalf("observed = %+v", got.Observed)
	}
	none := NewPosture(links, Request{})
	if none.Observed[0].Group != ObservedUnknown || !strings.Contains(none.Observed[0].Source, "does not end") {
		t.Fatalf("no TLS at this process must read unknown: %+v", none.Observed)
	}
	if blank := NewPosture(links, Request{TLS: true}); blank.Observed[0].Group != ObservedUnknown || !strings.Contains(blank.Observed[0].Source, "reported no key-exchange group") {
		t.Fatalf("TLS with no group needs its own source: %+v", blank.Observed)
	}
	raw, err := json.Marshal(none)
	if err != nil || !strings.Contains(string(raw), `"classical":null`) || !strings.Contains(string(raw), `"observed_groups":[`) {
		t.Fatalf("json = %s, %v", raw, err)
	}
}

// PQ-2 signs hybrid only when FIPS mode is off, so FIPS "on" (not only "enforced") must read Ed25519 only,
// and the SSH list still keeps the X25519 exchanges because only "enforced" breaks them.
func TestLinks_AuditFollowsFIPSEnabledNotEnforced(t *testing.T) {
	var audit, ssh Link
	for _, l := range Links(Deployment{HybridGroups: []string{"SecP256r1MLKEM768"}, SSHEnabled: true, FIPSEnabled: true, Request: Request{TLS: true}}) {
		switch l.ID {
		case "audit-checkpoints":
			audit = l
		case "ssh-gateway":
			ssh = l
		}
	}
	if audit.HybridCapable || !strings.Contains(audit.Configured, "Ed25519 only") || audit.Classical == nil || !*audit.Classical {
		t.Errorf("fips on, not enforced: audit = %+v, want Ed25519 only and classical", audit)
	}
	if !strings.Contains(ssh.Configured, "curve25519") {
		t.Errorf("fips on, not enforced: ssh = %q, want the X25519 exchanges kept", ssh.Configured)
	}
}

// Behind an ingress that forwards over TLS, the group this replica sees is the ingress's hop to wardynd: the
// public row stays unknown and the hop row carries the request's group. Where wardynd ends the client's own
// TLS, the group belongs to the public row. With no TLS at all both read unknown.
func TestNewPosture_IngressHopIsNotThePublicLeg(t *testing.T) {
	groups := []string{"X25519MLKEM768"}
	row := func(links []Link, id string) Link {
		for _, l := range links {
			if l.ID == id {
				return l
			}
		}
		t.Fatalf("no link %s", id)
		return Link{}
	}
	hop := Request{TLS: true, Forwarded: true, Group: "X25519MLKEM768"}
	links := Links(Deployment{HybridGroups: groups, SSHEnabled: true, Request: hop})
	got := NewPosture(links, hop)
	if row(links, "public-api").Observed != ObservedUnknown || row(links, "ingress-backend-hop").Observed != ObservedRequest {
		t.Errorf("forwarded TLS: public %q, hop %q", row(links, "public-api").Observed, row(links, "ingress-backend-hop").Observed)
	}
	if o := got.Observed[0]; o.Link != "ingress-backend-hop" || o.Group != "X25519MLKEM768" || !strings.Contains(o.Source, "client's connection to the ingress is not seen") {
		t.Errorf("forwarded TLS observed = %+v", o)
	}
	direct := Request{TLS: true, Group: "X25519MLKEM768"}
	links = Links(Deployment{HybridGroups: groups, SSHEnabled: true, Request: direct})
	if row(links, "public-api").Observed != ObservedRequest || row(links, "ingress-backend-hop").Observed != ObservedUnknown || NewPosture(links, direct).Observed[0].Link != "public-api" {
		t.Errorf("direct TLS: public %q, hop %q", row(links, "public-api").Observed, row(links, "ingress-backend-hop").Observed)
	}
	plain := Request{Forwarded: true}
	links = Links(Deployment{HybridGroups: groups, SSHEnabled: true, Request: plain})
	if row(links, "public-api").Observed != ObservedUnknown || row(links, "ingress-backend-hop").Observed != ObservedUnknown || NewPosture(links, plain).Observed[0].Group != ObservedUnknown {
		t.Errorf("plain HTTP behind an ingress must read unknown on both rows")
	}
}

// A gateway that is off says disabled and names no key-exchange class.
func TestLinks_DisabledSSHGateway(t *testing.T) {
	for _, l := range Links(Deployment{HybridGroups: []string{"X25519MLKEM768"}}) {
		if l.ID != "ssh-gateway" {
			continue
		}
		if !l.Disabled || !strings.HasPrefix(l.Configured, "disabled") || strings.Contains(l.Configured, "mlkem768") || l.Classical != nil {
			t.Fatalf("disabled gateway = %+v", l)
		}
		return
	}
	t.Fatal("no ssh-gateway row")
}
