// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The run-output finalisation contract (out-o2). Every path that ends a run
// goes through it, so a run's captured output is persisted once, masked, after
// the last bytes arrived, and never silently lost to a crash.
//
// It has two halves, both idempotent per run:
//
//   - prepareRunOutput, before teardown: a process that finalises a run it holds
//     no tail for recovers the output from the substrate, when its masking
//     manifest covers the run and the substrate can give it back, and otherwise
//     writes a capture_gap row (run_output_recover.go).
//   - finishRunOutput, once the process has exited or the sandbox is gone: the
//     drain barrier, the holdback flush, the fence and the persist.
//
// Entry points (each wired where the run ends): finalizeRunTail (the watcher's
// win, the boot reconciler, the lease end, the site-config probe reclaim), the
// watcher's CAS-loss returns, the kill, the idle stop (lifecycleStopper, through
// FinishRunOutput), and failAndRevoke. A watcher that finds its run kept does
// NOT finish: a kept run can be revived with its agent started again on the
// same run id, so the tail stays open until the run is terminal.

const (
	// runOutputDrainWait bounds how long finishRunOutput waits for the drivers'
	// copies into the tail to end after the process has exited.
	runOutputDrainWait = 5 * time.Second
	// runOutputSyncAttempts is how many times the final write is tried inline,
	// with backoff, before it is handed to a tracked retry loop.
	runOutputSyncAttempts = 3
	// runOutputRetryBase and runOutputRetryMax cap the backoff of those retries.
	runOutputRetryBase = 200 * time.Millisecond
	runOutputRetryMax  = 30 * time.Second
	// runOutputPendingStale is how long a pending row of a terminal run may sit
	// before the retention sweeper resolves it to a capture_gap row.
	runOutputPendingStale = 5 * time.Minute

	maskScopeRun = "run"
)

// outputCapture is the part of a liveMaskWriter that only a run's output tail
// uses. sealed: the capture is final, so a later write is accepted and dropped,
// never forwarded (the driver contract forbids failing it). dropped: a chunk was
// lost, to the seal or to the masking guard. uncovered: the guard turned false at
// some point, sticky, so the capture says it was not masked against the run's
// complete manifest throughout. onLate, when set, is called once, outside the
// writer's lock, for the first byte dropped after the seal. Guarded by the
// writer's mutex.
type outputCapture struct {
	sealed, dropped, uncovered bool
	lateSeen                   bool
	onLate                     func()
}

// dropSealed is the write path's first question: after the seal the chunk is
// dropped, and late is the one-time notice to call once the lock is released.
func (c *outputCapture) dropSealed() (late func(), sealed bool) {
	if !c.sealed {
		return nil, false
	}
	c.dropped = true
	if !c.lateSeen {
		c.lateSeen = true
		late = c.onLate
	}
	return late, true
}

// tailWriter is what the runner receives as SandboxSpec.ExecOutput: the masking
// writer's pipe, plus runner.OutputDrainer so the drivers report the start and
// end of each copy into it and the finisher can wait for the last bytes.
//
// cast, when set (attachAgentCast), is a macOS VM task run's agent output recording: every byte the tail
// takes, the gap marker included, is masked into it too, and it is saved when the copy ends. It is set
// before the writer is handed to a runner, and never changed after.
type tailWriter struct {
	t    *execOutputTail
	cast *agentCast
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.t.arrived.Store(w.t.ring.now().UnixNano())
	n, err := w.t.in.Write(p)
	if w.cast != nil {
		w.cast.write(p)
	}
	return n, err
}

func (w *tailWriter) BeginDrain() { w.t.beginDrain() }

// OutputGap (runner.OutputGapMarker): a recovered copy starts after skipped bytes the runner had
// already discarded. The row says so where they would have been and is marked incomplete.
func (w *tailWriter) OutputGap(skipped int64) {
	if w.cast != nil {
		w.cast.gapBytes.Store(skipped)
	}
	w.t.mw.mu.Lock()
	w.t.mw.capture.dropped = true
	w.t.mw.mu.Unlock()
	_, _ = w.Write([]byte(outputGapMarker(skipped)))
}

// outputGapMarker is the line a recovered row carries in place of the bytes a runner discarded.
func outputGapMarker(skipped int64) string {
	return fmt.Sprintf("[Wardyn: the first %d bytes of this run's output are missing. The runner had already discarded them when this server picked the run up.]\n", skipped)
}

// EndDrain must not block (runner.OutputDrainer), and the drain may end only
// once the copy's bytes are through the masker, or the finisher would seal ahead
// of them: the end waits for that on its own goroutine. The agent output cast is
// sealed before the drain ends and settled after, so its store wait never holds
// the finisher; its obligation, stored at dispatch, outlives a process that dies
// in between (sweepAgentCasts). A copy that ends in an error ends the cast's
// read the same way (agentCast.endRead): nothing copied keeps the obligation for
// the sweep, and a partial copy is saved cut, as the output row is incomplete.
func (w *tailWriter) EndDrain(err error) {
	if err != nil && w.cast != nil {
		w.cast.endRead("", err)
	}
	go func() {
		w.t.in.flush()
		var end func() error
		if w.cast != nil {
			end = w.cast.seal()
		}
		w.t.endDrain(err)
		if end != nil {
			_ = end() // logged where it failed; the obligation stays for the sweep
		}
	}()
}

// flushIn waits until every byte a driver has written so far is in the ring.
func (e *execOutputTail) flushIn() {
	if e.in != nil {
		e.in.flush()
	}
}

func (e *execOutputTail) beginDrain() {
	e.dmu.Lock()
	e.drains++
	e.wakeDrainLocked()
	e.dmu.Unlock()
}

func (e *execOutputTail) endDrain(err error) {
	e.dmu.Lock()
	if e.drains > 0 {
		e.drains--
	}
	if err != nil {
		e.drainErr = true
	}
	e.wakeDrainLocked()
	e.dmu.Unlock()
}

func (e *execOutputTail) wakeDrainLocked() {
	close(e.drainWake)
	e.drainWake = make(chan struct{})
}

// awaitDrains waits until every copy into the tail has ended, up to wait. It
// reports whether they all did, and none ended in an error.
func (e *execOutputTail) awaitDrains(ctx context.Context, wait time.Duration) bool {
	open, failed := e.awaitDrainsState(ctx, wait)
	return !open && !failed
}

// awaitDrainsState is awaitDrains with its two causes apart, read together: a copy still open when the wait ended,
// and a copy that ended in an error, however long before.
func (e *execOutputTail) awaitDrainsState(ctx context.Context, wait time.Duration) (open, failed bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		e.dmu.Lock()
		n, wake, bad := e.drains, e.drainWake, e.drainErr
		e.dmu.Unlock()
		if n == 0 {
			return false, bad
		}
		select {
		case <-wake:
		case <-timer.C:
			return true, bad
		case <-ctx.Done():
			return true, bad
		}
	}
}

// seal ends the capture: it flushes the masker's holdback into the ring (unless
// the run is uncovered, when the held bytes cannot be vouched for and are
// dropped), then fences the writer so a later byte is dropped, not kept. clean
// is the drain verdict: it is published with the finished flag in one critical
// section, so a read never sees a final capture without its incomplete verdict.
// It returns what the row holds.
func (e *execOutputTail) seal(uncoveredNow, clean bool) (out []byte, truncated, dropped, uncovered bool) {
	e.flushIn() // a write accepted before a clean barrier is in the row
	e.mw.mu.Lock()
	defer e.mw.mu.Unlock()
	if uncoveredNow {
		e.mw.capture.uncovered, e.mw.capture.dropped = true, e.mw.capture.dropped || len(e.mw.tail) > 0
	} else if held := releasedHoldback(e.mw.tail); len(held) > 0 {
		_, _ = e.sink.Write(held)
	}
	if e.sink.q != nil {
		e.sink.q.stop() // sealed: the final row replaces the chunks
	}
	e.mw.tail = nil
	e.mw.capture.sealed = true
	e.fmu.Lock()
	e.incomplete = !clean || e.mw.capture.dropped
	e.finished = true
	e.fmu.Unlock()
	return append([]byte{}, e.ring.buf...), e.ring.truncated, e.mw.capture.dropped, e.mw.capture.uncovered
}

// liveMaskScope is the mask_scope a capture carries: "" when this deployment
// keeps no masking manifests (nothing was proven either way), "run" when the
// writer held the run's complete manifest throughout, else "globals_only".
func (s *Server) liveMaskScope(uncovered bool) string {
	switch {
	case s.cfg.MaskManifests == nil:
		return ""
	case uncovered:
		return maskScopeGlobalsOnly
	}
	return maskScopeRun
}

func (s *Server) tailFor(runID uuid.UUID) *execOutputTail {
	s.execOutputs.mu.Lock()
	defer s.execOutputs.mu.Unlock()
	return s.execOutputs.m[runID]
}

// tailForRead is tailFor for a read of its bytes: the memory TTL is applied first, as readExecOutput applies it.
func (s *Server) tailForRead(runID uuid.UUID) *execOutputTail {
	s.execOutputs.mu.Lock()
	defer s.execOutputs.mu.Unlock()
	s.pruneExecOutputsLocked()
	return s.execOutputs.m[runID]
}

func (s *Server) outputDrainWait() time.Duration {
	if s.runOutputDrainWaitOverride > 0 {
		return s.runOutputDrainWaitOverride
	}
	return runOutputDrainWait
}

func (s *Server) outputRetryBase() time.Duration {
	if s.runOutputRetryBaseOverride > 0 {
		return s.runOutputRetryBaseOverride
	}
	return runOutputRetryBase
}

// FinishRunOutput is both halves of the contract, for a caller outside this
// package (cmd/wardynd's idle stop) that has already stopped the sandbox.
func (s *Server) FinishRunOutput(ctx context.Context, runID uuid.UUID) {
	s.prepareRunOutput(ctx, runID, false)
	s.finishRunOutput(ctx, runID)
}

// finishRunOutputDetached runs the contract on a tracked goroutine, so the
// caller (the kill) never waits for the drain barrier or the write. seenRef is
// the sandbox ref the kill saw: the kill clears the stored ref while this runs,
// and the contract decides from the run as the kill found it, so a killed run's
// capture-gap row never depends on which of the two lands first.
func (s *Server) finishRunOutputDetached(ctx context.Context, runID uuid.UUID, seenRef string) {
	ctx = context.WithoutCancel(ctx)
	s.goBackground(func() {
		ctx, cancel := context.WithTimeout(ctx, killCascadeTimeout)
		defer cancel()
		s.prepareRunOutputSeen(ctx, runID, false, seenRef)
		s.finishRunOutput(ctx, runID)
	})
}

// prepareRunOutput is the half before teardown. A process that holds no tail
// for a run that owes one recovers the output from the substrate when that is
// possible and safe, and otherwise writes the capture_gap row (run_output_recover.go):
// boot adoption, the reconciler, and the sweeper reach this on a restart or on
// another replica, where the bytes are not here. A run that is unrecordable or
// kept off the books, or on a runner that cannot capture output, owes nothing. graceful is true only when Wardyn is stopping
// a live sandbox into STOPPED (the idle and max-age stops and the lease end): an
// interactive run then keeps a snapshot of its pane (run_output_snapshot.go). Any
// other interactive run keeps nothing here.
func (s *Server) prepareRunOutput(ctx context.Context, runID uuid.UUID, graceful bool) {
	s.prepareRunOutputSeen(ctx, runID, graceful, "")
}

// prepareRunOutputSeen is prepareRunOutput for a caller that saw the run's sandbox ref before clearing it (the
// kill): an empty stored ref is read as seenRef, so the outcome does not depend on whether the clear landed
// before this read.
func (s *Server) prepareRunOutputSeen(ctx context.Context, runID uuid.UUID, graceful bool, seenRef string) {
	st := s.runOutputStore()
	if st == nil || s.cfg.ExecOutputTailOff || s.cfg.Store == nil {
		return
	}
	hasTail := s.tailFor(runID) != nil
	if hasTail && !graceful {
		return
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		return
	}
	if run.SandboxRef == "" {
		run.SandboxRef = seenRef
	}
	switch {
	case run.Interactive:
		if graceful {
			s.snapshotRunPane(ctx, st, run)
		}
	case runIsUnrecordable(run), hasTail:
	case s.recordingOutputEnabled(ctx, run):
		// Logged inside; a failure leaves the work durable for the sweep.
		_ = s.finalizeRecordingOutput(ctx, st, run)
	case s.execOutputUncaptured(ctx, run):
	default:
		s.recoverRunOutput(ctx, st, run, "no_tail")
	}
}

// writeGapRow resolves runID's pending row (or writes the row) as a capture
// gap with no bytes, never over a final row, and audits it. Chunks a gone
// replica left are written into the row instead, in the same store
// transaction (store.RunOutputStore.SaveGapRunOutput). A failed write keeps a
// pending row (made here when there was none) and the chunks, for the
// stale-pending sweep to try again.
func (s *Server) writeGapRow(ctx context.Context, st store.RunOutputStore, runID uuid.UUID, reason string) {
	s.writeSourceGapRow(ctx, st, runID, reason, "stdout")
}

// writeSourceGapRow is writeGapRow for a gap that source left: a recovery from the recording settles as a
// recording gap, so a read answers it as the run's other recording gaps are answered.
func (s *Server) writeSourceGapRow(ctx context.Context, st store.RunOutputStore, runID uuid.UUID, reason, source string) {
	s.writeGapRowFor(ctx, st, runID, reason, source, false)
}

// writeGapRowFor is writeSourceGapRow for a tail's own finaliser: own says the seal reported the tail's own recovered
// chunks covered, so they may become the row.
func (s *Server) writeGapRowFor(ctx context.Context, st store.RunOutputStore, runID uuid.UUID, reason, source string, own bool) {
	mine := "" // a recovery's chunks become a row only through its own covered seal
	if own {
		mine = s.replicaName() // this tail's covered seal vouches for its own chunks, never another recovery's
	}
	res, err := st.SaveGapRunOutput(ctx, runID, source, mine, s.liveMaskScope(false), s.cfg.RunOutputTailBytes)
	switch {
	case errors.Is(err, store.ErrRunOutputErased):
		s.fenceRunOutput(runID)
	case err != nil:
		slog.WarnContext(ctx, "wardynd: could not write a run's capture-gap row",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		// Any chunks stay: a pending row (made here when there was none) has the sweep try again.
		switch err := st.InsertPendingRunOutput(ctx, runID); {
		case errors.Is(err, store.ErrRunOutputErased):
			s.fenceRunOutput(runID)
		case err != nil:
			slog.WarnContext(ctx, "wardynd: could not keep a run's output pending after a failed gap write",
				slog.String("run_id", runID.String()), slog.Any("err", err))
		}
	case res == store.GapRowFromChunks:
		s.auditOutputFinalize(ctx, runID, map[string]any{"capture_gap": true, "incomplete": true, "reason": reason, "from_chunks": true})
	case res == store.GapRowEmpty:
		s.auditOutputFinalize(ctx, runID, map[string]any{"capture_gap": true, "reason": reason})
	}
}

// finishRunOutput is the half after the process has exited or the sandbox is
// gone. The first caller does the work; a later one waits for it (bounded by
// ctx) and returns. A tail the process does not hold, or one already
// committed and released, is a no-op.
func (s *Server) finishRunOutput(ctx context.Context, runID uuid.UUID) {
	e := s.tailFor(runID)
	if e == nil {
		return
	}
	e.fmu.Lock()
	if e.started {
		done := e.done
		e.fmu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return
	}
	e.started = true
	e.fmu.Unlock()
	defer close(e.done)

	st := s.runOutputStore()
	if st != nil {
		// The terminal-time claim: the sweeper must not read the old dispatch-time
		// one as an abandoned capture while this process is finishing it.
		if err := st.RefreshRunOutputClaim(ctx, runID); errors.Is(err, store.ErrRunOutputErased) {
			s.fenceRunOutput(runID)
			return
		}
	}
	open, failed := e.awaitDrainsState(ctx, s.outputDrainWait())
	clean := !open && !failed
	uncoveredNow := s.cfg.MaskManifests != nil && !s.maskCovered(ctx, runID)
	out, truncated, dropped, uncovered := e.seal(uncoveredNow, clean)
	e.fmu.Lock()
	fenced, gap := e.fenced, e.gapReason
	if gap == "" && e.recovered && uncovered {
		gap = "mask_uncovered" // a recovery never persists a row masked by the globals alone
	}
	e.fmu.Unlock()
	if fenced {
		return
	}
	if gap != "" {
		s.releaseRunOutput(runID, e)
		own := e.mirrored() && !uncovered // the seal's verdict on this tail's own chunks
		if st != nil {
			s.writeGapRowFor(ctx, st, runID, gap, "stdout", own)
		}
		return
	}
	reasons := map[string]any{}
	if open {
		reasons["drain"] = true
	}
	if failed {
		reasons["copy_error"] = true
	}
	if dropped {
		reasons["dropped"] = true
	}
	incomplete := !clean || dropped
	if st == nil {
		if incomplete {
			reasons["incomplete"] = true
			s.auditOutputFinalize(ctx, runID, reasons)
		}
		return
	}
	row := store.RunOutput{
		RunID: runID, Output: out, Truncated: truncated, Incomplete: incomplete,
		Source: "stdout", MaskScope: s.liveMaskScope(uncovered),
	}
	// The ring only drops its front, so out is the consecutive suffix [total-len(out), total) of this capture.
	// The store keeps the pair only while e.gen is still the run's current generation.
	if e.gen > 0 {
		e.mw.mu.Lock()
		total := e.ring.total
		e.mw.mu.Unlock()
		row.CaptureGen, row.TotalBytes = &e.gen, &total
	}
	s.persistFinalOutput(ctx, e, st, row, reasons)
}

type persistOutcome int

const (
	persistFailed persistOutcome = iota
	persistDone
	persistKept // the run's row was already final, so this write stored nothing and reports nothing
	persistStop // erased or fenced: nothing more to write, ever
)

// persistFinalOutput writes the final row: a few attempts inline with capped
// backoff, then a tracked retry loop for as long as the process lives. The
// bytes stay in memory meanwhile (bounded by the tail size per run), and each
// failed attempt refreshes the pending row's claim so the sweeper leaves it.
func (s *Server) persistFinalOutput(ctx context.Context, e *execOutputTail, st store.RunOutputStore, row store.RunOutput, reasons map[string]any) {
	backoff := s.outputRetryBase()
	for attempt := 1; attempt <= runOutputSyncAttempts; attempt++ {
		switch s.tryPersistOutput(ctx, e, st, &row) {
		case persistDone:
			if row.Incomplete {
				reasons["incomplete"] = true
				s.auditOutputFinalize(ctx, row.RunID, reasons)
				s.fillStdoutFromRecording(ctx, st, row)
			}
			return
		case persistKept, persistStop:
			return
		}
		if attempt < runOutputSyncAttempts {
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, runOutputRetryMax)
		}
	}
	reasons["persist_failing"] = true
	s.auditOutputFinalize(ctx, row.RunID, reasons)
	s.goBackground(func() { s.retryPersistOutput(e, st, row, backoff) })
}

// retryPersistOutput is the loop behind persistFinalOutput's inline attempts: it
// stops on success, on a tombstone, or when the daemon shuts down (the pending
// row then remains, and the sweeper resolves it to a capture gap).
func (s *Server) retryPersistOutput(e *execOutputTail, st store.RunOutputStore, row store.RunOutput, backoff time.Duration) {
	base := s.cfg.BaseCtx
	for {
		select {
		case <-base.Done():
			return
		case <-time.After(backoff):
		}
		switch s.tryPersistOutput(base, e, st, &row) {
		case persistDone:
			if row.Incomplete {
				s.fillStdoutFromRecording(base, st, row)
			}
			return
		case persistKept, persistStop:
			return
		}
		backoff = min(backoff*2, runOutputRetryMax)
	}
}

// tryPersistOutput is one write of the final row. A byte dropped since the seal
// is folded into the row's incomplete flag first; one dropped after the commit
// is the late-write path's (lateRunOutput).
func (s *Server) tryPersistOutput(ctx context.Context, e *execOutputTail, st store.RunOutputStore, row *store.RunOutput) persistOutcome {
	e.fmu.Lock()
	if e.fenced {
		e.fmu.Unlock()
		return persistStop
	}
	if e.late {
		row.Incomplete = true
	}
	wrote := row.Incomplete
	e.fmu.Unlock()
	wctx, rep := store.WithReplacedIncomplete(ctx)
	stored, err := st.SaveFinalRunOutput(wctx, *row)
	switch {
	case err == nil:
		e.fmu.Lock()
		e.committed, e.revision = true, rep.CapturedAt
		lateSince := stored && e.late && !wrote
		e.fmu.Unlock()
		s.releaseRunOutput(row.RunID, e)
		if as := s.repairAudits(); rep.Replaced && as != nil {
			s.deliverRepairAudit(ctx, as, rep.Owed) // owed since the commit: a sweep sends what this does not
		}
		if lateSince {
			// Owed whatever becomes of ctx, which may be a request's that is ending: the daemon's retries settle it.
			id, rev := row.RunID, rep.CapturedAt
			s.goBackground(func() { s.markLateIncompleteOwed(id, rev) })
		}
		if !stored {
			return persistKept
		}
		return persistDone
	case errors.Is(err, store.ErrRunOutputErased):
		s.fenceRunOutput(row.RunID)
		return persistStop
	}
	slog.WarnContext(ctx, "wardynd: could not write a run's final output row, will retry",
		slog.String("run_id", row.RunID.String()), slog.Any("err", err))
	if rerr := st.RefreshRunOutputClaim(ctx, row.RunID); errors.Is(rerr, store.ErrRunOutputErased) {
		s.fenceRunOutput(row.RunID)
		return persistStop
	}
	return persistFailed
}

// releaseRunOutput drops the memory copy once the row is committed: out of the
// map, and its buffer freed even though the driver still holds the writer until
// the sandbox goes.
func (s *Server) releaseRunOutput(runID uuid.UUID, e *execOutputTail) {
	s.execOutputs.mu.Lock()
	if s.execOutputs.m[runID] == e {
		delete(s.execOutputs.m, runID)
	}
	s.execOutputs.mu.Unlock()
	e.mw.mu.Lock()
	e.ring.buf, e.mw.tail = nil, nil
	e.mw.mu.Unlock()
}

// fenceRunOutput zeroes and drops this process's tail for runID and marks its
// finaliser fenced: the run's output was erased, so nothing may persist or
// serve it. Idempotent; called on any tombstone hit.
func (s *Server) fenceRunOutput(runID uuid.UUID) {
	s.execOutputs.mu.Lock()
	e := s.execOutputs.m[runID]
	delete(s.execOutputs.m, runID)
	s.execOutputs.mu.Unlock()
	if e == nil {
		return
	}
	e.fmu.Lock()
	e.fenced = true
	e.fmu.Unlock()
	// The chunk queue holds masked bytes of its own, retried while the database is down: stop it
	// before the ring is zeroed, or the erased bytes outlive the erasure until a write reaches the tombstone.
	e.dropChunks()
	e.mw.mu.Lock()
	clear(e.ring.buf[:cap(e.ring.buf)])
	clear(e.mw.tail)
	e.ring.buf, e.mw.tail, e.mw.capture.sealed = nil, nil, true
	e.mw.mu.Unlock()
}

// EraseRunOutputs erases runIDs' output for good: a tombstone and the deletion
// in one transaction (nothing at all if it fails), then this process's tails
// are zeroed and their finalisers fenced. Every other replica converges on its
// next touch, because every write and read checks the tombstone in its own
// transaction. ar-l1.4 calls it from erasure.Orchestrate.
func (s *Server) EraseRunOutputs(ctx context.Context, runIDs []uuid.UUID) error {
	if st, _ := s.cfg.Store.(store.RunOutputStore); st != nil {
		if err := st.EraseRunOutputs(ctx, runIDs); err != nil {
			return err
		}
	}
	for _, id := range runIDs {
		s.fenceRunOutput(id)
	}
	return nil
}

// lateRunOutput is the writer's notice that a byte arrived after the seal. Before
// the row commits, the persister folds it into the row; after, the row is
// marked incomplete and audited, on a tracked goroutine so the driver's Write
// never blocks on Postgres.
func (s *Server) lateRunOutput(runID uuid.UUID, e *execOutputTail) {
	e.fmu.Lock()
	committed, fenced, rev := e.committed, e.fenced, e.revision
	if !committed && !fenced {
		e.late = true
	}
	e.fmu.Unlock()
	if !committed || fenced {
		return
	}
	s.goBackground(func() { s.markLateIncompleteOwed(runID, rev) })
}

// lateMarkAttemptWait bounds one try of the incomplete mark a committed row owes.
const lateMarkAttemptWait = 10 * time.Second

// markLateIncompleteOwed settles the incomplete mark a committed row owes for a byte dropped after its
// commit. Each try runs on the daemon's context, bounded by lateMarkAttemptWait, with the final write's
// backoff (outputRetryBase doubling to runOutputRetryMax) between tries, until the mark lands or the output is erased: one failed write must not leave a
// capture that lost bytes labelled complete, and nothing else re-reads a committed row for this. Only the
// daemon's shutdown ends it early. rev is the committed row's captured_at: only that row takes the mark. Run it on a
// tracked goroutine.
func (s *Server) markLateIncompleteOwed(runID uuid.UUID, rev time.Time) {
	base := s.cfg.BaseCtx
	for backoff := s.outputRetryBase(); ; backoff = min(backoff*2, runOutputRetryMax) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(base), lateMarkAttemptWait)
		settled := s.markLateIncomplete(ctx, runID, rev)
		cancel()
		if settled {
			return
		}
		select {
		case <-base.Done():
			return
		case <-time.After(backoff):
		}
	}
}

// markLateIncomplete flips the committed row written at rev to incomplete and audits it. It reports whether the
// mark is settled: written, no row of that revision to mark (a later capture replaced it, and its own bytes are
// whole), no store, or the output erased (the tail is fenced). false is a failed write, which
// markLateIncompleteOwed tries again.
func (s *Server) markLateIncomplete(ctx context.Context, runID uuid.UUID, rev time.Time) bool {
	st := s.runOutputStore()
	if st == nil {
		return true
	}
	marked, err := st.MarkRunOutputIncomplete(ctx, runID, rev)
	switch {
	case errors.Is(err, store.ErrRunOutputErased):
		s.fenceRunOutput(runID)
	case err != nil:
		slog.WarnContext(ctx, "wardynd: could not mark a run's output row incomplete",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	case marked:
		s.auditOutputFinalize(ctx, runID, map[string]any{"incomplete": true, "late_write": true})
	default:
		slog.DebugContext(ctx, "wardynd: a late incomplete mark found its capture's row replaced, dropped",
			slog.String("run_id", runID.String()))
	}
	return true
}

// auditOutputFinalize records a capture that was not clean, or a complete one that replaced an incomplete
// row (outcome success): its flags, never its content.
func (s *Server) auditOutputFinalize(ctx context.Context, runID uuid.UUID, data map[string]any) {
	data = withFinalizeStep(data)
	outcome := "failure"
	if data["replaced_incomplete"] == true {
		outcome = "success" // a repair: the stored row is now the complete one
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.output.finalize",
		runID.String(), outcome, mustJSON(data)))
}

// finalizeSteps is the capture step and plain reason behind each flag of a run.output.finalize row,
// in the order the flags are tried. A flag that carries its own reason (capture_gap) keeps it.
var finalizeSteps = []struct{ flag, step, reason string }{
	{"persist_failing", "persist", "the final output row could not be written to the store after its inline retries; the retry loop carries on"},
	{"late_write", "late_write", "output arrived after the final row was committed, so the row was marked incomplete"},
	{"capture_gap", "capture", "no output could be captured for the run"},
	{"drain", "drain", "a driver's output copy did not end inside the drain barrier"},
	{"copy_error", "copy", "a driver's output copy ended in an error before the output's end"},
	{"dropped", "buffer", "part of the output was dropped before it was stored"},
	{"replaced_incomplete", "replace", "a complete capture replaced the incomplete row an earlier finaliser of the run wrote"},
}

// withFinalizeStep adds the failing step and its reason beside the flags (additive; a copy).
func withFinalizeStep(data map[string]any) map[string]any {
	out := maps.Clone(data)
	for _, f := range finalizeSteps {
		if data[f.flag] != true {
			continue
		}
		out["step"] = f.step
		if _, has := out["reason"]; !has {
			out["reason"] = f.reason
		}
		break
	}
	return out
}

// SweepRunOutputs is one pass of the retention sweeper: it deletes final rows
// older than the retention window and the live chunks of runs that ended
// before it, gives chunks that have no row the pending row they were owed
// (adoptOrphanChunks), then resolves the pending rows of terminal runs whose
// claim went stale to capture-gap rows (when persistence is on, the only time
// pending rows are written). A tail this process still holds is the
// finisher's own, and is left alone.
// Every pass, persistence on or off, sends the audit events replacements of
// incomplete rows still owe (settleRepairAudits).
func (s *Server) SweepRunOutputs(ctx context.Context) error {
	st, _ := s.cfg.Store.(store.RunOutputStore)
	if st == nil {
		return nil
	}
	var firstErr error
	if retention := s.cfg.RunOutputRetention; retention > 0 {
		n, err := st.DeleteRunOutputsOlderThan(ctx, retention)
		switch {
		case err != nil:
			firstErr = err
		case n > 0:
			s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardyn/run-output-sweeper", "run.output.retention.sweep",
				"run_outputs", "success", mustJSON(map[string]any{"deleted": n, "retention_days": int(retention.Hours() / 24)})))
		}
		// A run's live chunks expire with it, whatever row it has: a fault can leave chunks no row ages.
		if err := s.deleteEndedRunOutputChunks(ctx, retention); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := s.sweepAssistantSessions(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := s.sweepAgentCasts(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	// Owed before a restart that turned persistence off, an event is still owed.
	if err := s.settleRepairAudits(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	if s.cfg.RunOutputPersistOff {
		return firstErr
	}
	if err := s.adoptOrphanChunks(ctx, st); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := s.sweepStalePending(ctx, st); err != nil {
		return err
	}
	if err := s.sweepRecordingOutputs(ctx, st); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// outputSweepCursors holds where the next pass of sweepAgentCasts and of sweepStalePending starts: the last
// row of the pass before, nil for the oldest. Carried between passes so rows that fail on every pass cannot
// hold the first page. The zero value is ready.
type outputSweepCursors struct {
	mu                      sync.Mutex
	agentCast, stalePending *store.SweepCursor
}

// get reads the cursor at slot under the lock.
func (c *outputSweepCursors) get(slot **store.SweepCursor) *store.SweepCursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	return *slot
}

// set stores the cursor at slot under the lock.
func (c *outputSweepCursors) set(slot **store.SweepCursor, v *store.SweepCursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	*slot = v
}

// staleOutputSweepPage is how many stale pending rows one sweep takes.
const staleOutputSweepPage = 200

// sweepStalePending resolves one page of terminal runs' stale pending rows, from where the last pass stopped.
// A failed list keeps the position, as does a pass whose ctx ended; a short page starts the next pass from the
// oldest. A tail this process still holds is the finisher's own, and is left alone.
func (s *Server) sweepStalePending(ctx context.Context, st store.RunOutputStore) error {
	after := s.execOutputs.sweep.get(&s.execOutputs.sweep.stalePending)
	ids, next, err := st.ListStalePendingRunOutputs(ctx, runOutputPendingStale, after, staleOutputSweepPage)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if s.tailFor(id) == nil {
			s.resolveStalePending(ctx, st, id)
		}
	}
	if ctx.Err() == nil {
		s.execOutputs.sweep.set(&s.execOutputs.sweep.stalePending, next)
	}
	return nil
}

// resolveStalePending resolves a terminal run's abandoned pending row: by
// recovery from the substrate under the same coverage rule and bound as
// finalisation when that is possible, else to a capture-gap row.
func (s *Server) resolveStalePending(ctx context.Context, st store.RunOutputStore, runID uuid.UUID) {
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// A transient read fault must not become a permanent capture-gap row: the
		// pending row stays stale and the next sweep tries again (#2797).
		slog.WarnContext(ctx, "wardynd: reading a run to resolve its stale pending output failed; retrying next sweep",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return
	}
	if err != nil || run.Interactive || runIsUnrecordable(run) {
		s.writeGapRow(ctx, st, runID, "stale_pending")
		return
	}
	if s.recordingOutputEnabled(ctx, run) {
		s.settleStaleRecordingOutput(ctx, st, run)
		return
	}
	s.recoverRunOutput(ctx, st, run, "stale_pending")
	s.finishRunOutput(ctx, runID)
}
