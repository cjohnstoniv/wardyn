// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GET /runs/{id}/output (#1232) serves the end of a non-interactive run's combined stdout/stderr. wardynd keeps it in
// memory while the run lives (and, with persistence on, mirrors the masked bytes into run_output_chunks so any replica
// serves it: run_output_chunks.go), apart from the recording store, so a deployment with WARDYN_RECORDING_STORE=off can
// still read what its headless runs printed. An interactive run gets only the pane snapshot Wardyn takes when it stops the
// run (run_output_snapshot.go); with none it is refused, and the sentence says what this run kept: with recording on, its
// terminal is the recording's to keep; with recording off, nothing was kept (interactiveNothingKept).
// The tail is masked as it is written, as a live attach's recording is (liveMaskWriter), so a value the masking registry
// holds when it is printed never lands in it. A secret the registry does not hold yet, printed by the command, is kept
// like any log line (docs/OPERATIONS.md).
// With persistence on (WARDYN_RUN_OUTPUT_PERSIST, the default) the final tail is written once to run_outputs by the
// finalisation contract (run_output_final.go) and the memory copy is released; with it off the tail lives only in memory,
// for WARDYN_EXEC_OUTPUT_TAIL_TTL after its last output.

const (
	// defaultRunOutputTailBytes is WARDYN_RUN_OUTPUT_TAIL_BYTES's default: it
	// bounds each run's tail and what ?tail= may ask for.
	defaultRunOutputTailBytes = 64 << 10
	// defaultExecOutputTailTTL is WARDYN_EXEC_OUTPUT_TAIL_TTL's default.
	defaultExecOutputTailTTL = 24 * time.Hour
)

// outputRing keeps the last max bytes written to it. Not locked on
// its own: every access holds its execOutputTail's liveMaskWriter mutex.
type outputRing struct {
	max       int
	buf       []byte
	truncated bool // bytes were dropped off the front
	expired   bool // the TTL passed: buf is released and later writes are dropped
	last      time.Time
	now       func() time.Time
	total     int64         // bytes ever written: the absolute offset just past buf's last byte, within this capture
	wake      chan struct{} // closed and replaced on every write
}

// Write never fails: the runner drains the exec through it.
func (r *outputRing) Write(p []byte) (int, error) {
	n := len(p)
	if r.expired {
		return n, nil
	}
	if r.buf == nil {
		r.buf = make([]byte, 0, r.max)
	}
	if len(p) > r.max {
		p = p[len(p)-r.max:]
		r.truncated = true
	}
	if drop := len(r.buf) + len(p) - r.max; drop > 0 {
		r.buf = append(r.buf[:0], r.buf[drop:]...)
		r.truncated = true
	}
	r.buf = append(r.buf, p...)
	r.last = r.now()
	r.total += int64(n)
	if r.wake != nil {
		close(r.wake)
	}
	r.wake = make(chan struct{})
	return n, nil
}

// execOutputTail is one run's tail: the masking writer the runner writes to
// (through in), in front of the ring it fills, plus the finalisation state
// (run_output_final.go): the open drains, the once-guard and the erasure fence.
type execOutputTail struct {
	mw *liveMaskWriter
	// in is the drivers' way into mw: their copy is the agent's stdout drain, so
	// it must never wait on the masker's registry read (maskPipe). nil for the
	// pane snapshot, which writes mw directly.
	in *maskPipe
	// arrived is the clock at the drivers' latest write, in unix nanos: the TTL
	// counts from the output, not from when the masker got to it. A write dropped after the
	// seal can still extend a sealed memory-only tail's TTL, bounded by the sandbox's lifetime.
	arrived atomic.Int64
	ring    outputRing
	// sink is the masking writer's destination: the ring, mirrored into run_output_chunks
	// (run_output_chunks.go).
	sink *tailSink
	// gen is this capture's generation (takeCaptureGen): 0 when none was taken, so its chunks and final row
	// carry no offsets. Set before the tail is shared.
	gen int64

	dmu       sync.Mutex    // guards drains, drainErr and drainWake
	drains    int           // copies into this tail that have begun and not ended
	drainErr  bool          // a copy ended in an error
	drainWake chan struct{} // closed and replaced whenever drains changes

	fmu      sync.Mutex    // guards started, finished, incomplete, committed, revision, late, fenced, recovered and gapReason
	started  bool          // a finisher has taken the once-guard
	done     chan struct{} // closed when that finisher returns
	finished bool          // the tail is sealed: barrier closed, holdback flushed
	// incomplete: the finisher found bytes may be missing (a drain failed or timed out, or one was
	// dropped), so a memory read says so exactly as the stored row would.
	incomplete bool
	// committed: the final row is in Postgres, so a byte dropped now marks it
	// incomplete rather than reaching the row as it is written.
	committed bool
	revision  time.Time // committed: the captured_at of the row it wrote, the one row a late mark may flip
	late      bool      // a byte was dropped after the seal
	fenced    bool      // the run's output was erased: this tail is zeroed and dropped
	// recovered: the bytes were read back from the substrate by a process that
	// did not capture them live (run_output_recover.go). gapReason, when set,
	// says the recovery found nothing it may keep, so the finisher writes a
	// capture gap instead of this tail.
	recovered bool
	gapReason string
}

// lastOutput is when a driver last wrote, or the ring's own stamp for a tail no
// driver has written to.
func (e *execOutputTail) lastOutput() time.Time {
	if n := e.arrived.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return e.ring.last
}

func newExecOutputTail(max int, now func() time.Time) *execOutputTail {
	return &execOutputTail{
		ring:      outputRing{max: max, last: now(), now: now},
		drainWake: make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// execOutputTails holds every kept tail by run id. The zero value is ready.
//
// With persistence off an entry is pruned lazily, on the next open or read: TTL
// after its last output its buffer is released and it is marked expired, so a
// read can say so; after a second TTL the marker goes too. Memory is therefore
// bounded by the runs that printed within the last two TTLs. With persistence
// on a tail is released when its final row commits (or is erased), never by
// the TTL, so memory is bounded by the live and kept runs.
type execOutputTails struct {
	mu sync.Mutex
	m  map[uuid.UUID]*execOutputTail
	// sweep is where the next pass of the two oldest-first output sweeps starts (run_output_final.go).
	sweep outputSweepCursors
}

func (t *execOutputTails) pruneLocked(now time.Time, ttl time.Duration) {
	for id, e := range t.m {
		e.mw.mu.Lock()
		last := e.ring.last
		if !e.ring.expired {
			last = e.lastOutput()
		}
		idle := now.Sub(last)
		if idle >= ttl {
			e.ring.expired, e.ring.buf, e.mw.tail, e.ring.last = true, nil, nil, last
		}
		e.mw.mu.Unlock()
		if idle >= 2*ttl {
			delete(t.m, id)
		}
	}
}

// runOutputStore is the store persisting run output, or nil when persistence is
// off (WARDYN_RUN_OUTPUT_PERSIST=off, or a store that keeps none).
func (s *Server) runOutputStore() store.RunOutputStore {
	if s.cfg.RunOutputPersistOff {
		return nil
	}
	st, _ := s.cfg.Store.(store.RunOutputStore)
	return st
}

// openExecOutput starts runID's tail and returns the writer dispatch hands the
// runner (runner.SandboxSpec.ExecOutput), or nil when this run keeps none.
func (s *Server) openExecOutput(run types.AgentRun, interactive bool) io.Writer {
	return s.openExecOutputOn(context.Background(), run, interactive)
}

// openExecOutputOn is openExecOutput with its capture check, its coverage check
// and its pending row on ctx. A caller that holds the run's lock (the re-read at
// a run's end) passes its bounded context, so none of the three outlasts it.
func (s *Server) openExecOutputOn(ctx context.Context, run types.AgentRun, interactive bool) io.Writer {
	if s.cfg.ExecOutputTailOff || interactive || runIsUnrecordable(run) || s.execOutputUncaptured(ctx, run) {
		return nil
	}
	runID := run.ID
	// Door 3 of five (mask_manifest.go): the relay keeps nothing for a run whose
	// masking corpus this server cannot prove whole, and its writer drops a
	// chunk the moment that stops being true.
	if !s.maskCovered(ctx, runID) {
		s.refuseExecRelay(ctx, runID)
		return nil
	}
	// The pending row is the durable record that a capture is owed. A failed
	// insert is logged and does not fail the run: the final UPSERT still writes
	// the row. A tombstone means the run's output was erased: keep nothing.
	if s.owePendingOutput(ctx, runID) {
		return nil
	}
	e := newExecOutputTail(s.cfg.RunOutputTailBytes, s.cfg.Now)
	e.gen = s.takeCaptureGen(ctx, runID)
	e.sink = s.newTailSink(runID, &e.ring, e.gen)
	e.mw = &liveMaskWriter{reg: s.cfg.MaskRegistry, runID: runID, dst: e.sink, guard: s.maskGuard(runID), capture: outputCapture{onLate: func() { s.lateRunOutput(runID, e) }}}
	e.in = newMaskPipe(e.mw)
	t := &s.execOutputs
	t.mu.Lock()
	defer t.mu.Unlock()
	s.pruneExecOutputsLocked()
	if t.m == nil {
		t.m = map[uuid.UUID]*execOutputTail{}
	}
	t.m[runID] = e
	return &tailWriter{t: e}
}

// owePendingOutput records that runID's capture is owed and reports whether the
// run's output was erased, in which case nothing is kept.
func (s *Server) owePendingOutput(ctx context.Context, runID uuid.UUID) (erased bool) {
	st := s.runOutputStore()
	if st == nil {
		return false
	}
	err := st.InsertPendingRunOutput(ctx, runID)
	if errors.Is(err, store.ErrRunOutputErased) {
		s.fenceRunOutput(runID)
		return true
	}
	if err != nil {
		slog.Warn("wardynd: could not record that a run's output capture is owed", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	return false
}

// refuseExecRelay is door 3's refusal made visible: the relay keeps nothing,
// the denial is audited, and the pending row still goes in, so a process that
// dies before the run's finalisation leaves the sweeper a capture gap to write
// with its reason, not a run that owes nothing.
func (s *Server) refuseExecRelay(ctx context.Context, runID uuid.UUID) {
	slog.Warn("wardynd: the exec output relay is refused: the run's masking corpus is not provably whole", slog.String("run_id", runID.String()))
	s.auditUncovered(ctx, runID, types.ActorSystem, "wardynd", "exec.relay")
	s.owePendingOutput(ctx, runID)
}

// releasedHoldback is what a masker's withheld bytes become once no more output
// can complete them: a held-back run of secretmask.MinLen bytes or more is a
// secret cut short and is hidden (masking it against itself yields the
// placeholder); a shorter one is ordinary output that shares a few leading
// bytes with a secret. The read of an unfinished tail and the finisher's flush
// both use it.
func releasedHoldback(held []byte) []byte {
	if len(held) == 0 {
		return nil
	}
	return secretmask.NewMasker([][]byte{held}).Mask(held)
}

// execOutputView is one tail as a read sees it.
type execOutputView struct {
	out        []byte
	truncated  bool
	complete   bool // the capture is final: the barrier closed and the holdback is in out
	incomplete bool // bytes may be missing: the finisher's verdict, or a byte dropped since
	expired    bool // the TTL passed
	uncovered  bool // the writer lost the run's complete masking manifest at some point
}

// readExecOutput returns at most limit bytes from the end of runID's tail.
// withHold adds the bytes the masker is still holding back as a possible
// secret prefix to an unfinished tail, for a run that has ended and so gets no
// more output. kept is false when no tail is held.
func (s *Server) readExecOutput(runID uuid.UUID, limit int, withHold bool) (v execOutputView, kept bool) {
	t := &s.execOutputs
	t.mu.Lock()
	s.pruneExecOutputsLocked()
	e := t.m[runID]
	t.mu.Unlock()
	if e == nil {
		return execOutputView{}, false
	}
	e.fmu.Lock()
	v.complete, v.incomplete = e.finished, e.incomplete
	e.fmu.Unlock()
	e.flushIn()
	e.mw.mu.Lock()
	defer e.mw.mu.Unlock()
	if e.ring.expired {
		return execOutputView{expired: true}, true
	}
	v.uncovered = e.mw.capture.uncovered
	v.incomplete = v.incomplete || e.mw.capture.dropped
	v.out = append([]byte(nil), e.ring.buf...)
	if withHold && !v.complete {
		v.out = append(v.out, releasedHoldback(e.mw.tail)...)
	}
	v.truncated = e.ring.truncated
	if len(v.out) > limit {
		v.out, v.truncated = v.out[len(v.out)-limit:], true
	}
	return v, true
}

// pruneExecOutputsLocked applies the TTL, in the memory-only mode only; the
// caller holds the map's lock.
func (s *Server) pruneExecOutputsLocked() {
	if s.runOutputStore() != nil {
		return
	}
	s.execOutputs.pruneLocked(s.cfg.Now(), s.cfg.ExecOutputTailTTL)
}

// runOutputResponse is GET /runs/{id}/output's body; client.RunOutput mirrors it.
type runOutputResponse struct {
	Output    string `json:"output"`
	Truncated bool   `json:"truncated"` // output does not start at the run's first byte
	// Complete is true only for a final capture: a stored final row, or a
	// memory tail whose drain barrier closed and whose holdback was flushed. A
	// run that has finished is not yet complete until then. A later recording
	// upload can improve a finalized recording attempt.
	Complete   bool       `json:"complete"`
	Source     string     `json:"source"`                // "stdout", "pane_snapshot" or "recording"
	Incomplete bool       `json:"incomplete"`            // bytes may be missing: a drain timed out or failed, or a chunk was dropped
	CaptureGap bool       `json:"capture_gap"`           // the output could not be captured (no tail held, nothing to recover)
	MaskScope  string     `json:"mask_scope,omitempty"`  // "run": masked against the run's complete manifest throughout; "globals_only": not
	CapturedAt *time.Time `json:"captured_at,omitempty"` // when the final row was written; omitted while live
	// Flushed is true only when no later upload to the capture the row was read from can change the bytes served
	// (runOutputFlushed): a new capture, from a later start or a new cast, may replace them. Only on a stored
	// final row: a stdout capture that is neither incomplete nor a capture gap; a pane snapshot that is not a capture
	// gap; output read from the recording, not a capture gap, under the seal that stands now, from every part up to
	// the one its recorder marked as the cast's last, and not standing in for direct stdout. A live tail and shared
	// chunks answer false. It returns to false only on a late write or a start: a byte that reached stdout after the
	// row was stored (the row is marked incomplete, with a run.output.finalize row carrying late_write), a new cast's
	// first part over a sealed recording (the seal goes, with a recording.upload row carrying late_write), or a start
	// of the run's agent by this server, which opens a new cast. It says nothing of truncated, incomplete or
	// capture_gap, which a client checks on their own; on a recording row, incomplete keeps its meaning.
	// Incomplete stdout, which a kill that cuts the runner's copy short can leave, is never flushed: a complete capture
	// (another replica's) or the run's recording may still replace it, and no process can know that none will. A
	// client waiting on such a run waits for complete, true once the final row is stored.
	Flushed bool `json:"flushed"`
	// Agents is each agent's state in a run with several agents, as the last status
	// line in this output reads (runOutputAgents); absent otherwise.
	Agents []runAgentState `json:"agents,omitempty"`
}

// handleRunOutput serves GET /api/v1/runs/{id}/output?tail=N: owner or admin, with GET /runs/{id}'s 404 for anyone else.
// The one other 404 is run_output_erased, and it cannot leak existence: only a caller who may see the run gets past
// getRunForInspectOrStop. After that the answer is, in order: erased (404); output off (409); a final row, served on any
// replica with no manifest and no lease (200); a live read of an uncovered run (503); a live tail in this process (200);
// the live chunks another replica wrote (200); a pending row with nothing to read (409, read again shortly; a portal
// reading a terminal run is answered as for no row: portalReadsAsNoRow); for recordingReader's callers only, a run whose
// recording-derived output was erased (410, recording_erased); an interactive run (409, also what a pane snapshot's
// non-reader gets); a run on a runner that cannot capture output whose recording can hold it (409,
// run_output_not_captured: recordingMayHoldOutput); a runner whose capabilities cannot be read (409, run_output_not_kept);
// a run that ended longer ago than the retention window (410); otherwise not kept (409).
func (s *Server) handleRunOutput(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSponsorOrAdmin)
	if !ok {
		return
	}
	var limit int
	row, found, ok := s.runOutputReadable(w, r, run, s.readStoredRunOutput, func() (ok bool) {
		limit, ok = s.runOutputTailLimit(w, r)
		return ok
	})
	if !ok {
		return
	}
	var err error
	// The recording gate covers stored bytes, recovery facts and source reads,
	// including when the configured recording backend has since been disabled.
	_, delegated := audit.DelegationFrom(r.Context())
	// A portal never reads the pane snapshot, nor is told whether a recording failed, left a gap or was erased. An
	// issuer portal's own person has no console door, so their non-interactive run's command output recovered from
	// its recording is served to their grant; a recovery that failed or left a gap is answered as if the run had no
	// recording at all.
	reader := s.recordingReader(r, run) && !delegated
	commandReader := reader || (delegated && portalReadsOwnCommandOutput(r, run))
	if commandReader {
		row, found, err = s.repairRecordingOutput(r.Context(), run, row, found)
		if errors.Is(err, store.ErrRunOutputErased) {
			s.fenceRunOutput(id)
			writeErrorReason(w, http.StatusNotFound, reasonRunOutputErased, "this run's output was erased")
			return
		}
		if err != nil {
			writeServerError(w, r, "read run output", err)
			return
		}
	}
	// A withheld source answers as a run with no such row. A non-owner who is not an operator (a security admin) is
	// audited not_owner for another person's terminal text; a portal's withheld source writes no refusal row, since
	// its grant was refused nothing it may read.
	if found && sourceWithheld(row, reader, commandReader) {
		if !delegated {
			s.recordRefusal(r.Context(), r, authz.Deny(authz.ReasonNotOwner, id.String(), "").OnRun(id))
		}
		found = false
	}
	if found && delegated && portalReadsAsNoRow(run, row) {
		found = false
	}
	// A final row was masked before it was stored, so it needs no manifest here:
	// it is what makes a terminal run's output readable after every replica
	// restarted.
	if s.servesFinalRow(id, row, found) {
		out, truncated := row.Output, row.Truncated
		if len(out) > limit {
			out, truncated = out[len(out)-limit:], true
		}
		if !s.auditRunOutputRead(w, r, run, row.Source) {
			return
		}
		s.writeRunOutput(w, r, id, runOutputResponse{
			Output: string(out), Truncated: truncated, Complete: true, Source: row.Source, Incomplete: row.Incomplete,
			CaptureGap: row.CaptureGap, MaskScope: row.MaskScope, CapturedAt: row.CapturedAt, Flushed: runOutputFlushed(row),
		})
		return
	}
	// Door 5 of five (mask_manifest.go): the tail in this process was masked
	// against a registry this server must be able to prove whole. It guards the
	// live read: a run still running, or a tail this process holds that is not
	// yet sealed. A sealed tail was masked at write time and cannot gain bytes,
	// so it is served as a stored row is, after the sweeper has purged the
	// run's manifest (a terminal run with persistence off, for the TTL). A
	// terminal run with neither has only a stored row or nothing, and answers
	// below.
	if (!run.State.IsTerminal() || s.tailUnsealed(id)) && s.refuseUncovered(w, r, id, "runs.output") {
		return
	}
	if s.serveLiveOutput(w, r, id, run, limit) {
		return
	}
	s.refuseNoRunOutput(w, r, run, row, found, reader)
}

// runOutputTailLimit is the byte limit of a run output read: the configured tail, or the request's smaller
// ?tail=. ok is false once a ?tail= that is not a positive number has been answered 400.
func (s *Server) runOutputTailLimit(w http.ResponseWriter, r *http.Request) (limit int, ok bool) {
	limit = s.cfg.RunOutputTailBytes
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonRunOutputTailInvalid, "tail must be a positive number of bytes")
			return 0, false
		}
		limit = min(n, s.cfg.RunOutputTailBytes)
	}
	return limit, true
}

// serveLiveOutput answers a read from the tail this process holds, or from the chunks another replica
// has written, and reports whether it answered; an expired tail is answered 410.
func (s *Server) serveLiveOutput(w http.ResponseWriter, r *http.Request, id uuid.UUID, run types.AgentRun, limit int) bool {
	v, kept := s.readExecOutput(id, limit, run.State.IsTerminal())
	// No tail in this process: the replica that holds it has been writing it to run_output_chunks.
	if !kept && s.readSharedOutput(w, r, run, limit) {
		return true
	}
	if !kept {
		return false
	}
	if v.expired {
		writeErrorReason(w, http.StatusGone, reasonRunOutputExpired,
			"this run's output has expired: it is kept for WARDYN_EXEC_OUTPUT_TAIL_TTL after the run's last output")
		return true
	}
	s.writeRunOutput(w, r, id, runOutputResponse{
		Output: string(v.out), Truncated: v.truncated, Complete: v.complete, Source: "stdout", Incomplete: v.incomplete,
		MaskScope: s.liveMaskScope(v.uncovered),
	})
	return true
}

// runOutputFlushed is a stored final row's flushed (runOutputResponse.Flushed). A recording row needs the run's seal
// (store.RecordingSealer): with none, as for a recorder or proxy from before the seal, it stays false. It needs to have
// been read under the seal that stands now, every part up to the sealed one joined (partCounter.sealRead): a row read
// before the seal, or under a seal a late write or a new start has since replaced, is not. A row that filled direct
// stdout may yet give way to a complete stdout capture, so it is never flushed.
func runOutputFlushed(row store.RunOutput) bool {
	if row.CapturedAt == nil || row.CaptureGap {
		return false
	}
	switch row.Source {
	case "stdout":
		return !row.Incomplete
	case paneSnapshotSource:
		return true
	case recordingOutputSource:
		return !row.FillsStdout && row.Seal != nil && row.ReadUnderSeal != nil && *row.ReadUnderSeal == *row.Seal
	}
	return false
}

// auditRunOutputRead is an operator's read of another person's terminal text through a run's output: the
// pane snapshot or the output recovered from the recording, which recordingReader alone is served. It is
// audited as a replay of the recording is (recordingAuthorizer); the owner's own read, and the command output
// of any run, write none. ok is false once a read whose row was neither written nor spooled is answered 503:
// none of the text may be sent without its receipt.
func (s *Server) auditRunOutputRead(w http.ResponseWriter, r *http.Request, run types.AgentRun, source string) (ok bool) {
	if source != paneSnapshotSource && source != recordingOutputSource {
		return true
	}
	if !s.isOperator(r.Context()) || run.CreatedBy == principalFromRequest(r) {
		return true
	}
	actorType, actor := actorFromRequest(r)
	if !s.recordAuditDurably(r.Context(), s.auditEvent(&run.ID, actorType, actor, auditRunOutputRead, run.ID.String(), "success",
		mustJSON(map[string]string{"source": source}))) {
		slog.ErrorContext(r.Context(), "wardyn: run output read receipt not recorded; output withheld", slog.String("run", run.ID.String()))
		w.Header().Set("Retry-After", "30")
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable, runOutputReceiptFailedMsg)
		return false
	}
	return true
}

// runOutputReceiptFailedMsg is the 503 a read of another person's terminal text gets when its receipt could not be
// put on record.
const runOutputReceiptFailedMsg = "Wardyn could not record this read in the audit log, so the output was not sent. Try again in a minute."

// portalReadsOwnCommandOutput is whether a delegated request reads the command output of a non-interactive run
// that the request's own issuer-portal person created.
func portalReadsOwnCommandOutput(r *http.Request, run types.AgentRun) bool {
	return !run.Interactive && types.IsPortalPersonPrincipal(run.CreatedBy) && run.CreatedBy == principalFromRequest(r)
}

// sourceWithheld is whether row's source is one this caller may not read: the pane snapshot without the recordings
// rule, or recording-derived output to a caller who reads neither the recording nor its command output, or, for a
// command-output reader only, a recovery that left a gap.
func sourceWithheld(row store.RunOutput, reader, commandReader bool) bool {
	switch row.Source {
	case paneSnapshotSource:
		return !reader
	case recordingOutputSource:
		return !commandReader || (!reader && row.CaptureGap)
	}
	return false
}

// portalReadsAsNoRow is whether a portal's read answers row as a run with no row: an empty capture gap, whatever
// capture left it (a gap written before its source was kept may stand for a recording that failed or was erased),
// and any row still pending on a terminal run. A pending row's source does not say whether it waits on a recovery
// from the run's recording, which the deployment may since have stopped configuring, or on stdout another replica
// has not written, so none is told apart. A tail or chunks are still served after it, so stdout that was captured
// is never hidden.
func portalReadsAsNoRow(run types.AgentRun, row store.RunOutput) bool {
	if row.CapturedAt != nil {
		return row.CaptureGap && rowOutputLen(row) == 0
	}
	return run.State.IsTerminal()
}

// auditRunOutputRead is the audit action of an operator reading another person's recording-derived output.
const auditRunOutputRead = "run.output.read"

// auditRunOutputRefuse is the audit action of a portal's delegated read that could serve no output.
const auditRunOutputRefuse = "run.output.refuse"

// servesFinalRow reports whether a read serves runID's stored final row. A
// recording that yielded nothing does not hide a tail this process holds: the
// tail is read instead.
func (s *Server) servesFinalRow(runID uuid.UUID, row store.RunOutput, found bool) bool {
	if !found || row.CapturedAt == nil {
		return false
	}
	return row.Source != recordingOutputSource || !row.CaptureGap || s.tailFor(runID) == nil
}

// refuseNoRunOutput is handleRunOutput's last answer: nothing was served, and
// the cases say why, in the order its doc comment lists. reader is
// recordingReader's verdict for a caller that is not a portal's delegated token,
// the only caller told of a recording erasure.
func (s *Server) refuseNoRunOutput(w http.ResponseWriter, r *http.Request, run types.AgentRun, row store.RunOutput, found, reader bool) {
	uncaptured, captureKnown := s.execOutputCapture(r.Context(), run)
	recordingHeld := false
	recordingMay := func() bool {
		var may bool
		may, recordingHeld = s.recordingMayHoldOutput(r.Context(), run, reader)
		return may
	}
	status, reason, msg := http.StatusConflict, reasonRunOutputNotKept, "no output is kept for this run"
	switch {
	case found:
		msg = "this run's output is still being captured: read it again shortly"
	case reader && row.RecordingErased:
		// Last, not first: the fence covers the derived copy only, and direct
		// stdout this process or another replica still holds was served above.
		status, reason, msg = http.StatusGone, reasonRecordingErased, "recordings for this run have been erased"
	case run.Interactive:
		reason, msg = reasonRunOutputInteractive, s.interactiveNothingKept(run, reader)
	case uncaptured && recordingMay():
		reason, msg = reasonRunOutputNotCaptured, runOutputUnavailableMsg
		if recordingHeld {
			msg = "No command output is available here. You can open the run's recording."
		}
	case uncaptured: // nothing was captured and no recording arrived, so nothing expired either
	case !captureKnown:
		msg = "no output is kept for this run: the runner's capture capability could not be read"
	case s.cfg.RunOutputRetention > 0 && run.EndedAt != nil:
		expired, err := s.runOutputExpiredNow(r.Context(), run)
		if err != nil {
			writeServerError(w, r, "read the database's clock", err)
			return
		}
		if expired {
			status, reason, msg = http.StatusGone, reasonRunOutputExpired,
				"this run's output has expired: it is kept for WARDYN_RUN_OUTPUT_RETENTION_DAYS after the run ended"
		}
	}
	// A portal's read that ends here (not_kept, not_captured, interactive, or the retention window's expired) is
	// recorded with the public answer only, whatever was withheld, so the row tells the operator what the portal was
	// told and nothing about a recording. A console read writes none.
	if _, delegated := audit.DelegationFrom(r.Context()); delegated {
		actorType, actor := actorFromRequest(r)
		s.recordAudit(r.Context(), s.auditEvent(&run.ID, actorType, actor, auditRunOutputRefuse, run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": reason, "status": status})))
	}
	writeErrorReason(w, status, reason, msg)
}

// runOutputUnavailableMsg is run_output_not_captured's sentence for a read that may not be told
// whether the run's recording holds its output, or that has no evidence it does.
const runOutputUnavailableMsg = "No command output is available for this run."

// recordingMayHoldOutput is whether a read of run on a runner that does not capture output answers
// run_output_not_captured (may), and whether its sentence may point at the run's recording (held). held
// says only that a recording exists, not that it holds command output, and the sentence claims no more.
// Anyone but recordingReader's callers is answered may and not held, whether a recording was kept or
// not, so the answer never tells them which. For a reader, held is only a recording the store finds.
// A live run keeps may whatever the store says, since its recording may still be to come; an ended
// run's may drops only for a recording known to be absent, and the read then answers as a run that
// kept no output. A store that cannot say keeps may and drops held.
func (s *Server) recordingMayHoldOutput(ctx context.Context, run types.AgentRun, reader bool) (may, held bool) {
	if !reader {
		return true, false
	}
	live := !run.State.IsTerminal()
	if s.cfg.RecordingStore == nil {
		return live, false
	}
	_, _, err := s.cfg.RecordingStore.StatAndTail(ctx, run.ID.String(), 0)
	switch {
	case err == nil:
		return true, true
	case errors.Is(err, recording.ErrNotFound), errors.Is(err, recording.ErrErased):
		return live, false
	}
	return true, false
}

// interactiveNothingKept is the 409 sentence for an interactive run with no
// output to serve. Only a reader who may see a pane snapshot (the owner or an
// operator, never a portal's delegated token) reaches it with no row, so only
// they are told nothing was kept. Anyone else gets the recording sentence
// whether or not a snapshot exists, so the row's existence is not revealed.
// With recording off (Config.RecordingStore nil, which /healthz reports as
// components.recording) no sentence points at a recording, and only a run that
// ended other than STOPPED (a kill, a failure or a reconcile) is said not to
// have ended through a Wardyn stop: a STOPPED run whose snapshot was not
// taken, or a run still open, is told only that nothing is kept.
func (s *Server) interactiveNothingKept(run types.AgentRun, reader bool) string {
	if s.cfg.RecordingStore != nil || !reader {
		return "an interactive run keeps no output here: its terminal is the recording's to keep"
	}
	switch run.State {
	case types.RunKilled, types.RunFailed, types.RunCompleted:
		return "Nothing was kept from this interactive session: it did not end through a Wardyn stop, and recording is off on this deployment"
	}
	return "Nothing is kept from this interactive session, and recording is off on this deployment"
}

// execOutputCapture asks the runner that serves run whether it can capture an exec's output
// (runner.Capabilities.ExecOutputUncaptured): uncaptured is true for a runner that cannot, whose runs keep no tail, so a
// read says the output was not captured instead of serving an empty, complete one. The runner is the run's own: the
// self-hosted runner it was bound to, else the executor its pool named, else the executor that holds its sandbox, or before
// the create the one its class routes to (runner.ExecOutputReporter), else this deployment's executor. A run that is not
// recorded is captured whatever its runner says (the recorder wraps only a recorded run's exec) unless its runner records
// whatever it is asked (runnerRecordsUnasked). A self-hosted runner or named executor whose capabilities cannot be obtained
// now (offline, or no replica can reach it) leaves the answer to this deployment's executor, as does an executor that
// holds the sandbox or takes the class but cannot be asked, so a recorded run keeps its recording path and an unrecorded
// one keeps its tail. known is false only when this deployment's executor cannot be asked: the answer is then neither
// "captured" nor "uncaptured". A recorded recording-only run (types.RecordingOutputOnly, stored at dispatch) is uncaptured
// whatever its runner says: no copy of its output reaches a log, and its recording alone holds it.
func (s *Server) execOutputCapture(ctx context.Context, run types.AgentRun) (uncaptured, known bool) {
	if run.RecordingOutput == types.RecordingOutputOnly && run.NotRecorded == "" {
		return true, true
	}
	switch {
	case run.RunnerID != nil:
		if pc, err := s.runnerStreamCapabilities(ctx, *run.RunnerID); err == nil {
			return pc.ExecOutputUncaptured && (run.NotRecorded == "" || runnerRecordsUnasked(pc)), true
		}
	case run.RunnerPoolExecutor != "":
		if f, ok := s.executorFacts(ctx, run.RunnerPoolExecutor); ok {
			return f.ExecOutputUncaptured && run.NotRecorded == "", true
		}
	default:
		if r, ok := s.cfg.Runner.(runner.ExecOutputReporter); ok {
			if u, known := r.ExecOutputUncapturedFor(ctx, run.SandboxRef, s.runLaunchClass(ctx, run)); known {
				return u && run.NotRecorded == "", true
			}
		}
	}
	if s.cfg.Runner == nil {
		return false, true
	}
	caps, err := s.cfg.Runner.Capabilities(ctx)
	if err != nil {
		return false, false
	}
	return caps.ExecOutputUncaptured && run.NotRecorded == "", true
}

// runnerRecordsUnasked is a self-hosted runner older than per-run recording,
// which records by its own setting whatever its organisation asks
// (runner.TargetFacts.RecordsUnasked): a run marked not recorded is recorded
// there anyway.
func runnerRecordsUnasked(pc placementCaps) bool {
	sub, ok := pc.impl.(*remote.Substrate)
	if !ok {
		return false
	}
	c, ok := sub.Caps()
	return ok && c.Support.SessionRecording && !c.Support.RecordPerRun
}

// execOutputUncaptured is true when run's runner does not say it captures: it
// keeps no tail and writes no row for a runner that cannot capture or that
// cannot be asked.
func (s *Server) execOutputUncaptured(ctx context.Context, run types.AgentRun) bool {
	uncaptured, known := s.execOutputCapture(ctx, run)
	return uncaptured || !known
}

// tailUnsealed reports whether this process holds runID's tail and it is still
// open to writes: the finisher has not sealed it.
func (s *Server) tailUnsealed(runID uuid.UUID) bool {
	e := s.tailFor(runID)
	if e == nil {
		return false
	}
	e.fmu.Lock()
	defer e.fmu.Unlock()
	return !e.finished
}

// readStoredRunOutput reads runID's row, checking its erasure tombstone in the
// same transaction. A deployment with no run-output store has none.
func (s *Server) readStoredRunOutput(ctx context.Context, runID uuid.UUID) (store.RunOutput, bool, error) {
	st, _ := s.cfg.Store.(store.RunOutputStore)
	if st == nil {
		return store.RunOutput{}, false, nil
	}
	return st.GetRunOutput(ctx, runID)
}

// readStoredRunOutputMeta is readStoredRunOutput without the output's bytes when the store can leave them out; the
// row's OutputLen is then its length.
func (s *Server) readStoredRunOutputMeta(ctx context.Context, runID uuid.UUID) (store.RunOutput, bool, error) {
	if rr, ok := s.cfg.Store.(store.RunOutputRowReader); ok {
		return rr.GetRunOutputMeta(ctx, runID)
	}
	return s.readStoredRunOutput(ctx, runID)
}

// runOutputExpiredNow reports whether run ended longer ago than WARDYN_RUN_OUTPUT_RETENTION_DAYS, so a missing row
// is a deleted one. The window is counted on the database's clock (dbNow), which stamps ended_at, and that clock is
// read only for an ended run with a window set. An error is that clock not answering; each caller says what it then
// does.
func (s *Server) runOutputExpiredNow(ctx context.Context, run types.AgentRun) (bool, error) {
	if s.cfg.RunOutputRetention <= 0 || run.EndedAt == nil {
		return false, nil
	}
	now, err := s.dbNow(ctx)
	if err != nil {
		return false, err
	}
	return now.Sub(*run.EndedAt) > s.cfg.RunOutputRetention, nil
}
