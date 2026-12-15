// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// decisionLogFieldsNotIngested are egress.DecisionLog's top-level JSON fields
// decisionEvents (internal_decisions_batch.go) deliberately does NOT fold into the
// audit row's flat Data map: Request is exploded into host/port/method/path
// instead; Decision drives the action suffix ("egress."+Decision) and the
// outcome, never a Data field of its own; Scan becomes its OWN separate
// llm.scan.* event rather than riding this one; and Usage (a model call's token
// counts) is stored as its own usage row by ingestModelUsage and writes no egress
// row at all (run_model_usage.go; pinned by
// TestInternalDecision_MeteredCallIsOneDecisionRowAndOneUsageRow); DNS (one sandbox
// DNS query) is its own run.dns.query row and writes no egress row
// (TestPostDecision_DNSQueryIsItsOwnRow); and Candidate, which is written flat as candidate_rev and
// candidate_verdict (TestDecisionIngest_CandidateLandsInTheAuditRow); and Call (a call-end record), which is its
// own egress.call.end row (TestDecisionEvents_CallEndRow) and rides no decision row; and GitTransfer (a brokered
// git request's byte counts), which is its own egress.git.transfer row (TestDecisionEventsGitTransferRow).
var decisionLogFieldsNotIngested = map[string]bool{"request": true, "decision": true, "scan": true, "usage": true, "dns": true, "candidate": true, "call": true, "git_transfer": true}

// decisionLogFieldsFromHelper are the JSON fields decisionEvents writes by calling a DecisionLog method that sets the
// keys itself, so the key's name is not spelled in decisionEvents: the tag maps to the call the guard requires there.
// agent_tls_group and origin_tls_group are written by TLSAuditFields (egress/tls_evidence.go), the method the runner
// spool replay (store.runnerDecisionEvents) calls too, so a decision from a runner carries them the same way.
var decisionLogFieldsFromHelper = map[string]string{
	"agent_tls_group":  "dl.TLSAuditFields(fields)",
	"origin_tls_group": "dl.TLSAuditFields(fields)",
}

// TestHandlePostDecisionCarriesEveryDecisionLogField pins decisionEvents'
// CLOSED map[string]any literal (internal_decisions_batch.go) to egress.DecisionLog's actual
// field set BY JSON TAG, reflectively — nothing pinned this before this lane
// (see the Cause/Via fields it was written for): a field added to
// DecisionLog is silently dropped at the one ingest chokepoint that turns a
// proxy decision into an audit row, with no test net to catch it. That chokepoint is decisionEvents, which both
// the single post (handlePostDecision) and the batch post (handlePostDecisionBatch) call, so one pin covers both.
func TestHandlePostDecisionCarriesEveryDecisionLogField(t *testing.T) {
	src := readIngestSource(t)
	typ := reflect.TypeOf(egress.DecisionLog{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		if decisionLogFieldsNotIngested[tag] {
			continue
		}
		if call, ok := decisionLogFieldsFromHelper[tag]; ok {
			if !strings.Contains(src, call) {
				t.Errorf("egress.DecisionLog.%s (json %q) is carried by %s, which decisionEvents no longer calls", f.Name, tag, call)
			}
			continue
		}
		if !strings.Contains(src, `"`+tag+`"`) {
			t.Errorf("egress.DecisionLog.%s (json %q) is not referenced anywhere in decisionEvents — "+
				"a field silently dropped at the one place that turns a proxy decision into an audit row",
				f.Name, tag)
		}
	}
}

// readIngestSource returns decisionEvents' own function body (internal_decisions_batch.go,
// from its signature to the next top-level func), so the guard above is
// scoped to the ingest row builder and cannot be satisfied by an unrelated mention
// of the same word elsewhere in the file.
func readIngestSource(t *testing.T) string {
	t.Helper()
	// go test's cwd is the package directory, so "internal_decisions_batch.go" (this package's
	// own file) resolves without needing to locate the repo root.
	b, err := os.ReadFile("internal_decisions_batch.go")
	if err != nil {
		t.Fatalf("read internal_decisions_batch.go: %v", err)
	}
	full := string(b)
	start := strings.Index(full, "func (s *Server) decisionEvents(")
	if start < 0 {
		t.Fatal("decisionEvents not found in internal/api/internal_decisions_batch.go — re-anchor this guard")
	}
	rest := full[start+1:]
	end := strings.Index(rest, "\nfunc ")
	if end < 0 {
		t.Fatal("could not find the end of decisionEvents — re-anchor this guard")
	}
	return full[start : start+1+end]
}

// TestDecisionIngest_CauseAndViaLandInTheAuditRow is the end-to-end
// companion to the reflective guard above: it drives a real DecisionLog
// carrying Cause/Via through the actual HTTP ingest and reads back the
// PERSISTED audit event's Data payload, so a future refactor that keeps the
// map literal but stops it reaching the audit event still fails.
func TestDecisionIngest_CauseAndViaLandInTheAuditRow(t *testing.T) {
	h := newHarness(t)
	srv := h.srv
	runID := uuid.New()
	tok := h.mintRunToken(t, runID)

	const cause = "tcp dial: dial tcp 10.0.0.1:443: connect: connection refused"
	body, err := json.Marshal(egress.DecisionLog{
		Request:    egress.Request{Host: "portal.sso.us-east-1.amazonaws.com", Port: 443, Method: http.MethodGet},
		Decision:   egress.Deny,
		RuleSource: "builtin:dial-failed",
		Cause:      cause,
		Via:        "direct",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := do(t, srv, http.MethodPost, "/api/v1/internal/decisions", tok, string(body)); w.Code >= 300 {
		t.Fatalf("post decision: code = %d; body=%s", w.Code, w.Body.String())
	}

	if len(h.audit.events) == 0 {
		t.Fatal("no audit event recorded")
	}
	ev := h.audit.events[len(h.audit.events)-1]
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatalf("decode audit event data: %v (data=%s)", err, ev.Data)
	}
	if data["cause"] != cause {
		t.Errorf("audit event data[\"cause\"] = %v, want %q", data["cause"], cause)
	}
	if data["via"] != "direct" {
		t.Errorf("audit event data[\"via\"] = %v, want %q", data["via"], "direct")
	}
}

// TestDecisionIngest_TLSGroupsLandInTheAuditRow: the guard above accepts agent_tls_group and origin_tls_group on
// decisionEvents' call of TLSAuditFields, so this drives a decision carrying both through the real ingest and reads the
// persisted row: each leg's group is written, and a row about neither leg writes neither key.
func TestDecisionIngest_TLSGroupsLandInTheAuditRow(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	for name, c := range map[string]struct{ agent, origin string }{
		"both legs":   {"X25519", "X25519MLKEM768"},
		"neither leg": {"", ""},
	} {
		body, err := json.Marshal(egress.DecisionLog{
			Request: egress.Request{Host: "t.example", Port: 443, Method: http.MethodGet}, Decision: egress.Allow,
			RuleSource: egress.RuleSourcePolicyAllowed, AgentTLSGroup: c.agent, OriginTLSGroup: c.origin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", tok, string(body)); w.Code >= 300 {
			t.Fatalf("%s: post decision: code = %d; body=%s", name, w.Code, w.Body.String())
		}
		events := h.audit.snapshot()
		var data map[string]any
		if err := json.Unmarshal(events[len(events)-1].Data, &data); err != nil {
			t.Fatalf("%s: decode data: %v", name, err)
		}
		for key, want := range map[string]string{"agent_tls_group": c.agent, "origin_tls_group": c.origin} {
			got, has := data[key]
			if (want == "") == has || (has && got != want) {
				t.Errorf("%s: data[%q] = %v (present %v), want %q", name, key, got, has, want)
			}
		}
	}
}

// TestDecisionIngest_CandidateLandsInTheAuditRow: an allow checked against a unit's candidate allowlist writes
// candidate_rev and candidate_verdict, and an allow without one writes neither key.
func TestDecisionIngest_CandidateLandsInTheAuditRow(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	rev := egress.ListRevision([]string{"a.example"})
	for name, c := range map[string]*egress.CandidateVerdict{
		"checked":     {Rev: rev, Verdict: egress.CandidateWouldDeny},
		"not checked": nil,
	} {
		body, err := json.Marshal(egress.DecisionLog{
			Request: egress.Request{Host: "d.example", Port: 443, Method: http.MethodConnect}, Decision: egress.Allow,
			RuleSource: egress.RuleSourcePolicyAllowed, Candidate: c,
		})
		if err != nil {
			t.Fatal(err)
		}
		if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", tok, string(body)); w.Code >= 300 {
			t.Fatalf("%s: post decision: code = %d; body=%s", name, w.Code, w.Body.String())
		}
		events := h.audit.snapshot()
		if len(events) == 0 {
			t.Fatalf("%s: no audit event recorded", name)
		}
		var data map[string]any
		if err := json.Unmarshal(events[len(events)-1].Data, &data); err != nil {
			t.Fatal(err)
		}
		if c == nil {
			if _, has := data["candidate_rev"]; has {
				t.Errorf("%s: candidate_rev written on an allow with no candidate", name)
			}
			if _, has := data["candidate_verdict"]; has {
				t.Errorf("%s: candidate_verdict written on an allow with no candidate", name)
			}
			continue
		}
		if data["candidate_rev"] != rev || data["candidate_verdict"] != egress.CandidateWouldDeny {
			t.Errorf("%s: data = %v, want candidate_rev %s and candidate_verdict would_deny", name, data, rev)
		}
	}
}
