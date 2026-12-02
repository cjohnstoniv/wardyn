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
	st.finalSeen, st.known, st.fed = false, false, false
	switch {
	case first && st.hasCursor && st.curGen == a:
		b.started, b.next, b.rel, b.relOK, b.first = true, st.curOff, st.curOff, true, 0
	case first && !st.hasCursor:
	default:
		b.discard()
		b.started, b.relOK, b.restarts = false, false, true
	}
}

// readLive reads generation A from this process's tail, or from the chunks another replica wrote.
func (st *outputStream) readLive(ctx context.Context) {
	a, ok := st.authority(ctx)
	if !ok || a == 0 {
		return
	}
	st.switchGen(a)
	s := st.s
	cs := s.captureStore()
	if e := s.tailFor(st.id); e != nil && (cs == nil || e.gen == a) {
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
	rng, err := cs.ReadRunOutputChunksFrom(ctx, st.id, a, st.readFrom(), runOutputStreamRead)
	if errors.Is(err, store.ErrRunOutputErased) {
		s.fenceRunOutput(st.id)
		return
	}
	if err != nil {
		return
	}
	if rng.Unaligned {
		st.endNow = true
		return
	}
	reason := "trimmed"
	for _, seg := range rng.Segments {
		st.lb.feed(seg.Start, seg.Bytes, time.Now(), true, reason)
		reason = "dropped"
	}
}

// readTail feeds the line buffer from e's ring and reports whether more is waiting. It never includes the masker's
// holdback: the finisher flushes it into the ring before the tail is finished.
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
		p = append(p, e.ring.buf[from-front:min(total, from+runOutputStreamRead)-front]...)
	}
	if e.ring.wake == nil {
		e.ring.wake = make(chan struct{})
	}
	st.wake = e.ring.wake
	e.mw.mu.Unlock()
	e.fmu.Lock()
	finished, incomplete := e.finished, e.incomplete
	e.fmu.Unlock()
	if len(p) > 0 {
		st.lb.feed(from, p, time.Now(), true, "trimmed")
	}
	if finished && st.s.captureStore() == nil && from+int64(len(p)) >= total {
		st.total, st.known, st.complete = total, true, !incomplete && !dropped
	}
	return len(p) > 0 && from+int64(len(p)) < total
}

// observeRow reads the fence's final-row read. Once a row is captured it is the only source: when it cannot be
// served to this reader, whatever is buffered is discarded and the stream ends incomplete, never falling back to a
// tail or to chunks.
func (st *outputStream) observeRow(ctx context.Context, cur types.AgentRun, row store.RunOutput, found bool) {
	if !found || row.CapturedAt == nil {
		return
	}
	st.finalSeen = true
	a, ok := st.authority(ctx)
	if !ok || !st.servableRow(cur, row, a) {
		st.endNow = true
		return
	}
	total := *row.TotalBytes
	st.total, st.known = total, true
	if st.fed {
		return
	}
	st.fed = true
	b := &st.lb
	st.switchGen(a)
	b.rewind(st.hasCursor && st.curGen == a, st.curOff)
	if b.started && b.next > total {
		st.endNow = true // a cursor ahead of the capture's total
		return
	}
	st.complete = !row.Incomplete && !row.CaptureGap
	b.feed(total-int64(len(row.Output)), row.Output, time.Now(), false, "trimmed")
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
