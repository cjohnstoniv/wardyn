// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import "testing"

func TestTLSEvidence_StampAndAuditFields(t *testing.T) {
	var none *TLSEvidence
	d := DecisionLog{}
	none.Stamp(&d)
	data := map[string]any{}
	d.TLSAuditFields(data)
	if len(data) != 0 {
		t.Fatalf("a row about no connection carries %v", data)
	}
	ev := &TLSEvidence{Agent: "X25519"}
	ev.Stamp(&d)
	if d.AgentTLSGroup != "X25519" || d.OriginTLSGroup != "" {
		t.Fatalf("before the answer: %q/%q", d.AgentTLSGroup, d.OriginTLSGroup)
	}
	ev.SetOrigin("X25519MLKEM768")
	ev.Stamp(&d)
	d.TLSAuditFields(data)
	if data["agent_tls_group"] != "X25519" || data["origin_tls_group"] != "X25519MLKEM768" {
		t.Fatalf("audit fields = %v", data)
	}
	set := DecisionLog{AgentTLSGroup: TLSGroupUnknown, OriginTLSGroup: TLSGroupUnknown}
	ev.Stamp(&set)
	if set.AgentTLSGroup != TLSGroupUnknown || set.OriginTLSGroup != TLSGroupUnknown {
		t.Fatalf("Stamp overwrote a group the row set itself: %+v", set)
	}
}
