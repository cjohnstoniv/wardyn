// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Call spans on runs placed on runners, from the runner's spool through the organisation's ingest to the store, and
// the negotiation that decides whether a run's proxy writes them. The Postgres-backed test is guarded by
// WARDYN_TEST_PG and skipped cleanly when unset.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A runner whose caps say spool_version 2 gets spool_calls; caps without it, an unconnected runner and a server
// placement do not.
func TestProxyTrace_SpoolCallsByCaps(t *testing.T) {
	if !spoolCallsByCaps(runnerwire.Caps{SpoolVersion: 2}, true) {
		t.Error("a runner with spool_version 2 got no spool_calls")
	}
	if spoolCallsByCaps(runnerwire.Caps{}, true) || spoolCallsByCaps(runnerwire.Caps{SpoolVersion: 1}, true) {
		t.Error("a runner without spool_version 2 got spool_calls")
	}
	if spoolCallsByCaps(runnerwire.Caps{SpoolVersion: 2}, false) {
		t.Error("a runner that is not connected got spool_calls")
	}
	if (&Server{}).runSpoolCalls(types.AgentRun{ID: uuid.New(), TraceID: tracedRun().TraceID}) {
		t.Error("a server placement got spool_calls")
	}
	run := tracedRun()
	if got := proxyTrace(run, false, true); got == nil || !got.SpoolCalls {
		t.Errorf("proxyTrace(traced, spool calls) = %+v", got)
	}
	raw, err := runner.BuildProxyConfig(run.ID, runner.ProxyConfig{Trace: proxyTrace(run, false, false)}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "spool_calls") {
		t.Errorf("a config without spool calls names the key: %s", raw)
	}
}

// traceRows is the run's stored rows of action, in commit order.
func (f *replayFixture) traceRows(t *testing.T, action string) []types.AuditEvent {
	t.Helper()
	all, err := f.pg.ListAuditEventsAfterSeq(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out []types.AuditEvent
	for _, e := range all {
		if e.RunID != nil && *e.RunID == f.run.ID && e.Action == action {
			out = append(out, e.AuditEvent)
		}
	}
	return out
}

// replay replays the fixture's spool to the organisation at version maxV, each record through the ingest door.
func (f *replayFixture) replay(t *testing.T, maxV int) error {
	t.Helper()
	return f.spool.ReplayVersion(context.Background(), maxV, func(ctx context.Context, rows []runnerspool.Record) error {
		for _, r := range rows {
			b, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if err := f.srv.DecisionIngestFromRunner(ctx, f.runner.ID, runnerwire.Event{Kind: runnerwire.EventSpool, RunID: &f.run.ID, Data: b}); err != nil {
				return err
			}
		}
		return nil
	})
}

// spoolCall appends one traced call to the fixture's spool: its allow under span, then its call record.
func (f *replayFixture) spoolCall(t *testing.T, span string) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)
	req := egress.Request{RunID: f.run.ID, Host: "api.example.test", Port: 443, Method: "GET", Time: at}
	allow := egress.DecisionLog{Request: req, Decision: egress.Allow, RuleSource: "policy:allowed", SpanID: span}
	answered := at
	call := egress.DecisionLog{Request: req, Decision: egress.CallEnded, RuleSource: "policy:allowed", SpanID: span,
		Call: &egress.CallEnd{SpanID: span, Context: egress.CallContextRun, StartedAt: at, SentAt: at, AnsweredAt: &answered,
			EndedAt: at, Status: 200, Ending: egress.CallEndingComplete}}
	for _, d := range []egress.DecisionLog{allow, call} {
		if err := f.spool.Append(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
}

func traceDataOf(t *testing.T, e types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// One traced run on a runner, through every step: all current, the organisation downgraded, then upgraded again, and
// an older runner.
func TestRunnerTracing_EndToEnd_PG(t *testing.T) {
	f := newReplayFixture(t, false)
	const span1, span2 = "00f067aa0ba902b7", "b7ad6b7169203331"

	// 1. All current: the call record and the allow replay; the store has the call row and the allow's span id.
	f.spoolCall(t, span1)
	if err := f.replay(t, runnerspool.RecordVersion); err != nil {
		t.Fatal(err)
	}
	calls, allows := f.traceRows(t, egress.CallEndAction), f.traceRows(t, "egress.allow")
	if len(calls) != 1 || len(allows) != 1 {
		t.Fatalf("stored %d call rows and %d allows, want 1 each", len(calls), len(allows))
	}
	if d := traceDataOf(t, calls[0]); d["evidence_source"] != string(types.RunEvidenceRunnerAsserted) || d["call_invalid"] != nil ||
		calls[0].Actor != "runner:"+f.runner.ID.String() {
		t.Fatalf("call row actor %q data %v, want the runner's valid runner_asserted call", calls[0].Actor, d)
	}
	if d := traceDataOf(t, allows[0]); d["span_id"] != span1 {
		t.Fatalf("allow data %v, want span_id %s", d, span1)
	}

	// 2. The organisation is downgraded: the runner's AUTH_OK names no spool version, so it replays up to version 1
	// and holds the run's version-2 rows and everything after them. Nothing more is stored.
	f.spoolCall(t, span2)
	if err := f.spool.Append(context.Background(), egress.DecisionLog{Request: egress.Request{RunID: f.run.ID, Host: "api.example.test",
		Port: 443, Method: "GET", Time: time.Now().UTC().Truncate(time.Microsecond)}, Decision: egress.Allow, RuleSource: "policy:allowed"}); err != nil {
		t.Fatal(err)
	}
	if err := f.replay(t, 1); !errors.Is(err, runnerspool.ErrRecordAhead) {
		t.Fatalf("replay at version 1 = %v, want the hold", err)
	}
	if n, m := len(f.traceRows(t, egress.CallEndAction)), len(f.traceRows(t, "egress.allow")); n != 1 || m != 1 {
		t.Fatalf("the hold stored %d call rows and %d allows, want still 1 each", n, m)
	}

	// 3. Upgraded again: the held rows, then the later ordinary row, are stored in order, each once.
	if err := f.replay(t, runnerspool.RecordVersion); err != nil {
		t.Fatal(err)
	}
	if err := f.replay(t, runnerspool.RecordVersion); err != nil { // a second pass stores nothing again
		t.Fatal(err)
	}
	calls, allows = f.traceRows(t, egress.CallEndAction), f.traceRows(t, "egress.allow")
	if len(calls) != 2 || len(allows) != 3 {
		t.Fatalf("after the upgrade: %d call rows and %d allows, want 2 and 3", len(calls), len(allows))
	}
	if d := traceDataOf(t, allows[1]); d["span_id"] != span2 {
		t.Fatalf("second allow %v, want span_id %s", d, span2)
	}
	if d := traceDataOf(t, allows[2]); d["span_id"] != nil {
		t.Fatalf("the ordinary allow %v carries a span id", d)
	}

	// 4. Older runners. Caps without trace refuse the traced run at create. Caps with trace but no spool version get a
	// config without spool_calls, so the run's proxy writes no call record and no span id, and its rows replay as
	// today.
	run := tracedRun()
	older := runnerwire.Caps{}
	if r := proxySettingRunnerRefusal(older, true, runner.ProxyConfig{Trace: proxyTrace(run, false, spoolCallsByCaps(older, true))}); r == nil {
		t.Fatal("a runner without trace took a traced run")
	}
	noSpool := runnerwire.Caps{ProxySettings: []string{runnerwire.ProxySettingTrace}}
	if spoolCallsByCaps(noSpool, true) {
		t.Fatal("a runner without spool_version got spool_calls")
	}
	if err := f.spool.Append(context.Background(), egress.DecisionLog{Request: egress.Request{RunID: f.run.ID, Host: "api.example.test",
		Port: 443, Method: "GET", Time: time.Now().UTC().Truncate(time.Microsecond)}, Decision: egress.Allow, RuleSource: "policy:allowed"}); err != nil {
		t.Fatal(err)
	}
	if err := f.replay(t, 1); err != nil {
		t.Fatalf("a version-1 row at version 1 = %v, want it replayed", err)
	}
	if n, m := len(f.traceRows(t, egress.CallEndAction)), f.traceRows(t, "egress.allow"); n != 2 || len(m) != 4 || traceDataOf(t, m[3])["span_id"] != nil {
		t.Fatalf("after the older runner's row: %d call rows, %d allows; want 2 and 4 with no span id on the last", n, len(m))
	}
}

// oldAuthOK is the runner's end of a session whose AUTH_OK reads as an older organisation's: no spool_version.
type oldAuthOK struct{ runnerwire.Conn }

func (c oldAuthOK) ReadFrame(ctx context.Context) (runnerwire.Frame, error) {
	fr, err := c.Conn.ReadFrame(ctx)
	if err != nil || fr.Type != runnerwire.TypeAuthOK {
		return fr, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(fr.Payload, &m); err != nil {
		return fr, err
	}
	delete(m, "spool_version")
	fr.Payload, err = json.Marshal(m)
	return fr, err
}

// sentEvents is what the runner sent the organisation per run, in order: "spool <seq>" or "exit".
type sentEvents struct {
	mu  sync.Mutex
	got map[uuid.UUID][]string
}

func (s *sentEvents) see(in bool, fr runnerwire.Frame) {
	if in || fr.Type != runnerwire.TypeEvent {
		return
	}
	var ev runnerwire.Event
	if json.Unmarshal(fr.Payload, &ev) != nil || ev.RunID == nil {
		return
	}
	entry := ""
	switch ev.Kind {
	case runnerwire.EventSpool:
		var r struct{ Seq int64 }
		if json.Unmarshal(ev.Data, &r) != nil {
			return
		}
		entry = fmt.Sprint("spool ", r.Seq)
	case runnerwire.EventAgentExit:
		entry = "exit"
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got[*ev.RunID] = append(s.got[*ev.RunID], entry)
}

func (s *sentEvents) of(id uuid.UUID) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got[id])
}

// appendSpool appends logs to run's spool in the runner's state directory, as the run's proxy and runnerd's sink do.
func (f *runnerLeaseFixture) appendSpool(t *testing.T, run uuid.UUID, logs ...egress.DecisionLog) {
	t.Helper()
	sp, err := runnerspool.Open(filepath.Join(f.dir, "spools", run.String()), run)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	for _, d := range logs {
		if err := sp.Append(f.ctx, d); err != nil {
			t.Fatal(err)
		}
	}
}

// runTraceRows is run's stored rows of action, in commit order.
func runTraceRows(t *testing.T, st store.PG, runID uuid.UUID, action string) []types.AuditEvent {
	t.Helper()
	all, err := st.ListAuditEventsAfterSeq(context.Background(), 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out []types.AuditEvent
	for _, e := range all {
		if e.RunID != nil && *e.RunID == runID && e.Action == action {
			out = append(out, e.AuditEvent)
		}
	}
	return out
}

// The same scenario on the real runner side: runnerwire's client, the AUTH_OK spool version hook and the offline
// manager's replay, connected to this server's hub. A traced run's call records replay; a reconnect to an AUTH_OK
// without spool_version holds that run's version-2 rows, everything after them and its exit, while another run
// replays and the runner comes ready; a reconnect to a current AUTH_OK sends the held rows, then the exit, once.
func TestRunnerTracing_ReplayHoldOnTheRunnerSide_PG(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	sent := &sentEvents{got: map[uuid.UUID][]string{}}
	f.observe = sent.see
	traced, other := f.localRun(t, 0), f.localRun(t, 0)
	for _, r := range []*types.AgentRun{&traced, &other} {
		f.running(t, r, nil)
		f.placed(t, r)
	}
	const span1, span2 = "00f067aa0ba902b7", "b7ad6b7169203331"
	call := func(run uuid.UUID, span string) []egress.DecisionLog {
		at := time.Now().UTC().Truncate(time.Microsecond)
		req := egress.Request{RunID: run, Host: "api.example.test", Port: 443, Method: "GET", Time: at}
		answered := at
		return []egress.DecisionLog{{Request: req, Decision: egress.Allow, RuleSource: "policy:allowed", SpanID: span},
			{Request: req, Decision: egress.CallEnded, RuleSource: "policy:allowed", SpanID: span,
				Call: &egress.CallEnd{SpanID: span, Context: egress.CallContextRun, StartedAt: at, SentAt: at, AnsweredAt: &answered,
					EndedAt: at, Status: 200, Ending: egress.CallEndingComplete}}}
	}
	plain := func(run uuid.UUID) egress.DecisionLog {
		return egress.DecisionLog{Request: egress.Request{RunID: run, Host: "api.example.test", Port: 443, Method: "GET",
			Time: time.Now().UTC().Truncate(time.Microsecond)}, Decision: egress.Allow, RuleSource: "policy:allowed"}
	}

	// 1. All current: the call record and the allow replay on the connect.
	f.appendSpool(t, traced.ID, call(traced.ID, span1)...)
	f.appendSpool(t, other.ID, plain(other.ID))
	f.wrap = nil
	f.reconnect(t)
	if got := sent.of(traced.ID); !slices.Equal(got, []string{"spool 1", "spool 2"}) {
		t.Fatalf("traced run sent %q, want seq 1 and 2", got)
	}
	calls, allows := runTraceRows(t, f.st, traced.ID, egress.CallEndAction), runTraceRows(t, f.st, traced.ID, "egress.allow")
	if len(calls) != 1 || len(allows) != 1 || traceDataOf(t, allows[0])["span_id"] != span1 ||
		traceDataOf(t, calls[0])["evidence_source"] != string(types.RunEvidenceRunnerAsserted) {
		t.Fatalf("stored %d call rows and %d allows, want 1 each with span %s", len(calls), len(allows), span1)
	}

	// 2. An AUTH_OK without spool_version: the traced run's version-2 rows, the ordinary row after them and its exit
	// wait on the runner; the other run's new row replays, and the runner comes ready (reconnect checks it).
	f.appendSpool(t, traced.ID, append(call(traced.ID, span2), plain(traced.ID))...)
	f.appendSpool(t, other.ID, plain(other.ID))
	f.sub.exited.Store("fake-"+traced.ID.String(), 0)
	f.wrap = func(c runnerwire.Conn) runnerwire.Conn { return oldAuthOK{c} }
	f.reconnect(t)
	if got := sent.of(traced.ID); !slices.Equal(got, []string{"spool 1", "spool 2"}) {
		t.Fatalf("held run sent %q, want nothing past seq 2 and no exit", got)
	}
	if got := sent.of(other.ID); !slices.Equal(got, []string{"spool 1", "spool 2"}) {
		t.Fatalf("other run sent %q, want both its rows during the hold", got)
	}
	if n, m := len(runTraceRows(t, f.st, traced.ID, egress.CallEndAction)), len(runTraceRows(t, f.st, traced.ID, "egress.allow")); n != 1 || m != 1 {
		t.Fatalf("the hold stored %d call rows and %d allows, want still 1 each", n, m)
	}

	// 3. A current AUTH_OK again: the held rows in order, then the exit, each once; a further connect sends nothing.
	f.wrap = nil
	f.reconnect(t)
	f.reconnect(t)
	want := []string{"spool 1", "spool 2", "spool 3", "spool 4", "spool 5", "exit"}
	if got := sent.of(traced.ID); !slices.Equal(got, want) {
		t.Fatalf("traced run sent %q, want %q", got, want)
	}
	if got := sent.of(other.ID); !slices.Equal(got, []string{"spool 1", "spool 2"}) {
		t.Fatalf("other run sent %q after the upgrade, want each row once", got)
	}
	calls, allows = runTraceRows(t, f.st, traced.ID, egress.CallEndAction), runTraceRows(t, f.st, traced.ID, "egress.allow")
	if len(calls) != 2 || len(allows) != 3 {
		t.Fatalf("after the upgrade: %d call rows and %d allows, want 2 and 3", len(calls), len(allows))
	}
	if traceDataOf(t, allows[1])["span_id"] != span2 || traceDataOf(t, allows[2])["span_id"] != nil {
		t.Fatalf("allows %v / %v, want span %s then none", traceDataOf(t, allows[1]), traceDataOf(t, allows[2]), span2)
	}
}
