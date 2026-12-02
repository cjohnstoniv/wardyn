// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GET /runs/{id}/output/stream: a run's stdout as Server-Sent Events, one event per line (docs/operations/streaming-output.md).
// Bytes are read from the one authoritative capture (run_output_stream_source.go), held in a line buffer, and
// released at most once per runOutputStreamRelease, each release behind a fence that re-checks, on fresh reads,
// everything the opening checked. The stream is never wider than GET /runs/{id}/output at any moment.

// The stream's timers are variables so tests can shrink them.
var (
	runOutputStreamRelease = time.Second      // how often buffered lines are released, behind the fence
	runOutputStreamLinger  = time.Second      // a partial line goes out once this long passes with no newline
	runOutputStreamPoll    = time.Second      // how often another replica's chunks are read
	runOutputStreamSettle  = 30 * time.Second // how long a terminal run's capture may stay unfinished before the stream ends incomplete
)

const (
	runOutputStreamMaxLine = 16 << 10 // a longer line is split
	runOutputStreamRead    = 64 << 10 // the most bytes one read takes from a source
)

// streamItem is one event waiting for its release: an output line, or a gap.
type streamItem struct {
	output   bool
	offset   int64 // output: the line's first byte
	end      int64 // output: the offset just past it
	text     string
	from, to int64 // gap
	reason   string
}

// lineBuf turns the bytes of one capture into lines. Bytes arrive with their offsets; a jump in offsets is a gap.
type lineBuf struct {
	gen      int64
	started  bool  // next is set
	next     int64 // the offset just past the last byte fed
	first    int64 // the offset the stream began at; 0 when it resumed at a cursor
	rel      int64 // the offset just past the last byte released, valid when relOK
	relOK    bool
	relGaps  bool // a released item was a gap
	part     []byte
	partAt   int64
	since    time.Time // when part began
	items    []streamItem
	live     bool // an unreleased byte came from a tail or from chunks
	gaps     bool // a gap or restart was queued, so the stream cannot be complete
	restarts bool // the next feed opens with a restarted gap
}

// discard drops the partial line and every unreleased item, as a history change requires.
func (b *lineBuf) discard() {
	clear(b.part)
	b.part, b.items, b.live, b.gaps = nil, nil, false, b.relGaps
}

// rewind drops what is unreleased and points the buffer at the last released byte, or at the client's cursor
// when nothing was released and the cursor names this capture; with neither, the next feed starts the stream.
func (b *lineBuf) rewind(resume bool, off int64) {
	b.discard()
	switch {
	case b.relOK:
		b.started, b.next = true, b.rel
	case resume:
		b.started, b.next, b.rel, b.relOK, b.first = true, off, off, true, 0
	default:
		b.started = false
	}
}

// released notes what a release wrote.
func (b *lineBuf) released(it streamItem) {
	if it.output {
		b.rel, b.relOK = it.end, true
		return
	}
	b.rel, b.relOK, b.relGaps = it.to, true, true
}

func (b *lineBuf) emitPart() {
	b.items = append(b.items, streamItem{output: true, offset: b.partAt, end: b.partAt + int64(len(b.part)), text: string(b.part)})
	clear(b.part)
	b.part = nil
}

// feed adds p, whose first byte is offset start of capture b.gen. reason names the gap when start is not where
// the last byte ended.
func (b *lineBuf) feed(start int64, p []byte, now time.Time, live bool, reason string) {
	if b.restarts {
		b.restarts, b.gaps = false, true
		b.items = append(b.items, streamItem{from: start, to: start, reason: "restarted"})
		b.started, b.next = true, start
	}
	switch {
	case !b.started:
		b.started, b.next, b.first = true, start, start
	case start > b.next:
		if len(b.part) > 0 {
			b.emitPart()
		}
		b.items = append(b.items, streamItem{from: b.next, to: start, reason: reason})
		b.gaps, b.next = true, start
	case start < b.next:
		skip := b.next - start
		if skip >= int64(len(p)) {
			return
		}
		p = p[skip:]
	}
	b.live = b.live || live
	for len(p) > 0 {
		if len(b.part) == 0 {
			b.partAt, b.since = b.next, now
		}
		room := runOutputStreamMaxLine - len(b.part)
		n := len(p)
		if i := bytes.IndexByte(p, '\n'); i >= 0 && i+1 <= room {
			n = i + 1
		} else if n > room {
			n = room
		}
		b.part = append(b.part, p[:n]...)
		b.next += int64(n)
		p = p[n:]
		if b.part[len(b.part)-1] == '\n' || len(b.part) >= runOutputStreamMaxLine {
			b.emitPart()
		}
	}
}

// lingered emits a partial line that has waited a full linger.
func (b *lineBuf) lingered(now time.Time) {
	if len(b.part) > 0 && now.Sub(b.since) >= runOutputStreamLinger {
		b.emitPart()
	}
}

// outputStream is one open GET /runs/{id}/output/stream.
type outputStream struct {
	s         *Server
	w         http.ResponseWriter
	r         *http.Request
	rc        *http.ResponseController
	deadline  func(time.Time) error
	cut       *streamCut
	id        uuid.UUID
	principal string
	openedAt  time.Time
	actorType types.ActorType
	actor     string
	security  bool

	hasCursor bool
	curGen    int64 // the cursor's generation and offset
	curOff    int64
	cursor    string // the last cursor released, or the one the client sent

	lb        lineBuf
	finalSeen bool // a captured final row exists: it is the only source from now on
	fed       bool // the final row's bytes were fed
	known     bool // total is the capture's final total: a servable final row, or a finished tail with no capture store
	total     int64
	wake      <-chan struct{}
	lastPoll  time.Time
	termSince time.Time
	endNow    bool // end incomplete at the next release, serving nothing more
	complete  bool // the final capture was not incomplete or a capture gap
}

// parseOutputCursor reads a "<gen>:<offset>" cursor: two non-negative decimals of at most 19 digits.
func parseOutputCursor(v string) (gen, off int64, ok bool) {
	g, o, found := strings.Cut(v, ":")
	if !found {
		return 0, 0, false
	}
	var out [2]int64
	for i, f := range []string{g, o} {
		if f == "" || len(f) > 19 || strings.Trim(f, "0123456789") != "" {
			return 0, 0, false
		}
		n, err := strconv.ParseInt(f, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		out[i] = n
	}
	return out[0], out[1], true
}

// runOutputReadable is the read gate GET /runs/{id}/output and its stream share after the run's own gate: the data-out
// rule, the stored row and its erasure, and the deployment's kept-output switch. afterRule, when set, runs between the
// rule and the row read and returns false once it has answered. It answers and returns ok false on a refusal.
func (s *Server) runOutputReadable(w http.ResponseWriter, r *http.Request, run types.AgentRun, afterRule func() bool) (row store.RunOutput, found, ok bool) {
	if s.refuseDataOutReader(w, r, run, "output", dataOutKeepsOutputMsg, s.isSecurityOperator(r.Context())) {
		return row, false, false
	}
	if afterRule != nil && !afterRule() {
		return row, false, false
	}
	row, found, err := s.readStoredRunOutput(r.Context(), run.ID)
	switch {
	case errors.Is(err, store.ErrRunOutputErased):
		s.fenceRunOutput(run.ID)
		writeErrorReason(w, http.StatusNotFound, reasonRunOutputErased, "this run's output was erased")
		return row, false, false
	case err != nil:
		writeServerError(w, r, "read run output", err)
		return row, false, false
	}
	if s.cfg.ExecOutputTailOff {
		writeErrorReason(w, http.StatusConflict, reasonRunOutputOff,
			"this deployment keeps no run output (WARDYN_EXEC_OUTPUT_TAIL=off)")
		return row, false, false
	}
	return row, found, true
}

// handleRunOutputStream serves GET /api/v1/runs/{id}/output/stream. Whoever may read GET /runs/{id}/output may
// follow it, and the stream stops the moment that stops being true.
func (s *Server) handleRunOutputStream(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	admitted, admittedAt := time.Now(), s.cfg.Now().UTC()
	ar, endOpening, issuer := s.runEventsOpening(r)
	run, ok := s.runEventsOpeningRun(w, ar, id, issuer)
	endOpening()
	if !ok {
		return
	}
	if _, _, ok := s.runOutputReadable(w, r, run, nil); !ok {
		return
	}
	cursor, hasCursor, ok := s.streamOpeningRefusals(w, r, run)
	if !ok {
		return
	}
	actorType, actor := actorFromRequest(r)
	_, principal := actorFromRequest(r)
	release, ok := s.runEvents.openStream(runEventStreamer{actorType, principal})
	if !ok {
		s.refuse(w, r, authz.Deny(authz.ReasonEventStreamCap, id.String(),
			fmt.Sprintf("too many open event streams (max %d) — close one and retry", maxRunEventStreams)).OnRun(id))
		return
	}
	defer release()
	ctx, w, cut, stop, refusal := s.runEventsIssuerCut(r, w, id, principal, admitted, admittedAt)
	defer stop()
	if refusal != nil {
		writeErrorReason(w, refusal.status, refusal.reason, refusal.msg)
		return
	}
	rc := http.NewResponseController(w)
	st := &outputStream{s: s, w: w, r: r, rc: rc, cut: cut, id: id, principal: principal, actorType: actorType, actor: actor,
		openedAt: s.cfg.Now().UTC(), security: s.isSecurityOperator(r.Context()), cursor: cursor}
	st.deadline = rc.SetWriteDeadline
	if cut != nil {
		st.deadline = cut.SetWriteDeadline // refused once the stream is cut or ended: the batch stops
	}
	if st.hasCursor = hasCursor; hasCursor {
		st.curGen, st.curOff, _ = parseOutputCursor(cursor)
	} else {
		st.cursor = "0:0"
	}
	if err := st.write(func() error { return openEventStream(w, rc) }); err != nil {
		return
	}
	st.run(ctx)
}

// streamOpeningRefusals are the refusals only the stream makes, after the shared gate and before a slot is taken. It
// answers and returns ok false on one.
func (s *Server) streamOpeningRefusals(w http.ResponseWriter, r *http.Request, run types.AgentRun) (cursor string, hasCursor, ok bool) {
	id := run.ID
	switch {
	case run.Interactive:
		writeErrorReason(w, http.StatusConflict, reasonRunOutputInteractive, "this run is interactive: it has no command output to stream")
		return "", false, false
	case s.execOutputUncaptured(r.Context(), run):
		writeErrorReason(w, http.StatusConflict, reasonRunOutputNotCaptured, runOutputUnavailableMsg)
		return "", false, false
	case (!run.State.IsTerminal() || s.tailUnsealed(id)) && s.refuseUncovered(w, r, id, "runs.output.stream"):
		return "", false, false
	case !run.State.IsTerminal() && s.tailFor(id) == nil && !s.streamChunksKept():
		writeErrorReason(w, http.StatusConflict, reasonRunOutputNotKept, "no output is kept for this run")
		return "", false, false
	}
	cursor = cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("cursor"))
	if cursor != "" {
		if _, _, valid := parseOutputCursor(cursor); !valid {
			writeErrorReason(w, http.StatusBadRequest, reasonRunOutputCursorInvalid, "cursor must be <generation>:<offset>, two numbers")
			return "", false, false
		}
	}
	return cursor, cursor != "", true
}

// write runs fn under the batch's write deadline and clears it after.
func (st *outputStream) write(fn func() error) error {
	if err := st.deadline(time.Now().Add(cmp.Or(st.s.runEvents.write, runEventsWrite))); err != nil && st.cut != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	if err := st.rc.Flush(); err != nil {
		return err
	}
	if err := st.deadline(time.Time{}); err != nil && st.cut != nil {
		return err
	}
	return nil
}

// run is the stream's loop. Each tick reads the source, runs the fence and releases what passed it.
func (st *outputStream) run(ctx context.Context) {
	s := st.s
	daemon := ctx
	if s.cfg.BaseCtx != nil {
		daemon = s.cfg.BaseCtx
	}
	hold := time.NewTimer(cmp.Or(s.runEvents.hold, runEventsHold))
	defer hold.Stop()
	beat := time.NewTicker(cmp.Or(s.runEvents.beat, runEventsBeat))
	defer beat.Stop()
	tick := time.NewTicker(runOutputStreamRelease)
	defer tick.Stop()
	for {
		select {
		case <-st.wake:
			st.wake = nil
			st.readLive(ctx)
		case <-tick.C:
			if done := st.step(ctx); done {
				return
			}
		case <-beat.C:
			if st.write(func() error { _, err := fmt.Fprint(st.w, ": keepalive\n\n"); return err }) != nil {
				return
			}
		case <-hold.C:
			return
		case <-ctx.Done():
			return
		case <-daemon.Done():
			return
		}
	}
}

// step is one tick: read, fence, release, and end when the capture is final. It reports whether the stream is over.
func (st *outputStream) step(ctx context.Context) (done bool) {
	now := time.Now()
	if !st.finalSeen && !st.endNow {
		st.readLive(ctx)
	}
	cur, ok := st.fence(ctx)
	if !ok {
		return true
	}
	st.lb.lingered(now)
	if !st.finalSeen && cur.State.IsTerminal() && st.termSince.IsZero() {
		st.termSince = time.Now()
	}
	end, complete := st.endDecision(cur)
	if st.endNow {
		st.lb.discard()
	}
	if st.lb.live && !st.coverageHolds(ctx) {
		return true
	}
	if err := st.write(func() error { return st.release(end, complete, cur.State) }); err != nil {
		return true
	}
	return end
}

// release writes every unreleased item, then the end event when end is set.
func (st *outputStream) release(end, complete bool, state types.RunState) error {
	var sb strings.Builder
	for _, it := range st.lb.items {
		st.lb.released(it)
		if it.output {
			st.cursor = fmt.Sprintf("%d:%d", st.lb.gen, it.end)
			data, _ := json.Marshal(map[string]any{"offset": it.offset, "text": it.text})
			fmt.Fprintf(&sb, "id: %s\nevent: output\ndata: %s\n\n", st.cursor, data)
			continue
		}
		data, _ := json.Marshal(map[string]any{"from": it.from, "to": it.to, "reason": it.reason})
		fmt.Fprintf(&sb, "event: gap\ndata: %s\n\n", data)
	}
	st.lb.items, st.lb.live = nil, false
	if end {
		data, _ := json.Marshal(map[string]any{"state": state, "cursor": st.cursor, "complete": complete})
		fmt.Fprintf(&sb, "id: %s\nevent: end\ndata: %s\n\n", st.cursor, data)
	}
	_, err := fmt.Fprint(st.w, sb.String())
	return err
}

// endDecision is whether the stream ends at this release, and whether it ends complete. Partial lines are held
// back from an end that is not forced until they are out.
func (st *outputStream) endDecision(cur types.AgentRun) (end, complete bool) {
	if st.endNow {
		return true, false
	}
	if cur.State.IsTerminal() && !st.termSince.IsZero() && time.Since(st.termSince) >= runOutputStreamSettle {
		return true, false
	}
	if !cur.State.IsTerminal() || !st.capturedAll() {
		return false, false
	}
	if !st.finalSeen {
		st.lb.live = true // an end read from a tail needs coverage as its bytes do
	}
	return true, st.complete && !st.lb.gaps && st.lb.first == 0
}

// capturedAll is whether the capture is final and every byte up to its total is in the release. A partial line at
// the end goes out with it.
func (st *outputStream) capturedAll() bool {
	if !st.known || !st.lb.started || st.lb.next < st.total {
		return false
	}
	if len(st.lb.part) > 0 {
		st.lb.emitPart()
	}
	return true
}

// fence re-checks, on fresh reads, everything the opening checked. It reports false, with nothing more written, when
// the stream must end: the pending bytes are dropped, never flushed, and the reconnect meets the opening gate.
func (st *outputStream) fence(ctx context.Context) (types.AgentRun, bool) {
	s := st.s
	cur, err := s.cfg.Store.GetRun(ctx, st.id)
	if err != nil {
		return cur, false
	}
	row, found, err := s.readStoredRunOutput(ctx, st.id)
	if errors.Is(err, store.ErrRunOutputErased) {
		s.fenceRunOutput(st.id)
		return cur, false
	}
	if err != nil {
		return cur, false
	}
	st.observeRow(ctx, cur, row, found)
	if allowed, rule, err := s.dataOutAllows(ctx, cur, st.security); err != nil {
		return cur, false
	} else if !allowed {
		s.auditDataOutDenied(ctx, st.id, st.actorType, st.actor, "output.stream", rule)
		return cur, false
	}
	return cur, st.stillAuthorized(cur)
}

// coverageHolds is the fence's masking check, for a release that holds a byte read from a tail or from chunks
// (or an end read from a tail). A miss is audited and ends the stream.
func (st *outputStream) coverageHolds(ctx context.Context) bool {
	if st.s.maskCovered(ctx, st.id) {
		return true
	}
	st.s.auditUncovered(ctx, st.id, st.actorType, st.actor, "runs.output.stream")
	return false
}

// stillAuthorized is the fence's authority check on cur: a fresh authorization, not only a revocation check.
func (st *outputStream) stillAuthorized(cur types.AgentRun) bool {
	s, r := st.s, st.r
	if !s.ownsRunOrSponsorOrAdmin(r, cur) || s.portalRunReachable(r.Context(), cur) != nil {
		return false
	}
	if st.cut != nil {
		return true // an issuer portal's grant, session, identity and pin are held by its cut, every beat
	}
	if s.sessionRevokedSince(r, st.principal, st.openedAt) || s.delegationEndedSince(r) {
		return false
	}
	return true
}
