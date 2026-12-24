// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	callEndDoor = "/api/v1/internal/decisions"
	testSpanID  = "00f067aa0ba902b7"
)

// testCallEnd is a valid, complete, metered call record that ended a second ago.
func testCallEnd() *egress.CallEnd {
	end := time.Now().UTC().Add(-time.Second)
	answered := end.Add(-100 * time.Millisecond)
	return &egress.CallEnd{
		SpanID: testSpanID, Context: egress.CallContextRun,
		StartedAt: end.Add(-time.Second), SentAt: end.Add(-900 * time.Millisecond), AnsweredAt: &answered, EndedAt: end,
		Status: 200, Ending: egress.CallEndingComplete, Stream: true, RequestModel: "model-a",
		Usage: &egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: "api.anthropic.com", Model: "model-a",
			Input: 10, Output: 20, CacheRead: 5, State: "counted"},
	}
}

func testCallEndLog(call *egress.CallEnd) egress.DecisionLog {
	return egress.DecisionLog{
		Request: egress.Request{Host: "api.anthropic.com", Port: 443, Method: "POST"}, Decision: egress.CallEnded,
		RuleSource: "policy:allowlist", SpanID: testSpanID, Call: call,
	}
}

func callEndServer(h *harness, st *batchDoorStore, usageOff bool) (*Server, *recRecorder) {
	rec := &recRecorder{}
	cfg := baseTestConfig(h, st)
	cfg.Audit = rec
	cfg.ModelUsageOff = usageOff
	return New(cfg), rec
}

// postCallEnd posts dl through the door as a single post, as a batch of one, or as a batch record posted alone
// with its identity headers, and returns the audit rows it wrote.
func postCallEnd(t *testing.T, srv *Server, rec *recRecorder, tok, how string, dl egress.DecisionLog) []types.AuditEvent {
	t.Helper()
	switch how {
	case "single":
		raw, _ := json.Marshal(dl)
		rw := doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, string(raw), nil)
		if rw.Code != http.StatusAccepted {
			t.Fatalf("single post = %d %s", rw.Code, rw.Body.String())
		}
	case "batch":
		body, _ := batchBody(t, time.Now().UTC(), dl)
		rw := doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, body, batchHeaders(false))
		if rw.Code != http.StatusAccepted {
			t.Fatalf("batch post = %d %s", rw.Code, rw.Body.String())
		}
	case "alone":
		raw, _ := json.Marshal(dl)
		hdr := map[string]string{proxy.DecisionIDHeader: uuid.NewString(), proxy.DecisionTimeHeader: time.Now().UTC().Format(time.RFC3339Nano)}
		rw := doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, string(raw), hdr)
		if rw.Code != http.StatusAccepted {
			t.Fatalf("batch record alone = %d %s", rw.Code, rw.Body.String())
		}
	default:
		t.Fatalf("unknown way %q", how)
	}
	return rec.snapshot()
}

func callRowData(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("row data: %v", err)
	}
	return m
}

// TestDecisionEvents_CallEndRow: a posted call record, single and in a batch, writes one egress.call.end row
// with the documented keys and no path; no decision metric, no deny count and no idle-clock touch.
func TestDecisionEvents_CallEndRow(t *testing.T) {
	h := newHarness(t)
	for _, how := range []string{"single", "batch", "alone"} {
		t.Run(how, func(t *testing.T) {
			runID := uuid.New()
			tok := h.mintRunToken(t, runID)
			st := &batchDoorStore{}
			srv, rec := callEndServer(h, st, false)
			rows := postCallEnd(t, srv, rec, tok, how, testCallEndLog(testCallEnd()))
			if len(rows) != 1 || rows[0].Action != egress.CallEndAction || rows[0].Outcome != "success" {
				t.Fatalf("rows = %+v; want one successful %s row", rows, egress.CallEndAction)
			}
			d := callRowData(t, rows[0])
			for _, k := range []string{"span_id", "context", "started_at", "sent_at", "answered_at", "ended_at", "duration_ms",
				"status", "ending", "stream", "request_model", "usage", "host", "port", "method", "rule_source", "evidence_source"} {
				if _, ok := d[k]; !ok {
					t.Errorf("row lacks %q: %v", k, d)
				}
			}
			for _, k := range []string{"path", "call_invalid", "parent_span_id", "attempts"} {
				if _, ok := d[k]; ok {
					t.Errorf("row has %q: %v", k, d)
				}
			}
			if d["evidence_source"] != "wardyn" {
				t.Errorf("evidence_source = %v, want wardyn for a server-placed run posting directly", d["evidence_source"])
			}
			if denies, reauth := decisionCounters(srv); denies != 0 || reauth != 0 {
				t.Errorf("deny count %d, reauth %d; want neither", denies, reauth)
			}
			var buf bytes.Buffer
			srv.metrics.writeLatency(&buf)
			if strings.Contains(buf.String(), string(egress.CallEnded)) {
				t.Errorf("a call record reached the decision histogram:\n%s", buf.String())
			}
			if len(st.touched) != 0 || len(st.stamped) != 0 {
				t.Errorf("a call record touched %v, stamped %v; want neither", st.touched, st.stamped)
			}
		})
	}
}

// TestDecisionEvents_CallEndWithoutCall: a call.end decision with no call, and one with an invalid call, write
// call_invalid: true and a failure, and none of the record's fields.
func TestDecisionEvents_CallEndWithoutCall(t *testing.T) {
	h := newHarness(t)
	bad := testCallEnd()
	bad.SpanID = "not-a-span-id"
	for name, call := range map[string]*egress.CallEnd{"no call": nil, "invalid call": bad} {
		t.Run(name, func(t *testing.T) {
			tok := h.mintRunToken(t, uuid.New())
			srv, rec := callEndServer(h, &batchDoorStore{}, false)
			rows := postCallEnd(t, srv, rec, tok, "single", testCallEndLog(call))
			if len(rows) != 1 || rows[0].Action != egress.CallEndAction || rows[0].Outcome != "failure" {
				t.Fatalf("rows = %+v; want one failed %s row", rows, egress.CallEndAction)
			}
			d := callRowData(t, rows[0])
			if d["call_invalid"] != true || d["span_id"] != nil || d["usage"] != nil || d["started_at"] != nil {
				t.Errorf("data = %v; want call_invalid and no call field", d)
			}
		})
	}
}

// TestDecisionEvents_SpanIDOnRow: a decision with a valid span id stores it with its evidence source; an invalid
// one stores neither, and a decision without one is as it was.
func TestDecisionEvents_SpanIDOnRow(t *testing.T) {
	h := newHarness(t)
	srv, _ := callEndServer(h, &batchDoorStore{}, false)
	claims := &identity.Claims{RunID: uuid.New(), SPIFFEID: "spiffe://wardyn.local/run/x"}
	ctx := contextWithLiveRun(context.Background(), &types.AgentRun{ID: claims.RunID, State: types.RunRunning})
	allow := egress.DecisionLog{Request: egress.Request{Host: "api.example.com", Method: "GET"}, Decision: egress.Allow, RuleSource: "policy:allowlist"}
	for name, tc := range map[string]struct {
		span string
		want bool
	}{"valid": {testSpanID, true}, "upper case": {strings.ToUpper(testSpanID), false}, "short": {"00f0", false}, "none": {"", false}} {
		dl := allow
		dl.SpanID = tc.span
		ev, _ := srv.decisionEvents(ctx, claims, "", dl)
		d := callRowData(t, *ev)
		_, hasSpan := d["span_id"]
		_, hasSrc := d["evidence_source"]
		if hasSpan != tc.want || hasSrc != tc.want {
			t.Errorf("%s: span_id %v, evidence_source %v; want both %v (%v)", name, hasSpan, hasSrc, tc.want, d)
		}
		if tc.want && (d["span_id"] != testSpanID || d["evidence_source"] != "wardyn") {
			t.Errorf("%s: data = %v", name, d)
		}
	}
}

// TestDecisionEvents_RunSpanIDRefused: on a traced run, a decision and a git transfer naming the run span's own id
// store no span_id, and a call record naming it is call_invalid, as for a runner's spooled rows.
func TestDecisionEvents_RunSpanIDRefused(t *testing.T) {
	h := newHarness(t)
	srv, _ := callEndServer(h, &batchDoorStore{}, false)
	claims := &identity.Claims{RunID: uuid.New(), SPIFFEID: "spiffe://wardyn.local/run/x"}
	runnerID := uuid.New()
	run := &types.AgentRun{ID: claims.RunID, State: types.RunRunning, RunnerID: &runnerID, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736"}
	ctx := contextWithLiveRun(context.Background(), run)
	runSpan := tracectx.RunSpanID(run.TraceID, run.ID)
	call := testCallEnd()
	call.SpanID = runSpan
	allow := egress.DecisionLog{Request: egress.Request{Host: "api.example.com", Method: "GET"}, Decision: egress.Allow, SpanID: runSpan}
	transfer := allow
	transfer.GitTransfer = &egress.GitTransfer{Ending: egress.GitTransferComplete}
	for name, dl := range map[string]egress.DecisionLog{"decision": allow, "git transfer": transfer, "call": testCallEndLog(call)} {
		ev, _ := srv.decisionEvents(ctx, claims, "", dl)
		d := callRowData(t, *ev)
		if d["span_id"] != nil || (name == "call") != (d["call_invalid"] == true) {
			t.Errorf("%s: data = %v; want no span_id, and call_invalid on the call record alone", name, d)
		}
	}
	allow.SpanID = testSpanID
	if ev, _ := srv.decisionEvents(ctx, claims, "", allow); callRowData(t, *ev)["span_id"] != testSpanID {
		t.Errorf("a call span's own id was dropped: %s", ev.Data)
	}
}

// TestDecisionEvents_CallEndUsageOptOut: with ModelUsageOff, a metered call record posted alone, in a batch and as
// a batch record posted alone keeps its times, status, ending and stream and drops usage and request_model. With
// the opt-out off, the same records keep both. The proxy's record is not changed.
func TestDecisionEvents_CallEndUsageOptOut(t *testing.T) {
	h := newHarness(t)
	for _, off := range []bool{true, false} {
		for _, how := range []string{"single", "batch", "alone"} {
			t.Run(how+map[bool]string{true: " off", false: " on"}[off], func(t *testing.T) {
				tok := h.mintRunToken(t, uuid.New())
				srv, rec := callEndServer(h, &batchDoorStore{}, off)
				call := testCallEnd()
				rows := postCallEnd(t, srv, rec, tok, how, testCallEndLog(call))
				if len(rows) != 1 || rows[0].Action != egress.CallEndAction {
					t.Fatalf("rows = %+v; want one call row", rows)
				}
				d := callRowData(t, rows[0])
				for _, k := range []string{"started_at", "sent_at", "ended_at", "status", "ending", "stream", "span_id"} {
					if _, ok := d[k]; !ok {
						t.Errorf("row lacks %q: %v", k, d)
					}
				}
				_, hasUsage := d["usage"]
				_, hasModel := d["request_model"]
				if hasUsage == off || hasModel == off {
					t.Errorf("opt-out %v: usage %v, request_model %v; want both %v (%v)", off, hasUsage, hasModel, !off, d)
				}
			})
		}
	}
	call := testCallEnd()
	srv, _ := callEndServer(h, &batchDoorStore{}, true)
	claims := &identity.Claims{RunID: uuid.New()}
	srv.decisionEvents(context.Background(), claims, "", testCallEndLog(call))
	if call.Usage == nil || call.RequestModel == "" {
		t.Error("the opt-out changed the caller's record")
	}
}

// TestDecisionEvents_OriginByDoor: the same call record and span-id allow, through each door, carry the
// evidence source the authenticated request decides, never the body.
func TestDecisionEvents_OriginByDoor(t *testing.T) {
	h := newHarness(t)
	srv, _ := callEndServer(h, &batchDoorStore{}, false)
	runner := uuid.New()
	run := func(mut func(*types.AgentRun)) *types.AgentRun {
		r := &types.AgentRun{ID: uuid.New(), State: types.RunRunning}
		if mut != nil {
			mut(r)
		}
		return r
	}
	doors := []struct {
		name string
		ctx  func(*types.AgentRun) context.Context
		run  *types.AgentRun
		want string
	}{
		{"server-placed direct", func(r *types.AgentRun) context.Context { return contextWithLiveRun(context.Background(), r) }, run(nil), "wardyn"},
		{"runner relay", func(r *types.AgentRun) context.Context {
			return context.WithValue(contextWithLiveRun(context.Background(), r), relayRunnerKey{}, runner)
		}, run(nil), "runner_asserted"},
		{"in-process engine", func(r *types.AgentRun) context.Context {
			ctx := context.WithValue(contextWithLiveRun(context.Background(), r), relayRunnerKey{}, runner)
			return context.WithValue(ctx, viaOrgCallKey{}, true)
		}, run(nil), "wardyn"},
		{"run on a runner, no relay", func(r *types.AgentRun) context.Context { return contextWithLiveRun(context.Background(), r) },
			run(func(r *types.AgentRun) { r.RunnerID = &runner }), "runner_asserted"},
		{"run recorded runner-asserted", func(r *types.AgentRun) context.Context { return contextWithLiveRun(context.Background(), r) },
			run(func(r *types.AgentRun) { r.EvidenceSource = types.RunEvidenceRunnerAsserted }), "runner_asserted"},
		{"no live run", func(*types.AgentRun) context.Context { return context.Background() }, run(nil), "runner_asserted"},
	}
	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			ctx := door.ctx(door.run)
			claims := &identity.Claims{RunID: door.run.ID, SPIFFEID: "spiffe://wardyn.local/run/x"}
			if got := decisionOrigin(ctx); string(got) != door.want {
				t.Errorf("decisionOrigin = %q, want %q", got, door.want)
			}
			call, _ := srv.decisionEvents(ctx, claims, "", testCallEndLog(testCallEnd()))
			allow := egress.DecisionLog{Request: egress.Request{Host: "api.example.com", Method: "GET"}, Decision: egress.Allow, SpanID: testSpanID}
			spanned, _ := srv.decisionEvents(ctx, claims, "", allow)
			for _, ev := range []*types.AuditEvent{call, spanned} {
				if d := callRowData(t, *ev); d["evidence_source"] != door.want {
					t.Errorf("%s row says %v, want %s", ev.Action, d["evidence_source"], door.want)
				}
			}
			// A key the body adds for itself changes nothing: the proxy's struct has no field to carry it.
			forged := egress.DecisionLog{}
			raw := `{"request":{"host":"api.example.com","method":"GET"},"decision":"allow","span_id":"` + testSpanID + `","evidence_source":"wardyn"}`
			if err := json.Unmarshal([]byte(raw), &forged); err != nil {
				t.Fatal(err)
			}
			again, _ := srv.decisionEvents(ctx, claims, "", forged)
			if d := callRowData(t, *again); d["evidence_source"] != door.want {
				t.Errorf("a body's evidence_source moved the row to %v, want %s", d["evidence_source"], door.want)
			}
			// An ordinary allow without a span id gets neither key, through every door.
			plain, _ := srv.decisionEvents(ctx, claims, "", egress.DecisionLog{Request: egress.Request{Host: "api.example.com"}, Decision: egress.Allow})
			if d := callRowData(t, *plain); d["evidence_source"] != nil || d["span_id"] != nil {
				t.Errorf("an ordinary allow carries %v", d)
			}
		})
	}
}

// TestDecisionDoor_RefusesInconsistentCallEnd: a call-end record that carries a sibling decision field, and a call on
// any other decision, is refused with the decision-log reason through the single post, the batch record posted alone
// and the batch: no decision or call row, no clock touch, no deny count, no hint. A well-formed call-end record is taken by each.
func TestDecisionDoor_RefusesInconsistentCallEnd(t *testing.T) {
	h := newHarness(t)
	approval := uuid.New()
	withCall := func(edit func(dl *egress.DecisionLog)) egress.DecisionLog {
		dl := testCallEndLog(testCallEnd())
		edit(&dl)
		return dl
	}
	forms := map[string]egress.DecisionLog{
		"usage": withCall(func(dl *egress.DecisionLog) {
			dl.Usage = &egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", State: "counted", Input: 1}
		}),
		"dns": withCall(func(dl *egress.DecisionLog) {
			dl.DNS = &egress.DNSQuery{Name: "dns.example.com", Type: "A", Outcome: "answered", Via: "proxy"}
		}),
		"upstream fault": withCall(func(dl *egress.DecisionLog) { dl.UpstreamFault = "throttled" }),
		"scan bypass": withCall(func(dl *egress.DecisionLog) {
			dl.Scan = &egress.ScanSummary{Coverage: "tunneled-opaque", Action: "bypass"}
		}),
		"scan": withCall(func(dl *egress.DecisionLog) {
			dl.Scan = &egress.ScanSummary{Scanned: true, Coverage: "inspectable", Action: "block"}
		}),
		"path":            withCall(func(dl *egress.DecisionLog) { dl.Request.Path = "/v1/x" }),
		"approval id":     withCall(func(dl *egress.DecisionLog) { dl.ApprovalID = &approval }),
		"repeat":          withCall(func(dl *egress.DecisionLog) { dl.Repeat = 3 }),
		"cause":           withCall(func(dl *egress.DecisionLog) { dl.Cause = "dial" }),
		"gateway call id": withCall(func(dl *egress.DecisionLog) { dl.GatewayCallID = "call-1" }),
		"refusal": withCall(func(dl *egress.DecisionLog) {
			dl.Refusal = &egress.Refusal{By: egress.RefusedByWardyn, Reason: "policy"}
		}),
		"call on allow": {Request: egress.Request{Host: "api.example.com", Method: "GET"}, Decision: egress.Allow, RuleSource: "policy:allowlist",
			Call: testCallEnd()},
	}
	for name, dl := range forms {
		for _, how := range []string{"single", "alone", "batch"} {
			t.Run(name+" "+how, func(t *testing.T) {
				tok := h.mintRunToken(t, uuid.New())
				st := &batchDoorStore{}
				srv, rec := callEndServer(h, st, false)
				var w *httptest.ResponseRecorder
				switch how {
				case "single":
					raw, _ := json.Marshal(dl)
					w = doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, string(raw), nil)
				case "alone":
					raw, _ := json.Marshal(dl)
					hdr := map[string]string{proxy.DecisionIDHeader: uuid.NewString(), proxy.DecisionTimeHeader: time.Now().UTC().Format(time.RFC3339Nano)}
					w = doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, string(raw), hdr)
				case "batch":
					body, _ := batchBody(t, time.Now().UTC(), dl)
					w = doWithHeaders(t, srv, http.MethodPost, callEndDoor, tok, body, batchHeaders(false))
				}
				if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonInternalDecisionLogInvalid) {
					t.Fatalf("%s %s = %d %s, want 400 %s", name, how, w.Code, w.Body.String(), reasonInternalDecisionLogInvalid)
				}
				for _, row := range rec.snapshot() { // the refusal's own once-per-run trail row is the only one
					if row.Action != runReportLostAction {
						t.Errorf("a %s row was written for a refused post", row.Action)
					}
				}
				if denies, reauth := decisionCounters(srv); denies != 0 || reauth != 0 || len(st.touched) != 0 || len(st.stamped) != 0 {
					t.Errorf("side effects: denies %d reauth %d touched %v stamped %v", denies, reauth, st.touched, st.stamped)
				}
			})
		}
	}
	// The consistent record is taken by every door.
	for _, how := range []string{"single", "alone", "batch"} {
		tok := h.mintRunToken(t, uuid.New())
		srv, rec := callEndServer(h, &batchDoorStore{}, false)
		if rows := postCallEnd(t, srv, rec, tok, how, testCallEndLog(testCallEnd())); len(rows) != 1 {
			t.Errorf("%s: %d rows for a consistent call-end record, want 1", how, len(rows))
		}
	}
}

// TestConsistentDecision: the record the proxy writes for a call end is consistent, with or without a call, host and
// rule source; every sibling decision field, a decision other than call.end and a call on another decision are not.
func TestConsistentDecision(t *testing.T) {
	good := testCallEndLog(testCallEnd())
	if !consistentDecision(good) {
		t.Fatal("a well-formed call-end record was refused")
	}
	bare := egress.DecisionLog{Decision: egress.CallEnded}
	if !consistentDecision(bare) {
		t.Error("a call-end record with no call was refused")
	}
	for name, dl := range map[string]egress.DecisionLog{
		"ordinary allow":    {Request: egress.Request{Host: "api.example.com"}, Decision: egress.Allow, RuleSource: "policy:allowlist"},
		"ordinary deny":     {Request: egress.Request{Host: "api.example.com"}, Decision: egress.Deny},
		"dns":               {DNS: &egress.DNSQuery{Name: "x.example.com"}},
		"metered usage row": {Decision: egress.Allow, RuleSource: "llm:usage", Usage: &egress.ModelUsage{CallID: uuid.New()}},
	} {
		if !consistentDecision(dl) {
			t.Errorf("%s was refused", name)
		}
	}
	for name, edit := range map[string]func(dl *egress.DecisionLog){
		"usage":          func(dl *egress.DecisionLog) { dl.Usage = &egress.ModelUsage{} },
		"dns":            func(dl *egress.DecisionLog) { dl.DNS = &egress.DNSQuery{} },
		"upstream fault": func(dl *egress.DecisionLog) { dl.UpstreamFault = "x" },
		"scan":           func(dl *egress.DecisionLog) { dl.Scan = &egress.ScanSummary{} },
		"path":           func(dl *egress.DecisionLog) { dl.Request.Path = "/x" },
		"repeat":         func(dl *egress.DecisionLog) { dl.Repeat = 1 },
	} {
		dl := testCallEndLog(testCallEnd())
		edit(&dl)
		if consistentDecision(dl) {
			t.Errorf("a call-end record with %s was accepted", name)
		}
	}
	allow := egress.DecisionLog{Decision: egress.Allow, Call: testCallEnd()}
	if consistentDecision(allow) {
		t.Error("a call on an allow was accepted")
	}
}
