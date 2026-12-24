// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// appendingRecorder takes every event, and runs during once, inside its first Record.
type appendingRecorder struct {
	ids    []uuid.UUID
	during func()
}

func (r *appendingRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	if r.during != nil {
		r.during()
		r.during = nil
	}
	r.ids = append(r.ids, ev.ID)
	return nil
}

// A maintenance command opens the serving daemon's spool. What it appends while the daemon replays, and after
// the daemon rewrote or emptied the file, reaches the store: each event once.
func TestAuditSpoolKeepsAnotherProcessesAppends(t *testing.T) {
	for name, batch := range map[string]int{"rewritten": 2, "emptied": 100} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
			daemon, err := NewAuditSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			other, err := NewAuditSpool(path)
			if err != nil {
				t.Fatal(err)
			}
			var want []uuid.UUID
			add := func(sp *AuditSpool) {
				ev := newTestEvent("credential.mint")
				want = append(want, ev.ID)
				if err := sp.Append(ev); err != nil {
					t.Fatalf("Append: %v", err)
				}
			}
			for range 3 {
				add(daemon)
			}
			rec := &appendingRecorder{during: func() { add(other) }}
			if _, err := daemon.Drain(t.Context(), rec, batch); err != nil {
				t.Fatalf("first Drain: %v", err)
			}
			add(other)
			for range 3 {
				if _, err := daemon.Drain(t.Context(), rec, batch); err != nil {
					t.Fatalf("Drain: %v", err)
				}
			}
			if !slices.Equal(rec.ids, want) {
				t.Errorf("the store got %v, want each of %v once and in order", rec.ids, want)
			}
			if n := spoolLineCount(t, path); n != 0 || daemon.Lines() != 0 {
				t.Errorf("after the drain: %d lines on disk, gauge %d, want 0 and 0", n, daemon.Lines())
			}
			add(daemon)
			if daemon.Lines() != 1 {
				t.Errorf("gauge after one more append = %d, want 1", daemon.Lines())
			}
		})
	}
}
