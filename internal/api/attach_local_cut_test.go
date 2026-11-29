// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// A local terminal whose person's sign-in is cut while its grant is still in flight reads 4401 and why: the
// authority check evicts the holder and writes the close, and the grant that answers afterwards waits for that
// close to go out before the handler ends.
func TestAttachLocalCutWhileItsGrantIsInFlightCloses4401(t *testing.T) {
	rev := newAttachRevocations()
	rig := newLocalRig(t, localRigOpts{cfg: func(c *Config) { c.SessionRevocations = rev }})
	rig.srv.authorityTest = attachAuthorityTimings{every: authorityTick, lookup: 100 * time.Millisecond}
	release := make(chan struct{})
	rig.srv.localAttachSubs = func(uuid.UUID) localAttachSub { return heldGrantSub{fakeLocalSub: rig.sub, release: release} }
	end := drainLocal(rig.dial(t))
	waitFor(t, "the local holder to register", func() bool { return rig.srv.attachHolderFor(rig.run.ID) != nil })
	if err := rev.CutSessions(context.Background(), holderOwner); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cut to evict the holder", func() bool {
		h := rig.srv.attachHolderFor(rig.run.ID)
		return h != nil && h.evicted.Load()
	})
	close(release)
	var got error
	select {
	case got = <-end:
	case <-time.After(3 * time.Second):
		t.Fatal("the cut local socket is still open")
	}
	var ce websocket.CloseError
	if !errors.As(got, &ce) || ce.Code != attachAuthEndedCode || ce.Reason != attachAuthEndedReason {
		t.Fatalf("the local socket ended with %v, want %d %q", got, attachAuthEndedCode, attachAuthEndedReason)
	}
	waitFor(t, "the session to be recorded detached", func() bool { return len(rig.rows("session.detach")) > 0 })
	rows := rig.rows("session.detach")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"reason":"`+attachAuthEndedReason+`"`) {
		t.Errorf("session.detach rows = %+v, want one with reason %q", rows, attachAuthEndedReason)
	}
}
