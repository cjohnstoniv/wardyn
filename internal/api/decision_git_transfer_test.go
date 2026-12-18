// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

func testGitTransferLog(ending string) egress.DecisionLog {
	return egress.DecisionLog{
		Request:     egress.Request{Host: "github.com", Port: 443, Method: "POST", Path: "/wardyn/gh/octocat/hello-world/git-upload-pack"},
		Decision:    egress.Allow,
		RuleSource:  "brokered:git",
		SpanID:      testSpanID,
		GitTransfer: &egress.GitTransfer{BytesOut: 120, BytesIn: 4096, Ending: ending},
	}
}

// TestDecisionEventsGitTransferRow: a posted git transfer, single and in a batch, writes one egress.git.transfer row
// with the documented keys, success for a transfer read to its end and failure for a cut one; no decision metric, no
// deny count and no idle-clock touch.
func TestDecisionEventsGitTransferRow(t *testing.T) {
	h := newHarness(t)
	for _, how := range []string{"single", "batch", "alone"} {
		for ending, outcome := range map[string]string{egress.GitTransferComplete: "success", egress.GitTransferCut: "failure"} {
			t.Run(how+"/"+ending, func(t *testing.T) {
				tok := h.mintRunToken(t, uuid.New())
				st := &batchDoorStore{}
				srv, rec := callEndServer(h, st, false)
				rows := postCallEnd(t, srv, rec, tok, how, testGitTransferLog(ending))
				if len(rows) != 1 || rows[0].Action != egress.GitTransferAction || rows[0].Outcome != outcome || rows[0].Target != "github.com" {
					t.Fatalf("rows = %+v; want one %s row, outcome %s, target github.com", rows, egress.GitTransferAction, outcome)
				}
				d := callRowData(t, rows[0])
				for k, want := range map[string]any{"host": "github.com", "port": float64(443), "method": "POST", "rule_source": "brokered:git",
					"path": "/wardyn/gh/octocat/hello-world/git-upload-pack", "bytes_out": float64(120), "bytes_in": float64(4096), "ending": ending,
					"span_id": testSpanID, "evidence_source": "wardyn"} {
					if d[k] != want {
						t.Errorf("row %q = %v, want %v (row %v)", k, d[k], want, d)
					}
				}
				for _, k := range []string{"approval_id", "repeat", "candidate_rev", "policy_version"} {
					if _, ok := d[k]; ok {
						t.Errorf("row has %q: %v", k, d)
					}
				}
				if denies, reauth := decisionCounters(srv); denies != 0 || reauth != 0 {
					t.Errorf("deny count %d, reauth %d; want neither", denies, reauth)
				}
				if len(st.touched) != 0 || len(st.stamped) != 0 {
					t.Errorf("a git transfer touched %v, stamped %v; want neither", st.touched, st.stamped)
				}
			})
		}
	}
}

// TestConsistentDecisionRefusesGitTransferMixed: a git transfer is an allow carrying its counts and nothing else a
// row of another kind carries; the door refuses any other mix, so the DNS branch never routes one as a DNS query.
func TestConsistentDecisionRefusesGitTransferMixed(t *testing.T) {
	if !consistentDecision(testGitTransferLog(egress.GitTransferComplete)) {
		t.Fatal("a well-formed git transfer was refused")
	}
	for name, edit := range map[string]func(dl *egress.DecisionLog){
		"call":       func(dl *egress.DecisionLog) { dl.Call = testCallEnd() },
		"usage":      func(dl *egress.DecisionLog) { dl.Usage = &egress.ModelUsage{} },
		"dns":        func(dl *egress.DecisionLog) { dl.DNS = &egress.DNSQuery{} },
		"scan":       func(dl *egress.DecisionLog) { dl.Scan = &egress.ScanSummary{} },
		"deny":       func(dl *egress.DecisionLog) { dl.Decision = egress.Deny },
		"call.end":   func(dl *egress.DecisionLog) { dl.Decision = egress.CallEnded },
		"no verdict": func(dl *egress.DecisionLog) { dl.Decision = "" },
	} {
		dl := testGitTransferLog(egress.GitTransferComplete)
		edit(&dl)
		if consistentDecision(dl) {
			t.Errorf("a git transfer with %s was accepted", name)
		}
	}
}
