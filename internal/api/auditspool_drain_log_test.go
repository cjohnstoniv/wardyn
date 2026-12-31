// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sqlStateErr is a driver error that carries a SQLSTATE.
type sqlStateErr struct{ msg, state string }

func (e sqlStateErr) Error() string    { return e.msg }
func (e sqlStateErr) SQLState() string { return e.state }

// outcomeRejectingRecorder refuses one action with an error whose text quotes a distinctive value, as a store
// error that echoes an archived event's fields does.
type outcomeRejectingRecorder struct {
	fakeRecorder
	reject, secret string
}

func (r *outcomeRejectingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == r.reject {
		return fmt.Errorf("%w: action %q outcome %q: %w", store.ErrAuditOutcome, r.secret, r.secret, sqlStateErr{"value " + r.secret, "23514"})
	}
	return r.fakeRecorder.Record(ctx, ev)
}

// The drain's held-back warning, quarantine error and deferred-tick warning name the error's class and SQLSTATE,
// never its text: a store error can quote an archived event's action and outcome, or a value a driver echoes.
func TestAuditSpoolDrainLogsCarryNoStoreErrorText(t *testing.T) {
	const secret = "archived-value-5c2e81"
	for _, tc := range []struct {
		name    string
		actions []string
		want    string // the message the drain logs
	}{
		{"held back", []string{"poison"}, "held back after repeated store rejection"},
		{"quarantined", []string{"good.one", "poison", "good.two"}, "quarantined after repeated store rejection"},
		{"deferred", []string{"poison"}, "drain deferred (store still failing)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureSlog(t)
			sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
			if err != nil {
				t.Fatalf("NewAuditSpool: %v", err)
			}
			for _, action := range tc.actions {
				if err := sp.Append(newTestEvent(action)); err != nil {
					t.Fatalf("append %s: %v", action, err)
				}
			}
			rec := &outcomeRejectingRecorder{reject: "poison", secret: secret}
			for i := 0; i < spoolPoisonAttempts+2; i++ {
				sp.drainTick(context.Background(), rec, 100) // the tick StartDrain runs, through drainUntilIdle
			}
			out := logs.String()
			if !strings.Contains(out, tc.want) {
				t.Fatalf("the drain never logged %q: %s", tc.want, out)
			}
			for _, want := range []string{"store_error_class=outcome_rejected", "sqlstate=23514"} {
				if !strings.Contains(out, want) {
					t.Errorf("the log lacks %q: %s", want, out)
				}
			}
			if strings.Contains(out, secret) {
				t.Errorf("the log carries the store error's text: %s", out)
			}
		})
	}
}

// A cursor that can be neither written nor deleted is named as the cause, not the store, and leaves no staged rewrite
// behind.
func TestAuditSpoolStuckCursorIsNamedInTheLog(t *testing.T) {
	path, sp, _ := spoolPair(t)
	spoolAppend(t, sp, 4)
	// A directory with something in it is neither written over nor deleted.
	if err := os.MkdirAll(filepath.Join(path+".consumed", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	logs := captureSlog(t)
	sp.drainTick(t.Context(), &appendingRecorder{}, 3)
	if out := logs.String(); !strings.Contains(out, ".consumed file can be neither written nor deleted") || strings.Contains(out, "store still failing") {
		t.Errorf("the tick does not name the cursor alone: %s", out)
	}
	if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s.tmp: %v, want no staged rewrite left behind", path, err)
	}
}
