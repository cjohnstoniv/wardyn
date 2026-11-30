// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// Config's CheckRelease runs before the substrate for both release verbs, on the local ref: a refusal goes
// to the wire as itself, a plain refusal and never a gate code, and the substrate gets no call.
func TestGatedReleaseVerbsAskCheckReleaseFirst(t *testing.T) {
	for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
		t.Run(method, func(t *testing.T) {
			sub := newGatedSub(true)
			h := newGatedHarness(t, sub)
			var asked []string
			cfg := h.d.cfg
			cfg.CheckRelease = func(_ context.Context, ref string) error {
				asked = append(asked, ref)
				return runnerwire.Refuse("this run may not start its agent: the organisation contained it")
			}
			d, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			h.d = d
			_, err = h.call(t, method, h.release("fake-ref"))
			if gatedCode(err) != runnerwire.CodeRefused {
				t.Fatalf("%s = %v; want a plain refusal", method, err)
			}
			if len(asked) != 1 || asked[0] != "fake-ref" {
				t.Fatalf("CheckRelease saw %q; want the local ref once", asked)
			}
			if len(sub.released)+len(sub.awaited) != 0 || h.journal != 0 || h.refCall != 0 {
				t.Fatalf("a refused %s reached the substrate (%d) or the journal (%d, %d)", method, len(sub.released)+len(sub.awaited), h.journal, h.refCall)
			}
		})
	}
}
