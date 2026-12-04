// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// TestPolicyVersionFollowsTheReadersRecordVersion: a runner's sink writes policy_version, and a version-3 body,
// only when the runner's accept says it keeps version-3 records. An accept of 2 or less (a runner from before this
// field, whose organisation would refuse the row for good) gets the same rows with no field and no version above
// 2; an accept of 3 keeps it.
func TestPolicyVersionFollowsTheReadersRecordVersion(t *testing.T) {
	const version = "opa:wardyn-egress/1+0123456789ab"
	for _, tc := range []struct {
		accept int
		want   bool
	}{{0, false}, {1, false}, {2, false}, {3, true}} {
		p, rs, f, _ := runnerTraced(t, false, nil)
		p.sink.policyVersion = version
		acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.accept}, 1)
		plainGet(t, p, nil)
		bodies := queued(t, rs)
		if len(bodies) == 0 {
			t.Fatalf("accept %d: no record queued", tc.accept)
		}
		for _, b := range bodies {
			if got := b.Decision.PolicyVersion; (got == version) != tc.want || (got != "" && got != version) {
				t.Errorf("accept %d: policy_version %q, want kept %v", tc.accept, got, tc.want)
			}
			if tc.want && b.V != 3 || !tc.want && b.V > 1 {
				t.Errorf("accept %d: body version %d (kept %v)", tc.accept, b.V, tc.want)
			}
		}
		rs.mu.Lock()
		for _, r := range rs.buf {
			if has := strings.Contains(string(r.body), `"policy_version"`); has != tc.want {
				t.Errorf("accept %d: body names policy_version %v, want %v: %s", tc.accept, has, tc.want, r.body)
			}
		}
		rs.mu.Unlock()
	}
}

// TestTLSGroupsFollowTheReadersRecordVersion: a runner's sink writes the TLS groups, and a version-3 body, only when
// the runner's accept says it keeps version-3 records; at 2 or less the same row goes without them and without a
// version above 1, and the accept of a reconnect decides the next row, not one already queued.
func TestTLSGroupsFollowTheReadersRecordVersion(t *testing.T) {
	for _, tc := range []struct {
		accept int
		want   bool
	}{{0, false}, {1, false}, {2, false}, {3, true}} {
		p, rs, f, _ := runnerTraced(t, false, nil)
		acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.accept}, 1)
		ev := &egress.TLSEvidence{Agent: "X25519MLKEM768"}
		ev.SetOrigin("SecP256r1MLKEM768")
		p.sink.emit(egress.DecisionLog{Request: egress.Request{TLS: ev}, Decision: egress.Allow})
		bodies := queued(t, rs)
		if len(bodies) == 0 {
			t.Fatalf("accept %d: no record queued", tc.accept)
		}
		for _, b := range bodies {
			kept := b.Decision.AgentTLSGroup == "X25519MLKEM768" && b.Decision.OriginTLSGroup == "SecP256r1MLKEM768"
			if kept != tc.want || !tc.want && (b.Decision.AgentTLSGroup != "" || b.Decision.OriginTLSGroup != "" || b.V > 1) || tc.want && b.V != 3 {
				t.Errorf("accept %d: groups %q/%q, body version %d, want kept %v", tc.accept, b.Decision.AgentTLSGroup, b.Decision.OriginTLSGroup, b.V, tc.want)
			}
		}
		rs.mu.Lock()
		for _, r := range rs.buf {
			if has := strings.Contains(string(r.body), `"agent_tls_group"`); has != tc.want {
				t.Errorf("accept %d: body names agent_tls_group %v, want %v: %s", tc.accept, has, tc.want, r.body)
			}
		}
		rs.mu.Unlock()
	}
}
