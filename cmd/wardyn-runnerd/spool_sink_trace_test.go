// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runneractivity"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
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
		if acc := h.acceptAt(org); acc.RecordVersion != runnerspool.RecordVersion {
			t.Fatalf("organisation version %d: accept record_version %d, want %d", org, acc.RecordVersion, runnerspool.RecordVersion)
		}
	}
}

// The accept names the version the organisation stores, up to what this build keeps, beside record_version (which
// stays the build's): a proxy writes a version-3 field (the TLS groups, policy_version) only when both reach 3.
func TestSpoolSink_AcceptNamesOrgRecordVersion(t *testing.T) {
	for org, want := range map[int]int{0: 1, 1: 1, 2: 2, 3: 3, runnerspool.RecordVersion + 1: runnerspool.RecordVersion} {
		h := newSinkHarness(t)
		if acc := h.acceptAt(org); acc.OrgRecordVersion != want || acc.RecordVersion != runnerspool.RecordVersion {
			t.Fatalf("organisation version %d: accept org_record_version %d (want %d), record_version %d", org, acc.OrgRecordVersion, want, acc.RecordVersion)
		}
	}
}

// A session accepted while the organisation stores version 2 is ended when it starts storing version 3, so the proxy
// reconnects to an accept that lets it write the TLS groups, and again when it falls back.
func TestSpoolSink_RenegotiatesOrgRecordVersionBothWays(t *testing.T) {
	h := newSinkHarness(t)
	h.sink.org.Set(2)
	ended := 0
	c := h.dial(h.key, inst)
	for _, org := range []int{3, 2} {
		if acc := mustRead(t, c, proxy.FrameAccept); acc.OrgRecordVersion != 5-org || acc.RecordVersion != runnerspool.RecordVersion {
			t.Fatalf("accept names org_record_version %d, want %d", acc.OrgRecordVersion, 5-org)
		}
		mustRead(t, c, proxy.FrameGrant)
		h.sink.org.Set(org)
		if f, err := read(t, c); err == nil {
			t.Fatalf("the session stayed open when the organisation moved to %d: %+v", org, f)
		}
		ended++
		h.waitEnded(ended)
		c = h.dial(h.key, inst)
	}
	if acc := mustRead(t, c, proxy.FrameAccept); acc.OrgRecordVersion != 2 {
		t.Fatalf("accept names org_record_version %d, want 2", acc.OrgRecordVersion)
	}
}

// A session accepted before the runner's first connect has version 1's grant. The first version the organisation names
// ends it only when that version's grant differs, as a proxy reads its grant only at its accept; the reconnect gets the
// new grant and stays open when a later connect names the same version. A first version of 1 leaves the session open.
func TestSpoolSink_FirstVersionReconcilesProvisionalSessions(t *testing.T) {
	for _, first := range []int{1, 2, 3} {
		h := newSinkHarness(t)
		c := h.dial(h.key, inst)
		if acc := mustRead(t, c, proxy.FrameAccept); acc.Trace || acc.OrgRecordVersion != 1 {
			t.Fatalf("an accept before any connect = %+v, want version 1's grant", acc)
		}
		mustRead(t, c, proxy.FrameGrant)
		h.sink.org.Set(first)
		if first > 1 {
			if f, err := read(t, c); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("first version %d: the session with version 1's grant stayed open: %+v (%v)", first, f, err)
			}
			h.waitEnded(1)
			c = h.dial(h.key, inst)
			if acc := mustRead(t, c, proxy.FrameAccept); !acc.Trace || acc.OrgRecordVersion != first {
				t.Fatalf("first version %d: the reconnect's accept = %+v, want trace and org_record_version %d", first, acc, first)
			}
			mustRead(t, c, proxy.FrameGrant)
			h.sink.org.Set(first) // a later connect naming the same version
		}
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if f, err := proxy.ReadSinkFrame(c); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("first version %d: a session whose grant matches was touched: %+v (%v)", first, f, err)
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
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: body(runnerspool.RecordVersion+1, map[string]any{"future": 1})}); err != nil {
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
// an accept with no trace and this build's record_version; a session that was never granted them is left alone.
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
	if acc := mustRead(t, cg, proxy.FrameAccept); acc.Trace || acc.RecordVersion != runnerspool.RecordVersion {
		t.Fatalf("reconnect accept = %+v, want no trace and record_version %d", acc, runnerspool.RecordVersion)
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
// session the organisation granted no call spans (trace false, this build's record_version), as a replay after an organisation
// downgrade sends it.
func TestSpoolSink_RefusesUnderDeclaredBody(t *testing.T) {
	body := func(h *sinkHarness, v any, call, group bool) json.RawMessage {
		d := map[string]any{"request": map[string]any{"RunID": h.id, "Host": "example.test", "Time": time.Unix(1, 0).UTC()},
			"decision": "allow", "rule_source": "policy:allowed", "span_id": "00f067aa0ba902b7"}
		if call {
			d["call"] = map[string]any{"span_id": "00f067aa0ba902b7"}
		}
		if group {
			d["agent_tls_group"] = "X25519MLKEM768"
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
		v     any
		call  bool
		group bool
	}{"absent": {nil, false, false}, "zero": {0, false, false}, "one": {1, false, false}, "one with a call": {1, true, false},
		"two with a TLS group": {2, false, true}} {
		t.Run(name, func(t *testing.T) {
			h := newSinkHarness(t)
			c := h.dial(h.key, inst)
			acc := mustRead(t, c, proxy.FrameAccept)
			mustRead(t, c, proxy.FrameGrant)
			if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: acc.Gen, Seq: 1, Body: body(h, tc.v, tc.call, tc.group)}); err != nil {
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
	if acc.Trace || acc.RecordVersion != runnerspool.RecordVersion {
		t.Fatalf("accept = %+v, want no trace and record_version %d", acc, runnerspool.RecordVersion)
	}
	b := body(h, 2, false, false)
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

// One proxy, connected while its runner is offline and kept connected, follows its organisation from no version to 2,
// down to 1 and back to 2. Each change of grant closes its session, and each reconnect's accept carries the new
// grant; once the grant returns, a new call's version-2 record is stored and acknowledged. A connect that names the
// same version again leaves the session open.
func TestSpoolSink_RenegotiatesTraceBothWays(t *testing.T) {
	h := newSinkHarness(t)
	session := func(want bool) (*tls.Conn, uint64) {
		t.Helper()
		c := h.dial(h.key, inst)
		acc := mustRead(t, c, proxy.FrameAccept)
		mustRead(t, c, proxy.FrameGrant)
		if acc.Trace != want || acc.RecordVersion != runnerspool.RecordVersion {
			t.Fatalf("accept = %+v, want trace %v and record_version %d", acc, want, runnerspool.RecordVersion)
		}
		return c, acc.Gen
	}
	closed := func(c *tls.Conn, ended int) {
		t.Helper()
		if f, err := read(t, c); err == nil {
			t.Fatalf("the session stayed open: %+v", f)
		}
		h.waitEnded(ended)
	}
	c, _ := session(false) // offline: no AUTH_OK yet
	h.sink.org.Set(2)
	closed(c, 1)
	c, _ = session(true)
	h.sink.org.Set(1)
	closed(c, 2)
	c, _ = session(false)
	h.sink.org.Set(1) // a reconnect naming the same version
	_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if f, err := proxy.ReadSinkFrame(c); err == nil || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("an unchanged version touched the session: %+v (%v)", f, err)
	}
	h.sink.org.Set(2)
	closed(c, 3)
	c, gen := session(true)
	body, err := json.Marshal(proxy.RecordBody{V: 2, Decision: egress.DecisionLog{
		Request:  egress.Request{RunID: h.id, Host: "example.test", Time: time.Unix(1, 0).UTC()},
		Decision: egress.Allow, RuleSource: "policy:allowed", SpanID: "00f067aa0ba902b7"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: gen, Seq: 1, Body: body}); err != nil {
		t.Fatal(err)
	}
	if ack := mustRead(t, c, proxy.FrameAck); ack.Seq != 1 {
		t.Fatalf("ack = %+v", ack)
	}
	rows, err := h.spool().After(t.Context(), 0, 10)
	if err != nil || len(rows) != 1 || rows[0].V != 2 || rows[0].Decision.SpanID != "00f067aa0ba902b7" {
		t.Fatalf("spool rows = %+v (%v), want the new call's version-2 record", rows, err)
	}
}
