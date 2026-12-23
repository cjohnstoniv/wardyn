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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	runOutputStreamMaxLine = 16 << 10  // a longer line is split
	runOutputStreamRead    = 64 << 10  // the most bytes one read takes from a source
	runOutputStreamPend    = 512 << 10 // the most bytes held between two releases; a source is not read past it
	runOutputStreamEvents  = 8192      // the most events held between two releases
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
	partLive bool // the partial line holds such a byte: it keeps live set across releases until it goes out
	pendB    int  // bytes fed and not released: the partial line and the items
	gaps     bool // a gap or restart was queued, so the stream cannot be complete
	restarts bool // the next feed opens with a restarted gap
}

// discard drops the partial line and every unreleased item, as a history change requires. A restarted gap the client
// was not sent yet opens the next feed instead.
func (b *lineBuf) discard() {
	b.restarts = b.restarts || slices.ContainsFunc(b.items, func(it streamItem) bool { return it.reason == "restarted" })
	clear(b.part)
	b.part, b.items, b.live, b.partLive, b.pendB, b.gaps = nil, nil, false, false, 0, b.relGaps
}

// rewind drops what is unreleased and points the buffer at the last released byte, or at the client's cursor
// when nothing was released and the cursor names this capture; with neither, the next feed starts the stream.
func (b *lineBuf) rewind(resume bool, off int64) {
	b.discard()
	switch {
	case b.relOK:
		b.started, b.next = true, b.rel
	case resume:
		b.started, b.next, b.rel, b.relOK, b.first, b.restarts = true, off, off, true, 0, false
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

// emitPart queues the whole partial line as one event: at a line end, before a gap, and at the end of the capture,
// where a trailing sequence that never became a whole UTF-8 character goes out as it is (JSON sends each such byte
// as U+FFFD, as GET /output does for the same bytes).
func (b *lineBuf) emitPart() {
	b.live = b.live || b.partLive
	b.partLive = false
	b.items = append(b.items, streamItem{output: true, offset: b.partAt, end: b.partAt + int64(len(b.part)), text: string(b.part)})
	clear(b.part)
	b.part = nil
}

// splitPart queues the partial line at a boundary that is not a line end, its size or the linger, holding back a
// trailing UTF-8 character that has not arrived whole so no character is cut across two events. The held bytes
// stay the partial line, unreleased and counted in pendB, and start the next event; a partial line that is all
// such bytes waits for the next byte or for the end of the capture.
func (b *lineBuf) splitPart() {
	k := utf8Held(b.part)
	if k == len(b.part) {
		return
	}
	held := slices.Clone(b.part[len(b.part)-k:])
	b.part = b.part[:len(b.part)-k]
	at, live := b.partAt+int64(len(b.part)), b.partLive
	b.emitPart()
	if k > 0 {
		b.part, b.partAt, b.partLive = held, at, live
	}
}

// utf8Held is how many trailing bytes of p begin a UTF-8 character that has not arrived whole: 0 to 3. Bytes that can
// never become a character are not held.
func utf8Held(p []byte) int {
	for i := len(p) - 1; i >= 0 && i > len(p)-utf8.UTFMax; i-- {
		if utf8.RuneStart(p[i]) {
			if utf8.FullRune(p[i:]) {
				return 0
			}
			return len(p) - i
		}
	}
	return 0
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
		b.pendB += n
		b.partLive = b.partLive || live
		b.next += int64(n)
		p = p[n:]
		if b.part[len(b.part)-1] == '\n' {
			b.emitPart()
		} else if len(b.part) >= runOutputStreamMaxLine {
			b.splitPart()
		}
	}
}

// fit is the prefix of p, whose first byte is offset start, that the buffer may take now: within what it may hold
// between two releases, in bytes and in events. It follows feed exactly, so every event feed would queue is counted: a
// restart, a gap and the partial line it flushes, each line end and each split of an over-long line (with the bytes of
// a character the split holds back), and the one slot the partial line left over will take when it goes out. A source
// is read no further than this, so a fast writer cannot grow the buffer faster than it is released.
func (b *lineBuf) fit(start int64, p []byte) []byte {
	limit := runOutputStreamEvents - len(b.items)
	cost, part, from := 0, len(b.part), 0
	prior := b.part[max(0, len(b.part)-(utf8.UTFMax-1)):] // the partial line's last bytes, which a split right away may hold
	switch {
	case b.restarts:
		cost, part, prior = 1, 0, nil
	case b.started && start > b.next:
		cost = 1
		if part > 0 {
			cost++
		}
		part, prior = 0, nil
	case b.started && start < b.next:
		if skip := b.next - start; skip < int64(len(p)) {
			from = int(skip)
		} else {
			return p // nothing of it is new
		}
	}
	if cost+slot(part) > limit {
		return nil
	}
	end := min(len(p), from+max(0, runOutputStreamPend-b.pendB))
	for i := from; i < end; i++ {
		switch part++; {
		case p[i] == '\n':
			cost, part = cost+1, 0
		case part >= runOutputStreamMaxLine:
			last := p[max(from, i+2-utf8.UTFMax) : i+1]
			if len(last) < utf8.UTFMax-1 {
				last = append(slices.Clone(prior), last...)
			}
			cost, part = cost+1, utf8Held(last)
		}
		if cost+slot(part) > limit {
			return p[:i]
		}
	}
	return p[:end]
}

// slot is the event a partial line of n bytes will take when it goes out.
func slot(n int) int {
	if n > 0 {
		return 1
	}
	return 0
}

// room is how many bytes the buffer may still take; zero pauses the stream's reads.
func (b *lineBuf) room() int {
	if len(b.items)+slot(len(b.part)) >= runOutputStreamEvents {
		return 0
	}
	return max(0, runOutputStreamPend-b.pendB)
}

// lingered emits a partial line that has waited a full linger.
func (b *lineBuf) lingered(now time.Time) {
	if len(b.part) > 0 && now.Sub(b.since) >= runOutputStreamLinger {
		b.splitPart()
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

	rowSeen    bool      // a final row was fed from: a later read that is not that row ends the stream
	rowCap     time.Time // the row's revision (captured_at), which names it
	rowStart   int64     // the capture offset of the row's first byte, and the offset just past its last
	rowEnd     int64
	rowNext    int64 // the offset of the next row byte to read
	pendTail   bool  // an unreleased byte was read from this process's tail
	pendChunks bool  // an unreleased byte was read from chunks another replica wrote
	recovered  bool  // the run's chunks include a recovery's (sticky: a terminal run never serves them)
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
// rule, the stored row and its erasure, and the deployment's kept-output switch. read is the row read: the whole row
// for GET /output, its metadata for the stream, which takes the bytes later in slices. afterRule, when set, runs between
// the rule and the row read and returns false once it has answered. It answers and returns ok false on a refusal.
func (s *Server) runOutputReadable(w http.ResponseWriter, r *http.Request, run types.AgentRun,
	read func(context.Context, uuid.UUID) (store.RunOutput, bool, error), afterRule func() bool) (row store.RunOutput, found, ok bool) {
	if s.refuseDataOutReader(w, r, run, "output", dataOutKeepsOutputMsg, s.isSecurityOperator(r.Context())) {
		return row, false, false
	}
	if afterRule != nil && !afterRule() {
		return row, false, false
	}
	row, found, err := read(r.Context(), run.ID)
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
	if _, _, ok := s.runOutputReadable(w, r, run, s.readStoredRunOutputMeta, nil); !ok {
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
	if !st.finalSeen && cur.State.IsTerminal() && st.termSince.IsZero() {
		st.termSince = time.Now()
	}
	held := !st.capturePinned(ctx)
	if !held {
		hold, end := st.sourceAllowed(ctx, cur)
		held = hold
		st.endNow = st.endNow || end
	}
	if held && !st.endNow {
		if !st.settled(cur) {
			return false // nothing is written on an authority or a source that could not be established now
		}
		st.endNow = true
	}
	st.lb.lingered(now)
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
	st.lb.items, st.lb.live, st.lb.pendB = nil, st.lb.partLive, len(st.lb.part) // a partial line read from a source keeps needing coverage until it is out
	if !st.lb.live {
		st.pendTail, st.pendChunks = false, false
	}
	if end {
		// The end names the authoritative boundary the stream reached, whether or not an output event moved it: the
		// last released offset of this capture, or 0 for a capture that was empty and read to its end. An end forced after
		// the buffer was discarded keeps the last delivered or input cursor: it must not advertise, or skip, what it withheld.
		switch {
		case st.lb.relOK && st.lb.gen > 0:
			st.cursor = fmt.Sprintf("%d:%d", st.lb.gen, st.lb.rel)
		case !st.endNow && st.lb.gen > 0 && st.lb.started && st.known && st.total == 0 && st.lb.next == 0 && len(st.lb.part) == 0:
			st.cursor = fmt.Sprintf("%d:%d", st.lb.gen, st.lb.next)
		}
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
	if st.settled(cur) {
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

// settled is whether a terminal run's capture stayed unfinished for the settle bound. The bound is for waiting for a
// capture: once a final row exists it is drained under the release and connection limits alone.
func (st *outputStream) settled(cur types.AgentRun) bool {
	return !st.finalSeen && cur.State.IsTerminal() && !st.termSince.IsZero() && time.Since(st.termSince) >= runOutputStreamSettle
}

// capturePinned re-reads the run's current capture generation at the release and reports whether this tick may write.
// A generation that cannot be read, or is zero, holds the tick: what is buffered is dropped and re-read from the last
// released byte. A generation other than the buffer's restarts the buffer on it. Either way nothing is written.
func (st *outputStream) capturePinned(ctx context.Context) bool {
	a, ok := st.authority(ctx)
	switch {
	case !ok || a == 0:
		st.holdBack()
		return false
	case a != st.lb.gen:
		st.switchGen(a)
		return false
	}
	return true
}

// holdBack drops what is buffered and points the stream back at the last released byte, so the next reads fetch it
// again from the source: nothing is lost by holding a release.
func (st *outputStream) holdBack() {
	st.lb.rewind(st.hasCursor && st.curGen == st.lb.gen, st.curOff)
	st.fed = false
	st.pendTail, st.pendChunks = false, false
}

// sourceAllowed re-applies, at the release, the rules GET /output applies before it serves a source, to the bytes
// buffered from it: a memory-only tail serves nothing past its TTL, and shared chunks serve nothing of a terminal run
// past retention on the database's clock, nor a recovery's chunks. An expired source ends the stream incomplete; a
// source that cannot be established now, a clock that cannot be read, or recovered chunks of a terminal run hold the
// release, and nothing is emitted on a guess.
func (st *outputStream) sourceAllowed(ctx context.Context, cur types.AgentRun) (hold, end bool) {
	s := st.s
	if !st.lb.live {
		return false, false
	}
	if st.pendTail && s.runOutputStore() == nil {
		e := s.tailForRead(st.id)
		if e == nil {
			return false, true
		}
		e.mw.mu.Lock()
		expired := e.ring.expired
		e.mw.mu.Unlock()
		if expired {
			return false, true
		}
	}
	if st.pendChunks && cur.State.IsTerminal() {
		if sharedChunksWithheld(cur, st.recovered) {
			return true, false
		}
		switch expired, err := s.runOutputExpiredNow(ctx, cur); {
		case err != nil:
			return true, false
		case expired:
			return false, true
		}
	}
	return false, false
}

// capturedAll is whether the capture is final and every byte up to its total is in the release. A partial line at
// the end goes out with it.
func (st *outputStream) capturedAll() bool {
	if !st.known || !st.lb.started || st.lb.next != st.total || (st.fed && st.rowNext < st.rowEnd) {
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
	row, found, err := s.readStoredRunOutputMeta(ctx, st.id)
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
	if !s.ownsRunOrSponsorOrAdmin(r, cur) || s.portalRunReachable(r.Context(), cur) != nil || s.admittedTokenGone(r.Context()) {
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
