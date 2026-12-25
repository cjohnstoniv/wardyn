// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// judgedSendHook, when set by a test, runs after a call was judged on its session's caps (pinCaps) and before it is
// sent on that session.
var judgedSendHook func()

// pinnedCaps is the caps of sess, the pinned session a call is then sent on, so the call is judged on
// the caps of the runner process that decodes it. A session replaced between this read and the send fails the send
// instead (a pin reaches its own session only), so a spec is never sent to a session it was not judged for, whose
// older decoder could drop a field the spec relies on. Another replica's session answers at its own door
// (holderCaps), never through a holder read afresh. This replica's session answers the caps it reported, and none
// once another session is bound to publish caps; a Link attached by Attach (the loopback) binds none.
func (s *Substrate) pinnedCaps(ctx context.Context, sess session) (runnerwire.Caps, bool) {
	if pp, ok := sess.(*peerPinned); ok {
		return s.holderCaps(ctx, pp.pt, pp.runner, pp.route)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if pin, ok := sess.(pinnedPeer); ok && s.capsPeer != nil && s.capsPeer != pin.p {
		return runnerwire.Caps{}, false
	}
	if s.caps == nil {
		return runnerwire.Caps{}, false
	}
	return *s.caps, true
}

// pinCaps pins the session a call is sent on and reads that session's caps (pinnedCaps). Offline, or with no caps
// known for that session, the call is refused as the runner being offline, which a later try retries (a teardown
// queues it).
func (s *Substrate) pinCaps(ctx context.Context) (session, runnerwire.Caps, error) {
	if !s.t.Online() {
		return nil, runnerwire.Caps{}, errOffline
	}
	sess, err := s.pin(ctx)
	if err != nil {
		return nil, runnerwire.Caps{}, err
	}
	c, ok := s.pinnedCaps(ctx, sess)
	if !ok {
		return nil, runnerwire.Caps{}, fmt.Errorf("%w: no capabilities reported yet", runner.ErrRunnerOffline)
	}
	return sess, c, nil
}

// replaceOutcome is a sent replace_proxy's error for the caller. Only the runner's own answer can say the old proxy was
// left untouched: with none received (the link dropped, or ctx ended), the runner may have replaced or stopped it.
func replaceOutcome(err error) error {
	var answered *runnerwire.Error
	if err == nil || errors.As(err, &answered) {
		return err
	}
	return fmt.Errorf("%w: no answer from the runner: %w", runner.ErrProxyReplaceFailed, err)
}

// refCallFenced is refCall acting for policy generation gen (0 names none, and the wire omits it). The generation is
// decided on the caps of the session the call is sent on (pinCaps): it goes only when that session's own caps carry
// ProxyFence, so it is never dropped on a predecessor's caps for a replacement that reads it, nor sent on a
// replacement's caps to a predecessor that would not.
func (s *Substrate) refCallFenced(ctx context.Context, method, ref string, gen int, result any) error {
	if gen == 0 {
		return s.refCall(ctx, method, ref, result)
	}
	if err := s.own(ref); err != nil {
		return err
	}
	sess, c, err := s.pinCaps(ctx)
	if err != nil {
		return err
	}
	if !c.ProxyFence {
		gen = 0
	}
	if judgedSendHook != nil {
		judgedSendHook()
	}
	return sess.Call(ctx, method, runnerwire.RefArgs{Ref: ref, PolicyGeneration: gen}, result)
}

// HeldCaps is what the holder answers the door method caps with (ServeHolderMethod): the caps the session that
// method was authorised for reported, read under the lock that publishes them. None when ctx names no such session
// of this runner, or once another session is bound to publish caps, so a replacement that attached while the method
// ran is never answered for the session the caller pinned.
func (s *Substrate) HeldCaps(ctx context.Context) (runnerwire.Caps, bool) {
	pin, ok := ctx.Value(pinnedSendKey{}).(pinnedPeer)
	if l, isLink := s.t.(*Link); !ok || !isLink || pin.l != l || pin.p == nil {
		return runnerwire.Caps{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.capsPeer != pin.p || s.caps == nil {
		return runnerwire.Caps{}, false
	}
	return *s.caps, true
}
