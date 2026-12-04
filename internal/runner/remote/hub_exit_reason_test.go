// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import "testing"

// A claimed runner's AUTH_OK says this organisation reads AgentExit.Reason, so the runner may send it.
func TestHub_AuthOKExitReason(t *testing.T) {
	eachTransport(t, func(t *testing.T, realWire bool) {
		f := newInventoryFixture(t, realWire)
		if _, ok, _ := f.open(t, nil); !ok.ExitReason {
			t.Fatal("AUTH_OK does not say the organisation reads an agent exit's reason")
		}
	})
}
