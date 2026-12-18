// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// quarantineTestRecorder accepts every event except the ones whose id is in refuse, and records what it accepted.
type quarantineTestRecorder struct {
	mu     sync.Mutex
	refuse map[uuid.UUID]error
	got    []uuid.UUID
	calls  int
	hook   func() // runs at the start of every Record
}

func (r *quarantineTestRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.hook != nil {
		r.hook()
	}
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

// A big sidecar is streamed, not held: the reader buffer is far smaller than the file, and the lines the store keeps refusing
// come out verbatim and in order behind the one that landed.
func TestAuditSpool_RetryQuarantine_LargeKeptTail(t *testing.T) {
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
	if in.Len() < 8*spoolCopyChunk {
		t.Fatalf("the sidecar is %d bytes, want it well over the %d byte reader buffer", in.Len(), spoolCopyChunk)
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

// A valid record bigger than the reader buffer (and the old 1 MiB threshold's spirit) is attempted one record at a
// time; only a record over the per-record cap is copied through unattempted, in its place and ended by a newline even
// when it was the unterminated last line, and the warning counts it.
func TestAuditSpool_RetryQuarantine_LargeRecordsAndTheRecordCap(t *testing.T) {
	old := quarantineRetryRecordMax
	quarantineRetryRecordMax = 200 << 10
	defer func() { quarantineRetryRecordMax = old }()
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	first, bigValid, over, last, overLast := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pad := func(id uuid.UUID, size int) string {
		b, err := json.Marshal(spoolLine{AuditEvent: types.AuditEvent{ID: id, Time: time.Now().UTC(), Action: "egress.deny",
			Data: json.RawMessage(`{"path":"` + strings.Repeat("x", size) + `"}`)}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	lValid, lOver, lOverLast := pad(bigValid, 150<<10), pad(over, 300<<10), pad(overLast, 250<<10)
	if len(lValid) <= spoolCopyChunk || len(lValid) >= quarantineRetryRecordMax || len(lOver) <= quarantineRetryRecordMax {
		t.Fatal("the fixtures no longer straddle the reader buffer and the record cap")
	}
	in := quarantineTestLine(t, first, false) + "\n" + lValid + "\n" + lOver + "\n" + quarantineTestLine(t, last, false) + "\n" + lOverLast
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(5)
	rec := &quarantineTestRecorder{}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err != nil || landed != 3 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 3 landed (the large valid record too) and 2 left", landed, left, err)
	}
	if rec.calls != 3 {
		t.Errorf("the store was asked %d times, want 3: an over-cap record is not sent", rec.calls)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != lOver+"\n"+lOverLast+"\n" {
		t.Errorf("sidecar = %d bytes, want the two over-cap records verbatim, each ended by a newline", len(got))
	}
	if q := sp.Quarantined(); q != 2 {
		t.Errorf("Quarantined() = %d, want 2", q)
	}
	if out := logs.String(); !strings.Contains(out, "oversize=2") {
		t.Errorf("the warning does not count the copied-through records: %s", out)
	}
}

// A deferral at the head with a large tail behind it: nothing is copied, no temporary file is made at any point, the
// directory is as it was, and the whole tail is counted.
func TestAuditSpool_RetryQuarantine_DeferredHeadCreatesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	sp, err := NewAuditSpool(filepath.Join(dir, "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	head := uuid.New()
	var in strings.Builder
	in.WriteString(quarantineTestLine(t, head, false) + "\n")
	const n = 3000
	for i := 0; i < n; i++ {
		in.WriteString(quarantineTestLine(t, uuid.New(), false) + "\n")
	}
	if err := os.WriteFile(sp.quarantinePath(), []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(n + 1)
	names := func() string {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, e := range es {
			b.WriteString(e.Name() + " ")
		}
		return b.String()
	}
	before := names()
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{head: audit.ErrReplayDeferred}}
	rec.hook = func() {
		if _, err := os.Stat(sp.quarantinePath() + ".tmp"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a temporary file exists during the pass: %v", err)
		}
	}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err != nil || landed != 0 || left != n+1 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want nothing landed and all %d lines left", landed, left, err, n+1)
	}
	if rec.calls != 1 {
		t.Errorf("the store was asked %d times, want 1: the deferral stops the pass", rec.calls)
	}
	if after := names(); after != before {
		t.Errorf("directory entries changed: %q, was %q", after, before)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in.String() || sp.Quarantined() != n+1 {
		t.Errorf("sidecar changed or count %d, want %d", sp.Quarantined(), n+1)
	}
}

// Lines before the first one to land are copied once, in place, with blank separators gone from the count: the
// gauge is set to what is left in the file whatever it held before, a restored sidecar's boot count included.
func TestAuditSpool_RetryQuarantine_PrefixKeptAndGaugeSetToWhatIsLeft(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "audit-spool.jsonl")
	sp, err := NewAuditSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2, acc := uuid.New(), uuid.New(), uuid.New()
	l1, l2, la := quarantineTestLine(t, r1, false), quarantineTestLine(t, r2, false), quarantineTestLine(t, acc, true)
	in := l1 + "\n\n" + "{not json\n" + la + "\n\n" + l2 + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(-1) // a count that failed, or a fixture that wrote the file after the spool opened
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{r1: errors.New("invalid input"), r2: errors.New("invalid input")}}
	landed, left, err := sp.RetryQuarantine(context.Background(), rec)
	if err != nil || landed != 1 || left != 3 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 1 landed and 3 left", landed, left, err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != l1+"\n\n{not json\n"+l2+"\n" {
		t.Errorf("sidecar = %q, want the prefix as it was, then the kept suffix", got)
	}
	if q := sp.Quarantined(); q != 3 {
		t.Errorf("Quarantined() = %d, want exactly the 3 lines left", q)
	}
	// Reopened, the boot count sees the same three records, not the blank separator; and a pass that lands nothing
	// sets the gauge to the depth it observed.
	reopened, err := NewAuditSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if q := reopened.Quarantined(); q != 3 {
		t.Errorf("after a reopen Quarantined() = %d, want 3 records", q)
	}
	reopened.quarantined.Store(9)
	refuse := &quarantineTestRecorder{refuse: map[uuid.UUID]error{r1: errors.New("invalid input"), r2: errors.New("invalid input")}}
	if landed, left, err := reopened.RetryQuarantine(context.Background(), refuse); err != nil || landed != 0 || left != 3 {
		t.Fatalf("a pass that lands nothing = %d, %d, %v; want 0 landed and 3 left", landed, left, err)
	}
	if q := reopened.Quarantined(); q != 3 {
		t.Errorf("after a pass that landed nothing Quarantined() = %d, want the observed 3", q)
	}
	// Everything lands: the file goes and the gauge reads 0, though it had read more.
	sp.quarantined.Store(7)
	if landed, left, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{}); err != nil || landed != 2 || left != 1 {
		t.Fatalf("second pass = %d, %d, %v; want 2 landed and the unparseable line left", landed, left, err)
	}
	if q := sp.Quarantined(); q != 1 {
		t.Errorf("Quarantined() = %d, want 1", q)
	}
	if err := os.WriteFile(sp.quarantinePath(), []byte(l1+"\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	if landed, left, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{}); err != nil || landed != 1 || left != 0 {
		t.Fatalf("full recovery = %d, %d, %v", landed, left, err)
	}
	if _, err := os.Stat(sp.quarantinePath()); !errors.Is(err, os.ErrNotExist) || sp.Quarantined() != 0 {
		t.Errorf("after a full recovery the file is %v and the gauge %d, want it gone and 0", err, sp.Quarantined())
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

// Whatever is at the staging name after the cleanup (here a directory) is never opened: the pass tries no line, says
// why, and leaves the original sidecar and its count alone.
func TestAuditSpool_RetryQuarantine_BlockedStagingNameKeepsTheOriginal(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	in := quarantineTestLine(t, uuid.New(), false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sp.quarantinePath()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(1)
	rec := &quarantineTestRecorder{}
	if landed, left, err := sp.RetryQuarantine(context.Background(), rec); err != nil || landed != 0 || left != 1 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want nothing landed and 1 left", landed, left, err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in || sp.Quarantined() != 1 || rec.calls != 0 {
		t.Errorf("sidecar = %q, count %d, %d store calls; want the original, 1 and none", got, sp.Quarantined(), rec.calls)
	}
	if out := logs.String(); !strings.Contains(out, "stopped=temp_blocked") {
		t.Errorf("the warning does not give the cause: %s", out)
	}
}

// A count that fails part-way is logged and the reported left is marked a lower bound; a count that read the whole
// sidecar says it is exact.
func TestQuarantineTempBlocked_CountErrorIsALowerBound(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	dir := t.TempDir()
	tmp := filepath.Join(dir, "q.tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	good, err := os.Create(filepath.Join(dir, "q"))
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	if _, err := good.WriteString("{\"a\":1}\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := good.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if left, blocked := quarantineTempBlocked(context.Background(), good, tmp, nil); !blocked || left != 1 {
		t.Fatalf("readable sidecar = %d, %v; want 1, blocked", left, blocked)
	}
	if out := logs.String(); !strings.Contains(out, "left_is_lower_bound=false") || !strings.Contains(out, "count_error=<nil>") {
		t.Errorf("an exact count is not marked exact: %s", out)
	}
	bad, err := os.Open(filepath.Join(dir, "q"))
	if err != nil {
		t.Fatal(err)
	}
	bad.Close() // every read of it now fails
	var badLogs lockedBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&badLogs, nil)))
	if _, blocked := quarantineTempBlocked(context.Background(), bad, tmp, nil); !blocked {
		t.Fatal("a directory at the staging name is not reported as blocking")
	}
	if out := badLogs.String(); !strings.Contains(out, "left_is_lower_bound=true") || !strings.Contains(out, "count_error=") || strings.Contains(out, "count_error=<nil>") {
		t.Errorf("the failed count is not logged as a lower bound: %s", out)
	}
}

// A staging file that cannot be removed is logged even when no sidecar exists to retry.
func TestAuditSpool_RetryQuarantine_NoSidecarLogsAFailedCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove a file in a read-only directory")
	}
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	dir := t.TempDir()
	sp, err := NewAuditSpool(filepath.Join(dir, "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sp.quarantinePath()+".tmp", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if landed, left, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{}); err != nil || landed != 0 || left != 0 {
		t.Fatalf("no sidecar = %d, %d, %v; want 0, 0, nil", landed, left, err)
	}
	if out := logs.String(); !strings.Contains(out, "cleanup_error=") {
		t.Errorf("the failed cleanup is not logged: %s", out)
	}
}

// A symlink at the staging name is not followed: the file it points to is untouched, the link stays, the sidecar and
// the gauge are as they were, and no line that could have landed is sent.
func TestAuditSpool_RetryQuarantine_SymlinkAtTheStagingNameIsNotFollowed(t *testing.T) {
	dir := t.TempDir()
	sp, err := NewAuditSpool(filepath.Join(dir, "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "unrelated.txt")
	if err := os.WriteFile(victim, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, sp.quarantinePath()+".tmp"); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	in := quarantineTestLine(t, uuid.New(), false) + "\n" + quarantineTestLine(t, uuid.New(), false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	rec := &quarantineTestRecorder{} // would accept every line
	if landed, left, err := sp.RetryQuarantine(context.Background(), rec); err != nil || landed != 0 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want nothing landed and 2 left", landed, left, err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "do not touch" {
		t.Errorf("the file the symlink points to was written: %q", got)
	}
	if fi, err := os.Lstat(sp.quarantinePath() + ".tmp"); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was removed or replaced: %v", err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in || sp.Quarantined() != 2 || rec.calls != 0 {
		t.Errorf("sidecar = %q, count %d, %d store calls; want the original, 2 and none", got, sp.Quarantined(), rec.calls)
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

// A store that refuses every line leaves the sidecar as it was and says so once, with counts and the reason but no
// line content.
func TestAuditSpool_RetryQuarantine_StoreDownWarnsAndKeepsEverything(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	a, b := uuid.New(), uuid.New()
	in := quarantineTestLine(t, a, false) + "\n" + quarantineTestLine(t, b, false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	const archived = "archived-action-7f3a9c"
	down := fmt.Errorf("%w: action %q outcome %q", store.ErrAuditOutcome, archived, archived)
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{a: down, b: down}}
	if landed, left, err := sp.RetryQuarantine(context.Background(), rec); err != nil || landed != 0 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 0 landed, 2 left", landed, left, err)
	}
	if got, _ := os.ReadFile(sp.quarantinePath()); string(got) != in || sp.Quarantined() != 2 {
		t.Errorf("sidecar = %q, count %d; want it unchanged and 2", got, sp.Quarantined())
	}
	out := logs.String()
	if n := strings.Count(out, "not all re-fed"); n != 1 {
		t.Fatalf("the warning was logged %d times, want once: %s", n, out)
	}
	for _, want := range []string{"level=WARN", "landed=0", "left=2", "store_error_class=outcome_rejected", "next start"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "evil.example") || strings.Contains(out, a.String()) || strings.Contains(out, archived) {
		t.Errorf("the warning carries line content: %s", out)
	}
}

// A pass that stops early says why, and a pass that lands everything says nothing.
func TestAuditSpool_RetryQuarantine_WarnsOnlyWhenSomethingWaits(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	deferred := uuid.New()
	if err := os.WriteFile(sp.quarantinePath(), []byte(quarantineTestLine(t, uuid.New(), false)+"\n"+quarantineTestLine(t, deferred, false)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp.quarantined.Store(2)
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{deferred: audit.ErrReplayDeferred}}
	if _, _, err := sp.RetryQuarantine(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); !strings.Contains(out, "re-sealed") || !strings.Contains(out, "landed=1") {
		t.Errorf("a deferral that stopped the pass was not reported with its reason: %s", out)
	}
	var logs2 lockedBuffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs2, nil)))
	if err := os.WriteFile(sp.quarantinePath(), []byte(quarantineTestLine(t, uuid.New(), false)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{}); err != nil {
		t.Fatal(err)
	}
	if out := logs2.String(); strings.Contains(out, "not all re-fed") {
		t.Errorf("a pass that landed everything warned: %s", out)
	}
}

type codedTestError struct{ state, text string }

func (e codedTestError) Error() string    { return e.text }
func (e codedTestError) SQLState() string { return e.state }

// The warning's class for a store refusal is one of a closed set, and its SQLSTATE only a five-character code.
func TestStoreErrorClass(t *testing.T) {
	for _, c := range []struct {
		err          error
		class, state string
	}{
		{nil, "none", ""},
		{audit.ErrReplayDeferred, "deferred", ""},
		{fmt.Errorf("%w: action %q", store.ErrAuditOutcome, "x"), "outcome_rejected", ""},
		{store.ErrAuditAppendBusy, "lock_wait", ""},
		{codedTestError{"55P03", "secret-text"}, "lock_wait", "55P03"},
		{codedTestError{"57014", "secret-text"}, "timeout", "57014"},
		{context.DeadlineExceeded, "timeout", ""},
		{codedTestError{"08006", "secret-text"}, "store_unavailable", "08006"},
		{codedTestError{"23514", "secret-text"}, "other", "23514"},
		{codedTestError{"bad state; secret-text", "secret-text"}, "other", ""},
		{errors.New("secret-text"), "other", ""},
	} {
		if got := storeErrorClass(c.err); got != c.class {
			t.Errorf("storeErrorClass(%v) = %q, want %q", c.err, got, c.class)
		}
		if got := storeErrorSQLState(c.err); got != c.state {
			t.Errorf("storeErrorSQLState(%v) = %q, want %q", c.err, got, c.state)
		}
	}
}

// A temporary file a crashed rewrite left behind is removed at the next start, with or without a sidecar, and a
// leftover that is not a regular file is not touched.
func TestAuditSpool_RetryQuarantine_RemovesAnAbandonedTemporaryFile(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := sp.quarantinePath() + ".tmp"
	if err := os.WriteFile(tmp, []byte("half a rewrite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if landed, left, err := sp.RetryQuarantine(context.Background(), &quarantineTestRecorder{}); err != nil || landed != 0 || left != 0 {
		t.Fatalf("no sidecar = %d, %d, %v", landed, left, err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the abandoned temporary file with no sidecar: %v, want it removed", err)
	}
	line := quarantineTestLine(t, uuid.New(), false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmp, []byte("half a rewrite"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Staging uses O_EXCL, so the pass could not even start its rewrite over the leftover: it is gone before the
	// store is first asked.
	rec := &quarantineTestRecorder{hook: func() {
		if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the abandoned temporary file was still there when the store was first asked: %v", err)
		}
	}}
	if landed, left, err := sp.RetryQuarantine(context.Background(), rec); err != nil || landed != 1 || left != 0 {
		t.Fatalf("with a sidecar = %d, %d, %v", landed, left, err)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the abandoned temporary file beside a sidecar: %v, want it removed", err)
	}
}

// The boot count falls back to at least 1 when the sidecar cannot be read, or not in full, and says so.
func TestBootQuarantineDepth_UnreadableFallbacks(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	dir := t.TempDir()
	if n := bootQuarantineDepth(filepath.Join(dir, "none")); n != 0 {
		t.Errorf("no sidecar = %d, want 0", n)
	}
	// A directory opens and then fails its first read: a partial read of nothing.
	if n := bootQuarantineDepth(dir); n != 1 || !strings.Contains(logs.String(), "not read in full") {
		t.Errorf("a sidecar that fails mid-read = %d, log %q; want 1 and a warning", n, logs.String())
	}
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root from opening the file")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.WriteFile(locked, []byte("{}\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if n := bootQuarantineDepth(locked); n != 1 || !strings.Contains(logs.String(), "unreadable at start") {
		t.Errorf("an unopenable sidecar = %d, log %q; want 1 and a warning", n, logs.String())
	}
}

// One blank rule: a line holding only a non-breaking space is a record at boot and after a pass alike.
func TestAuditSpool_RetryQuarantine_OneBlankRuleAtBootAndInThePass(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "audit-spool.jsonl")
	sp, err := NewAuditSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	refused := uuid.New()
	in := "\u00a0\n \t\n" + quarantineTestLine(t, refused, false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewAuditSpool(spoolPath)
	if err != nil {
		t.Fatal(err)
	}
	if q := reopened.Quarantined(); q != 2 {
		t.Fatalf("boot count = %d, want 2 (the non-breaking space line and the record)", q)
	}
	rec := &quarantineTestRecorder{refuse: map[uuid.UUID]error{refused: errors.New("invalid input")}}
	if landed, left, err := reopened.RetryQuarantine(context.Background(), rec); err != nil || landed != 0 || left != 2 {
		t.Fatalf("RetryQuarantine = %d, %d, %v; want 0 landed and the same 2 left", landed, left, err)
	}
	if q := reopened.Quarantined(); q != 2 {
		t.Errorf("after the pass Quarantined() = %d, want the same 2", q)
	}
}

// notingRecorder accepts every event and notes it as the store would for a replay: held when its id is in held,
// else appended.
type notingRecorder struct{ held map[uuid.UUID]bool }

func (r notingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	st := audit.BatchAppended
	if r.held[ev.ID] {
		st = audit.BatchHeld
	}
	audit.NoteBatch(ctx, ev.ID, st)
	return nil
}

// A decision line the start-up retry lands first is handed to the OnDecisionsLanded hook, as Drain hands its
// own; a decision line the store already held, and a line of no decision post, are not.
func TestAuditSpool_RetryQuarantineHandsDecisionFirstAppendsOn(t *testing.T) {
	sp, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	first, held, plain := uuid.New(), uuid.New(), uuid.New()
	lines := quarantineTestLine(t, first, true) + "\n" + quarantineTestLine(t, held, true) + "\n" + quarantineTestLine(t, plain, false) + "\n"
	if err := os.WriteFile(sp.quarantinePath(), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	sp.OnDecisionsLanded(func(_ context.Context, evs []types.AuditEvent) {
		for _, ev := range evs {
			got = append(got, ev.ID)
		}
	})
	if landed, left, err := sp.RetryQuarantine(context.Background(), notingRecorder{held: map[uuid.UUID]bool{held: true}}); err != nil || landed != 3 || left != 0 {
		t.Fatalf("RetryQuarantine = %d landed, %d left, %v; want 3, 0, nil", landed, left, err)
	}
	if len(got) != 1 || got[0] != first {
		t.Fatalf("hook got %v, want only the first-appended decision line %s", got, first)
	}
}
