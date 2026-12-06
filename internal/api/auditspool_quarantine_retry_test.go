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
	calls  int
}

func (r *quarantineTestRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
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

// A big sidecar is streamed, not held: the buffer is far smaller than the file, and the lines the store keeps refusing
// come out verbatim and in order behind the one that landed.
func TestAuditSpool_RetryQuarantine_LargeKeptTail(t *testing.T) {
	old := quarantineRetryBuf
	quarantineRetryBuf = 4096
	defer func() { quarantineRetryBuf = old }()
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	first := uuid.New()
	refuse := map[uuid.UUID]error{}
	var in, tail strings.Builder
	in.WriteString(quarantineTestLine(t, first, false) + "\n")
	const n = 3000
	for i := 0; i < n; i++ {
		id := uuid.New()
		refuse[id] = errors.New("invalid input")
		l := quarantineTestLine(t, id, i%2 == 0) + "\n"
		in.WriteString(l)
		tail.WriteString(l)
	}
	if in.Len() < 100*quarantineRetryBuf {
		t.Fatalf("the sidecar is %d bytes, want it far over the %d byte buffer", in.Len(), quarantineRetryBuf)
	}
	if err := os.WriteFile(sp.quarantinePath(), []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(n + 1)
	landed, left, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{refuse: refuse})
	if err != nil || landed != 1 || left != n {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 1 landed and %d left", landed, left, err, n)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != tail.String() {
		t.Errorf("the kept tail changed: %d bytes, want %d", len(got), tail.Len())
	}
	if q := sp.Quarantined(); q != n {
		t.Errorf("Quarantined() = %d, want %d", q, n)
	}
	if _, err := os.Stat(sp.quarantinePath() + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary file was left behind: %v", err)
	}
}

// A line longer than the buffer is neither parsed nor sent to the store, and stays byte for byte, in its place and
// ended by a newline even when it was the unterminated last line of the file.
func TestAuditSpool_RetryQuarantine_LineLongerThanTheBuffer(t *testing.T) {
	old := quarantineRetryBuf
	quarantineRetryBuf = 1024
	defer func() { quarantineRetryBuf = old }()
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	first, big, last, bigLast := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pad := func(id uuid.UUID) string {
		b, err := json.Marshal(spoolLine{AuditEvent: types.AuditEvent{ID: id, Time: time.Now().UTC(), Action: "egress.deny",
			Data: json.RawMessage(`{"path":"` + strings.Repeat("x", 5000) + `"}`)}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	lBig, lBigLast := pad(big), pad(bigLast)
	in := quarantineTestLine(t, first, false) + "\n" + lBig + "\n" + quarantineTestLine(t, last, false) + "\n" + lBigLast
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(4)
	rec := &quarantineTestRecorder{}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err != nil || landed != 2 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 2 landed and 2 left", landed, left, err)
	}
	if rec.calls != 2 {
		t.Errorf("the store was asked %d times, want 2: a line over the buffer is not sent", rec.calls)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != lBig+"\n"+lBigLast+"\n" {
		t.Errorf("sidecar = %d bytes, want the two long lines verbatim, each ended by a newline", len(got))
	}
	if q := sp.Quarantined(); q != 2 {
		t.Errorf("Quarantined() = %d, want 2", q)
	}
}

// After the pass deadline no store call is made, and the file is as it was.
func TestAuditSpool_RetryQuarantine_NoStoreCallAfterTheDeadline(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	in := quarantineTestLine(t, uuid.New(), false) + "\n" + quarantineTestLine(t, uuid.New(), false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := &quarantineTestRecorder{}
	if landed, left, err := sp.RetryQuarantine(ctx, rec); err != nil || landed != 0 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 0 landed, 2 left", landed, left, err)
	}
	if rec.calls != 0 {
		t.Errorf("the store was asked %d times after the deadline", rec.calls)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in {
		t.Errorf("sidecar = %q, want it untouched", got)
	}
}

// A replacement that cannot start leaves the original sidecar and the count alone.
func TestAuditSpool_RetryQuarantine_FailedReplacementKeepsTheOriginal(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	in := quarantineTestLine(t, uuid.New(), false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sp.quarantinePath()+".tmp", 0o700); err != nil { // the temporary file cannot be created
		t.Fatal(err)
	}
	sp.quarantined.Store(1)
	rec := &quarantineTestRecorder{}
	if landed, _, err := sp.RetryQuarantine(context.Background(), rec); err == nil || landed != 0 {
		t.Fatalf("RetryQuarantine = %d, %v; want an error and nothing landed", landed, err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in || sp.Quarantined() != 1 || rec.calls != 0 {
		t.Errorf("sidecar = %q, count %d, %d store calls; want the original, 1 and none", got, sp.Quarantined(), rec.calls)
	}
}

// The name changed but the directory sync failed: the count follows the file, and the durability error is returned.
func TestAuditSpool_RetryQuarantine_DirSyncFailureAfterReplace(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	keep := uuid.New()
	l1, l2 := quarantineTestLine(t, uuid.New(), false), quarantineTestLine(t, keep, false)
	if err := os.WriteFile(sp.quarantinePath(), []byte(l1+"\n"+l2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	oldSync := fsyncSpoolDir
	fsyncSpoolDir = func(string) error { return errors.New("directory sync failed") }
	defer func() { fsyncSpoolDir = oldSync }()
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{keep: errors.New("invalid input")}}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err == nil || landed != 1 || left != 1 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 1 landed, 1 left and the sync error", landed, left, err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != l2+"\n" || sp.Quarantined() != 1 {
		t.Errorf("sidecar = %q, count %d; want the kept line and 1", got, sp.Quarantined())
	}
}
