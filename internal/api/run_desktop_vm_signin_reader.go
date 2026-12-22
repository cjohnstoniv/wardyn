// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// vmSignInReader is the one re-read a run's recorded desktop streams on this replica share: every
// vmSignInRecheck it reads the run's sign-in mark, take overs and desktop sign-in once for all of
// them, not once per stream. The first stream to watch starts it and the last to close stops it.
// A read that fails, is late, or is still in flight at the next recheck takes each open stream's own
// hold, as each stream's own read did. A read that answers ends a stream's own hold only if it began
// after that stream joined, so no stream records on a read older than it. Each stream's first two
// reads stay its own (watchVMSignIn). Server.vmSignInMu guards every field but apply.
type vmSignInReader struct {
	s        *Server
	src      *vmSignInWatch                  // whose run and stores the reads use; it may have closed since
	streams  map[*vmSignInWatch]vmSignInJoin // the run's open streams
	reads    uint64                          // reads begun
	answered uint64                          // the last read that answered
	reading  bool                            // a read is in flight
	end      context.CancelFunc              // stops the reader
	apply    sync.Mutex                      // held while a read's answer, or a recheck's hold on a read in flight, is applied
}

// vmSignInJoin is a stream's place at its run's reader: ctx is the stream's own, and after is the
// number of reads begun before it joined, none of which ends its hold.
type vmSignInJoin struct {
	ctx   context.Context
	after uint64
}

// watch joins the stream to its run's shared re-read until ctx ends.
func (w *vmSignInWatch) watch(ctx context.Context) {
	if w == nil {
		return
	}
	r := w.s.joinVMSignIn(ctx, w)
	context.AfterFunc(ctx, func() { w.s.leaveVMSignIn(r, w) })
}

// joinVMSignIn adds w to its run's reader, starting one when the run has none. A stream that also reads
// desktop sign-ins becomes the one the reads use, so joining never narrows what a stream is checked for.
func (s *Server) joinVMSignIn(ctx context.Context, w *vmSignInWatch) *vmSignInReader {
	s.vmSignInMu.Lock()
	defer s.vmSignInMu.Unlock()
	r := s.vmSignInReaders[w.run.ID]
	if r == nil {
		rctx, end := context.WithCancel(context.WithoutCancel(s.cfg.BaseCtx))
		r = &vmSignInReader{s: s, src: w, streams: map[*vmSignInWatch]vmSignInJoin{}, end: end}
		if s.vmSignInReaders == nil {
			s.vmSignInReaders = map[uuid.UUID]*vmSignInReader{}
		}
		s.vmSignInReaders[w.run.ID] = r
		go r.watch(rctx)
	} else if r.src.sg == nil && w.sg != nil {
		r.src = w
	}
	r.streams[w] = vmSignInJoin{ctx: ctx, after: r.reads}
	return r
}

// leaveVMSignIn drops w from r, and stops r once no stream is left. When the reads used w, an open
// stream takes its place, one that also reads desktop sign-ins if w did: leaving never narrows a read.
func (s *Server) leaveVMSignIn(r *vmSignInReader, w *vmSignInWatch) {
	s.vmSignInMu.Lock()
	defer s.vmSignInMu.Unlock()
	delete(r.streams, w)
	if len(r.streams) == 0 {
		r.end()
		delete(s.vmSignInReaders, w.run.ID)
	} else if r.src == w {
		for o := range r.streams {
			if o.sg != nil || w.sg == nil {
				r.src = o
				break
			}
		}
	}
}

// watch rechecks every vmSignInRecheck until ctx ends. s.vmSignInTick, when set, replaces the ticker
// (tests).
func (r *vmSignInReader) watch(ctx context.Context) {
	var tick <-chan time.Time
	if r.s.vmSignInTick == nil {
		t := time.NewTicker(vmSignInRecheck)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			r.recheck(ctx, nil)
		case done := <-r.s.vmSignInTick:
			r.recheck(ctx, done)
		}
	}
}

// recheck re-reads on a goroutine of its own, bounded by vmSignInReadWait, so a read that stalls
// never keeps a stream recording: one still unanswered at the next recheck holds every open stream,
// as a failed or late one does, until a re-read answers. A stream that has closed (its ctx ended)
// takes no hold. done, when set, is closed once this recheck's read has answered, or at once when
// one was still in flight or the reader has stopped (tests).
func (r *vmSignInReader) recheck(ctx context.Context, done chan struct{}) {
	finish := func() {
		if done != nil {
			close(done)
		}
	}
	if ctx.Err() != nil {
		finish()
		return
	}
	r.s.vmSignInMu.Lock()
	stalled, src := r.reading, r.src
	if !stalled {
		r.reading = true
		r.reads++
	}
	n := r.reads
	r.s.vmSignInMu.Unlock()
	if stalled {
		r.holdInFlight(n)
		finish()
		return
	}
	go func() {
		defer finish()
		rctx, cancel := context.WithTimeout(ctx, cmp.Or(r.s.vmSignInWait, vmSignInReadWait))
		defer cancel()
		if err := src.syncRun(rctx); err != nil {
			r.hold()
		} else {
			r.apply.Lock()
			r.s.vmSignInMu.Lock()
			r.answered = n
			r.s.vmSignInMu.Unlock()
			for _, w := range r.open(n) {
				w.holdUnread(false)
			}
			r.apply.Unlock()
		}
		r.s.vmSignInMu.Lock()
		r.reading = false
		r.s.vmSignInMu.Unlock()
	}()
}

// hold takes each open stream's own hold.
func (r *vmSignInReader) hold() {
	for _, w := range r.open(0) {
		w.holdUnread(true)
	}
}

// holdInFlight is hold for a recheck that found read n in flight. It is applied after any answer to n:
// a stream that answer released is not held again on it.
func (r *vmSignInReader) holdInFlight(n uint64) {
	r.apply.Lock()
	defer r.apply.Unlock()
	r.s.vmSignInMu.Lock()
	ws := make([]*vmSignInWatch, 0, len(r.streams))
	for w, j := range r.streams {
		if j.ctx.Err() == nil && (r.answered < n || j.after >= n) {
			ws = append(ws, w)
		}
	}
	r.s.vmSignInMu.Unlock()
	for _, w := range ws {
		w.holdUnread(true)
	}
}

// open lists the streams whose ctx has not ended and, when n is set, that joined before read n
// began. It is taken under the lock and used after it: a hold writes audit rows.
func (r *vmSignInReader) open(n uint64) []*vmSignInWatch {
	r.s.vmSignInMu.Lock()
	defer r.s.vmSignInMu.Unlock()
	ws := make([]*vmSignInWatch, 0, len(r.streams))
	for w, j := range r.streams {
		if j.ctx.Err() == nil && (n == 0 || j.after < n) {
			ws = append(ws, w)
		}
	}
	return ws
}
