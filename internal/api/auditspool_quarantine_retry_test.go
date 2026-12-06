// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// quarantineTestRecorder accepts every event except the ones whose id is in refuse, and records what it accepted.
type quarantineTestRecorder struct {
	mu     sync.Mutex
	refuse map[uuid.UUID]error
	got    []uuid.UUID
}

func (r *quarantineTestRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.refuse[ev.ID]; err != nil {
		return err
	}
	r.got = append(r.got, ev.ID)
	return nil
}

func quarantineTestLine(t *testing.T, id uuid.UUID, decision bool) string {
	t.Helper()
	b, err := json.Marshal(spoolLine{AuditEvent: types.AuditEvent{ID: id, Time: time.Now().UTC(), ActorType: types.ActorSystem,
		Actor: "proxy", Action: "egress.deny", Target: "evil.example", Outcome: "denied"}, DecisionReplay: decision})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// RetryQuarantine takes the lines the store now accepts out of the sidecar and keeps the rest verbatim: a refused
// line, an unparseable one. The counter follows, a later pass takes the line the store has since accepted, and a
// sidecar with nothing left is removed.
func TestAuditSpool_RetryQuarantine(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	accepted, refused := uuid.New(), uuid.New()
	lineAccepted := quarantineTestLine(t, accepted, true)
	lineRefused := quarantineTestLine(t, refused, false)
	const garbage = `{not json`
	qpath := sp.quarantinePath()
	if err := os.WriteFile(qpath, []byte(lineAccepted+"\n"+lineRefused+"\n"+garbage+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(3)
	ctx := context.Background()

	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{refused: errors.New("invalid input")}}
	landed, left, err := sp.RetryQuarantine(ctx, rec)
	if err != nil || landed != 1 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 1 landed and 2 left", landed, left, err)
	}
	if len(rec.got) != 1 || rec.got[0] != accepted {
		t.Errorf("the store took %v, want only %s", rec.got, accepted)
	}
	got, err := os.ReadFile(qpath)
	if err != nil {
		t.Fatal(err)
	}
	if want := lineRefused + "\n" + garbage + "\n"; string(got) != want {
		t.Errorf("sidecar = %q, want the two kept lines verbatim %q", got, want)
	}
	if q := sp.Quarantined(); q != 2 {
		t.Errorf("Quarantined() = %d, want 2", q)
	}

	// Nothing landed: the file is not touched.
	if landed, left, err := sp.RetryQuarantine(ctx, rec); err != nil || landed != 0 || left != 2 {
		t.Fatalf("second pass with the same refusal = %d, %d, %v; want 0 landed, 2 left", landed, left, err)
	}

	// The store now accepts the refused line; the unparseable one stays.
	rec = &quarantineTestRecorder{}
	if landed, left, err := sp.RetryQuarantine(ctx, rec); err != nil || landed != 1 || left != 1 {
		t.Fatalf("third pass = %d, %d, %v; want 1 landed, 1 left", landed, left, err)
	}
	if got, _ := os.ReadFile(qpath); string(got) != garbage+"\n" {
		t.Errorf("sidecar = %q, want only the unparseable line", got)
	}
	if q := sp.Quarantined(); q != 1 {
		t.Errorf("Quarantined() = %d, want 1", q)
	}

	// With the unparseable line gone by hand, a line that lands empties the sidecar and removes it.
	only := uuid.New()
	if err := os.WriteFile(qpath, []byte(quarantineTestLine(t, only, false)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if landed, left, err := sp.RetryQuarantine(ctx, &quarantineTestRecorder{}); err != nil || landed != 1 || left != 0 {
		t.Fatalf("last pass = %d, %d, %v; want 1 landed, 0 left", landed, left, err)
	}
	if _, err := os.Stat(qpath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sidecar after the last line landed: %v, want it removed", err)
	}
	if q := sp.Quarantined(); q != 0 {
		t.Errorf("Quarantined() = %d, want 0", q)
	}

	// No sidecar at all is not an error.
	if landed, left, err := sp.RetryQuarantine(ctx, &quarantineTestRecorder{}); err != nil || landed != 0 || left != 0 {
		t.Errorf("no sidecar = %d, %d, %v; want 0, 0, nil", landed, left, err)
	}
}

// A refusal that says nothing about the line (the store did not answer, or the row waits for its key) stops the
// pass: that line and every line after it stay, and the lines before it that landed still leave.
func TestAuditSpool_RetryQuarantine_StopsOnDeferral(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	first, second, third := uuid.New(), uuid.New(), uuid.New()
	l1, l2, l3 := quarantineTestLine(t, first, false), quarantineTestLine(t, second, false), quarantineTestLine(t, third, false)
	if err := os.WriteFile(sp.quarantinePath(), []byte(l1+"\n"+l2+"\n"+l3+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(3)
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{second: audit.ErrReplayDeferred}}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err != nil || landed != 1 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 1 landed, 2 left", landed, left, err)
	}
	if len(rec.got) != 1 {
		t.Errorf("the store was asked past the deferral: accepted %v", rec.got)
	}
	got, _ := os.ReadFile(sp.quarantinePath())
	if want := l2 + "\n" + l3 + "\n"; string(got) != want {
		t.Errorf("sidecar = %q, want %q", got, want)
	}
	if strings.Count(string(got), "\n") != 2 || sp.Quarantined() != 2 {
		t.Errorf("Quarantined() = %d, want 2", sp.Quarantined())
	}
}
