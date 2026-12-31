// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An event that comes without an id gets one in the spool, so each replay of its line offers the store the same event.
func TestAuditSpoolGivesAnEventWithoutAnIDOne(t *testing.T) {
	was := spoolStart
	t.Cleanup(func() { spoolStart = was })
	_, sp, _ := spoolPair(t)
	ev := newTestEvent("credential.mint")
	ev.ID = uuid.Nil
	for range 2 {
		if err := sp.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	// While the start of the file cannot be read, every pass replays the lines and retires none.
	spoolStart = func(io.ReaderAt, int64, int64) (sum [sha256.Size]byte, ok bool) { return sum, false }
	var passes [2][]uuid.UUID
	for i := range passes {
		rec := &appendingRecorder{}
		if _, err := sp.Drain(t.Context(), rec, 100); !errors.Is(err, errSpoolStartUnread) {
			t.Fatalf("Drain: %v, want errSpoolStartUnread", err)
		}
		passes[i] = rec.ids
	}
	ids := passes[0]
	if len(ids) != 2 || ids[0] == uuid.Nil || ids[1] == uuid.Nil || ids[0] == ids[1] || !slices.Equal(ids, passes[1]) {
		t.Errorf("two replays gave the ids %v and %v, want the same two, neither nil nor each other", ids, passes[1])
	}
}

// Lines an older release wrote have no spool_id, and one may have no event id: each is still replayed, with those of
// this release behind it.
func TestAuditSpoolReplaysLinesOfAnOlderRelease(t *testing.T) {
	const old = `{"id":"00000000-0000-0000-0000-000000000000","time":"2026-01-02T03:04:05Z","actor_type":"system","actor":"a","action":"run.kill","outcome":"success"}`
	path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
	if err := os.WriteFile(path, []byte(old+"\n"+old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp, err := NewAuditSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	fresh := newTestEvent("run.create")
	if err := sp.Append(fresh); err != nil {
		t.Fatal(err)
	}
	spoolDrained(t, sp, types.AuditEvent{}, types.AuditEvent{}, fresh)
}

// A refill as long as the old content that repeats its long first line, and whose last replayed line is long and ends
// the same, is read whole.
func TestAuditSpoolRefilledWithTheSameFirstAndLastReplayedLines(t *testing.T) {
	path, daemon, other := spoolPair(t)
	long := func(times int) types.AuditEvent {
		ev := newTestEvent("credential.mint")
		ev.Target = strings.Repeat("x", times*spoolCursorAnchor)
		return ev
	}
	first := long(2)
	fill := func(sp *AuditSpool) []types.AuditEvent {
		evs := []types.AuditEvent{first, newTestEvent("credential.mint"), long(8), long(32)}
		for _, ev := range evs {
			if err := sp.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		return evs
	}
	fill(daemon)
	if n, err := daemon.Drain(t.Context(), &appendingRecorder{}, 3); err != nil || n != 3 || daemon.consumed == 0 {
		t.Fatalf("Drain = %d, %v with the cursor at %d; want 3 and a cursor behind them", n, err, daemon.consumed)
	}
	size := spoolFileSize(path)
	spoolRefilled(t, other, 0)
	fresh := fill(other)
	if spoolFileSize(path) != size {
		t.Fatalf("the refill has %d bytes, want the %d of the old content", spoolFileSize(path), size)
	}
	spoolDrained(t, daemon, fresh...)
}

// A line torn inside its spool_id field starts as every new line does. When another process empties the file and fills
// it again during a pass, the new line in that place is read whole.
func TestAuditSpoolRefilledOverALineTornInItsSpoolID(t *testing.T) {
	const id = "00000000-0000-0000-0000-00000000000a"
	const old = `{"id":"` + id + `","time":"2026-01-02T03:04:05Z","actor_type":"system","actor":"a","action":"run.kill","outcome":"success"}` + "\n"
	path, daemon, other := spoolPair(t)
	if _, err := daemon.f.WriteString(old + `{"spool_id":`); err != nil {
		t.Fatal(err)
	}
	fresh := newTestEvent("run.create")
	rec := &appendingRecorder{during: func() {
		if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
			t.Error(err)
		}
		if err := other.Append(fresh); err != nil {
			t.Error(err)
		}
	}}
	if _, err := daemon.Drain(t.Context(), rec, 100); err != nil {
		t.Fatal(err)
	}
	spoolDrained(t, daemon, types.AuditEvent{ID: uuid.MustParse(id)}, fresh)
}
