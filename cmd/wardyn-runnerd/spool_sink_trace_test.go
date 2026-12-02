// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runneractivity"
)

// acceptAt opens a session with the organisation at version org (0: before any connect) and returns its accept.
func (h *sinkHarness) acceptAt(org int) proxy.SinkFrame {
	h.t.Helper()
	if org > 0 {
		h.sink.org.Set(org)
	}
	c := h.dial(h.key, inst)
	acc := mustRead(h.t, c, proxy.FrameAccept)
	mustRead(h.t, c, proxy.FrameGrant)
	return acc
}

func TestSpoolSink_AcceptTraceFollowsOrg(t *testing.T) {
	for org, want := range map[int]bool{1: false, 2: true} {
		h := newSinkHarness(t)
		if acc := h.acceptAt(org); acc.Trace != want {
			t.Fatalf("organisation version %d: accept trace %v, want %v", org, acc.Trace, want)
		}
	}
}

func TestSpoolSink_AcceptNamesRecordVersion(t *testing.T) {
	for _, org := range []int{0, 1, 2} {
		h := newSinkHarness(t)
		if acc := h.acceptAt(org); acc.RecordVersion != 2 {
			t.Fatalf("organisation version %d: accept record_version %d, want 2", org, acc.RecordVersion)
		}
	}
}

func TestSpoolSink_StartsOffline(t *testing.T) {
	h := newSinkHarness(t)
	if acc := h.acceptAt(0); acc.Trace {
		t.Fatal("a runner that has not connected granted call spans")
	}
}

// A record body newer than this runner keeps ends the session: nothing persisted, no ack, the producer seq where it
// was. A version-2 body is persisted and acknowledged.
func TestSpoolSink_RefusesNewerBody(t *testing.T) {
	h := newSinkHarness(t)
	c := h.dial(h.key, inst)
	acc := mustRead(t, c, proxy.FrameAccept)
	mustRead(t, c, proxy.FrameGrant)
	body := func(v int, extra map[string]any) json.RawMessage {
		d := map[string]any{"request": map[string]any{"RunID": h.id, "Host": "example.test", "Time": time.Unix(1, 0).UTC()},
			"decision": "allow", "rule_source": "policy:allowed", "span_id": "00f067aa0ba902b7"}
		m := map[string]any{"admitted": false, "epoch": "00000000-0000-0000-0000-000000000000", "v": v, "decision": d}
		for k, x := range extra {
			m[k] = x
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before, err := h.sink.Liability(t.Context(), h.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: body(3, map[string]any{"future": 1})}); err != nil {
		t.Fatal(err)
	}
	if f, err := read(t, c); err == nil {
		t.Fatalf("a version-3 body was answered: %+v", f)
	}
	after, err := h.sink.Liability(t.Context(), h.id)
	if err != nil {
		t.Fatal(err)
	}
	if before.Producer.Seq != after.Producer.Seq || after.Producer.Seq != 0 {
		t.Fatalf("producer seq %d -> %d, want it unmoved at 0", before.Producer.Seq, after.Producer.Seq)
	}
	rows, err := h.spool().After(t.Context(), 0, 10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("spool holds %d rows (%v), want none", len(rows), err)
	}

	c = h.dial(h.key, inst)
	acc = mustRead(t, c, proxy.FrameAccept)
	mustRead(t, c, proxy.FrameGrant)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: body(2, nil)}); err != nil {
		t.Fatal(err)
	}
	if ack := mustRead(t, c, proxy.FrameAck); ack.Seq != 1 {
		t.Fatalf("ack = %+v", ack)
	}
	rows, err = h.spool().After(t.Context(), 0, 10)
	if err != nil || len(rows) != 1 || rows[0].V != 2 || rows[0].Decision.SpanID != "00f067aa0ba902b7" {
		t.Fatalf("spool rows = %+v (%v), want the version-2 record with its span id", rows, err)
	}
}

// When the organisation's version drops below 2, the session granted call spans is closed and its proxy reconnects to
// an accept with no trace and record_version 2; a session that was never granted them is left alone.
func TestSpoolSink_EndsTraceSessionsWhenOrgDrops(t *testing.T) {
	granted, ungranted := newSinkHarness(t), newSinkHarness(t)
	ungranted.sink.org.Set(1)
	cu := ungranted.dial(ungranted.key, inst)
	if acc := mustRead(t, cu, proxy.FrameAccept); acc.Trace {
		t.Fatal("organisation version 1 granted call spans")
	}
	mustRead(t, cu, proxy.FrameGrant)

	granted.sink.org.Set(2)
	cg := granted.dial(granted.key, inst)
	if acc := mustRead(t, cg, proxy.FrameAccept); !acc.Trace {
		t.Fatal("organisation version 2 did not grant call spans")
	}
	mustRead(t, cg, proxy.FrameGrant)

	granted.sink.org.Set(1)
	ungranted.sink.org.Set(1)
	if f, err := read(t, cg); err == nil {
		t.Fatalf("the granted session stayed open: %+v", f)
	}
	granted.waitEnded(1)
	cg = granted.dial(granted.key, inst)
	if acc := mustRead(t, cg, proxy.FrameAccept); acc.Trace || acc.RecordVersion != 2 {
		t.Fatalf("reconnect accept = %+v, want no trace and record_version 2", acc)
	}
	mustRead(t, cg, proxy.FrameGrant)

	// The ungranted session still carries records.
	body, _ := json.Marshal(proxy.RecordBody{Decision: egress.DecisionLog{
		Request: egress.Request{RunID: ungranted.id, Host: "example.test", Time: time.Unix(1, 0).UTC()}, Decision: egress.Allow, RuleSource: "policy:allowed"}})
	if err := proxy.WriteSinkFrame(cu, proxy.SinkFrame{T: proxy.FrameRecord, Gen: 1, Seq: 1, Body: body}); err != nil {
		t.Fatal(err)
	}
	if ack := mustRead(t, cu, proxy.FrameAck); ack.Seq != 1 {
		t.Fatalf("the ungranted session's ack = %+v", ack)
	}
}

// A body that declares a lower version than its decision needs (a span id or a call record under an absent, 0 or 1 v)
// ends the session before the spool, the ack or the activity signal sees it. An honest version-2 body still goes on a
// session the organisation granted no call spans (trace false, record_version 2), as a replay after an organisation
// downgrade sends it.
func TestSpoolSink_RefusesUnderDeclaredBody(t *testing.T) {
	body := func(h *sinkHarness, v any, call bool) json.RawMessage {
		d := map[string]any{"request": map[string]any{"RunID": h.id, "Host": "example.test", "Time": time.Unix(1, 0).UTC()},
			"decision": "allow", "rule_source": "policy:allowed", "span_id": "00f067aa0ba902b7"}
		if call {
			d["call"] = map[string]any{"span_id": "00f067aa0ba902b7"}
		}
		m := map[string]any{"admitted": true, "activity": true, "epoch": uuid.New(), "decision": d}
		if v != nil {
			m["v"] = v
		}
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, tc := range map[string]struct {
		v    any
		call bool
	}{"absent": {nil, false}, "zero": {0, false}, "one": {1, false}, "one with a call": {1, true}} {
		t.Run(name, func(t *testing.T) {
			h := newSinkHarness(t)
			c := h.dial(h.key, inst)
			acc := mustRead(t, c, proxy.FrameAccept)
			mustRead(t, c, proxy.FrameGrant)
			if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: body(h, tc.v, tc.call)}); err != nil {
				t.Fatal(err)
			}
			if f, err := read(t, c); err == nil {
				t.Fatalf("an under-declared body was answered: %+v", f)
			}
			l, err := h.sink.Liability(t.Context(), h.id)
			if err != nil || l.Producer.Seq != 0 {
				t.Fatalf("producer seq %d (%v), want it unmoved at 0", l.Producer.Seq, err)
			}
			if rows, err := h.spool().After(t.Context(), 0, 10); err != nil || len(rows) != 0 {
				t.Fatalf("spool holds %d rows (%v), want none", len(rows), err)
			}
			if _, err := runneractivity.Read(filepath.Join(h.dir, "spools", h.id.String())); err == nil {
				t.Fatal("an under-declared body signalled activity")
			}
		})
	}

	h := newSinkHarness(t)
	h.sink.org.Set(1)
	c := h.dial(h.key, inst)
	acc := mustRead(t, c, proxy.FrameAccept)
	mustRead(t, c, proxy.FrameGrant)
	if acc.Trace || acc.RecordVersion != 2 {
		t.Fatalf("accept = %+v, want no trace and record_version 2", acc)
	}
	b := body(h, 2, false)
	var rb map[string]any
	_ = json.Unmarshal(b, &rb)
	rb["admitted"], rb["activity"] = false, false
	b, _ = json.Marshal(rb)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: b}); err != nil {
		t.Fatal(err)
	}
	if ack := mustRead(t, c, proxy.FrameAck); ack.Seq != 1 {
		t.Fatalf("ack = %+v", ack)
	}
	rows, err := h.spool().After(t.Context(), 0, 10)
	if err != nil || len(rows) != 1 || rows[0].V != 2 || rows[0].Decision.SpanID != "00f067aa0ba902b7" {
		t.Fatalf("spool rows = %+v (%v), want the version-2 record with its span id", rows, err)
	}
}
