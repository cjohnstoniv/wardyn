// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
)

// runRetentionLedger stands for the database's run_retention_receipts: DeleteExpiredRuns adds to it, and the
// receipt call turns what is owed into one row and clears it, or fails and leaves it, as the store's one
// transaction does. A new ledger over the same `owed` and `rows` is a restarted process.
type runRetentionLedger struct {
	mu        sync.Mutex
	owed      int
	rows      []int
	failCalls map[int]error // the receipt calls (1-based) that fail
	receipts  int           // calls to the receipt
	rcptTicks []uuid.UUID   // the tick each receipt call named
	doneCtxs  int           // receipt calls whose context was already done
}

func (l *runRetentionLedger) add(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.owed += n
}

func (l *runRetentionLedger) RecordRunRetentionReceipt(ctx context.Context) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.receipts++
	l.rcptTicks = append(l.rcptTicks, store.RunRetentionTick(ctx))
	if ctx.Err() != nil {
		l.doneCtxs++
	}
	if err := l.failCalls[l.receipts]; err != nil {
		return 0, err
	}
	if l.owed == 0 {
		return 0, nil
	}
	n := l.owed
	l.rows = append(l.rows, n)
	l.owed = 0
	return n, nil
}

// fakeRunRetentionStore answers DeleteExpiredRuns from a script, then 0, and counts the calls.
type fakeRunRetentionStore struct {
	*runRetentionLedger
	script     []int
	errAt      int // the call (1-based) that returns err after its count; 0 never
	err        error
	calls      int
	batchTicks []uuid.UUID // the tick each batch named
}

func newFakeRunRetentionStore(script ...int) *fakeRunRetentionStore {
	return &fakeRunRetentionStore{runRetentionLedger: &runRetentionLedger{}, script: script}
}

func (f *fakeRunRetentionStore) DeleteExpiredRuns(ctx context.Context, _ time.Duration, limit int) (int, error) {
	f.calls++
	f.batchTicks = append(f.batchTicks, store.RunRetentionTick(ctx))
	n := 0
	if f.calls <= len(f.script) {
		n = f.script[f.calls-1]
	}
	if n > limit {
		n = limit
	}
	f.add(n)
	if f.errAt == f.calls {
		return n, f.err
	}
	return n, nil
}

// alwaysFullRunRetentionStore returns a full batch on every call.
type alwaysFullRunRetentionStore struct {
	*runRetentionLedger
	calls int
}

func (a *alwaysFullRunRetentionStore) DeleteExpiredRuns(_ context.Context, _ time.Duration, limit int) (int, error) {
	a.calls++
	a.add(limit)
	return limit, nil
}

// cancellingRunRetentionStore deletes one batch and then ends the tick's context, as a lost leader term does.
type cancellingRunRetentionStore struct {
	*runRetentionLedger
	cancel context.CancelFunc
}

func (c cancellingRunRetentionStore) DeleteExpiredRuns(context.Context, time.Duration, int) (int, error) {
	c.add(7)
	c.cancel()
	return 7, nil
}

func TestValidateRunHistoryRetentionDays(t *testing.T) {
	for _, n := range []int{0, 30, maxRetentionDays} {
		if err := validateRunHistoryRetentionDays(n); err != nil {
			t.Errorf("%d refused: %v", n, err)
		}
	}
	for _, n := range []int{-1, 1, 29, maxRetentionDays + 1} {
		if err := validateRunHistoryRetentionDays(n); err == nil {
			t.Errorf("%d accepted, want refused", n)
		}
	}
}

// A tick that deleted nothing and owes nothing writes no audit row; one that deleted runs writes one row with the
// total, also when a later batch failed, and returns that error.
func TestRunRetentionSweepTickAuditsOnlyDeletions(t *testing.T) {
	after := 30 * 24 * time.Hour
	ctx := context.Background()

	t.Run("nothing deleted", func(t *testing.T) {
		st := newFakeRunRetentionStore()
		if err := runRetentionSweepTick(ctx, st, after); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if st.calls != 1 || len(st.rows) != 0 {
			t.Fatalf("calls = %d, audit rows = %d; want 1 and 0", st.calls, len(st.rows))
		}
	})

	t.Run("three batches", func(t *testing.T) {
		st := newFakeRunRetentionStore(500, 500, 2)
		if err := runRetentionSweepTick(ctx, st, after); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if st.calls != 3 {
			t.Fatalf("calls = %d, want 3", st.calls)
		}
		assertRunRetentionRows(t, st.runRetentionLedger, 1002)
	})

	t.Run("error after a batch", func(t *testing.T) {
		boom := errors.New("database down")
		st := newFakeRunRetentionStore(500, 0)
		st.errAt, st.err = 2, boom
		if err := runRetentionSweepTick(ctx, st, after); !errors.Is(err, boom) {
			t.Fatalf("tick = %v, want the store's error", err)
		}
		if st.calls != 2 {
			t.Fatalf("calls = %d, want 2", st.calls)
		}
		assertRunRetentionRows(t, st.runRetentionLedger, 500)
	})
}

// The receipt owed from an earlier tick fails: the tick deletes nothing and returns the error, and the next tick
// writes that row first, as its own, and only then deletes and writes its own.
func TestRunRetentionSweepTickPaysTheOwedReceiptBeforeDeleting(t *testing.T) {
	after := 30 * 24 * time.Hour
	boom := errors.New("audit chain busy")
	st := newFakeRunRetentionStore(3)
	st.owed = 5
	st.failCalls = map[int]error{1: boom}
	if err := runRetentionSweepTick(context.Background(), st, after); !errors.Is(err, boom) {
		t.Fatalf("tick = %v, want the receipt's error", err)
	}
	if st.calls != 0 || len(st.rows) != 0 || st.owed != 5 {
		t.Fatalf("delete calls = %d, rows = %v, owed = %d after the failed first receipt; want 0, none, 5", st.calls, st.rows, st.owed)
	}
	if err := runRetentionSweepTick(context.Background(), st, after); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(st.rows) != 2 || st.rows[0] != 5 || st.rows[1] != 3 || st.owed != 0 {
		t.Fatalf("rows = %v, owed = %d; want [5 3] (the earlier tick's own row first) and nothing owed", st.rows, st.owed)
	}
}

// The receipt for a tick's own deletions fails: the tick reports it and writes no row, and the next tick, which
// deletes nothing itself, delivers the count once. A third tick writes nothing more.
func TestRunRetentionSweepTickRedeliversAFailedReceipt(t *testing.T) {
	after := 30 * 24 * time.Hour
	boom := errors.New("audit chain busy")
	st := newFakeRunRetentionStore(500, 3)
	st.failCalls = map[int]error{2: boom} // the first call is the tick's opening receipt, the second its closing one
	if err := runRetentionSweepTick(context.Background(), st, after); !errors.Is(err, boom) {
		t.Fatalf("tick = %v, want the receipt's error", err)
	}
	if len(st.rows) != 0 || st.owed != 503 {
		t.Fatalf("rows = %v, owed = %d after the failed receipt; want none and 503", st.rows, st.owed)
	}
	for range 2 {
		if err := runRetentionSweepTick(context.Background(), st, after); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	assertRunRetentionRows(t, st.runRetentionLedger, 503)
}

// Every batch and the closing receipt of a tick name the tick's own id, each tick a different one, and the opening
// receipt names none: a closing receipt that runs late then clears only its own tick's count (the store's
// TestRunRetentionReceiptLateDrainSparesTheNextTickPG), and the opening one pays whatever is owed.
func TestRunRetentionSweepTickNamesItsOwnTick(t *testing.T) {
	st := newFakeRunRetentionStore(500, 2, 500, 1)
	for range 2 {
		if err := runRetentionSweepTick(context.Background(), st, 30*24*time.Hour); err != nil {
			t.Fatalf("tick: %v", err)
		}
	}
	// calls: tick 1 = batches 1, 2; tick 2 = batches 3, 4. Receipts per tick: opening, closing.
	if len(st.batchTicks) != 4 || len(st.rcptTicks) != 4 {
		t.Fatalf("batches = %d, receipts = %d; want 4 and 4", len(st.batchTicks), len(st.rcptTicks))
	}
	t1, t2 := st.batchTicks[0], st.batchTicks[2]
	if t1 == uuid.Nil || t2 == uuid.Nil || t1 == t2 || st.batchTicks[1] != t1 || st.batchTicks[3] != t2 {
		t.Fatalf("batch ticks = %v; want two batches under each of two different non-nil ticks", st.batchTicks)
	}
	if st.rcptTicks[0] != uuid.Nil || st.rcptTicks[2] != uuid.Nil || st.rcptTicks[1] != t1 || st.rcptTicks[3] != t2 {
		t.Fatalf("receipt ticks = %v; want nil for the opening ones and each tick's own for the closing ones", st.rcptTicks)
	}
}

// pollRetention waits for cond (read under the ledger's lock) or fails the test.
func pollRetention(t *testing.T, l *runRetentionLedger, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		l.mu.Lock()
		ok := cond()
		l.mu.Unlock()
		if ok {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// With the window off the worker only writes the owed row, polls for the whole leader term, retries a failure at
// the next poll, and never deletes.
func TestRunRetentionReceiptOnlyWorker(t *testing.T) {
	run := func(st *fakeRunRetentionStore) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { runRetentionReceiptOnly(ctx, st, time.Millisecond); close(done) }()
		return func() { cancel(); <-done }
	}

	t.Run("recovers an owed count once", func(t *testing.T) {
		st := newFakeRunRetentionStore(9)
		st.owed = 7
		st.failCalls = map[int]error{1: errors.New("audit chain busy")}
		stop := run(st)
		pollRetention(t, st.runRetentionLedger, "the retried row", func() bool { return len(st.rows) == 1 })
		pollRetention(t, st.runRetentionLedger, "two more polls", func() bool { return st.receipts >= 4 })
		stop()
		assertRunRetentionRows(t, st.runRetentionLedger, 7)
		if st.calls != 0 {
			t.Fatalf("delete calls = %d, want 0 (an eligible run is never deleted)", st.calls)
		}
	})

	t.Run("a late batch is found by a later poll", func(t *testing.T) {
		st := newFakeRunRetentionStore(9)
		stop := run(st)
		pollRetention(t, st.runRetentionLedger, "an empty first poll", func() bool { return st.receipts >= 1 })
		st.mu.Lock()
		empty := len(st.rows) == 0
		st.mu.Unlock()
		if !empty {
			t.Fatal("a row was written after an empty poll, want none")
		}
		st.add(5) // the previous leader's last batch commits after this worker's first drain
		pollRetention(t, st.runRetentionLedger, "the late batch's row", func() bool { return len(st.rows) == 1 })
		stop()
		assertRunRetentionRows(t, st.runRetentionLedger, 5)
		if st.calls != 0 {
			t.Fatalf("delete calls = %d, want 0", st.calls)
		}
	})

	t.Run("ends with the term", func(t *testing.T) {
		st := newFakeRunRetentionStore()
		st.owed = 1
		st.failCalls = map[int]error{1: errors.New("down"), 2: errors.New("down"), 3: errors.New("down"), 4: errors.New("down")}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runRetentionReceiptOnly(ctx, st, time.Hour)
		if st.receipts != 1 {
			t.Fatalf("receipt calls = %d after the term ended, want 1", st.receipts)
		}
	})
}

// The process dies after the batches and before the receipt: the owed count lives in the database, so the new
// process's first tick writes the one row, whatever its own sweep found.
func TestRunRetentionSweepTickReceiptSurvivesARestart(t *testing.T) {
	after := 30 * 24 * time.Hour
	before := newFakeRunRetentionStore(500, 500, 2)
	for range 3 { // the batches of the tick that never got to its receipt
		n, _ := before.DeleteExpiredRuns(context.Background(), after, runRetentionBatch)
		if n < runRetentionBatch {
			break
		}
	}
	restarted := &fakeRunRetentionStore{runRetentionLedger: &runRetentionLedger{owed: before.owed}}
	if err := runRetentionSweepTick(context.Background(), restarted, after); err != nil {
		t.Fatalf("tick: %v", err)
	}
	assertRunRetentionRows(t, restarted.runRetentionLedger, 1002)
}

func assertRunRetentionRows(t *testing.T, l *runRetentionLedger, deleted int) {
	t.Helper()
	if len(l.rows) != 1 || l.rows[0] != deleted || l.owed != 0 {
		t.Fatalf("audit rows = %v, still owed %d; want one row counting %d and nothing owed", l.rows, l.owed, deleted)
	}
}

// One tick deletes at most runRetentionMaxBatches batches, however much is left.
func TestRunRetentionSweepTickStopsAtMaxBatches(t *testing.T) {
	st := &alwaysFullRunRetentionStore{runRetentionLedger: &runRetentionLedger{}}
	if err := runRetentionSweepTick(context.Background(), st, 30*24*time.Hour); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if st.calls != 20 {
		t.Fatalf("calls = %d, want 20", st.calls)
	}
	assertRunRetentionRows(t, st.runRetentionLedger, 20*runRetentionBatch)
}

// Unset, the window is 0: every run is kept.
func TestRunHistoryRetentionFlagDefaultsToKeepForever(t *testing.T) {
	ensureUnset(t, "WARDYN_RUN_HISTORY_RETENTION_DAYS")
	prevArgs, prevFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args = prevArgs; flag.CommandLine = prevFlags })
	resetFlags(t)
	os.Args = []string{"wardynd-test"}
	if got := *parseBootFlags().runHistoryRetention; got != 0 {
		t.Fatalf("default WARDYN_RUN_HISTORY_RETENTION_DAYS = %d, want 0 (keep forever)", got)
	}
}

// The receipt of a tick whose context ended after its deletes is still written, on a context that is not done.
func TestRunRetentionSweepTickAuditsAfterTheTermEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := cancellingRunRetentionStore{runRetentionLedger: &runRetentionLedger{}, cancel: cancel}
	if err := runRetentionSweepTick(ctx, st, 30*24*time.Hour); err != nil {
		t.Fatalf("tick: %v", err)
	}
	assertRunRetentionRows(t, st.runRetentionLedger, 7)
	if st.doneCtxs != 0 {
		t.Fatal("the receipt was written on the cancelled tick context")
	}
}

// Boot refuses a window inside the floor: WARDYN_RUN_HISTORY_RETENTION_DAYS=15 stops the server before any worker
// starts, and 30 passes.
func TestValidateBootPostureRefusesAShortRunHistoryWindow(t *testing.T) {
	prevArgs, prevFlags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args = prevArgs; flag.CommandLine = prevFlags })
	os.Args = []string{"wardynd-test"}
	for _, tc := range []struct {
		days    string
		refused bool
	}{{"15", true}, {"30", false}} {
		t.Setenv("WARDYN_RUN_HISTORY_RETENTION_DAYS", tc.days)
		resetFlags(t)
		err := validateBootPosture(parseBootFlags(), tlsPosture{})
		if got := err != nil && strings.Contains(err.Error(), "WARDYN_RUN_HISTORY_RETENTION_DAYS"); got != tc.refused {
			t.Errorf("days %s: validateBootPosture = %v, want refused %v", tc.days, err, tc.refused)
		}
	}
}

// The boot wiring registers the run_retention sweep when a window is set, and not when it is unset.
func TestStartBackgroundWorkersRegistersRunRetention(t *testing.T) {
	for _, tc := range []struct {
		days int
		want bool
	}{{0, false}, {30, true}} {
		ctx, cancel := context.WithCancel(context.Background())
		srv := api.New(api.Config{ImageBuilder: &fakeSweepImageBuilder{}, RunnerTarget: "none"})
		zeroDur := time.Duration(0)
		zeroInt, persistOff, days := 0, false, tc.days
		f := &bootFlags{
			runOutputPersist: &persistOff, autoStopInterval: &zeroDur, approvalExpiryInterval: &zeroDur,
			approvalExpiryAfter: &zeroDur, recordingRetention: &zeroInt, runHistoryRetention: &days,
		}
		t.Setenv("WARDYN_GROUNDTRUTH_TOKEN_FILE", "")
		ticks := sweephealth.New(sweephealth.NewMemStore(), "r1", nil)
		startBackgroundWorkers(ctx, f, srv, nil, nil, store.PG{}, nil, nil, nil, nil, nil, ticks, nil /* no store health */, nil /* no groundtruth token delivery */)
		got := false
		for _, s := range ticks.Registered() {
			got = got || s.Name == sweephealth.RunRetention
		}
		cancel()
		if got != tc.want {
			t.Errorf("days %d: run_retention registered = %v, want %v", tc.days, got, tc.want)
		}
	}
}

// A compose install sets the window from its env file, as it does the recording window: the variable passes
// through with an empty default, which keeps every run.
func TestComposePassesRunHistoryRetentionThrough(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "compose", "docker-compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const line = `WARDYN_RUN_HISTORY_RETENTION_DAYS: "${WARDYN_RUN_HISTORY_RETENTION_DAYS:-}"`
	if !strings.Contains(string(raw), line) {
		t.Fatalf("deploy/compose/docker-compose.yaml has no %s", line)
	}
}
