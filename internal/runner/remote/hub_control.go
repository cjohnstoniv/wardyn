// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Revoke ends the active session after H3 has durably revoked the runner row.
// Stored-row verification on every new connection enforces the durable gate;
// this method alone is intentionally not a substitute for that transaction.
func (h *Hub) Revoke(ctx context.Context, id uuid.UUID) error {
	return h.endWithControl(ctx, id, runnerwire.TypeRevoked, "runner_revoked", nil, "")
}

// Goaway forces the next connection through full admission, for replica drain
// or an administrative session reset. It does not revoke the registered key.
func (h *Hub) Goaway(ctx context.Context, id uuid.UUID) error {
	return h.endWithControl(ctx, id, runnerwire.TypeGoaway, "fresh_session_required", nil, "")
}

// GoawaySession is Goaway for one fresh session (the id Admission.BeginInventory was given): it ends id's
// session only while it is still that one, so a caller that decided on an older session never ends the
// session that replaced it, nor cancels the admission that may be bringing it up.
func (h *Hub) GoawaySession(ctx context.Context, id uuid.UUID, session string) error {
	return h.endWithControl(ctx, id, runnerwire.TypeGoaway, "fresh_session_required", nil, session)
}

// GoawayAll sends every session Goaway, as after runners are switched off.
func (h *Hub) GoawayAll(ctx context.Context) error {
	h.mu.Lock()
	ids := slices.Collect(maps.Keys(h.sessions))
	h.mu.Unlock()
	// Concurrently: each Goaway may wait out its own 1 s bound on a stalled link, and the caller
	// (the runners settings write) waits for all of them.
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { errs[i] = h.Goaway(ctx, id) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Online reports whether id's current session reached its own READY and its
// peer is still up. A session in transition holds its slot and reads offline
// rather than making the caller wait for it. A current-activity check also
// holds the slot, across a store round trip, but moves nothing: the peer it
// verified is read from activityPeer, so a connected runner stays online. A peer whose authority deadline is
// reached on the clock now (equality included) reads offline, whether or not its expiry has run yet.
func (h *Hub) Online(id uuid.UUID) bool {
	h.mu.Lock()
	s := h.sessions[id]
	h.mu.Unlock()
	if s == nil {
		return false
	}
	if !s.mu.TryLock() {
		p := s.activityPeer.Load()
		return p != nil && p.Online() && s.readyID.Load() != nil && !h.authorityLapsed(s, p)
	}
	defer s.mu.Unlock()
	return s.peer != nil && s.peer.Online() && s.readyFor(s.id) && !h.authorityLapsed(s, s.peer)
}

// endWithControl ends id's session with a control frame. With only set, it ends the session only while it still
// serves that peer, and with session set only while it is still that fresh session: a caller that decided on an
// older session's state must not end the one that replaced it.
func (h *Hub) endWithControl(ctx context.Context, id uuid.UUID, kind runnerwire.Type, reason string, only *runnerwire.Peer, session string) error {
	h.mu.Lock()
	s := h.sessions[id]
	h.mu.Unlock()
	if s == nil {
		return nil
	}
	if !s.mu.TryLock() {
		if only == nil && session == "" {
			// An admission holds the slot, perhaps stalled on a durable call or a dead link: end it now rather
			// than after its own timeouts.
			s.activityPeer.Store(nil) // a pending revoke reads offline, as it did before an activity check could hold the slot
			if abort := s.abort.Load(); abort != nil {
				(*abort)()
			}
		}
		// Bound to a peer or session, wait for the holder instead of cancelling it: it may be a reconnect
		// replacing the session this call was made for, or an activity check, the resume timer or Close.
		s.mu.Lock()
	}
	var revoked string // the session a REVOKED end drops the holder row of, once the slot is released
	defer func() {
		if revoked != "" {
			h.dropHolder(id, revoked) // it never resumes: every new connection is checked against the stored row
		}
	}()
	defer s.mu.Unlock()
	if s.peer == nil || (only != nil && s.peer != only) || (session != "" && s.id != session) {
		return nil
	}
	if kind == runnerwire.TypeRevoked {
		revoked = s.id
	}
	s.readyID.Store(nil)
	s.link.suspend(s.peer)
	defer s.peer.Close()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// The bound closes the link: a send queued behind a stalled write returns
	// only once the link is down.
	defer context.AfterFunc(ctx, s.peer.Close)()
	payload, err := runnerwire.Marshal(runnerwire.Reason{Reason: reason})
	if err != nil {
		return err
	}
	// Best effort: the session is suspended and the deferred Close ends the link either way. A peer
	// inside the resume window may be dead, so its Send can fail with DeadlineExceeded, net.ErrClosed or
	// ErrRunnerOffline, and none of those leaves the runner any less revoked.
	if err := s.peer.Send(ctx, runnerwire.Frame{Type: kind, Payload: payload}); err != nil {
		slog.DebugContext(ctx, "runner control frame not delivered", slog.String("runner", id.String()), slog.String("reason", reason), slog.Any("err", err))
	}
	return nil
}

// hubClock is the Hub's clock for authority deadlines and the recheck schedule. Tests use a controlled one.
type hubClock interface {
	Now() time.Time
	// AfterFunc runs f in its own goroutine once d has passed, as time.AfterFunc does; stop cancels it.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }

// authorityResetBound bounds the reset frame's write to a session whose authority expired; it closes regardless.
const authorityResetBound = time.Second

// peerAuthority is one live peer's authority deadline: the start of the last read that confirmed its runner's row as
// claimed, plus maxUnconfirmedAuthority. Its timer is bound to that peer alone, so it never ends a replacement.
// Fields under Hub.mu.
type peerAuthority struct {
	deadline time.Time
	stop     func() bool
	// expired is set once, at the deadline; nothing re-arms or clears it.
	expired bool
}

// armAuthority sets auth's deadline and arms its timer, stopping the one it replaces. The caller holds h.mu.
func (h *Hub) armAuthority(peer *runnerwire.Peer, auth *peerAuthority, deadline time.Time) {
	if auth.stop != nil {
		auth.stop()
	}
	auth.deadline = deadline
	auth.stop = h.clock.AfterFunc(deadline.Sub(h.clock.Now()), func() { h.authorityDue(peer, auth) })
}

// confirmAuthority moves the deadline of each session in live whose runner rows (read from readAt) shows claimed.
// A row left out, a failed read, or any other state moves nothing. Nor does a read that ends at or past a session's
// deadline: that session's authority has expired, and a late answer never revives it.
func (h *Hub) confirmAuthority(live map[*runnerwire.Peer]liveSession, rows map[uuid.UUID]types.Runner, readAt time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now, deadline := h.clock.Now(), readAt.Add(maxUnconfirmedAuthority)
	for peer, ls := range live {
		row, ok := rows[ls.id]
		if cur, still := h.live[peer]; !ok || row.State != types.RunnerClaimed || !still || cur.auth != ls.auth ||
			ls.auth.expired || !now.Before(ls.auth.deadline) || !deadline.After(ls.auth.deadline) {
			continue
		}
		h.armAuthority(peer, ls.auth, deadline)
	}
}

// errAuthorityLapsed refuses a session whose authority deadline was reached before its admission finished.
var errAuthorityLapsed = fmt.Errorf("%w: the runner's registration was not confirmed within the bound", runnerwire.ErrNotReady)

// authorityLapsed reports whether peer's authority has ended: fenced by authorityDue, or past its deadline with the
// timer not yet run. A peer the Hub does not track reports false. The caller does not hold h.mu.
func (h *Hub) authorityLapsed(s *hubSession, peer *runnerwire.Peer) bool {
	if s.fenced.Load() == peer {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ls, ok := h.live[peer]
	return ok && (ls.auth.expired || !h.clock.Now().Before(ls.auth.deadline))
}

// ready makes peer READY on link, for a fresh session's READY and a resumed session alike, only if peer's authority
// deadline is still ahead on the clock at that moment (equality is past it), decided under the link's lock: a timer
// running late never lets the gate open, and a refused peer never passes through READY. authorityDue marks the
// peer expired before it takes that lock to close the gate, so a READY that wins the race is closed right after.
// A session built outside a Hub (unit tests of configureAdmission) has no authority to check.
func (s *hubSession) ready(link *Link, peer *runnerwire.Peer) error {
	if s.hub == nil {
		return link.Ready(peer)
	}
	err := link.readyIf(peer, func() bool { return s.hub.authorized(peer) })
	if err != nil && s.hub.authorityLapsed(s, peer) {
		// The expiry's reset may close the peer before this READY; the refusal is still its lapsed authority.
		return errAuthorityLapsed
	}
	return err
}

// authorized reports whether peer is tracked and its authority deadline is still ahead.
func (h *Hub) authorized(peer *runnerwire.Peer) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls, ok := h.live[peer]
	return ok && !ls.auth.expired && h.clock.Now().Before(ls.auth.deadline)
}

// authorityDue ends peer's session once its authority deadline is reached (equality included), unless a read moved
// the deadline first. It fences the session before any write: dispatch stops at once, the peer reads offline and
// cannot be made READY or resumed. It then sends GOAWAY (runnerwire.ReasonAuthorityUnconfirmed) under its own short
// bound and closes the peer. Unread is not revoked: the runner keeps its key and reconnects with a fresh session,
// which admission lets in only on a read of its row as claimed.
func (h *Hub) authorityDue(peer *runnerwire.Peer, auth *peerAuthority) {
	h.mu.Lock()
	ls, ok := h.live[peer]
	if !ok || ls.auth != auth || auth.expired || h.clock.Now().Before(auth.deadline) {
		h.mu.Unlock()
		return
	}
	auth.expired = true
	ls.s.fenced.Store(peer)
	h.mu.Unlock()
	ls.s.activityPeer.CompareAndSwap(peer, nil)
	ls.link.suspend(peer)
	slog.WarnContext(h.ctx, "runner session ended: its registration could not be confirmed within the bound; it may reconnect",
		slog.String("runner", ls.id.String()), slog.Duration("bound", maxUnconfirmedAuthority))
	go h.resetPeer(peer)
}

// resetPeer sends peer GOAWAY (ReasonAuthorityUnconfirmed), best effort under authorityResetBound, and closes it.
func (h *Hub) resetPeer(peer *runnerwire.Peer) {
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	defer h.clock.AfterFunc(authorityResetBound, func() { cancel(); peer.Close() })()
	defer peer.Close()
	payload, err := runnerwire.Marshal(runnerwire.Reason{Reason: runnerwire.ReasonAuthorityUnconfirmed})
	if err == nil {
		err = peer.Send(ctx, runnerwire.Frame{Type: runnerwire.TypeGoaway, Payload: payload})
	}
	if err != nil {
		slog.DebugContext(ctx, "runner reset frame not delivered", slog.Any("err", err))
	}
}
