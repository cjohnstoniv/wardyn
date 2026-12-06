// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// nulDeny is an egress.deny whose path holds an encoded NUL.
func nulDeny() types.AuditEvent {
	run := uuid.New()
	return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &run, ActorType: types.ActorSystem, Actor: "proxy",
		Action: "egress.deny", Target: "evil.example", Outcome: "denied",
		Data: json.RawMessage(`{"host":"evil.example","path":"/a\u0000b"}`)}
}

func wantSinkNormalized(t *testing.T, what string, ev types.AuditEvent) {
	t.Helper()
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatalf("%s: sink data %s: %v", what, ev.Data, err)
	}
	if strings.Contains(string(ev.Data), `\u0000`) || data["path"] != "/a�b" {
		t.Errorf("%s: the sink got %s, want the stored form with U+FFFD", what, ev.Data)
	}
	if list, _ := data["sanitized"].([]any); len(list) != 1 || list[0] != "data/path" {
		t.Errorf("%s: the sink got %s, want sanitized to name data/path", what, ev.Data)
	}
}

// With the store refusing the write, the sinks are still sent the normalized event (no NUL, the list in place), with
// no hashes, single and batch: the spooled replay then lands the same bytes.
func TestFanoutRecorder_NULSinkGetsStoredFormOnFailedWrite(t *testing.T) {
	sink := &recordedSink{}
	rec := fanoutRecorder{primary: store.Recorder{Pool: deadPool(t)}, fanout: sinks.NewFanout(sink)}
	if err := rec.Record(t.Context(), nulDeny()); err == nil {
		t.Fatal("a write through a dead pool succeeded")
	}
	got := sink.got()
	if len(got) != 1 {
		t.Fatalf("the sink got %d events, want 1", len(got))
	}
	wantSinkNormalized(t, "single", got[0])
	if got[0].RowHash != "" || got[0].PrevHash != "" {
		t.Errorf("the sink got hashes %q %q for a row that was not stored", got[0].PrevHash, got[0].RowHash)
	}
}

// The normal recorder stores a NUL path and sends the sinks what it stored, with the hashes the database computed.
func TestFanoutRecorder_NULStoredAndSentNormalized_PG(t *testing.T) {
	pool := pgPool(t)
	sink := &recordedSink{}
	rec := fanoutRecorder{primary: store.Recorder{Pool: pool}, fanout: sinks.NewFanout(sink)}
	single := nulDeny()
	if err := rec.Record(t.Context(), single); err != nil {
		t.Fatalf("single: %v", err)
	}
	batch := []types.AuditEvent{nulDeny(), nulDeny()}
	if err := rec.RecordBatch(t.Context(), batch); err != nil {
		t.Fatalf("batch: %v", err)
	}
	got := sink.got()
	if len(got) != 3 {
		t.Fatalf("the sink got %d events, want 3", len(got))
	}
	for i, ev := range got {
		wantSinkNormalized(t, "event "+string(rune('1'+i)), ev)
		if ev.RowHash == "" {
			t.Errorf("event %d reached the sink with no row hash", i+1)
		}
		var stored string
		if err := pool.QueryRow(t.Context(), `SELECT data->>'path' FROM audit_events WHERE id = $1`, ev.ID).Scan(&stored); err != nil || stored != "/a�b" {
			t.Errorf("event %d stored path %q (%v), want the replaced path", i+1, stored, err)
		}
	}
}
