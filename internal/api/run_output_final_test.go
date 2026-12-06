// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// memRunOutputs is store.RunOutputStore over a map, in front of any other
// store: the contract's tombstone, pending/final and gap rules (a complete
// stdout also replaces a recording row of its mask scope that filled
// incomplete stdout, fills), with a switch to
// make the next final writes fail. The Postgres behaviour of the same rules is
// pinned in run_output_final_pg_test.go.
type memRunOutputs struct {
	store.Store
	mu        sync.Mutex
	rows      map[uuid.UUID]store.RunOutput
	erased    map[uuid.UUID]bool
	saves     map[uuid.UUID]int
	failSave  int // the next N SaveFinalRunOutput calls fail
	recording map[uuid.UUID]memRecordingOutput
	fills     map[uuid.UUID]bool // the run's recording row stands in for its incomplete direct stdout (fills_stdout)

	recordingGapChunks []byte        // the run's ordinary live chunks, which a recording row without bytes gives way to
	recordingUncovered bool          // a recording row with bytes answers ErrRecordingOutputUncovered
	queueDelay         time.Duration // QueueRecordingRunOutput takes this long, or until its context ends
}

func newMemRunOutputs(inner store.Store) *memRunOutputs {
	return &memRunOutputs{Store: inner, rows: map[uuid.UUID]store.RunOutput{}, erased: map[uuid.UUID]bool{}, saves: map[uuid.UUID]int{}, recording: map[uuid.UUID]memRecordingOutput{}, fills: map[uuid.UUID]bool{}}
}

func (m *memRunOutputs) InsertPendingRunOutput(_ context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[id] {
		return store.ErrRunOutputErased
	}
	if _, ok := m.rows[id]; !ok {
		m.rows[id] = store.RunOutput{RunID: id, Source: "stdout", ClaimedAt: time.Now()}
	}
	return nil
}

func (m *memRunOutputs) RefreshRunOutputClaim(_ context.Context, id uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[id] {
		return store.ErrRunOutputErased
	}
	if r, ok := m.rows[id]; ok && r.CapturedAt == nil {
		r.ClaimedAt = time.Now()
		m.rows[id] = r
	}
	return nil
}

func (m *memRunOutputs) SaveFinalRunOutput(_ context.Context, o store.RunOutput) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[o.RunID] {
		return false, store.ErrRunOutputErased
	}
	if m.failSave > 0 {
		m.failSave--
		return false, errors.New("postgres is down")
	}
	complete := o.Source == "stdout" && !o.Incomplete && !o.CaptureGap
	if r, ok := m.rows[o.RunID]; ok && r.CapturedAt != nil && !(r.Source == "stdout" && r.CaptureGap) &&
		!(complete && r.Source == "stdout" && r.Incomplete && !r.CaptureGap && o.MaskScope == r.MaskScope) &&
		!(r.Source == recordingOutputSource && m.fills[o.RunID] && !r.CaptureGap && o.Source == "stdout" && !o.Incomplete && !o.CaptureGap && o.MaskScope == r.MaskScope) {
		return false, nil
	}
	now := time.Now()
	o.CapturedAt, o.ClaimedAt = &now, now
	o.Output = append([]byte{}, o.Output...)
	m.rows[o.RunID] = o
	delete(m.fills, o.RunID)
	m.saves[o.RunID]++
	return true, nil
}

// SaveGapRunOutput holds no chunks: it writes the empty gap, or nothing over a final row.
func (m *memRunOutputs) SaveGapRunOutput(_ context.Context, id uuid.UUID, source, _, _ string, _ int) (store.GapRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[id] {
		return store.GapRowNone, store.ErrRunOutputErased
	}
	if r, ok := m.rows[id]; ok && r.CapturedAt != nil {
		return store.GapRowNone, nil
	}
	now := time.Now()
	m.rows[id] = store.RunOutput{RunID: id, Source: source, Incomplete: source == recordingOutputSource, CaptureGap: true,
		CapturedAt: &now, ClaimedAt: now}
	return store.GapRowEmpty, nil
}

func (m *memRunOutputs) MarkRunOutputIncomplete(_ context.Context, id uuid.UUID, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[id] {
		return false, store.ErrRunOutputErased
	}
	r, ok := m.rows[id]
	if !ok || r.CapturedAt == nil {
		return false, nil
	}
	r.Incomplete = true
	m.rows[id] = r
	return true, nil
}

func (m *memRunOutputs) GetRunOutput(_ context.Context, id uuid.UUID) (store.RunOutput, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.erased[id] {
		return store.RunOutput{}, false, store.ErrRunOutputErased
	}
	r, ok := m.rows[id]
	r.RecordingErased = m.recording[id].erased
	if m.recording[id].requested > 0 && r.Source == "stdout" && r.CaptureGap && r.CapturedAt != nil && len(r.Output) == 0 {
		r.Source, r.Incomplete = recordingOutputSource, true
	}
	if r.RecordingErased && r.Source == recordingOutputSource {
		return store.RunOutput{RecordingErased: true}, false, nil
	}
	return r, ok, nil
}

func (m *memRunOutputs) EraseRunOutputs(_ context.Context, ids []uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		m.erased[id] = true
		delete(m.rows, id)
		delete(m.fills, id)
		p := m.recording[id]
		p.completed, p.token = p.requested, uuid.Nil
		m.recording[id] = p
	}
	return nil
}

func (m *memRunOutputs) DeleteRunOutputsOlderThan(_ context.Context, age time.Duration) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, r := range m.rows {
		if r.CapturedAt != nil && time.Since(*r.CapturedAt) > age {
			delete(m.rows, id)
			delete(m.fills, id)
			n++
		}
	}
	return n, nil
}

func (m *memRunOutputs) ListStalePendingRunOutputs(ctx context.Context, age time.Duration, _ *store.SweepCursor, limit int) ([]uuid.UUID, *store.SweepCursor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []uuid.UUID
	for id, r := range m.rows {
		if r.CapturedAt != nil || time.Since(r.ClaimedAt) <= age || len(out) >= limit {
			continue
		}
		if run, err := m.Store.GetRun(ctx, id); err == nil && run.State.IsTerminal() {
			out = append(out, id)
		}
	}
	return out, nil, nil
}

func (m *memRunOutputs) row(id uuid.UUID) (store.RunOutput, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	return r, ok
}

func (m *memRunOutputs) saveCount(id uuid.UUID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saves[id]
}

// outputRunner is a runner whose agent exits cleanly and which counts every
// call that would read the substrate, so a test can prove none was made.
type outputRunner struct {
	*fakeRunner
	mu    sync.Mutex
	reads int
}

func (r *outputRunner) Wait(context.Context, string) (int, error) { return 0, nil }
func (r *outputRunner) StopSandbox(context.Context, string) error { return nil }
func (r *outputRunner) KillSandbox(context.Context, string) error { return nil }
func (r *outputRunner) read()                                     { r.mu.Lock(); r.reads++; r.mu.Unlock() }
func (r *outputRunner) Status(context.Context, string) (runner.Status, error) {
	r.read()
	return runner.Status{}, errors.New("not expected")
}
func (r *outputRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	r.read()
	return runner.Status{}, errors.New("not expected")
}
func (r *outputRunner) ExecStream(context.Context, string, runner.ExecSpec) (*runner.ExecSession, error) {
	r.read()
	return nil, errors.New("not expected")
}
func (r *outputRunner) readCount() int { r.mu.Lock(); defer r.mu.Unlock(); return r.reads }

// outputFixture is one server whose store keeps run outputs in memory, a
// RUNNING non-interactive run seeded in it, and its recorders.
type outputFixture struct {
	srv   *Server
	mem   *memRunOutputs
	st    *dispatchTestStore
	audit *syncAudit
	rn    *outputRunner
	run   types.AgentRun
}

func newOutputFixture(t *testing.T, shape ...func(*Config)) *outputFixture {
	t.Helper()
	h := newHarness(t)
	run := newFinalizeRun()
	run.SandboxRef = "sbx-out"
	st := &dispatchTestStore{run: run, state: types.RunRunning}
	mem := newMemRunOutputs(st)
	audit := &syncAudit{}
	rn := &outputRunner{fakeRunner: &fakeRunner{}}
	baseCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := baseTestConfig(h, mem)
	cfg.Runner, cfg.Broker, cfg.Audit, cfg.BaseCtx = rn, &raceBroker{}, audit, baseCtx
	for _, f := range shape {
		f(&cfg)
	}
	srv := New(cfg)
	srv.runOutputRetryBaseOverride = time.Millisecond
	srv.runOutputDrainWaitOverride = 2 * time.Second
	return &outputFixture{srv: srv, mem: mem, st: st, audit: audit, rn: rn, run: run}
}

// open starts the run's tail and returns its writer as a driver holds it.
func (f *outputFixture) open(t *testing.T) *tailWriter {
	t.Helper()
	w, ok := f.srv.openExecOutput(f.run, false).(*tailWriter)
	if !ok {
		t.Fatal("openExecOutput returned no tail writer")
	}
	return w
}

func (f *outputFixture) get(t *testing.T) (int, runOutputResponse) {
	t.Helper()
	w := do(t, f.srv, http.MethodGet, "/api/v1/runs/"+f.run.ID.String()+"/output", adminToken, "")
	var got runOutputResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %q: %v", w.Body, err)
		}
	}
	return w.Code, got
}

// finalRow waits for the run's final row.
func (f *outputFixture) finalRow(t *testing.T) store.RunOutput {
	t.Helper()
	var r store.RunOutput
	waitFor(t, "the final output row", func() bool {
		var ok bool
		r, ok = f.mem.row(f.run.ID)
		return ok && r.CapturedAt != nil
	})
	return r
}

// The row is masked before it is inserted, not at read: a registered secret
// printed whole, split across two writes, and held back as the final bytes is
// absent from the stored bytes themselves.
func TestFinishRunOutput_MasksBeforeInsert(t *testing.T) {
	reg := secretmask.NewRegistry()
	f := newOutputFixture(t, func(c *Config) { c.MaskRegistry = reg })
	reg.Add(f.run.ID, []byte("s3cr3t-token-value"))
	w := f.open(t)
	writeExecOutput(t, w, "whole s3cr3t-token-value here\n", "split s3cr3t-to", "ken-value done\n", "held s3cr3t-tok")
	f.srv.FinishRunOutput(t.Context(), f.run.ID)

	row := f.finalRow(t)
	stored := string(row.Output)
	if strings.Contains(stored, "s3cr3t-to") {
		t.Fatalf("the stored bytes hold the secret: %q", stored)
	}
	if want := "whole <secret-hidden> here\nsplit <secret-hidden> done\nheld <secret-hidden>"; stored != want {
		t.Fatalf("stored %q, want %q", stored, want)
	}
	if row.Incomplete || row.CaptureGap || row.Source != "stdout" {
		t.Errorf("a clean capture came out %+v", row)
	}
	if got := f.srv.tailFor(f.run.ID); got != nil {
		t.Error("the memory tail outlived its committed row")
	}
}

// A fake driver that writes after Wait returned but inside the barrier lands in
// the row, complete. Past the barrier the row is incomplete and the late bytes
// never reach it; a byte after the commit marks the committed row incomplete and
// audits it.
func TestFinishRunOutput_DrainBarrier(t *testing.T) {
	t.Run("writes inside the barrier land", func(t *testing.T) {
		f := newOutputFixture(t)
		w := f.open(t)
		writeExecOutput(t, w, "before exit\n")
		w.BeginDrain()
		go func() {
			time.Sleep(60 * time.Millisecond) // the process has exited; the copy has not reached EOF
			_, _ = w.Write([]byte("after exit\n"))
			w.EndDrain(nil)
		}()
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		row := f.finalRow(t)
		if string(row.Output) != "before exit\nafter exit\n" || row.Incomplete {
			t.Fatalf("row %q incomplete=%v, want both lines and a complete capture", row.Output, row.Incomplete)
		}
		if len(f.audit.eventsFor(f.run.ID, "run.output.finalize")) != 0 {
			t.Error("a clean capture wrote a run.output.finalize row")
		}
	})

	t.Run("past the barrier the row is incomplete and the late bytes never appear", func(t *testing.T) {
		f := newOutputFixture(t)
		f.srv.runOutputDrainWaitOverride = 30 * time.Millisecond
		w := f.open(t)
		writeExecOutput(t, w, "before exit\n")
		w.BeginDrain() // a copy that never ends in time
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		row := f.finalRow(t)
		if !row.Incomplete || string(row.Output) != "before exit\n" {
			t.Fatalf("row %q incomplete=%v, want the early bytes and incomplete", row.Output, row.Incomplete)
		}
		if n, err := w.Write([]byte("LATE\n")); err != nil || n != 5 {
			t.Fatalf("a write after the seal = %d, %v; the driver contract forbids failing it", n, err)
		}
		w.EndDrain(nil)
		waitFor(t, "the late write to be audited", func() bool {
			return len(f.audit.eventsFor(f.run.ID, "run.output.finalize")) >= 2
		})
		if r, _ := f.mem.row(f.run.ID); strings.Contains(string(r.Output), "LATE") {
			t.Fatalf("a byte after the seal reached the row: %q", r.Output)
		}
	})

	t.Run("a byte after the commit marks the row incomplete and is audited", func(t *testing.T) {
		f := newOutputFixture(t)
		w := f.open(t)
		writeExecOutput(t, w, "all of it\n")
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if row := f.finalRow(t); row.Incomplete {
			t.Fatal("the row was incomplete before any late byte")
		}
		writeExecOutput(t, w, "one more\n", "and another\n")
		waitFor(t, "the row to turn incomplete and the late write to be audited", func() bool {
			r, _ := f.mem.row(f.run.ID)
			return r.Incomplete && len(f.audit.eventsFor(f.run.ID, "run.output.finalize")) >= 1
		})
		evs := f.audit.eventsFor(f.run.ID, "run.output.finalize")
		if len(evs) != 1 || !strings.Contains(string(evs[0].Data), "late_write") {
			t.Fatalf("audit rows %v, want exactly one run.output.finalize naming the late write", evs)
		}
		if r, _ := f.mem.row(f.run.ID); string(r.Output) != "all of it\n" {
			t.Errorf("row %q, want the committed bytes untouched", r.Output)
		}
	})
}

// Every terminal path ends in exactly one final row per run, and finishing
// again, from any other path, writes nothing more.
func TestFinishRunOutput_EveryEntryPointYieldsOneRow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger func(t *testing.T, f *outputFixture)
	}{
		{"watcher win", func(t *testing.T, f *outputFixture) { f.srv.startCompletionWatcher(f.run.ID, "sbx-out", "exec-1") }},
		{"watcher CAS loss", func(t *testing.T, f *outputFixture) {
			f.st.mu.Lock()
			f.st.state = types.RunKilled
			f.st.mu.Unlock()
			f.srv.startCompletionWatcher(f.run.ID, "sbx-out", "exec-1")
		}},
		{"kill", func(t *testing.T, f *outputFixture) {
			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/kill", adminToken, "")
			if w.Code != http.StatusAccepted {
				t.Fatalf("kill = %d %s", w.Code, w.Body)
			}
			f.srv.WaitBackground()
		}},
		{"idle stop", func(t *testing.T, f *outputFixture) { f.srv.FinishRunOutput(t.Context(), f.run.ID) }},
		{"lease end", func(t *testing.T, f *outputFixture) {
			f.srv.finalizeRunTail(t.Context(), f.run.ID, "sbx-out", "run.lease.ended", "success", map[string]any{})
		}},
		{"reconcile", func(t *testing.T, f *outputFixture) {
			f.srv.reconcileFinalize(t.Context(), f.run.ID, types.RunFailed, "sbx-out", "reconciled exit")
		}},
		{"dispatch failure", func(t *testing.T, f *outputFixture) {
			f.srv.failAndRevoke(t.Context(), f.run.ID, types.RunRunning, "the task could not start")
		}},
		{"probe reclaim", func(t *testing.T, f *outputFixture) { f.srv.reclaimProbeRun(t.Context(), f.run.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutputFixture(t)
			writeExecOutput(t, f.open(t), "line one\n", "line two\n")
			tc.trigger(t, f)
			row := f.finalRow(t)
			if string(row.Output) != "line one\nline two\n" || row.Incomplete || row.CaptureGap {
				t.Fatalf("row %+v, want both lines, clean", row)
			}
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			f.srv.finishRunOutput(t.Context(), f.run.ID)
			f.srv.WaitBackground()
			if n := f.mem.saveCount(f.run.ID); n != 1 {
				t.Fatalf("%d final writes, want exactly 1", n)
			}
		})
	}
}

// A kept run is not finished when its agent exits: the tail stays open, the
// revived agent's bytes join the ones from before, and ending the run writes one
// row holding both.
func TestFinishRunOutput_KeptRunRevivedThenEndedHasOneRow(t *testing.T) {
	f := newOutputFixture(t)
	w := f.open(t)
	w.BeginDrain()
	writeExecOutput(t, w, "before the lease ended\n")
	w.EndDrain(nil)
	f.st.mu.Lock()
	f.st.run.LostAt = &f.run.CreatedAt // kept: runIsKept
	f.st.mu.Unlock()
	f.srv.startCompletionWatcher(f.run.ID, "sbx-out", "exec-1")
	time.Sleep(100 * time.Millisecond) // the watcher's Wait returned; it must not have finalized
	if _, ok := f.mem.row(f.run.ID); !ok {
		t.Fatal("the pending row vanished")
	}
	if r, _ := f.mem.row(f.run.ID); r.CapturedAt != nil {
		t.Fatal("the watcher finished a kept run's output")
	}
	if f.srv.tailFor(f.run.ID) == nil {
		t.Fatal("the kept run's tail was released")
	}

	w.BeginDrain() // revived: the agent is started again on the same run id
	writeExecOutput(t, w, "after the revive\n")
	w.EndDrain(nil)
	f.st.mu.Lock()
	f.st.run.LostAt = nil
	f.st.mu.Unlock()
	f.srv.finalizeRunTail(t.Context(), f.run.ID, "sbx-out", "run.lease.ended", "success", map[string]any{})

	row := f.finalRow(t)
	if string(row.Output) != "before the lease ended\nafter the revive\n" || row.Incomplete {
		t.Fatalf("row %q incomplete=%v, want bytes from before and after the revive, complete", row.Output, row.Incomplete)
	}
	if n := f.mem.saveCount(f.run.ID); n != 1 {
		t.Fatalf("%d final writes, want 1", n)
	}
}

// A process that holds no tail for a run it finalises writes a capture gap with
// no bytes and reads nothing from the substrate.
func TestFinishRunOutput_NoTailWritesACaptureGap(t *testing.T) {
	f := newOutputFixture(t)
	f.srv.finalizeRunTail(t.Context(), f.run.ID, "sbx-out", "run.reconcile", "success", map[string]any{})
	row := f.finalRow(t)
	if !row.CaptureGap || len(row.Output) != 0 || row.CapturedAt == nil {
		t.Fatalf("row %+v, want a capture gap with no bytes", row)
	}
	if n := f.rn.readCount(); n != 0 {
		t.Fatalf("the finaliser made %d substrate reads, want none", n)
	}
	if len(f.audit.eventsFor(f.run.ID, "run.output.finalize")) != 1 {
		t.Error("a capture gap is not audited once")
	}
	code, got := f.get(t)
	if code != http.StatusOK || !got.CaptureGap || !got.Complete || got.Output != "" {
		t.Fatalf("read = %d %+v, want 200, a complete capture gap", code, got)
	}

	// A run that owes nothing gets no row.
	for name, mutate := range map[string]func(*types.AgentRun){
		"interactive":  func(r *types.AgentRun) { r.Interactive = true },
		"sign-in task": func(r *types.AgentRun) { r.Task = harnessLoginTask },
	} {
		g := newOutputFixture(t)
		mutate(&g.st.run)
		g.srv.FinishRunOutput(t.Context(), g.run.ID)
		if _, ok := g.mem.row(g.run.ID); ok {
			t.Errorf("%s run got an output row", name)
		}
	}
}

// A memory read of a sealed tail carries the same incomplete flag the row would: an
// interrupted copy, a drain that timed out, or a row still being written.
func TestFinishRunOutput_MemoryFinalKeepsIncomplete(t *testing.T) {
	t.Run("persist off, interrupted copy", func(t *testing.T) {
		f := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
		w := f.open(t)
		w.BeginDrain()
		writeExecOutput(t, w, "kept output\n")
		w.EndDrain(errors.New("interrupted output copy"))
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if code, got := f.get(t); code != http.StatusOK || !got.Complete || !got.Incomplete {
			t.Fatalf("a final memory read = %d %+v, want complete and incomplete", code, got)
		}
	})

	t.Run("persist off, drain timeout", func(t *testing.T) {
		f := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
		f.srv.runOutputDrainWaitOverride = 30 * time.Millisecond
		w := f.open(t)
		writeExecOutput(t, w, "before exit\n")
		w.BeginDrain() // a copy that never ends in time
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if code, got := f.get(t); code != http.StatusOK || !got.Complete || !got.Incomplete {
			t.Fatalf("a final memory read = %d %+v, want complete and incomplete", code, got)
		}
	})

	t.Run("row write pending, then landed", func(t *testing.T) {
		f := newOutputFixture(t)
		w := f.open(t)
		w.BeginDrain()
		writeExecOutput(t, w, "kept output\n")
		w.EndDrain(errors.New("interrupted output copy"))
		f.mem.mu.Lock()
		f.mem.failSave = 5 // more than the inline attempts, so the row is still pending after the finish
		f.mem.mu.Unlock()
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if r, _ := f.mem.row(f.run.ID); r.CapturedAt != nil {
			t.Fatal("the row committed while the store was failing")
		}
		if code, got := f.get(t); code != http.StatusOK || !got.Complete || !got.Incomplete {
			t.Fatalf("a read before the row landed = %d %+v, want complete and incomplete", code, got)
		}
		if row := f.finalRow(t); !row.Incomplete {
			t.Fatalf("the stored row = %+v, want incomplete", row)
		}
		f.srv.WaitBackground()
	})
}

// A read concurrent with the finish never sees a final capture before its
// incomplete verdict: the verdict and the finished flag are published together.
func TestFinishRunOutput_NoFinalReadBeforeTheVerdict(t *testing.T) {
	for i := 0; i < 300; i++ {
		f := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
		w := f.open(t)
		w.BeginDrain()
		writeExecOutput(t, w, "kept output\n")
		w.EndDrain(errors.New("interrupted output copy"))
		seen := make(chan execOutputView, 1)
		go func() {
			for {
				if v, _ := f.srv.readExecOutput(f.run.ID, 1<<10, false); v.complete {
					seen <- v
					return
				}
				runtime.Gosched()
			}
		}()
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if v := <-seen; !v.incomplete {
			t.Fatalf("iteration %d: the first final read = %+v, want incomplete after a drain error", i, v)
		}
	}
}

// A failing write is retried with backoff, bytes held in memory, until it lands;
// the failure is audited once.
func TestFinishRunOutput_RetriesAFailingWrite(t *testing.T) {
	f := newOutputFixture(t)
	writeExecOutput(t, f.open(t), "must not be lost\n")
	f.mem.mu.Lock()
	f.mem.failSave = 5 // more than the inline attempts, so the tracked loop finishes the job
	f.mem.mu.Unlock()
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if r, _ := f.mem.row(f.run.ID); r.CapturedAt != nil {
		t.Fatal("the row committed while the store was failing")
	}
	if code, got := f.get(t); code != http.StatusOK || got.Output != "must not be lost\n" || !got.Complete {
		t.Fatalf("a read during the outage = %d %+v, want the bytes from memory, complete", code, got)
	}
	row := f.finalRow(t)
	if string(row.Output) != "must not be lost\n" || row.Incomplete {
		t.Fatalf("row %q incomplete=%v after the retries", row.Output, row.Incomplete)
	}
	evs := f.audit.eventsFor(f.run.ID, "run.output.finalize")
	if len(evs) != 1 || !strings.Contains(string(evs[0].Data), "persist_failing") {
		t.Fatalf("audit rows %v, want one run.output.finalize naming persist_failing", evs)
	}
	f.srv.WaitBackground()
}

// The settings matrix: master off collects nothing and refuses stored rows;
// persist off writes no rows and still serves stored ones; a row of a run that
// ended past retention reads 410 once it is gone.
func TestRunOutput_SettingsMatrix(t *testing.T) {
	t.Run("master off", func(t *testing.T) {
		f := newOutputFixture(t, func(c *Config) { c.ExecOutputTailOff = true })
		if f.srv.openExecOutput(f.run, false) != nil {
			t.Fatal("the master switch off still opened a tail")
		}
		if _, ok := f.mem.row(f.run.ID); ok {
			t.Fatal("the master switch off wrote a pending row")
		}
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if _, ok := f.mem.row(f.run.ID); ok {
			t.Fatal("the master switch off wrote a final row")
		}
		now := time.Now()
		f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Output: []byte("old"), Source: "stdout", CapturedAt: &now}
		if code, _ := f.get(t); code != http.StatusConflict {
			t.Fatalf("a stored row with the master off = %d, want 409 %s", code, reasonRunOutputOff)
		}
	})

	t.Run("persist off", func(t *testing.T) {
		f := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
		writeExecOutput(t, f.open(t), "memory only\n")
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if _, ok := f.mem.row(f.run.ID); ok {
			t.Fatal("persist off wrote a row")
		}
		if code, got := f.get(t); code != http.StatusOK || got.Output != "memory only\n" || !got.Complete {
			t.Fatalf("persist off read = %d %+v, want the memory tail, complete after the finish", code, got)
		}
		g := newOutputFixture(t, func(c *Config) { c.RunOutputPersistOff = true })
		now := time.Now()
		g.mem.rows[g.run.ID] = store.RunOutput{RunID: g.run.ID, Output: []byte("stored earlier"), Source: "stdout", CapturedAt: &now}
		if code, got := g.get(t); code != http.StatusOK || got.Output != "stored earlier" {
			t.Fatalf("persist off must still serve stored rows: %d %+v", code, got)
		}
	})

	t.Run("retention", func(t *testing.T) {
		f := newOutputFixture(t, func(c *Config) { c.RunOutputRetention = 30 * 24 * time.Hour })
		ended := time.Now().Add(-40 * 24 * time.Hour)
		f.st.mu.Lock()
		f.st.state, f.st.run.EndedAt = types.RunCompleted, &ended
		f.st.mu.Unlock()
		old := time.Now().Add(-35 * 24 * time.Hour)
		f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Output: []byte("stale"), Source: "stdout", CapturedAt: &old}
		if err := f.srv.SweepRunOutputs(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.mem.row(f.run.ID); ok {
			t.Fatal("the sweep kept a row past the window")
		}
		w := do(t, f.srv, http.MethodGet, "/api/v1/runs/"+f.run.ID.String()+"/output", adminToken, "")
		if w.Code != http.StatusGone || !strings.Contains(w.Body.String(), reasonRunOutputExpired) {
			t.Fatalf("a deleted row of an expired run = %d %s, want 410 %s", w.Code, w.Body, reasonRunOutputExpired)
		}
		if evs := f.audit.eventsFor(uuid.Nil, "run.output.retention.sweep"); len(evs) != 0 {
			t.Errorf("unexpected run-scoped rows %v", evs)
		}
	})
}

// The sweeper resolves a terminal run's stale pending row to a capture gap, and
// leaves one whose tail this process still holds.
func TestSweepRunOutputs_ResolvesStalePendingRows(t *testing.T) {
	f := newOutputFixture(t)
	f.st.mu.Lock()
	f.st.state = types.RunFailed
	f.st.mu.Unlock()
	f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Source: "stdout", ClaimedAt: time.Now().Add(-10 * time.Minute)}
	held := f.open(t) // this process still holds the tail: the finisher's
	_ = held
	f.mem.mu.Lock()
	f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Source: "stdout", ClaimedAt: time.Now().Add(-10 * time.Minute)}
	f.mem.mu.Unlock()
	if err := f.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.mem.row(f.run.ID); r.CapturedAt != nil {
		t.Fatal("the sweeper resolved a capture this process is still finishing")
	}
	f.srv.fenceRunOutput(f.run.ID) // the tail goes away (a restart)
	if err := f.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.mem.row(f.run.ID); !r.CaptureGap || r.CapturedAt == nil {
		t.Fatalf("row %+v, want the stale pending row resolved to a capture gap", r)
	}
}

// After an erasure, reads answer 404 run_output_erased, and a finaliser, a retry
// and a pending insert all fail to recreate the row. A second server holding the
// tail drops it, zeroed, at its next touch, asserted on the server struct.
func TestEraseRunOutputs(t *testing.T) {
	a := newOutputFixture(t)
	// B is a second server over the same store, holding a live tail for the run.
	cfgB := baseTestConfig(newHarness(t), a.mem)
	cfgB.Runner, cfgB.Audit = a.rn, &syncAudit{}
	b := New(cfgB)
	b.runOutputRetryBaseOverride = time.Millisecond
	wb, ok := b.openExecOutput(a.run, false).(*tailWriter)
	if !ok {
		t.Fatal("B opened no tail")
	}
	writeExecOutput(t, wb, "secret-ish output held on B\n")
	tail := b.tailFor(a.run.ID)
	tail.flushIn() // the write is in the ring, as a read would see it
	ring := tail.ring.buf
	if len(ring) == 0 {
		t.Fatal("B's ring is empty")
	}

	// A holds a blocked finaliser: the store fails, so its row sits in retry.
	writeExecOutput(t, a.open(t), "held on A\n")
	a.mem.mu.Lock()
	a.mem.failSave = 1 << 20
	a.mem.mu.Unlock()
	a.srv.FinishRunOutput(t.Context(), a.run.ID)

	if err := a.srv.EraseRunOutputs(t.Context(), []uuid.UUID{a.run.ID}); err != nil {
		t.Fatal(err)
	}
	if a.srv.tailFor(a.run.ID) != nil {
		t.Error("the erasing process kept its tail")
	}
	if w := do(t, a.srv, http.MethodGet, "/api/v1/runs/"+a.run.ID.String()+"/output", adminToken, ""); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), reasonRunOutputErased) {
		t.Fatalf("a read after the erasure = %d %s, want 404 %s", w.Code, w.Body, reasonRunOutputErased)
	}
	a.mem.mu.Lock()
	a.mem.failSave = 0 // the store recovers; the blocked finaliser's retry must still not recreate the row
	a.mem.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	a.srv.WaitBackground()
	if _, ok := a.mem.row(a.run.ID); ok {
		t.Fatal("a retry recreated the erased row")
	}
	if a.srv.openExecOutput(a.run, false) != nil {
		t.Error("a pending insert recreated a tail for an erased run")
	}

	// B still holds the tail until it touches the run; its first read drops and zeroes it.
	if b.tailFor(a.run.ID) == nil {
		t.Fatal("B lost its tail before touching the run")
	}
	if w := do(t, b, http.MethodGet, "/api/v1/runs/"+a.run.ID.String()+"/output", adminToken, ""); w.Code != http.StatusNotFound {
		t.Fatalf("B's read = %d, want 404", w.Code)
	}
	b.execOutputs.mu.Lock()
	_, held := b.execOutputs.m[a.run.ID]
	b.execOutputs.mu.Unlock()
	if held {
		t.Fatal("B's execOutputs still has the run after the erasure was seen")
	}
	if tail.ring.buf != nil || !bytes.Equal(ring, make([]byte, len(ring))) {
		t.Fatalf("B's ring buffer was not zeroed: %q", ring)
	}

	// And B's finaliser, had it run first, would have hit the tombstone too.
	wb2, _ := b.openExecOutput(a.run, false).(*tailWriter)
	if wb2 != nil {
		t.Fatal("B opened a tail for an erased run")
	}
	b.FinishRunOutput(t.Context(), a.run.ID)
	if _, ok := a.mem.row(a.run.ID); ok {
		t.Fatal("B's finaliser recreated the erased row")
	}
}

// A tail held by a server that has not yet seen an erasure is zeroed by its own
// finaliser's tombstone hit, not only by a read.
func TestEraseRunOutputs_FinaliserTouchFencesTheTail(t *testing.T) {
	f := newOutputFixture(t)
	tw := f.open(t)
	writeExecOutput(t, tw, "held\n")
	tail := f.srv.tailFor(f.run.ID)
	if err := f.mem.EraseRunOutputs(t.Context(), []uuid.UUID{f.run.ID}); err != nil { // another replica erased it
		t.Fatal(err)
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if f.srv.tailFor(f.run.ID) != nil || tail.ring.buf != nil {
		t.Fatal("the finaliser's tombstone hit left the tail in memory")
	}
	if _, ok := f.mem.row(f.run.ID); ok {
		t.Fatal("the finaliser wrote a row for an erased run")
	}
	if n, _ := tw.Write([]byte("late\n")); n != 5 {
		t.Fatal("a fenced writer must still accept writes")
	}
}

// An erasure fence drops the tail's queued chunk bytes too, not only the ring: the queue retries
// them while the database is unreachable, so they would outlive the erasure in memory.
func TestFenceRunOutput_DropsTheQueuedChunks(t *testing.T) {
	f := newOutputFixture(t)
	f.open(t)
	f.srv.execOutputs.mu.Lock()
	tail := f.srv.execOutputs.m[f.run.ID]
	f.srv.execOutputs.mu.Unlock()
	q := &chunkQueue{s: f.srv, run: f.run.ID}
	tail.mw.mu.Lock()
	tail.sink.q = q
	tail.mw.mu.Unlock()
	q.add([]byte("masked bytes the database has not taken"))
	q.mu.Lock()
	held := q.pend
	q.mu.Unlock()

	f.srv.fenceRunOutput(f.run.ID)

	if strings.Trim(string(held), "\x00") != "" {
		t.Errorf("the queued bytes were dropped but not zeroed: %q", held)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pend) != 0 || !q.stopped {
		t.Fatalf("after the fence the chunk queue holds %d byte(s), stopped=%v; want it emptied and stopped", len(q.pend), q.stopped)
	}
}

// An incomplete final write that meets a row already final stores nothing, so it is not audited as an incomplete
// capture: the stored row stayed as it was. Over a pending row the same write is stored and audited.
func TestFinalOutputAuditsOnlyAStoredIncompleteRow(t *testing.T) {
	for _, final := range []bool{true, false} {
		f := newOutputFixture(t)
		writeExecOutput(t, f.open(t), "part\n")
		if final {
			now := time.Now()
			f.mem.mu.Lock()
			f.mem.rows[f.run.ID] = store.RunOutput{RunID: f.run.ID, Output: []byte("part\nand the rest\n"), Source: "stdout", CapturedAt: &now}
			f.mem.mu.Unlock()
		}
		row := store.RunOutput{RunID: f.run.ID, Output: []byte("part\n"), Incomplete: true, Source: "stdout"}
		f.srv.persistFinalOutput(t.Context(), f.srv.tailFor(f.run.ID), f.mem, row, map[string]any{"drain": true})
		got, _ := f.mem.row(f.run.ID)
		audits := miscCovFinalizeData(t, f)
		switch {
		case final && (string(got.Output) != "part\nand the rest\n" || got.Incomplete || len(audits) != 0):
			t.Fatalf("over a final row: %q incomplete=%v, audits %v; want the row unchanged and no audit", got.Output, got.Incomplete, audits)
		case !final && (string(got.Output) != "part\n" || !got.Incomplete || len(audits) != 1 || audits[0]["incomplete"] != true):
			t.Fatalf("over a pending row: %q incomplete=%v, audits %v; want the incomplete row and its audit", got.Output, got.Incomplete, audits)
		}
		if f.srv.tailFor(f.run.ID) != nil {
			t.Fatal("the tail outlived the final row")
		}
	}
}

// The double keeps PG's fills_stdout rules: the mark goes with the row it was on, so after a fill, a retention delete, a
// recording gap and a recording a complete stdout replaces nothing; and a complete stdout replaces incomplete stdout of
// its own mask scope, and only that.
func TestMemRunOutputs_FillMarkGoesWithItsRowAndCompleteStdoutReplacesIncompleteStdout(t *testing.T) {
	f := newOutputFixture(t)
	f.st.mu.Lock()
	f.st.state = types.RunCompleted
	f.st.mu.Unlock()
	ctx, mem, id := t.Context(), f.mem, f.run.ID
	record := func(o store.RunOutput) store.RecordingSaved {
		t.Helper()
		if err := mem.QueueRecordingRunOutput(ctx, id, 0, 0, true); err != nil {
			t.Fatal(err)
		}
		claim, ok, err := mem.ClaimRecordingRunOutput(ctx, id, 0, time.Hour)
		if err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		saved, err := mem.SaveRecordingRunOutput(ctx, claim, o, 0, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}
	complete := func() bool {
		t.Helper()
		stored, err := mem.SaveFinalRunOutput(ctx, store.RunOutput{RunID: id, Source: "stdout", Output: []byte("whole\n")})
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	before := []byte("before\n")
	sum := sha256.Sum256(before)
	if _, err := mem.SaveFinalRunOutput(ctx, store.RunOutput{RunID: id, Source: "stdout", Output: before, Incomplete: true}); err != nil {
		t.Fatal(err)
	}
	// A recording that continues the incomplete stdout is a fill.
	if saved := record(store.RunOutput{RunID: id, Source: recordingOutputSource, Output: []byte("before\nmore\n"), Continues: sum[:]}); saved != store.RecordingSavedRow || !mem.fills[id] {
		t.Fatalf("fill: saved %v, fills %v", saved, mem.fills[id])
	}
	// Its retention delete takes the mark with it: the recording gap and recording after it are no fill.
	if n, err := mem.DeleteRunOutputsOlderThan(ctx, 0); err != nil || n != 1 || mem.fills[id] {
		t.Fatalf("retention delete: %d %v, fills %v", n, err, mem.fills[id])
	}
	if gap, err := mem.SaveGapRunOutput(ctx, id, recordingOutputSource, "", "", 0); err != nil || gap != store.GapRowEmpty {
		t.Fatalf("gap: %v %v", gap, err)
	}
	if saved := record(store.RunOutput{RunID: id, Source: recordingOutputSource, Output: []byte("read again\n")}); saved != store.RecordingSavedRow {
		t.Fatalf("recording: saved %v", saved)
	}
	if complete() {
		t.Fatal("a complete stdout replaced a recording row that filled nothing")
	}
	// A complete stdout replaces incomplete stdout of its own mask scope, and only that.
	for _, scope := range []string{"", "run"} {
		inc := newOutputFixture(t)
		if _, err := inc.mem.SaveFinalRunOutput(ctx, store.RunOutput{RunID: inc.run.ID, Source: "stdout", Output: before, Incomplete: true}); err != nil {
			t.Fatal(err)
		}
		stored, err := inc.mem.SaveFinalRunOutput(ctx, store.RunOutput{RunID: inc.run.ID, Source: "stdout", Output: []byte("whole\n"), MaskScope: scope})
		if replaces := scope == ""; err != nil || stored != replaces {
			t.Fatalf("scope %q: complete stdout over incomplete stdout stored=%v err=%v, want %v", scope, stored, err, replaces)
		}
	}
}

const cutStdout = "before the agent\n"

// revisionedOutputStore is outputRecordingStore with cast revisions, which the file store under it has none of: the
// digest of the joined cast's bytes, so a recording written again with other bytes has another revision, as the
// Postgres store's xmin gives it (recording.RevisionedStore). revision, when set, stands in for the digest.
type revisionedOutputStore struct {
	*outputRecordingStore
	fs       *recording.FSStore
	revision func(ctx context.Context, runID string) (string, error)
}

func (r *revisionedOutputStore) JoinedRevision(ctx context.Context, runID string) (string, error) {
	if r.revision != nil {
		return r.revision(ctx, runID)
	}
	rc, err := recording.OpenJoined(ctx, r.fs, runID)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return "", err
	}
	return string(h.Sum(nil)), nil
}

// newCutStdoutFixture is a finished run whose captured stdout came out incomplete (its copy was cut short), in front of
// a recording store whose cast is cast, or none when cast is empty. The run's output is not finalised yet.
func newCutStdoutFixture(t *testing.T, cast string, shape ...func(*Config)) (*outputFixture, *revisionedOutputStore) {
	t.Helper()
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rs := &revisionedOutputStore{outputRecordingStore: &outputRecordingStore{Store: fs}, fs: fs}
	f := newOutputFixture(t, append([]func(*Config){func(c *Config) { c.RecordingStore = rs }}, shape...)...)
	w := f.open(t)
	w.BeginDrain()
	writeExecOutput(t, w, cutStdout)
	w.EndDrain(errors.New("the agent's log follow ended early"))
	f.st.mu.Lock()
	f.st.state = types.RunCompleted
	f.st.mu.Unlock()
	f.run.State = types.RunCompleted
	if cast != "" {
		saveOutputCast(t, rs, f.run.ID, cast)
	}
	return f, rs
}

// A part the recorder commits after its recording filled the run's row is read into the row too: the recorder uploads
// before it exits, so the fill is often of a recording that is not complete yet.
func TestRecordingOutput_ACommitAfterTheFillExtendsTheRow(t *testing.T) {
	const answered = partsHeader + `[0,"o","before the agent\n"]` + "\n" + `[880.3,"o","the answer\n"]` + "\n"
	f, rs := newCutStdoutFixture(t, answered)
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if r := f.finalRow(t); string(r.Output) != cutStdout+"the answer\n" || r.Source != recordingOutputSource {
		t.Fatalf("filled row = %q from %s, want the recording's", r.Output, r.Source)
	}
	saveOutputCast(t, rs, f.run.ID, answered+`[881,"o","a late line\n"]`+"\n")
	if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout+"the answer\na late line\n" || r.Source != recordingOutputSource || !r.Incomplete {
		t.Fatalf("row after the late commit = %q from %s incomplete=%v, want the whole recording, incomplete", r.Output, r.Source, r.Incomplete)
	}
}

// A recording that was read against a run's incomplete stdout and could not fill it is not read again for that row
// while the recording keeps its revision: the row stays what it was, and the recording is opened again when it is saved
// again, whether it grew or not.
func TestRecordingOutput_ARecordingThatCannotFillIsNotReadAgain(t *testing.T) {
	const other = partsHeader + `[0,"o","other bytes, and more of them than the stdout holds\n"]` + "\n"
	f, rs := newCutStdoutFixture(t, other)
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	opened := rs.opens.Load()
	if opened == 0 {
		t.Fatal("the run's end did not read the recording")
	}
	upload := func() {
		t.Helper()
		if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
			t.Fatal(err)
		}
	}
	read := func(what string) {
		t.Helper()
		if n := rs.opens.Load(); n == opened {
			t.Fatalf("%s: the recording was not read again", what)
		} else {
			opened = n
		}
	}
	upload() // the same recording, committed again
	if n := rs.opens.Load(); n != opened {
		t.Fatalf("an unchanged recording was opened %d more times, want none", n-opened)
	}
	// Equal length, other bytes: a new revision, which a length would not tell from the one judged.
	saveOutputCast(t, rs, f.run.ID, strings.Replace(other, "other bytes", "OTHER BYTES", 1))
	upload()
	read("an equal-length recording of other bytes")
	upload()
	if n := rs.opens.Load(); n != opened {
		t.Fatalf("the second recording was opened %d more times, want none", n-opened)
	}
	saveOutputCast(t, rs, f.run.ID, other+`[1,"o","and a line more\n"]`+"\n")
	upload() // a longer recording is a new question
	read("a recording that grew")
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout || r.Source != "stdout" {
		t.Fatalf("row = %q from %s, want the stdout as it was", r.Output, r.Source)
	}
}

// A recording that is not a cast at all, as the plain log a recorder without asciinema uploads is not, is judged as one
// that cannot fill the row is: it is not opened again while it keeps its revision, and it is read again once it is saved
// again. A cast saved later that continues the row still fills it.
func TestRecordingOutput_APlainLogRecordingIsNotDecodedAgain(t *testing.T) {
	const plain = cutStdout + "a plain log, not a cast\n"
	f, rs := newCutStdoutFixture(t, plain)
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	opened := rs.opens.Load()
	if opened == 0 {
		t.Fatal("the run's end did not read the recording")
	}
	upload := func() {
		t.Helper()
		if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 { // repeated recovery triggers on one revision
		upload()
	}
	if n := rs.opens.Load(); n != opened {
		t.Fatalf("an unchanged plain log was opened %d more times, want none", n-opened)
	}
	saveOutputCast(t, rs, f.run.ID, strings.Replace(plain, "plain", "PLAIN", 1))
	upload()
	if n := rs.opens.Load(); n == opened {
		t.Fatal("a plain log saved again with other bytes was not read again")
	}
	const answered = partsHeader + `[0,"o","before the agent\n"]` + "\n" + `[1,"o","the answer\n"]` + "\n"
	saveOutputCast(t, rs, f.run.ID, answered)
	upload()
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout+"the answer\n" || r.Source != recordingOutputSource {
		t.Fatalf("row = %q from %s, want the cast that continues the stdout", r.Output, r.Source)
	}
}

// A read that fails inside an event leaves the bytes unjudged: the recovery stays pending as unavailable, and its retry
// at the same revision reads the recording again and fills the row. A verdict made on the cut-short event would have
// kept the retry from reading at all.
func TestRecordingOutput_ATransientErrorInsideAnEventIsRetriedAtTheSameRevision(t *testing.T) {
	const answered = partsHeader + `[0,"o","before the agent\n"]` + "\n" + `[1,"o","the answer\n"]` + "\n"
	f, rs := newCutStdoutFixture(t, answered)
	var cut atomic.Bool
	rs.open = func(ctx context.Context, key string) (io.ReadCloser, error) {
		if key == recording.CastKey(f.run.ID.String(), "") && cut.CompareAndSwap(false, true) {
			head := answered[:len(answered)-12] // the second event, cut short by the read's error
			return io.NopCloser(io.MultiReader(strings.NewReader(head), iotest.ErrReader(errors.New("connection reset by peer")))), nil
		}
		return rs.Store.OpenCast(ctx, key)
	}
	rev, err := rs.JoinedRevision(t.Context(), f.run.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if !cut.Load() {
		t.Fatal("the run's end did not read the recording")
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout || r.Source != "stdout" {
		t.Fatalf("row after the cut read = %q from %s, want the stdout as it was", r.Output, r.Source)
	}
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	pending := p.requested > p.completed
	p.claimedAt = time.Now().Add(-2 * runOutputPendingStale)
	f.mem.recording[f.run.ID] = p
	f.mem.mu.Unlock()
	if !pending {
		t.Fatal("a read error inside an event settled the recovery, want it pending")
	}
	if again, err := rs.JoinedRevision(t.Context(), f.run.ID.String()); err != nil || again != rev {
		t.Fatalf("the recording's revision moved (%v), want the retry at the same one", err)
	}
	if err := f.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout+"the answer\n" || r.Source != recordingOutputSource {
		t.Fatalf("row after the retry = %q from %s, want the recording's", r.Output, r.Source)
	}
}

// What one server learned of a recording is its own: another server, with the same run and the same row, asks again.
// The set is bounded, and a full one keeps the newest verdict.
func TestNoFillVerdicts_AreOneServersAndBounded(t *testing.T) {
	a, b := &Server{}, &Server{}
	id, at := uuid.New(), time.Now()
	a.noFill.remember(id, at, "rev-1")
	if !a.noFill.holds(id, at, "rev-1") || b.noFill.holds(id, at, "rev-1") {
		t.Fatal("a verdict is held by the server that made it and by no other")
	}
	if a.noFill.holds(id, at, "rev-2") || a.noFill.holds(id, at.Add(time.Second), "rev-1") {
		t.Fatal("a verdict outlived the revision or the row it was made for")
	}
	// A verdict expires, so a transaction id that recurs after a wraparound misleads it for a bounded time.
	oldClock := noFillClock
	t.Cleanup(func() { noFillClock = oldClock })
	made := time.Now()
	noFillClock = func() time.Time { return made }
	exp := uuid.New()
	a.noFill.remember(exp, at, "rev-1")
	noFillClock = func() time.Time { return made.Add(noFillVerdictTTL - time.Second) }
	if !a.noFill.holds(exp, at, "rev-1") {
		t.Fatal("a verdict expired before its time")
	}
	noFillClock = func() time.Time { return made.Add(noFillVerdictTTL) }
	if a.noFill.holds(exp, at, "rev-1") {
		t.Fatal("a verdict outlived noFillVerdictTTL")
	}
	noFillClock = oldClock
	for range 2 * maxNoFillVerdicts {
		a.noFill.remember(uuid.New(), at, "rev")
	}
	last := uuid.New()
	a.noFill.remember(last, at, "rev")
	if n := len(a.noFill.m); n > maxNoFillVerdicts || !a.noFill.holds(last, at, "rev") {
		t.Fatalf("%d verdicts held, want at most %d with the newest among them", n, maxNoFillVerdicts)
	}
}

// The retry is made durable on the persistence's own budget, and only the recording read has the short one: a store
// that is slow to take the write, and a recording that is slow to read, still leave the work queued for the sweep.
func TestRecordingOutput_AFinishTimeFillQueuesOnTheOuterBudget(t *testing.T) {
	f, rs := newCutStdoutFixture(t, partsHeader+`[0,"o","before the agent\n"]`+"\n")
	f.srv.runOutputFinishFillWaitOverride = 100 * time.Millisecond
	f.mem.queueDelay = 400 * time.Millisecond // four times the read's budget
	rs.open = func(ctx context.Context, _ string) (io.ReadCloser, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	f.mem.mu.Unlock()
	if p.requested == 0 || p.requested == p.completed {
		t.Fatalf("recording work = %+v, want it queued and still pending", p)
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout || r.Source != "stdout" {
		t.Fatalf("row = %q from %s, want the stdout as it was", r.Output, r.Source)
	}
}

// A recording whose revision is slow to learn is under the same deadline as its content: the finish-time fill gives up
// at its budget without opening the recording, and leaves the work queued for the sweep.
func TestRecordingOutput_ASlowRevisionIsUnderTheRecordingDeadline(t *testing.T) {
	f, rs := newCutStdoutFixture(t, partsHeader+`[0,"o","before the agent\n"]`+"\n")
	f.srv.runOutputFinishFillWaitOverride = 100 * time.Millisecond
	rs.revision = func(ctx context.Context, _ string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	start := time.Now()
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a slow revision held the run's end for %v", took)
	}
	if n := rs.opens.Load(); n != 0 {
		t.Fatalf("the recording was opened %d times after its revision ran out of time", n)
	}
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	f.mem.mu.Unlock()
	if p.requested == 0 || p.requested == p.completed {
		t.Fatalf("recording work = %+v, want it queued and still pending", p)
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout || r.Source != "stdout" {
		t.Fatalf("row = %q from %s, want the stdout as it was", r.Output, r.Source)
	}
}

// The recording read that follows the run's end, which teardown waits for, runs on a short budget; the same read from an
// upload keeps the full one.
func TestRecordingOutput_TheFinishTimeFillHasAShortBudget(t *testing.T) {
	const answered = partsHeader + `[0,"o","before the agent\n"]` + "\n" + `[880.3,"o","the answer\n"]` + "\n"
	f, rs := newCutStdoutFixture(t, partsHeader+`[0,"o","other bytes\n"]`+"\n")
	var left []time.Duration
	var mu sync.Mutex
	rs.open = func(ctx context.Context, key string) (io.ReadCloser, error) {
		if dl, ok := ctx.Deadline(); ok && key == f.run.ID.String() {
			mu.Lock()
			left = append(left, time.Until(dl))
			mu.Unlock()
		}
		return rs.Store.OpenCast(ctx, key)
	}
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	saveOutputCast(t, rs, f.run.ID, answered)
	if err := f.srv.uploadedRecordingOutput(t.Context(), f.run.ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(left) < 2 || left[0] > runOutputFinishFillWait || left[len(left)-1] <= runOutputFinishFillWait {
		t.Fatalf("time left to read at the run's end and at an upload = %v, want the first within %v and the second beyond it", left, runOutputFinishFillWait)
	}
}

// stuckCorpus is a shared masking corpus that, once stuck is set, never answers a freshness read: Fresh returns only
// when the caller's context ends. Its other methods do nothing.
type stuckCorpus struct{ stuck atomic.Bool }

func (*stuckCorpus) PutRun(uuid.UUID, []byte) error                  { return nil }
func (*stuckCorpus) GlobalGeneration(context.Context) (int64, error) { return 0, nil }
func (*stuckCorpus) EvictGlobal(string, string, time.Time) error     { return nil }
func (*stuckCorpus) RetireOwnerGlobals(context.Context, string, time.Time) error {
	return nil
}
func (*stuckCorpus) SweepGlobals(context.Context, time.Time) (int, error) { return 0, nil }
func (*stuckCorpus) PersistedRuns(context.Context) ([]uuid.UUID, error)   { return nil, nil }
func (*stuckCorpus) PurgeRuns(context.Context, []uuid.UUID) error         { return nil }
func (*stuckCorpus) EraseOwner(context.Context, string) (int, error)      { return 0, nil }
func (*stuckCorpus) PutGlobal(int64, string, string, []secretmask.GlobalPut, bool, time.Time) error {
	return nil
}

func (c *stuckCorpus) Fresh(ctx context.Context, _ time.Time) error {
	if !c.stuck.Load() {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// A shared masking corpus that does not answer is read under the recording read's deadline, chunk by chunk: the
// finish-time fill gives up at its budget, not at the corpus's own 5 second bound, keeps none of the recording's bytes,
// and leaves the work pending as a read over its budget, not settled as uncovered data.
func TestRecordingOutput_AStuckCorpusIsUnderTheRecordingDeadline(t *testing.T) {
	corpus := &stuckCorpus{}
	reg := secretmask.NewRegistry()
	reg.SetBackend(corpus)
	f, _ := newCutStdoutFixture(t, partsHeader+`[0,"o","before the agent\n"]`+"\n"+`[1,"o","the answer\n"]`+"\n",
		func(c *Config) { c.MaskRegistry = reg })
	if open, _ := f.srv.tailFor(f.run.ID).awaitDrainsState(t.Context(), 5*time.Second); open {
		t.Fatal("the captured stdout's drain did not end")
	}
	f.srv.runOutputFinishFillWaitOverride = 100 * time.Millisecond
	corpus.stuck.Store(true)
	start := time.Now()
	f.srv.FinishRunOutput(t.Context(), f.run.ID)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a corpus that does not answer held the run's end for %v", took)
	}
	f.mem.mu.Lock()
	p := f.mem.recording[f.run.ID]
	f.mem.mu.Unlock()
	if p.requested == 0 || p.requested == p.completed {
		t.Fatalf("recording work = %+v, want it queued and still pending", p)
	}
	if r, _ := f.mem.row(f.run.ID); string(r.Output) != cutStdout || r.Source != "stdout" {
		t.Fatalf("row = %q from %s, want the stdout as it was", r.Output, r.Source)
	}
}
