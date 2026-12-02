// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// judgedSendHook, when set by a test, runs after a create or a revive was judged on its session's caps and before
// it is sent on that session.
var judgedSendHook func()

// pinnedCaps is the caps of sess, the pinned session a create or a revive is then sent on, so the call is judged on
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

// pinCaps pins the session a create is sent on and reads that session's caps (pinnedCaps). Offline, or with no
// caps known for that session, the create is refused as the runner being offline, which a later try retries.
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
