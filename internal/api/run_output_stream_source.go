// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The stream reads one capture at a time. Offsets are comparable only within one capture, and the capture that
// counts is the run's current generation A, read fresh at every read and every fence (the run_output_captures
// row; with no capture store, the generation of this process's own tail). Only bytes of generation A are ever
// served: a stream whose cursor names another generation, or whose A changes, discards what it buffered and
// restarts on A's kept front. A only grows, so the stream never moves back to an older capture.

// captureStore is the store holding capture generations, or nil with persistence off or a store that keeps none.
func (s *Server) captureStore() store.RunOutputCaptureStore {
	if s.runOutputStore() == nil {
		return nil
	}
	cs, _ := s.cfg.Store.(store.RunOutputCaptureStore)
	return cs
}

// streamChunksKept is whether another replica's chunks can serve a stream: a capture store and a chunk store.
func (s *Server) streamChunksKept() bool {
	_, ok := s.cfg.Store.(store.RunOutputChunkStore)
	return ok && s.captureStore() != nil
}

// takeCaptureGen is the generation of a new capture of runID's stdout. With a capture store it is the store's next
// one, one strictly increasing integer per run on every replica. Without one (persistence off, or a store that keeps
// none) it is a random positive 63-bit value from crypto/rand, random per capture and compared by equality only: a
// collision with a previous cursor's generation after a process restart or reassignment is negligibly probable, and
// zero stays invalid. A failed allocation is logged and does not fail the run: gen 0 stores no offsets, and the
// stream ends incomplete on them.
func (s *Server) takeCaptureGen(ctx context.Context, runID uuid.UUID) int64 {
	if cs := s.captureStore(); cs != nil {
		gen, err := cs.NextRunOutputCapture(ctx, runID)
		if err != nil {
			slog.Warn("wardynd: could not take a run's output capture generation", slog.String("run_id", runID.String()), slog.Any("err", err))
			return 0
		}
		return gen
	}
	for {
		var b [8]byte
		if _, err := crand.Read(b[:]); err != nil {
			return 0
		}
		if gen := int64(binary.BigEndian.Uint64(b[:]) &^ (1 << 63)); gen > 0 {
			return gen
		}
	}
}

// authority is the generation the stream serves now. ok is false when it could not be read this time.
func (st *outputStream) authority(ctx context.Context) (gen int64, ok bool) {
	s := st.s
	if cs := s.captureStore(); cs != nil {
		gen, err := cs.RunOutputCaptureGen(ctx, st.id)
		if errors.Is(err, store.ErrRunOutputErased) {
			s.fenceRunOutput(st.id)
		}
		return gen, err == nil
	}
	if e := s.tailFor(st.id); e != nil {
		return e.gen, true
	}
	return 0, true
}

// readFrom is where the next read starts: just past the last byte fed, or the capture's start.
func (st *outputStream) readFrom() int64 {
	if st.lb.started {
		return st.lb.next
	}
	return 0
}

// switchGen points the line buffer at generation a. A cursor of a is resumed; any other cursor, and any change of
// a mid-stream, discards the buffer, partial line included, and restarts on a's kept front.
func (st *outputStream) switchGen(a int64) {
	b := &st.lb
	if b.gen == a {
		return
	}
	first := b.gen == 0
	b.gen = a
	st.finalSeen, st.known, st.fed, st.rowSeen = false, false, false, false
	switch {
	case first && st.hasCursor && st.curGen == a:
		b.started, b.next, b.rel, b.relOK, b.first = true, st.curOff, st.curOff, true, 0
	case first && !st.hasCursor:
	default:
		b.discard()
		b.started, b.relOK, b.restarts = false, false, true
	}
}

// readLive reads generation A from this process's tail, or from the chunks another replica wrote. It reads nothing
// while the line buffer holds as much as one release may carry: the next release makes room.
func (st *outputStream) readLive(ctx context.Context) {
	if st.finalSeen || st.endNow {
		return // a final row is the only source from the moment it exists
	}
	a, ok := st.authority(ctx)
	if !ok || a == 0 {
		return
	}
	st.switchGen(a)
	s := st.s
	cs := s.captureStore()
	if st.lb.room() == 0 {
		return
	}
	if e := s.tailForRead(st.id); e != nil && e.gen == a {
		for range 16 {
			if !st.readTail(e) {
				break
			}
		}
		return
	}
	if cs == nil || (!st.lastPoll.IsZero() && time.Since(st.lastPoll) < runOutputStreamPoll) {
		return
	}
	st.lastPoll = time.Now()
	rng, err := cs.ReadRunOutputChunksFrom(ctx, st.id, a, st.readFrom(), min(runOutputStreamRead, st.lb.room()))
	if errors.Is(err, store.ErrRunOutputErased) {
		s.fenceRunOutput(st.id)
		return
	}
	if err != nil {
		return
	}
	st.recovered = st.recovered || rng.Recovered
	if rng.Unaligned {
		st.endNow = true
		return
	}
	reason := "trimmed"
	if rng.Preceded {
		reason = "dropped"
	}
	for _, seg := range rng.Segments {
		p := st.lb.fit(seg.Start, seg.Bytes)
		if len(p) > 0 {
			st.lb.feed(seg.Start, p, time.Now(), true, reason)
			st.pendChunks = true
		}
		if len(p) < len(seg.Bytes) {
			break
		}
		reason = "dropped"
	}
}

// readTail feeds the line buffer from e's ring and reports whether more is waiting and fits. It never includes the
// masker's holdback: the finisher flushes it into the ring before the tail is finished.
func (st *outputStream) readTail(e *execOutputTail) (more bool) {
	e.flushIn()
	e.mw.mu.Lock()
	if e.ring.expired {
		e.mw.mu.Unlock()
		return false
	}
	total := e.ring.total
	dropped := e.mw.capture.dropped
	front := total - int64(len(e.ring.buf))
	from := max(st.readFrom(), front)
	var p []byte
	if from < total {
		end := min(total, from+int64(min(runOutputStreamRead, st.lb.room())))
		p = append(p, e.ring.buf[from-front:end-front]...)
	}
	if e.ring.wake == nil {
		e.ring.wake = make(chan struct{})
	}
	st.wake = e.ring.wake
	e.mw.mu.Unlock()
	if from > total {
		// A cursor past everything this capture wrote cannot be one it issued: the stream restarts on its front.
		st.lb.discard()
		st.lb.started, st.lb.relOK, st.lb.restarts = false, false, true
		return true
	}
	e.fmu.Lock()
	finished, incomplete := e.finished, e.incomplete
	e.fmu.Unlock()
	reached := from + int64(len(p))
	p = st.lb.fit(from, p)
	if len(p) > 0 {
		st.lb.feed(from, p, time.Now(), true, "trimmed")
		st.pendTail = true
	}
	if exact := from + int64(len(p)); finished && st.s.captureStore() == nil && exact == total && reached == exact {
		if !st.lb.started || st.lb.restarts { // an empty capture, finished: it starts and ends at its total, a pending restart first
			st.lb.feed(from, nil, time.Now(), true, "trimmed")
		}
		st.total, st.known, st.complete = total, true, !incomplete && !dropped
	}
	return len(p) > 0 && from+int64(len(p)) < total && st.lb.room() > 0
}

// observeRow reads the fence's final-row read. Once a row is captured it is the only source: when it cannot be
// served to this reader, whatever is buffered is discarded and the stream ends incomplete, never falling back to a
// tail or to chunks. The same holds when the row that was being fed disappears (retention) or is replaced by a later
// write. Its bytes are read as the buffer has room for them, a bounded slice at a time, and its incomplete and
// capture-gap marks are read again at every observation.
func (st *outputStream) observeRow(ctx context.Context, cur types.AgentRun, row store.RunOutput, found bool) {
	if !found || row.CapturedAt == nil {
		if st.finalSeen {
			st.endNow = true // the row that authorized this stream's bytes is gone
		}
		return
	}
	a, ok := st.authority(ctx)
	if ok {
		st.switchGen(a) // the buffer is on the authoritative capture before any state of the row is installed
	}
	st.finalSeen = true
	if !ok || !st.servableRow(cur, row, a) {
		st.endNow = true
		return
	}
	total := *row.TotalBytes
	if st.rowSeen && (!row.CapturedAt.Equal(st.rowCap) || total != st.total) {
		st.endNow = true // a later write replaced the row that was being fed
		return
	}
	st.total, st.known = total, true
	st.complete = !row.Incomplete && !row.CaptureGap
	if !st.fed {
		st.fed, st.rowSeen, st.rowCap = true, true, *row.CapturedAt
		n := int64(rowOutputLen(row))
		st.rowStart, st.rowEnd = total-n, total
		b := &st.lb
		b.rewind(st.hasCursor && st.curGen == a, st.curOff)
		if b.started && b.next > total {
			st.endNow = true // a cursor ahead of the capture's total
			return
		}
		st.rowNext = st.rowStart
		if b.started {
			st.rowNext = max(st.rowNext, b.next)
		}
		if n == 0 {
			b.feed(total, nil, time.Now(), false, "trimmed") // an empty capture still starts the stream at its total
		}
	}
	st.feedRow(ctx, row)
}

// rowOutputLen is the length of row's output, whether or not its bytes were read.
func rowOutputLen(row store.RunOutput) int { return max(row.OutputLen, len(row.Output)) }

// feedRow feeds the final row's bytes that the line buffer has room for, each read bounded by what it may take.
func (st *outputStream) feedRow(ctx context.Context, row store.RunOutput) {
	for st.rowNext < st.rowEnd {
		room := st.lb.room()
		if room == 0 {
			return
		}
		data, ok := st.rowBytes(ctx, row, int(min(int64(min(runOutputStreamRead, room)), st.rowEnd-st.rowNext)))
		if !ok {
			return
		}
		p := st.lb.fit(st.rowNext, data)
		if len(p) > 0 {
			st.lb.feed(st.rowNext, p, time.Now(), false, "trimmed")
			st.rowNext += int64(len(p))
		}
		if len(p) < len(data) {
			return
		}
	}
}

// rowBytes is the next n bytes of the final row at rowNext: a slice cut in the database when the store can, else
// from the row as read. It reports false when they could not be read now, and ends the stream when the row is no
// longer the one being fed.
func (st *outputStream) rowBytes(ctx context.Context, row store.RunOutput, n int) ([]byte, bool) {
	off := int(st.rowNext - st.rowStart)
	if rr, ok := st.s.cfg.Store.(store.RunOutputRowReader); ok && row.Output == nil {
		b, found, err := rr.ReadRunOutputSlice(ctx, st.id, st.rowCap, off, n)
		switch {
		case err != nil:
			return nil, false // read again at the next tick
		case !found || len(b) == 0:
			st.endNow = true
			return nil, false
		}
		return b, true
	}
	if off+n > len(row.Output) {
		st.endNow = true
		return nil, false
	}
	return row.Output[off : off+n], true
}

// servableRow is whether this reader may be served row: a stdout capture of generation a with offsets, that
// handleRunOutput would not withhold from this reader either.
func (st *outputStream) servableRow(cur types.AgentRun, row store.RunOutput, a int64) bool {
	if row.Source != "stdout" || row.CaptureGen == nil || *row.CaptureGen != a || row.TotalBytes == nil {
		return false
	}
	_, delegated := audit.DelegationFrom(st.r.Context())
	reader := st.s.recordingReader(st.r, cur) && !delegated
	commandReader := reader || (delegated && portalReadsOwnCommandOutput(st.r, cur))
	return !sourceWithheld(row, reader, commandReader) && !(delegated && portalReadsAsNoRow(cur, row))
}
