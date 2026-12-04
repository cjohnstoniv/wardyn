// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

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

// An explicit report on PUT /site-config is what a stored nothing means, so it is accepted either way round.
func TestPutSiteConfigAcceptsAnExplicitReport(t *testing.T) {
	report := types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumReport}}}
	if msg := inlineBaselineRefusal(report, types.SiteConfig{}); msg != "" {
		t.Fatalf("an explicit report over a stored nothing was refused: %s", msg)
	}
	if msg := inlineBaselineRefusal(types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{}}}, report); msg != "" {
		t.Fatalf("an empty tls block over a stored report was refused: %s", msg)
	}
	require := types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumRequire}}}
	if msg := inlineBaselineRefusal(require, types.SiteConfig{}); !strings.Contains(msg, "egress.tls.post_quantum") {
		t.Fatalf("require over a stored nothing: %q", msg)
	}
}

// An MCP sandbox's proxy carries egress.tls.post_quantum as the run's proxy does, and the proxy accepts it there.
func TestMCPSandboxProxyCarriesTLSPostQuantum(t *testing.T) {
	s := &Server{}
	for _, pq := range []string{"", proxy.PostQuantumRequire} {
		b, err := s.renderMCPProxyConfig(types.AgentRun{ID: uuid.New()}, types.RunPolicySpec{}, "tok", nil, nil, mcpTestRelaySHA, mcpOwn{}, pq)
		if err != nil {
			t.Fatal(err)
		}
		var pc proxy.Config
		if err := json.Unmarshal(b, &pc); err != nil || pc.TLSPostQuantum != pq {
			t.Fatalf("pq %q: config carries %q (%v)", pq, pc.TLSPostQuantum, err)
		}
		if strings.Contains(string(b), "tls_post_quantum") != (pq != "") {
			t.Fatalf("pq %q: key presence wrong in %s", pq, b)
		}
	}
}
