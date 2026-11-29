// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"fmt"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// sessionCaps is a handler whose caps publish only from the session attached last (Substrate). attachSession binds
// every session it attaches, so a session's own caps publish and a replaced session's late ones never do.
type sessionCaps interface {
	attachCaps(peer *runnerwire.Peer, resumed bool)
	handleSessionCaps(from *runnerwire.Peer, ev runnerwire.Event)
}

var _ sessionCaps = (*Substrate)(nil)

// AttachSession prepares an authenticated fresh session without admitting calls or
// unsolicited streams. Start drives it; Ready admits dispatch after replay or
// the full PENDING/STATE/spool/READY sequence. Attach retains its loopback API.
func (l *Link) AttachSession(conn runnerwire.Conn, cfg runnerwire.PeerConfig) *runnerwire.Peer {
	return l.attachSession(conn, cfg, false)
}

// attachSession is AttachSession of a fresh or a resumed session. Only the new session's caps publish from here on,
// bound before Start lets any of its events in; a fresh one starts with none, a resumed one keeps them (attachCaps).
// attachCaps takes the substrate's lock under l.mu: the substrate never calls the link while holding its own.
func (l *Link) attachSession(conn runnerwire.Conn, cfg runnerwire.PeerConfig, resumed bool) *runnerwire.Peer {
	l.mu.Lock()
	defer l.mu.Unlock()
	cfg.Org = true
	var self *runnerwire.Peer
	sc, _ := l.h.(sessionCaps)
	if l.h != nil {
		checked := cfg.OnEventChecked
		h := l.h
		cfg.OnEventChecked = func(ev runnerwire.Event) error {
			if checked != nil {
				if err := checked(ev); err != nil {
					return err
				}
			}
			if sc != nil && ev.Kind == runnerwire.EventCaps {
				sc.handleSessionCaps(self, ev)
				return nil
			}
			h.HandleEvent(ev)
			return nil
		}
		cfg.OnOpen = func(s *runnerwire.Stream, o runnerwire.Open) error {
			if !l.HeldHere() {
				return runnerwire.ErrNotReady
			}
			return h.HandleOpen(s, o)
		}
	}
	old := l.peer
	l.peer = runnerwire.NewPeer(conn, cfg)
	self = l.peer
	if sc != nil {
		sc.attachCaps(self, resumed)
	}
	l.ready, l.stated, l.admit = false, false, nil
	if old != nil {
		old.Close()
	}
	return l.peer
}

// Ready admits only the exact peer that completed admission, never a stale
// connection's READY racing a newer attachment.
func (l *Link) Ready(peer *runnerwire.Peer) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.peer != peer || !peer.Online() {
		return fmt.Errorf("%w: superseded session", runnerwire.ErrNotReady)
	}
	l.ready, l.admit = true, nil
	return nil
}

// readyIf is Ready decided under the link's lock: the gate opens only if admit, asked at that moment, says yes.
// A check made just before cannot be overtaken, and a refused peer is never READY, not even for an instant.
func (l *Link) readyIf(peer *runnerwire.Peer, admit func() bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.peer != peer || !peer.Online() {
		return fmt.Errorf("%w: superseded session", runnerwire.ErrNotReady)
	}
	if !admit() {
		return errAuthorityLapsed
	}
	l.ready, l.admit = true, admit
	return nil
}

// readyNow reports whether the gate is open now: ready, and the check it opened under (readyIf), asked again at
// this moment, still says yes, so a peer past its authority deadline admits no work before its expiry has run.
// The caller holds l.mu; admit takes Hub.mu and the Hub's clock, in that order, after it.
func (l *Link) readyNow() bool {
	return l.ready && (l.admit == nil || l.admit())
}

// ReadyPeer is the session Ready admitted, nil while none is admitted and online. A caller that
// keeps it can tell the same session from a reconnect's.
func (l *Link) ReadyPeer() *runnerwire.Peer {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.readyNow() || l.peer == nil || !l.peer.Online() {
		return nil
	}
	return l.peer
}

// Close rejects dispatch immediately and ends the active peer.
func (l *Link) Close() {
	l.mu.Lock()
	l.ready = false
	p := l.peer
	l.mu.Unlock()
	if p != nil {
		p.Close()
	}
}

// stateFinal records that peer's final STATE page reached the org, or that peer resumed a session
// already past it: judging that page is the org's last refusal of a session for an open action.
func (l *Link) stateFinal(peer *runnerwire.Peer) {
	l.mu.Lock()
	if l.peer == peer {
		l.stated = true
	}
	l.mu.Unlock()
}

// requireFresh ends a session past its final STATE page (stateFinal), after a teardown was queued.
// The runner learns of a queued action only from a fresh session's PENDING, sent once at the session's
// start, and judging the final STATE page is the last time the org refuses a session for an open
// action; one queued after that look would otherwise wait for the next reconnect, however far off.
// That holds once the session is READY too: the teardown was queued because its call found the link
// not ready, and nothing in a session that became ready meanwhile carries it. Before the final page,
// the page itself is refused; a link with no live peer has nothing to end, as its next session reads
// the queue.
func (l *Link) requireFresh(ctx context.Context) {
	l.mu.Lock()
	p, stated := l.peer, l.stated
	l.mu.Unlock()
	if p == nil || !stated || !p.Online() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	defer p.Close()
	if payload, err := runnerwire.Marshal(runnerwire.Reason{Reason: "fresh_session_required"}); err == nil {
		_ = p.Send(ctx, runnerwire.Frame{Type: runnerwire.TypeGoaway, Payload: payload})
	}
}

// suspend closes the dispatch gate before a terminal control is written.
func (l *Link) suspend(peer *runnerwire.Peer) {
	l.mu.Lock()
	if l.peer == peer {
		l.ready = false
	}
	l.mu.Unlock()
}

// Send carries LEASE and administrative control on the active session. Under a holder door method (ctx from
// ServeHolderMethod) it sends only on the session that method was authorised for: a session replaced since is
// errOffline, and the frame never reaches its replacement.
func (l *Link) Send(ctx context.Context, frame runnerwire.Frame) error {
	if pin, ok := ctx.Value(pinnedSendKey{}).(pinnedPeer); ok {
		if pin.l != l || l.current() != pin.p || !l.HeldHere() {
			return errOffline
		}
		return pin.p.Send(ctx, frame)
	}
	p := l.current()
	if p == nil || !l.HeldHere() {
		return errOffline
	}
	return p.Send(ctx, frame)
}

// pinnedSendKey carries, in a holder door method's context, the session the method was authorised for.
type pinnedSendKey struct{}
