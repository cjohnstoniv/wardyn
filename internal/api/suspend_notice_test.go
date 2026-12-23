// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// suspendObservations is the count of wardyn_revocation_seconds{kind="suspend"} on this replica.
func suspendObservations(t *testing.T, srv *Server) float64 {
	t.Helper()
	var buf bytes.Buffer
	srv.metrics.writeLatency(&buf)
	return histSeries(t, buf.String(), `wardyn_revocation_seconds_count{kind="suspend"}`)
}

// warmReusedSessions puts one entry in each cache a suspension drops, and reports, for each on its own, whether it
// still holds one: the inbound sessions and the reasserted UI sessions.
func warmReusedSessions(srv *Server) (held func() (inbound, reassert bool)) {
	srv.uiReassertMu.Lock()
	if srv.uiReassert == nil {
		srv.uiReassert = map[string]time.Time{}
	}
	srv.uiReassert["warm"] = time.Now()
	srv.uiReassertMu.Unlock()
	srv.uiInbound.remember("warm", uiSession{Principal: "p"}, time.Now(), srv.uiInbound.drops.Load())
	return func() (bool, bool) {
		srv.uiInbound.mu.Lock()
		inbound := len(srv.uiInbound.sessions)
		srv.uiInbound.mu.Unlock()
		srv.uiReassertMu.Lock()
		defer srv.uiReassertMu.Unlock()
		return inbound > 0, len(srv.uiReassert) > 0
	}
}

// wantDropped fails t unless neither cache warmReusedSessions warmed still holds a session.
func wantDropped(t *testing.T, held func() (bool, bool), what string) {
	t.Helper()
	if inbound, reassert := held(); inbound || reassert {
		t.Errorf("%s: inbound sessions held %v, reasserted sessions held %v; want both dropped", what, inbound, reassert)
	}
}

// wantKept fails t unless both caches warmReusedSessions warmed still hold their session.
func wantKept(t *testing.T, held func() (bool, bool), what string) {
	t.Helper()
	if inbound, reassert := held(); !inbound || !reassert {
		t.Errorf("%s: inbound sessions held %v, reasserted sessions held %v; want both kept", what, inbound, reassert)
	}
}

func suspendNoticeMessage(origin string, data string) livebus.Message {
	return livebus.Message{Kind: livebus.KindSuspension, Origin: origin, Data: json.RawMessage(data)}
}

// A suspension's cut empties the sessions this replica reuses, so an inbound token that was revoked passes only
// until the cut, and it records one suspend observation.
func TestSuspensionCutDropsAndObserves(t *testing.T) {
	h, _ := inboundHarness(t)
	if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
	}
	h.srv.cfg.Store.(*uiTokenStore).update("wdn_alice", func(tok *types.APIToken) { at := time.Now(); tok.RevokedAt = &at })
	if rec := h.call("wdn_alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("a call on the reused session = %d, want 200 before the cut", rec.Code)
	}
	holds := warmReusedSessions(h.srv)
	if inbound, reassert := holds(); !inbound || !reassert {
		t.Fatalf("the caches were not warmed: inbound %v, reasserted %v", inbound, reassert)
	}
	h.srv.suspensionCut(time.Now().Add(-time.Second))
	wantDropped(t, holds, "after the cut")
	if rec := h.call("wdn_alice", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("a call after the cut = %d %s, want 401", rec.Code, rec.Body.String())
	}
	if got := suspendObservations(t, h.srv); got != 1 {
		t.Errorf("suspend observations = %v, want 1", got)
	}
}

// The notice carries the suspension's start and nothing that names a person.
func TestSuspensionNoticeNamesNoOne(t *testing.T) {
	srv, closedErr := miscCovBusServer(t, "replica-a")
	logs := miscCovCaptureLogs(t)
	srv.suspensionCut(time.Now())
	srv.WaitBackground()
	rec, ok := logs.find("a notice to the other replicas was not sent")
	if !ok {
		t.Fatalf("no notice was sent (the closed pool says %v)", closedErr)
	}
	if v, _ := logs.attr(rec, "kind"); v.String() != livebus.KindSuspension {
		t.Errorf("kind = %v, want %s", v, livebus.KindSuspension)
	}
	if v, _ := logs.attr(rec, "run_id"); v.String() != uuid.Nil.String() {
		t.Errorf("run_id = %v, want the nil id", v)
	}
	raw, err := json.Marshal(suspensionNotice{Start: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["start"]; !ok || len(fields) != 1 {
		t.Errorf("notice data = %s, want only the start", raw)
	}
}

// A notice from another replica empties both caches and records one observation; this replica's own notice
// records nothing, because the sender dropped before it published.
func TestSuspensionNoticeFromPeerDrops(t *testing.T) {
	srv := newHarness(t).srv
	holds := warmReusedSessions(srv)
	start, _ := json.Marshal(suspensionNotice{Start: time.Now().Add(-time.Second)})

	srv.onSuspensionNotice(suspendNoticeMessage(srv.replicaName(), string(start)))
	wantKept(t, holds, "after this replica's own notice")
	if got := suspendObservations(t, srv); got != 0 {
		t.Errorf("own notice observations = %v, want 0", got)
	}

	srv.onSuspensionNotice(suspendNoticeMessage("another-replica", string(start)))
	wantDropped(t, holds, "after a peer's notice")
	if got := suspendObservations(t, srv); got != 1 {
		t.Errorf("peer notice observations = %v, want 1", got)
	}
}

// A notice that cannot be read still drops, since a drop is the safe answer, and records nothing.
func TestSuspensionNoticeBadDataStillDrops(t *testing.T) {
	for name, data := range map[string]string{"not json": `{`, "wrong shape": `"x"`, "no start": `{}`, "empty": ``} {
		t.Run(name, func(t *testing.T) {
			srv := newHarness(t).srv
			holds := warmReusedSessions(srv)
			srv.onSuspensionNotice(suspendNoticeMessage("another-replica", data))
			wantDropped(t, holds, "after an unreadable notice")
			if got := suspendObservations(t, srv); got != 0 {
				t.Errorf("observations = %v, want 0", got)
			}
		})
	}
}

// A start in the future (this replica's clock behind the sender's) reads as zero.
func TestSuspendObservedClampsNegative(t *testing.T) {
	var m metrics
	m.suspendObserved(-time.Hour)
	var buf bytes.Buffer
	m.writeLatency(&buf)
	out := buf.String()
	if got := histSeries(t, out, `wardyn_revocation_seconds_count{kind="suspend"}`); got != 1 {
		t.Errorf("count = %v, want 1", got)
	}
	if got := histSeries(t, out, `wardyn_revocation_seconds_sum{kind="suspend"}`); got != 0 {
		t.Errorf("sum = %v, want 0", got)
	}
}
