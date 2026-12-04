// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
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
		accept, org int
		want        bool
	}{{0, 0, false}, {1, 1, false}, {2, 2, false}, {3, 0, false}, {3, 2, false}, {2, 3, false}, {3, 3, true}} {
		p, rs, f, _ := runnerTraced(t, false, nil)
		p.sink.policyVersion = version
		acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.accept, OrgRecordVersion: tc.org}, 1)
		plainGet(t, p, nil)
		bodies := queued(t, rs)
		if len(bodies) == 0 {
			t.Fatalf("accept %d/%d: no record queued", tc.accept, tc.org)
		}
		for _, b := range bodies {
			if got := b.Decision.PolicyVersion; (got == version) != tc.want || (got != "" && got != version) {
				t.Errorf("accept %d/%d: policy_version %q, want kept %v", tc.accept, tc.org, got, tc.want)
			}
			if tc.want && b.V != 3 || !tc.want && b.V > 1 {
				t.Errorf("accept %d/%d: body version %d (kept %v)", tc.accept, tc.org, b.V, tc.want)
			}
		}
		rs.mu.Lock()
		for _, r := range rs.buf {
			if has := strings.Contains(string(r.body), `"policy_version"`); has != tc.want {
				t.Errorf("accept %d/%d: body names policy_version %v, want %v: %s", tc.accept, tc.org, has, tc.want, r.body)
			}
		}
		rs.mu.Unlock()
	}
}

// TestTLSGroupsFollowTheReadersRecordVersion: a runner's sink writes the TLS groups, and a version-3 body, only when
// the runner's accept says it keeps version-3 records and its organisation stores them; at 2 or less the same row goes without them and without a
// version above 1, and the accept of a reconnect decides the next row, not one already queued.
func TestTLSGroupsFollowTheReadersRecordVersion(t *testing.T) {
	for _, tc := range []struct {
		accept, org int
		want        bool
	}{{0, 0, false}, {1, 1, false}, {2, 2, false}, {3, 0, false}, {3, 2, false}, {2, 3, false}, {3, 3, true}} {
		p, rs, f, _ := runnerTraced(t, false, nil)
		acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: tc.accept, OrgRecordVersion: tc.org}, 1)
		ev := &egress.TLSEvidence{Agent: "X25519MLKEM768"}
		ev.SetOrigin("SecP256r1MLKEM768")
		p.sink.emit(egress.DecisionLog{Request: egress.Request{TLS: ev}, Decision: egress.Allow})
		bodies := queued(t, rs)
		if len(bodies) == 0 {
			t.Fatalf("accept %d/%d: no record queued", tc.accept, tc.org)
		}
		for _, b := range bodies {
			kept := b.Decision.AgentTLSGroup == "X25519MLKEM768" && b.Decision.OriginTLSGroup == "SecP256r1MLKEM768"
			if kept != tc.want || !tc.want && (b.Decision.AgentTLSGroup != "" || b.Decision.OriginTLSGroup != "" || b.V > 1) || tc.want && b.V != 3 {
				t.Errorf("accept %d/%d: groups %q/%q, body version %d, want kept %v", tc.accept, tc.org, b.Decision.AgentTLSGroup, b.Decision.OriginTLSGroup, b.V, tc.want)
			}
		}
		rs.mu.Lock()
		for _, r := range rs.buf {
			if has := strings.Contains(string(r.body), `"agent_tls_group"`); has != tc.want {
				t.Errorf("accept %d/%d: body names agent_tls_group %v, want %v: %s", tc.accept, tc.org, has, tc.want, r.body)
			}
		}
		rs.mu.Unlock()
	}
}

// A version-3 record queued while the organisation stored version 3 still goes to a reconnect whose accept says the
// organisation now stores less: the hold keys on what the runner keeps (record_version), so nothing behind it waits,
// and the runner's replay is what holds the row until the organisation stores it again.
func TestTLSGroupsQueuedRecordSurvivesOrgRollback(t *testing.T) {
	p, rs, f, _ := runnerTraced(t, false, nil)
	c := acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 3, OrgRecordVersion: 3}, 1)
	ev := &egress.TLSEvidence{Agent: "X25519MLKEM768"}
	p.sink.emit(egress.DecisionLog{Request: egress.Request{TLS: ev}, Decision: egress.Allow})
	first := readFrame(t, c)
	if first.T != FrameRecord || first.Seq != 1 {
		t.Fatalf("session 1 got %+v, want record 1", first)
	}
	c.Close()
	c2 := acceptAs(t, rs, f.next(), SinkFrame{Gen: 2, RecordVersion: 3, OrgRecordVersion: 2}, 2)
	again := readFrame(t, c2)
	if again.T != FrameRecord || again.Seq != 1 || !strings.Contains(string(again.Body), `"agent_tls_group"`) || string(again.Body) != string(first.Body) {
		t.Fatalf("reconnect got %+v, want record 1 resent unchanged", again)
	}
	p.sink.emit(egress.DecisionLog{Request: egress.Request{TLS: ev}, Decision: egress.Allow})
	next := readFrame(t, c2)
	var body RecordBody
	if err := json.Unmarshal(next.Body, &body); err != nil || next.T != FrameRecord || next.Seq != 2 || body.V > 1 || body.Decision.AgentTLSGroup != "" {
		t.Fatalf("next row = %+v (%v), want record 2 written without the groups", next, err)
	}
}
