// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey/subjectkeytest"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A replay of an event the table already holds reaches the sinks with the stored row's hashes, not empty ones.
// The existing landedRecorder tests run on a closed pool and so cannot reach a store without Postgres.
func TestPG_LandedRecorderEmitsTheStoredHashesForAReplayedDuplicate(t *testing.T) {
	pool := subjectkeytest.ThrowawayDB(t)
	sink := &captureSink{}
	rec := landedRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC().Truncate(time.Microsecond), ActorType: types.ActorSystem,
		Actor: "wardynd", Action: "approval.decide", Outcome: "success"}

	stored := ev
	if err := store.InsertAuditEvent(t.Context(), pool, &stored); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := rec.Record(store.WithAuditReplay(t.Context()), ev); err != nil {
		t.Fatalf("replayed write: %v", err)
	}
	got := sink.events()
	if len(got) != 1 {
		t.Fatalf("the sink received %d events, want 1", len(got))
	}
	if got[0].RowHash == "" || got[0].RowHash != stored.RowHash || got[0].PrevHash != stored.PrevHash {
		t.Errorf("the sink's hashes %q/%q, want the stored %q/%q", got[0].PrevHash, got[0].RowHash, stored.PrevHash, stored.RowHash)
	}
}

// The drain sends a decision post's row to the sinks on its first append only, and tells the drain which delivery
// that was: a second delivery of the row (another replica's drain, or the decision door's direct retry) is held
// and sends nothing.
func TestPG_LandedRecorderSendsADecisionRowOnItsFirstAppendOnly(t *testing.T) {
	pool := subjectkeytest.ThrowawayDB(t)
	sink := &captureSink{}
	rec := landedRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}
	run := uuid.New()
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC().Truncate(time.Microsecond), RunID: &run,
		ActorType: types.ActorAgent, Actor: "spiffe://test", Action: "egress.deny", Outcome: "denied"}

	for i, want := range []audit.BatchStatus{audit.BatchAppended, audit.BatchHeld} {
		ctx, out := audit.WithBatchOutcome(store.WithDecisionReplay(t.Context(), time.Hour))
		if err := rec.Record(ctx, ev); err != nil {
			t.Fatalf("delivery %d: %v", i+1, err)
		}
		if got := out.Status(ev.ID); got != want {
			t.Fatalf("delivery %d noted %v, want %v", i+1, got, want)
		}
		if n := len(sink.events()); n != 1 {
			t.Fatalf("after delivery %d the sink received %d events, want 1", i+1, n)
		}
	}
}
