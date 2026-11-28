// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type refusingRecorder struct{ err error }

func (r refusingRecorder) Record(context.Context, types.AuditEvent) error { return r.err }

// A failed store write that the spool kept is still an error, but one that
// says the event was accepted (audit.ErrSpooled) and still names the store's
// failure; with no spool to keep it, it is the store's failure alone.
func TestSpoolingRecorder_SpooledEventIsAccepted(t *testing.T) {
	down := errors.New("store unreachable")
	spool, err := api.NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	ev := types.AuditEvent{ID: uuid.New(), Action: "runner.resident.erase", Outcome: "success"}

	err = spoolingRecorder{inner: refusingRecorder{down}, spool: spool}.Record(t.Context(), ev)
	if !errors.Is(err, audit.ErrSpooled) || !errors.Is(err, down) {
		t.Fatalf("spooled write = %v, want ErrSpooled wrapping the store's error", err)
	}
	if spool.Lines() != 1 {
		t.Fatalf("spool holds %d lines, want the event", spool.Lines())
	}
	err = spoolingRecorder{inner: refusingRecorder{down}}.Record(t.Context(), ev)
	if errors.Is(err, audit.ErrSpooled) || !errors.Is(err, down) {
		t.Fatalf("unspooled write = %v, want the store's error and no ErrSpooled", err)
	}
	if err := (spoolingRecorder{inner: refusingRecorder{}, spool: spool}).Record(t.Context(), ev); err != nil || spool.Lines() != 1 {
		t.Fatalf("stored write = %v with %d spool lines, want nil and nothing spooled", err, spool.Lines())
	}
}

// An event written under a decision post's ctx (store.WithDecisionReplay) keeps that on its spool line, one at a
// time and in a batch, so the drain looks it up by run and id; any other ctx writes the plain line as before.
func TestSpoolingRecorder_SpoolLineKeepsTheDecisionMark(t *testing.T) {
	down := errors.New("store unreachable")
	read := func(path string) []string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	events := []types.AuditEvent{
		{ID: uuid.New(), Action: "egress.allow", Outcome: "success"},
		{ID: uuid.New(), Action: "llm.scan.alert", Outcome: "success"},
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"a decision post", store.WithDecisionReplay(t.Context(), time.Hour), true},
		{"any other write", t.Context(), false},
	} {
		path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
		spool, err := api.NewAuditSpool(path)
		if err != nil {
			t.Fatal(err)
		}
		rec := spoolingRecorder{inner: refusingRecorder{down}, spool: spool}
		if err := rec.RecordBatch(tc.ctx, events); !errors.Is(err, audit.ErrSpooled) {
			t.Fatalf("%s: batch = %v, want ErrSpooled", tc.name, err)
		}
		if err := rec.Record(tc.ctx, events[0]); !errors.Is(err, audit.ErrSpooled) {
			t.Fatalf("%s: single = %v, want ErrSpooled", tc.name, err)
		}
		lines := read(path)
		if len(lines) != 3 {
			t.Fatalf("%s: %d spool lines, want 3", tc.name, len(lines))
		}
		for i, l := range lines {
			if got := strings.Contains(l, `"decision_replay":true`); got != tc.want {
				t.Fatalf("%s: line %d marked = %v, want %v: %s", tc.name, i, got, tc.want, l)
			}
		}
	}
}
