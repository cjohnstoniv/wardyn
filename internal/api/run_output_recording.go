// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const recordingOutputSource = "recording"

// errRecordingOutputOverBudget is a source read that ended on its deadline
// rather than failing: the work stays pending for a later attempt.
var errRecordingOutputOverBudget = errors.New("recording output read outlived its budget")

// errRecordingOutputUnavailable is a source read that failed, not on its deadline and not with an answer (the
// recording erased, missing or invalid): a part that cannot be read, or a store that does not answer. The work
// stays pending for a later attempt, and a stale row settles on it only past recordingOutputReadGiveUp.
var errRecordingOutputUnavailable = errors.New("recording output source is temporarily unavailable")

// recordingOutputEnabled is whether run's output is read from its recording:
// only a recorded run whose own runner keeps no tail (execOutputCapture), and
// whose output has not expired (runOutputExpiredNow). A run whose tail this
// process holds reads that tail, so a recording that yields nothing never hides
// output that was captured. A database clock that cannot be read leaves the run
// on its recording path for this pass: a false here would send the run's end and
// the stale sweep (run_output_final.go) to recoverRunOutput, which writes a gap
// and marks the run not recorded. The read door judges the window strictly
// (repairRecordingOutput).
func (s *Server) recordingOutputEnabled(ctx context.Context, run types.AgentRun) bool {
	on, _ := s.recordingOutputEnabledNow(ctx, run)
	return on
}

// recordingOutputEnabledNow is recordingOutputEnabled with the clock's error: the
// bool is the answer as if the run had not expired, and the error is the
// database's clock not answering. It reads that clock once, and not at all for a run the other
// rules already rule out.
func (s *Server) recordingOutputEnabledNow(ctx context.Context, run types.AgentRun) (bool, error) {
	if s.cfg.RecordingStore == nil || s.cfg.ExecOutputTailOff || s.runOutputStore() == nil ||
		run.Interactive || runIsUnrecordable(run) || run.NotRecorded != "" || s.tailFor(run.ID) != nil {
		return false, nil
	}
	expired, err := s.runOutputExpiredNow(ctx, run)
	if expired {
		return false, nil
	}
	uncaptured, known := s.execOutputCapture(ctx, run)
	return known && uncaptured, err
}

// recordingFillsStdoutNow is recordingOutputEnabledNow for a recorded run whose runner captured its stdout: whether
// row, the run's final row, is a direct stdout capture that came out incomplete, which the run's recording may fill.
// The store keeps the recording's output in its place only when it holds every byte the row does and more
// (store.RunOutputStore.SaveRecordingRunOutput), as a recording row: incomplete, never vouched whole. The bool and
// the error are as recordingOutputEnabledNow's.
func (s *Server) recordingFillsStdoutNow(ctx context.Context, run types.AgentRun, row store.RunOutput) (bool, error) {
	if row.Source != "stdout" || !row.Incomplete || row.CaptureGap || row.Truncated {
		return false, nil
	}
	return s.recordingReadsRowNow(ctx, run)
}

// recordingReadsRowNow is whether run's recording may be read into its output row at all: a recorded run, not expired,
// with the store and the output store the read needs. The bool and the error are as recordingOutputEnabledNow's.
func (s *Server) recordingReadsRowNow(ctx context.Context, run types.AgentRun) (bool, error) {
	if s.cfg.RecordingStore == nil || s.cfg.ExecOutputTailOff || s.runOutputStore() == nil ||
		run.Interactive || runIsUnrecordable(run) || run.NotRecorded != "" {
		return false, nil
	}
	expired, err := s.runOutputExpiredNow(ctx, run)
	return !expired, err
}

// fillStdoutFromRecording follows a direct stdout capture just stored incomplete (row) with the recovery a capture
// gap waiting on a recording runs (finalizeRecordingOutput), when the run's recording may fill it
// (recordingFillsStdoutNow). A recording not uploaded yet is read when its upload commits (uploadedRecordingOutput).
func (s *Server) fillStdoutFromRecording(ctx context.Context, st store.RunOutputStore, row store.RunOutput) {
	if s.cfg.Store == nil || s.cfg.RecordingStore == nil {
		return
	}
	run, err := s.cfg.Store.GetRun(ctx, row.RunID)
	if err != nil {
		return
	}
	if fill, err := s.recordingFillsStdoutNow(ctx, run, row); fill && err == nil {
		// The retry is made durable first, on the persistence's own budget (ctx). Only the recording read is opportunistic:
		// the run's teardown waits for it, so it gets a short budget, and a read that outlives it leaves the work pending,
		// its claim held until it goes stale (runOutputPendingStale), when the sweep reads it with the full budget
		// (outputRecoverWait); the read door asks again only after that.
		if err := s.queueRecordingOutput(ctx, st, run, false); err != nil {
			s.logRecordingOutputError(ctx, run.ID, err)
			return
		}
		s.logRecordingOutputError(ctx, run.ID, s.recoverRecordingOutputWithin(ctx, st, run, s.finishFillWait()))
	}
}

// runOutputFinishFillWait bounds the recording read that follows a run's captured stdout stored incomplete
// (fillStdoutFromRecording), which the run's end waits for.
const runOutputFinishFillWait = 3 * time.Second

func (s *Server) finishFillWait() time.Duration {
	if s.runOutputFinishFillWaitOverride > 0 {
		return s.runOutputFinishFillWaitOverride
	}
	return runOutputFinishFillWait
}

// verdictSet remembers, per run, that the run's recording was read against the stdout row captured at rowAt and could
// not fill it (the recording holds other bytes or fewer, so it does not continue the row, or it is not a cast, as a
// plain log is not), when the recording was at revision rev (recording.JoinedRevision, which changes whenever any part
// is written again, by any replica, whatever its length; the file store has none, so its casts are always read). The same row against the same revision gets the same
// answer, so recoverRecordingOutput reads neither again: a reader of such a row would otherwise cost one recording read
// for every claim cooldown (runOutputPendingStale) for as long as it reads. A different row or revision is a new
// question. The revision is Postgres's 32-bit transaction id, which can recur after a wraparound, so a verdict also
// expires after noFillVerdictTTL, and a recurrence can mislead it for that long at most. It lives in one Server, in
// memory, and is bounded: past maxNoFillVerdicts one verdict makes room for the next, and a lost verdict costs one read.
type verdictSet struct {
	mu sync.Mutex
	m  map[uuid.UUID]noFillVerdict
}

const (
	maxNoFillVerdicts = 4096
	noFillVerdictTTL  = 10 * time.Minute
)

// noFillClock is the verdicts' clock; a variable for tests.
var noFillClock = time.Now

type noFillVerdict struct {
	rowAt time.Time
	rev   string
	made  time.Time
}

func (v *verdictSet) holds(id uuid.UUID, rowAt time.Time, rev string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	got, ok := v.m[id]
	if ok && noFillClock().Sub(got.made) >= noFillVerdictTTL {
		delete(v.m, id)
		return false
	}
	return ok && got.rev == rev && got.rowAt.Equal(rowAt)
}

func (v *verdictSet) remember(id uuid.UUID, rowAt time.Time, rev string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.m == nil {
		v.m = map[uuid.UUID]noFillVerdict{}
	}
	if _, ok := v.m[id]; !ok && len(v.m) >= maxNoFillVerdicts {
		for old := range v.m { // any one: a lost verdict is one read, and the rest stay
			delete(v.m, old)
			break
		}
	}
	v.m[id] = noFillVerdict{rowAt: rowAt, rev: rev, made: noFillClock()}
}

// recordingRevision is the revision of run's recording across its parts, or false when the store has none or it cannot
// be read: no verdict is then kept or used.
func (s *Server) recordingRevision(ctx context.Context, runID uuid.UUID) (string, bool) {
	rev, ok, err := recording.JoinedRevision(ctx, s.cfg.RecordingStore, runID.String())
	return rev, ok && err == nil
}

// stdoutAwaitsRecording is whether run has ended with a row its recording may still add to: captured stdout stored
// incomplete, which the recording may fill (recordingFillsStdoutNow), or a row the recording already stands in for, which
// a part committed after the fill extends (the recorder uploads before it exits, so a late commit is usual). A row that
// cannot be read answers false, and the read door's repair asks again.
func (s *Server) stdoutAwaitsRecording(ctx context.Context, run types.AgentRun) bool {
	if !run.State.IsTerminal() {
		return false
	}
	row, found, err := s.readStoredRunOutputMeta(ctx, run.ID)
	if err != nil || !found || row.CapturedAt == nil {
		return false
	}
	if row.Source == recordingOutputSource && !row.CaptureGap {
		on, err := s.recordingReadsRowNow(ctx, run)
		return on && err == nil
	}
	fill, err := s.recordingFillsStdoutNow(ctx, run, row)
	return fill && err == nil
}

// uploadedRecordingOutput runs only after the cast commit. The durable work
// record precedes the receipt; a crash between those stores remains an
// unacknowledged upload, repairable by an authorized missing/gap output read.
func (s *Server) uploadedRecordingOutput(ctx context.Context, runID uuid.UUID) error {
	if s.cfg.Store == nil || s.cfg.RecordingStore == nil || s.cfg.ExecOutputTailOff || s.runOutputStore() == nil {
		return nil
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil || run.Interactive || runIsUnrecordable(run) {
		return err
	}
	// An expired run owes no recording output. A window that cannot be judged is the upload's error, as a run that
	// cannot be read is.
	if expired, err := s.runOutputExpiredNow(ctx, run); err != nil || expired {
		return err
	}
	// The runner never withholds a receipt: one that cannot be asked owes
	// nothing here, like one that captures. The cast is kept, and the run's end
	// or an authorized read asks the runner again. A run whose captured stdout
	// was stored incomplete before this upload owes the recovery that may fill it.
	if uncaptured, _ := s.execOutputCapture(ctx, run); !uncaptured && !s.stdoutAwaitsRecording(ctx, run) {
		return nil
	}
	st := s.runOutputStore()
	if err := s.queueRecordingOutput(ctx, st, run, true); err != nil {
		return err
	}
	if run.State.IsTerminal() {
		// The recording is already kept and its recovery owed. Failure here is
		// retried from that durable record and does not withdraw the receipt.
		s.logRecordingOutputError(ctx, run.ID, s.recoverRecordingOutput(ctx, st, run))
	}
	return nil
}

func (s *Server) queueRecordingOutput(ctx context.Context, st store.RunOutputStore, run types.AgentRun, newRecording bool) error {
	err := st.QueueRecordingRunOutput(ctx, run.ID, s.cfg.RunOutputRetention, runOutputPendingStale, newRecording)
	if errors.Is(err, store.ErrRunOutputErased) || errors.Is(err, store.ErrRecordingOutputErased) {
		return nil // the selected output scope owes no new copy of this recording
	}
	return err
}

// finalizeRecordingOutput queues and runs one recovery of run's output from its recording, logging a failure that
// leaves the work pending, and returns the recovery's error for a caller that settles on it.
func (s *Server) finalizeRecordingOutput(ctx context.Context, st store.RunOutputStore, run types.AgentRun) error {
	err := s.queueRecordingOutput(ctx, st, run, false)
	if err == nil {
		err = s.recoverRecordingOutput(ctx, st, run)
	}
	s.logRecordingOutputError(ctx, run.ID, err)
	return err
}

// recordingOutputReadGiveUp is how long after a run ended (its ended_at, else its last update) a stale pending
// row keeps waiting on a recording whose read runs over its budget (outputRecoverWait) or fails on every try: about
// six tries at the claim's five-minute cooldown (runOutputPendingStale). Past it the row becomes a capture gap;
// agentCastReadGiveUp is the same bound for the cast obligation.
const recordingOutputReadGiveUp = 30 * time.Minute

// runEndedBeforeReader is the store read that answers the give-up on the database's clock (store.PG).
type runEndedBeforeReader interface {
	RunEndedBefore(ctx context.Context, runID uuid.UUID, age time.Duration) (bool, error)
}

// recordingReadGaveUp is whether run ended longer ago than recordingOutputReadGiveUp, asked of the database in one
// read so the stamp and the compare share a clock. A store that cannot answer, or a read that fails, answers false:
// the row stays pending for the next sweep rather than becoming a gap.
func (s *Server) recordingReadGaveUp(ctx context.Context, st store.RunOutputStore, runID uuid.UUID) bool {
	r, ok := st.(runEndedBeforeReader)
	if !ok {
		return false
	}
	ended, err := r.RunEndedBefore(ctx, runID, recordingOutputReadGiveUp)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: reading a run's end to settle its pending output failed; retrying next sweep",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return false
	}
	return ended
}

// settleStaleRecordingOutput is finalizeRecordingOutput for a stale pending row. A recording that can never give
// the output (erased), or whose read runs over its budget or cannot be read on a try made recordingOutputReadGiveUp
// or more after the run ended, turns the row into a capture gap with that reason; a later read of the recording
// that succeeds still replaces it. Each of these gaps is a recording gap (settleRecordingGap). A read cut short by
// the pass's own deadline, or a transient error before the give-up, leaves the row pending for the next sweep.
func (s *Server) settleStaleRecordingOutput(ctx context.Context, st store.RunOutputStore, run types.AgentRun) {
	err := s.finalizeRecordingOutput(ctx, st, run)
	switch {
	case errors.Is(err, store.ErrRecordingOutputErased):
		s.settleRecordingGap(ctx, st, run.ID, "recording_erased")
	case errors.Is(err, errRecordingOutputOverBudget) && ctx.Err() == nil && s.recordingReadGaveUp(ctx, st, run.ID):
		s.settleRecordingGap(ctx, st, run.ID, "recording_over_budget")
	case errors.Is(err, errRecordingOutputUnavailable) && ctx.Err() == nil && s.recordingReadGaveUp(ctx, st, run.ID):
		s.settleRecordingGap(ctx, st, run.ID, "recording_unavailable")
	}
}

// settleRecordingGap resolves the pending row of a run whose recording can never give its output (reason). The gap
// keeps the recording as its source, as a recovery that found no recording writes it: a portal is answered as for a
// run with no usable recording (sourceWithheld), and an erasure's fence reads it as no row (store.PG.GetRunOutput).
// Chunks a gone replica left are still written into the row instead, as stdout (writeGapRow).
func (s *Server) settleRecordingGap(ctx context.Context, st store.RunOutputStore, runID uuid.UUID, reason string) {
	s.writeSourceGapRow(ctx, st, runID, reason, recordingOutputSource)
}

func (s *Server) logRecordingOutputError(ctx context.Context, runID uuid.UUID, err error) {
	if err != nil && !errors.Is(err, store.ErrRunOutputErased) && !errors.Is(err, store.ErrRecordingOutputErased) {
		slog.WarnContext(ctx, "wardynd: recording output recovery remains pending", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

func (s *Server) recoverRecordingOutput(ctx context.Context, st store.RunOutputStore, run types.AgentRun) error {
	return s.recoverRecordingOutputWithin(ctx, st, run, s.outputRecoverWait())
}

// recoverRecordingOutputWithin is recoverRecordingOutput with everything that touches the recording (its revision, its
// content, and the second attempt) under one deadline, wait from now; the claim and the write that settle it keep ctx.
// A deadline that passes leaves the claim held and the work pending, for the sweep.
func (s *Server) recoverRecordingOutputWithin(ctx context.Context, st store.RunOutputStore, run types.AgentRun, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	// One newer upload may have invalidated the first read. Further work stays
	// durable for the elected sweep, rather than looping behind a busy uploader.
	for attempt := 0; attempt < 2; attempt++ {
		claim, ok, err := st.ClaimRecordingRunOutput(ctx, run.ID, s.cfg.RunOutputRetention, runOutputPendingStale)
		if err != nil || !ok {
			return err
		}
		stdout, stdoutAt := stdoutToContinue(ctx, st, run.ID)
		// Measured before the read, so a recording saved again during it is asked again, never taken as judged.
		var rev string
		var revised bool
		if stdout != nil {
			ioCtx, cancel := context.WithDeadline(ctx, deadline)
			rev, revised = s.recordingRevision(ioCtx, run.ID)
			expired := errors.Is(ioCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
			cancel()
			if expired {
				return errRecordingOutputOverBudget
			}
		}
		var row store.RunOutput
		var reason string
		if revised && s.noFill.holds(run.ID, *stdoutAt, rev) {
			// This recording was judged unable to fill this row: the claim is settled over the final row without a read,
			// as for any gap, which never replaces it.
			row = recordingOutputGap(run.ID)
		} else {
			row, reason = s.readRecordingOutput(ctx, run.ID, stdout, deadline)
		}
		switch reason {
		case "recording_over_budget":
			return errRecordingOutputOverBudget
		case "recording_unavailable":
			return errRecordingOutputUnavailable
		case "recording_erased":
			if _, err := st.EraseRecordingRunOutputs(ctx, []uuid.UUID{run.ID}); err != nil {
				return err
			}
			// The same answer a later claim gives once the fence is set, so the caller settles on this pass.
			return store.ErrRecordingOutputErased
		}
		// A row without bytes gives way to the run's ordinary live chunks, if any: they are its stdout.
		scope, limit := s.liveMaskScope(false), s.cfg.RunOutputTailBytes
		saved, err := st.SaveRecordingRunOutput(ctx, claim, row, s.cfg.RunOutputRetention, scope, limit)
		if errors.Is(err, store.ErrRecordingOutputUncovered) {
			reason = "mask_uncovered"
			clear(row.Output)
			row = recordingOutputGap(run.ID)
			saved, err = st.SaveRecordingRunOutput(ctx, claim, row, s.cfg.RunOutputRetention, scope, limit)
		}
		if err != nil {
			return err
		}
		// The same bytes give the same answer: a recording that does not continue the row, and one that is not a cast at
		// all (a plain log), are judged for its revision. Every other gap may change without a new revision.
		judged := reason == "" && !row.CaptureGap && row.Continues == nil || reason == "recording_invalid"
		if revised && judged && saved == store.RecordingSavedNone {
			s.noFill.remember(run.ID, *stdoutAt, rev)
		}
		switch saved {
		case store.RecordingSavedRow:
			s.auditRecordingOutput(ctx, row, reason)
			return nil
		case store.RecordingSavedChunks:
			if reason == "" {
				reason = "recording_empty" // the recording was read, and held no output
			}
			s.auditOutputFinalize(ctx, run.ID, map[string]any{"capture_gap": true, "incomplete": true, "reason": reason, "from_chunks": true})
			return nil
		}
	}
	return nil
}

// auditRecordingOutput is the recording path's run.output.finalize row. Output
// that was recovered is a success, and its incomplete flag says it can never be
// vouched whole; only a gap is a failed capture, and its row carries the failing
// step as every other finalize row does (withFinalizeStep keeps this reason).
func (s *Server) auditRecordingOutput(ctx context.Context, row store.RunOutput, reason string) {
	outcome := "success"
	if row.CaptureGap {
		outcome = "failure"
	}
	s.recordAudit(ctx, s.auditEvent(&row.RunID, types.ActorSystem, "wardynd", "run.output.finalize", row.RunID.String(), outcome,
		mustJSON(withFinalizeStep(map[string]any{"source": row.Source, "incomplete": row.Incomplete, "capture_gap": row.CaptureGap, "reason": reason}))))
}

func recordingOutputGap(runID uuid.UUID) store.RunOutput {
	return store.RunOutput{RunID: runID, Source: recordingOutputSource, Incomplete: true, CaptureGap: true}
}

// readRecordingOutput reads run's recording into its masked output row, or answers a gap and its reason. stdout, when
// not nil, is the run's direct stdout that came out incomplete (stdoutToContinue): a row whose masked output begins
// with every byte of it and holds more carries its digest (Continues), which the store asks of a row that replaces it.
// The recording's I/O ends at deadline.
func (s *Server) readRecordingOutput(ctx context.Context, runID uuid.UUID, stdout []byte, deadline time.Time) (store.RunOutput, string) {
	gap := recordingOutputGap(runID)
	// The coverage lookups are recording I/O too (they read the manifest store), so they share the read's deadline: one
	// that runs out of time is the budget ending, which leaves the work pending, not data found uncovered.
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	expired := func() bool { return errors.Is(readCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil }
	if !s.maskCovered(readCtx, runID) {
		if expired() {
			return gap, "recording_over_budget"
		}
		return gap, "mask_uncovered"
	}
	// The tail is private and takes no capture generation: a new one would leave the run's stored stdout and its
	// chunks behind the stream's authority (outputStream.servableRow), and no reader of this tail asks for one.
	tail := newExecOutputTail(s.cfg.RunOutputTailBytes, s.cfg.Now)
	tail.sink = &tailSink{ring: &tail.ring}
	begins := &prefixCheck{want: stdout}
	// The writer's freshness and coverage reads per chunk are bounded by the read's deadline too, so the wait for the
	// reader below ends with it.
	tail.mw = &liveMaskWriter{reg: s.cfg.MaskRegistry, runID: runID, dst: io.MultiWriter(tail.sink, begins),
		guard: s.maskGuardUntil(readCtx, runID), ctx: readCtx}
	// A sealed cast is read up to its sealed part only: a part above it was stored before the seal.
	parts := &partCounter{Store: s.cfg.RecordingStore}
	if reason := s.limitToSealedPart(readCtx, runID, parts, expired); reason != "" {
		return gap, reason
	}
	done := make(chan error, 1)
	go func() {
		if err := readCtx.Err(); err != nil {
			done <- err // cut before the store was opened: nothing is written into tail
			return
		}
		rc, err := recording.OpenJoined(readCtx, parts, runID.String())
		if err == nil {
			// Each batch still refreshes after its bytes arrive; per-event
			// freshness would cap a healthy recovery at 20 events per second.
			batch := bufio.NewWriterSize(tail.mw, maskPipeMax)
			err = recording.CopyOutput(readCtx, batch, rc)
			if err == nil {
				err = readCtx.Err()
			}
			if err == nil {
				err = batch.Flush()
			}
			if err == nil {
				err = readCtx.Err()
			}
			_ = rc.Close()
		}
		done <- err
	}()
	var readErr error
	select {
	case readErr = <-done:
	case <-readCtx.Done():
		readErr = readCtx.Err()
		<-done // the reader writes into tail until it returns; tail is sealed and released below
	}
	// A read that ran out of time keeps no bytes, so it asks no closing coverage
	// question: in a sweep pass the caller's own deadline is what ended it, and
	// a coverage read on that context could only answer "uncovered".
	overBudget := readErr != nil && errors.Is(readCtx.Err(), context.DeadlineExceeded)
	closing := !overBudget && !s.maskCovered(readCtx, runID)
	if closing && expired() {
		overBudget = true // the closing lookup ran out of the budget: the bytes are held back, and the work stays pending
	}
	out, truncated, _, uncovered := tail.seal(closing, true)
	s.releaseRunOutput(runID, tail)
	// A read that ran out of time is the budget ending, whatever a coverage lookup cut short by it answered: the bytes are
	// held back either way, and the work stays pending for a read with the full budget, which settles real uncovered data.
	if overBudget && (closing || uncovered) {
		clear(out)
		return gap, "recording_over_budget"
	}
	if errors.Is(readErr, recording.ErrErased) {
		clear(out)
		return gap, "recording_erased"
	}
	if uncovered {
		clear(out)
		return gap, "mask_uncovered"
	}
	if readErr != nil {
		clear(out)
		return gap, recordingReadErrReason(readErr, overBudget)
	}
	// The reader has returned (done), so the counter is no longer written.
	row := store.RunOutput{
		RunID: runID, Output: out, Truncated: truncated, Source: recordingOutputSource,
		Incomplete: true, MaskScope: s.liveMaskScope(false), ReadUnderSeal: parts.sealRead(),
	}
	// A truncated row has lost its start, so the check is the stream's; the bytes the seal released last never pass
	// it, and a stdout that reaches into them is not shown continued.
	if stdout != nil && (truncated && begins.held() || !truncated && len(out) > len(stdout) && bytes.HasPrefix(out, stdout)) {
		sum := sha256.Sum256(stdout)
		row.Continues = sum[:]
	}
	return row, ""
}

// limitToSealedPart sets parts.seal to the run's seal, if the cast is sealed. A failed seal read answers the gap
// reason; expired says the read's deadline ended it.
func (s *Server) limitToSealedPart(ctx context.Context, runID uuid.UUID, parts *partCounter, expired func() bool) string {
	sealer, ok := s.cfg.Store.(store.RecordingSealer)
	if !ok {
		return ""
	}
	seal, found, err := sealer.RecordingSeal(ctx, nil, runID)
	switch {
	case err != nil && expired():
		return "recording_over_budget"
	case err != nil:
		return "recording_unavailable"
	case found && seal.Part > 0:
		parts.seal = &seal
	}
	return ""
}

// recordingReadErrReason names the gap a failed recording read leaves.
func recordingReadErrReason(readErr error, overBudget bool) string {
	switch {
	case errors.Is(readErr, recording.ErrNotFound):
		return "recording_missing"
	case errors.Is(readErr, recording.ErrInvalidCast):
		return "recording_invalid"
	case overBudget:
		return "recording_over_budget"
	}
	return "recording_unavailable"
}

// partCounter is the recording store readRecordingOutput joins a cast through, counting the parts the join took: the
// number a seal is measured against (sealRead). recording.OpenJoined opens part k on its k-th open and ends at the first
// part that is missing or whose header line is not part 1's, so the parts joined are part 1 and each later part opened
// whose first line, as read through it, is part 1's whole header line. With seal set (the run's seal, read before the
// join), no part above the sealed one is opened: to the join it is missing.
type partCounter struct {
	recording.Store
	seal   *store.RecordingSeal
	opened []*headerTap
}

// OpenCast opens key through the store and watches its first line.
func (c *partCounter) OpenCast(ctx context.Context, key string) (io.ReadCloser, error) {
	if c.seal != nil && len(c.opened) >= c.seal.Part {
		return nil, recording.ErrNotFound
	}
	rc, err := c.Store.OpenCast(ctx, key)
	if err != nil {
		return nil, err
	}
	t := &headerTap{ReadCloser: rc, h: sha256.New()}
	c.opened = append(c.opened, t)
	return t, nil
}

// joined is how many parts the join took, once its reader has returned.
func (c *partCounter) joined() int {
	if len(c.opened) == 0 {
		return 0
	}
	first := c.opened[0]
	if !first.whole {
		return 1 // a cast without a complete header line is never split
	}
	n := 1
	for _, t := range c.opened[1:] {
		if !t.whole || t.sum != first.sum {
			break
		}
		n++
	}
	return n
}

// sealRead is the epoch of the seal the join was read under when it joined every part up to the sealed one, which the
// row keeps (runOutputFlushed); nil otherwise. The seal was read before any part: one that still stands when the row is
// read stood through the whole join, and no part it covers changed meanwhile (uploadSeal).
func (c *partCounter) sealRead() *uuid.UUID {
	if c.seal == nil || c.joined() != c.seal.Part {
		return nil
	}
	return &c.seal.Epoch
}

// headerTap digests the first line of what is read through it, newline included.
type headerTap struct {
	io.ReadCloser
	h           hash.Hash
	done, whole bool
	sum         [sha256.Size]byte
}

func (t *headerTap) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if !t.done {
		b := p[:n]
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			t.h.Write(b[:i+1])
			t.done, t.whole = true, true
			t.h.Sum(t.sum[:0])
		} else {
			t.h.Write(b)
			t.done = err != nil
		}
	}
	return n, err
}

// stdoutToContinue is the bytes of run's final row, and when it was captured, when that row is direct stdout that came out
// incomplete, which a recording row replaces only when it continues them (readRecordingOutput); nil for any other row, or none.
func stdoutToContinue(ctx context.Context, st store.RunOutputStore, runID uuid.UUID) ([]byte, *time.Time) {
	row, found, err := st.GetRunOutput(ctx, runID)
	if err != nil || !found || row.CapturedAt == nil || row.Source != "stdout" || !row.Incomplete || row.CaptureGap || row.Truncated {
		return nil, nil
	}
	return append([]byte{}, row.Output...), row.CapturedAt
}

// prefixCheck follows what is written to it against want: held reports that it began with all of want.
type prefixCheck struct {
	want []byte
	n    int
	diff bool
}

func (p *prefixCheck) Write(b []byte) (int, error) {
	if k := min(len(b), len(p.want)-p.n); k > 0 && !p.diff {
		p.diff = !bytes.Equal(b[:k], p.want[p.n:p.n+k])
	}
	p.n += len(b)
	return len(b), nil
}

func (p *prefixCheck) held() bool { return !p.diff && p.n >= len(p.want) }

// repairRecordingOutput runs only for a caller that may read recovered command output: a
// recordingReader, or an issuer portal's grant for its own person's non-interactive run. A cooldown
// bounds rereads of unchanged gaps, including a lost upload receipt on restart.
func (s *Server) repairRecordingOutput(ctx context.Context, run types.AgentRun, row store.RunOutput, found bool) (store.RunOutput, bool, error) {
	if !run.State.IsTerminal() {
		return row, found, nil
	}
	// The read door rebuilds no output on a guess: a window it cannot judge is the read's error (a 500). A final row
	// is read again from the recording only when it is captured stdout that came out incomplete.
	var on bool
	var err error
	if found && row.CapturedAt != nil && !row.CaptureGap {
		on, err = s.recordingFillsStdoutNow(ctx, run, row)
	} else {
		on, err = s.recordingOutputEnabledNow(ctx, run)
	}
	if !on {
		return row, found, nil
	}
	if err != nil {
		return row, found, err
	}
	st := s.runOutputStore()
	if err := s.queueRecordingOutput(ctx, st, run, false); err != nil {
		return row, found, err
	}
	err = s.recoverRecordingOutput(ctx, st, run)
	s.logRecordingOutputError(ctx, run.ID, err)
	// A pending row on an erased recording settles here as the sweep settles it, as a recovery that found no
	// recording settles at this door, so the answer does not change when the sweep reaches the row.
	if errors.Is(err, store.ErrRecordingOutputErased) && found && row.CapturedAt == nil {
		s.settleRecordingGap(ctx, st, run.ID, "recording_erased")
	}
	return s.readStoredRunOutput(ctx, run.ID)
}

func (s *Server) sweepRecordingOutputs(ctx context.Context, st store.RunOutputStore) error {
	if s.cfg.RecordingStore == nil || s.cfg.ExecOutputTailOff {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ids, err := st.ListPendingRecordingRunOutputs(ctx, runOutputPendingStale, 200)
	if err != nil {
		return err
	}
	// A recording that cannot be read holds back no other run: the pass reads the rest of its page and answers that
	// error at its end. It stays the pass's error, as a failing recording store is, while the run is inside its
	// give-up (recordingReadGaveUp); past it the run's pending row settles as a gap (settleStaleRecordingOutput), and
	// the recording is that run's outcome alone, logged with its id.
	var unreadable error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return unreadable // the remaining page is still durable for the next pass
		}
		run, err := s.cfg.Store.GetRun(ctx, id)
		if err != nil {
			return err
		}
		if run.Interactive || runIsUnrecordable(run) {
			continue
		}
		err = s.recoverRecordingOutput(ctx, st, run)
		switch {
		case errors.Is(err, errRecordingOutputOverBudget):
			// That run's outcome, not the pass's: a sandbox sizes its own recording,
			// and one slow read must not turn the whole sweep's health stale.
			s.logRecordingOutputError(ctx, run.ID, err)
		case errors.Is(err, errRecordingOutputUnavailable):
			s.logRecordingOutputError(ctx, run.ID, err)
			if unreadable == nil && ctx.Err() == nil && !s.recordingReadGaveUp(ctx, st, run.ID) {
				unreadable = err
			}
		case err != nil && !errors.Is(err, store.ErrRunOutputErased) && !errors.Is(err, store.ErrRecordingOutputErased):
			return err
		}
	}
	return unreadable
}
