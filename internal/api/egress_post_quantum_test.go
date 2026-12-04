// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// egress.tls.post_quantum rides the egress-baseline declaration: report is stored as nothing, require round-trips,
// any other value is refused, and a change is audited before and after.
func TestEgressBaselineCarriesTLSPostQuantum(t *testing.T) {
	for in, want := range map[string]string{"": "", proxy.PostQuantumReport: "", proxy.PostQuantumRequire: proxy.PostQuantumRequire} {
		got, err := normalizeEgressBaselineBody(egressBaselineBody{TLSPostQuantum: in})
		if err != nil || got.TLSPostQuantum != want {
			t.Errorf("tls_post_quantum %q: got %q, %v", in, got.TLSPostQuantum, err)
		}
	}
	if _, err := normalizeEgressBaselineBody(egressBaselineBody{TLSPostQuantum: "only"}); err == nil {
		t.Error("an unknown tls_post_quantum was accepted")
	}
	sc := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
	if sc.EgressPostQuantum() != proxy.PostQuantumRequire || egressBaselineState(sc).TLSPostQuantum != proxy.PostQuantumRequire {
		t.Fatalf("require did not round-trip: %+v", sc.Egress)
	}
	if cleared := withEgressBaseline(sc, egressBaselineBody{}); cleared.Egress != nil {
		t.Fatalf("report left an egress block: %+v", cleared.Egress)
	}
	data := egressBaselineAuditData(egressBaselineState(types.SiteConfig{}), egressBaselineState(sc))
	if data["tls_post_quantum_before"] != proxy.PostQuantumReport || data["tls_post_quantum_after"] != proxy.PostQuantumRequire {
		t.Fatalf("audit data = %v", data)
	}
	if _, ok := egressBaselineAuditData(egressBaselineState(sc), egressBaselineState(sc))["tls_post_quantum_after"]; ok {
		t.Fatal("an unchanged setting is in the audit data")
	}
	// The default state hashes as it did before the field existed.
	if computeETag(egressBaselineState(types.SiteConfig{})) != computeETag(egressBaselineBody{BaselineHosts: []string{}, InternalHostSuffixes: []string{}}) {
		t.Fatal("the default state's hash changed")
	}
}

// PUT /site-config never changes egress.tls.post_quantum: a document silent about it carries it forward, and one
// that names another value is refused.
func TestPutSiteConfigNeverChangesTLSPostQuantum(t *testing.T) {
	stored := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{BaselineHosts: []string{"a.example"}, TLSPostQuantum: proxy.PostQuantumRequire})
	silent := types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"a.example"}}}
	if msg := inlineBaselineRefusal(silent, stored); msg != "" {
		t.Fatalf("a document silent about tls was refused: %s", msg)
	}
	lowered := types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"a.example"}, TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumReport}}}
	if msg := inlineBaselineRefusal(lowered, stored); !strings.Contains(msg, "egress.tls.post_quantum") {
		t.Fatalf("lowering through PUT /site-config: %q", msg)
	}
}
