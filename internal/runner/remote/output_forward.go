// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// outputForward is one run's sink-less output opens on their way to its launcher, under Substrate.mu.
type outputForward struct {
	attempting bool          // an attempt is running
	ready      *readyForward // a stream the launcher accepted, for the runner's next retry
	refusedAt  time.Time     // the last refusal; zero for none
	waitSince  time.Time     // the first LauncherWait read since the last other answer; zero for none
	touched    time.Time     // the last open
	ceiling    time.Duration // forwardWaitCeiling as read when the entry was made, for its expiry timers
}

// readyForward is a stream the launcher accepted for an open at offset, over its own peer WebSocket.
type readyForward struct {
	offset int64
	st     *runnerwire.Stream
	peer   *runnerwire.Peer
}

func (r *readyForward) drop() {
	if r == nil {
		return
	}
	r.st.Abort(runnerwire.ResetCancelled)
	r.peer.Close()
}

// outputForwarder is this Substrate's Link and peer client when a sink-less output open may be forwarded: a Link
// routed through the holder view, with the launcher read set. Both are nil otherwise.
func (s *Substrate) outputForwarder() (*Link, *PeerTransport) {
	l, ok := s.t.(*Link)
	if !ok || s.opts.RunOutputLauncher == nil {
		return nil, nil
	}
	if pt := l.peerTransport(); pt != nil {
		return l, pt
	}
	return nil, nil
}

// forwardOpen answers, at once, a runner's output open for run id that found no sink here. It never waits: it runs
// on the session's read loop. A ready forward at the open's offset is taken and copied; a refusal in the last
// forwardRefusedFor refuses; otherwise an attempt starts, unless one is running or forwardMaxAttempts are, and the
// open is answered capacity so the runner retries at the same offset. A run beyond forwardMaxPending tracked runs
// is answered capacity at once, with no entry made.
func (s *Substrate) forwardOpen(l *Link, pt *PeerTransport, st *runnerwire.Stream, id uuid.UUID, o runnerwire.Open) error {
	now := time.Now()
	s.mu.Lock()
	f := s.forwards[id]
	if f == nil {
		if len(s.forwards) >= forwardMaxPending {
			s.mu.Unlock()
			return runnerwire.ErrOpenCapacity
		}
		f = s.newForward(id)
	}
	f.touched = now
	r := f.ready
	f.ready = nil
	if r != nil && r.offset == o.Offset {
		s.mu.Unlock()
		go copyForward(st, r)
		return nil
	}
	refused := !f.refusedAt.IsZero() && now.Sub(f.refusedAt) < forwardRefusedFor
	if !refused && !f.attempting && s.attemptsRunning() < forwardMaxAttempts {
		f.attempting = true
		go s.forwardAttempt(l, pt, id, o)
	}
	s.mu.Unlock()
	r.drop() // a stream opened at another offset than this open's
	if refused {
		return ErrUnsupportedStream
	}
	return runnerwire.ErrOpenCapacity
}

// attemptsRunning counts the forward attempts under way. The caller holds s.mu; the entries are bounded by
// forwardMaxPending.
func (s *Substrate) attemptsRunning() int {
	n := 0
	for _, f := range s.forwards {
		if f.attempting {
			n++
		}
	}
	return n
}

// newForward adds run id's entry and arms its expiry, off the session's read loop. The caller holds s.mu.
func (s *Substrate) newForward(id uuid.UUID) *outputForward {
	f := &outputForward{touched: time.Now(), ceiling: forwardWaitCeiling}
	s.forwards[id] = f
	time.AfterFunc(f.ceiling, func() { s.expireForward(id, f) })
	return f
}

// expireForward drops f once it has gone its ceiling without an open and holds no attempt or stream, and
// otherwise looks again when it could first be due.
func (s *Substrate) expireForward(id uuid.UUID, f *outputForward) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forwards[id] != f {
		return
	}
	idle := f.ceiling - time.Since(f.touched)
	if f.attempting || f.ready != nil || idle > 0 {
		time.AfterFunc(max(idle, f.ceiling/10), func() { s.expireForward(id, f) })
		return
	}
	delete(s.forwards, id)
}

// forwardAttempt runs one attempt for run id under forwardAttemptTimeout and records what it found: a ready
// stream, a refusal, or nothing, so the next retry starts a new attempt.
func (s *Substrate) forwardAttempt(l *Link, pt *PeerTransport, id uuid.UUID, o runnerwire.Open) {
	ctx, cancel := context.WithTimeout(context.Background(), forwardAttemptTimeout)
	defer cancel()
	ready, refused := s.tryForward(ctx, l, pt, id, o)
	s.mu.Lock()
	f := s.forwards[id]
	if f == nil {
		f = s.newForward(id)
	}
	f.attempting = false
	if refused {
		f.refusedAt = time.Now()
	}
	stale := f.ready
	if ready != nil {
		f.ready = ready
		time.AfterFunc(forwardReadyFor, func() { s.dropReady(id, ready) })
	} else {
		stale = nil
	}
	s.mu.Unlock()
	stale.drop()
}

// dropReady resets r if no retry took it.
func (s *Substrate) dropReady(id uuid.UUID, r *readyForward) {
	s.mu.Lock()
	f := s.forwards[id]
	mine := f != nil && f.ready == r
	if mine {
		f.ready = nil
	}
	s.mu.Unlock()
	if mine {
		r.drop()
	}
}

// waitFor records one launcher read for run id: a LauncherWait starts the wait clock or reports it past
// forwardWaitCeiling; any other answer clears it.
func (s *Substrate) waitFor(id uuid.UUID, wait bool) (over bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.forwards[id]
	if f == nil {
		return false
	}
	switch {
	case !wait:
		f.waitSince = time.Time{}
	case f.waitSince.IsZero():
		f.waitSince = now
	case now.Sub(f.waitSince) >= forwardWaitCeiling:
		f.waitSince = time.Time{} // answered as LauncherNone
		return true
	}
	return false
}

// tryForward reads the run's launcher and, when it is another replica, opens the runner's output there on this
// replica's session. It answers the launcher's accepted stream, or whether the open is refused for now.
func (s *Substrate) tryForward(ctx context.Context, l *Link, pt *PeerTransport, id uuid.UUID, o runnerwire.Open) (*readyForward, bool) {
	at, err := s.opts.RunOutputLauncher(ctx, id)
	if err != nil {
		return nil, false
	}
	switch at.State {
	case LauncherNone:
		s.waitFor(id, false)
		return nil, true
	case LauncherWait:
		return nil, s.waitFor(id, true)
	}
	s.waitFor(id, false)
	if at.ReplicaID == pt.Self() {
		return nil, true // the launcher is this replica, and it has no sink for the run
	}
	l.mu.Lock()
	runnerID := l.runner
	l.mu.Unlock()
	// HeldHere, not Online: the open is forwarded from this replica's own session, the one the view names here.
	route, ok := l.holder()
	if !ok || route.ReplicaID != pt.Self() || !l.HeldHere() {
		return nil, false
	}
	fp, err := pt.openOutput(ctx, runnerID, PeerRoute{ReplicaID: at.ReplicaID, PeerURL: at.PeerURL, SessionID: route.SessionID}, id)
	if err != nil {
		re := (*peerRefusedError)(nil)
		return nil, errors.As(err, &re) && re.class == "no_sink"
	}
	fst, err := fp.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: o.Target, Offset: o.Offset})
	if err != nil {
		fp.Close()
		re := (*runnerwire.ResetError)(nil)
		return nil, errors.As(err, &re) && re.Code == runnerwire.ResetRefused
	}
	return &readyForward{offset: o.Offset, st: fst, peer: fp}, false
}

// forwardPassHook, when set by a test, runs in copyForward's watch once either stream has ended, before the watch
// passes that end's reset on; fwd is the holder's stream to the launcher.
var forwardPassHook atomic.Pointer[func(fwd *runnerwire.Stream)]

// copyForward copies the runner's output stream to the launcher's and passes an end or a reset each way: the
// launcher half-closes its side at once, as receiveOutput does, and the runner's EOF half-closes the launcher's. A
// copy that fails resets the other stream with the reset that ended its own (passedReset), so a refusal reaches the
// runner as a refusal whichever of the copies and the watch sees it first. The launcher's peer WebSocket ends with
// the copy.
func copyForward(runnerSt *runnerwire.Stream, r *readyForward) {
	defer r.peer.Close()
	go peerCopy(runnerSt, r.st)
	go func() {
		from, to := r.st, runnerSt
		select {
		case <-r.st.Done():
		case <-runnerSt.Done():
			from, to = runnerSt, r.st
		}
		if h := forwardPassHook.Load(); h != nil {
			(*h)(r.st)
		}
		if re := (*runnerwire.ResetError)(nil); errors.As(from.Err(), &re) {
			to.Abort(re.Code)
		}
	}()
	if _, err := io.Copy(r.st, runnerSt); err != nil {
		runnerSt.Abort(passedReset(r.st))
		r.st.Abort(passedReset(runnerSt))
		return
	}
	_ = r.st.CloseWrite()
	t := time.NewTimer(forwardReadyFor)
	defer t.Stop()
	select {
	case <-r.st.Done():
	case <-r.peer.Done():
	case <-t.C:
	}
}
