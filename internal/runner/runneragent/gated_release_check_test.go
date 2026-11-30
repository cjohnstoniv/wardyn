// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"errors"
	"strings"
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

// CheckRelease is asked again after the substrate answers success: a refusal then is the answer, worded so
// it does not claim the release did not apply, and the substrate was called once.
func TestGatedReleaseVerbsAskCheckReleaseAgainAfterTheCall(t *testing.T) {
	for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
		t.Run(method, func(t *testing.T) {
			sub := newGatedSub(true)
			h := newGatedHarness(t, sub)
			asked := 0
			cfg := h.d.cfg
			cfg.CheckRelease = func(context.Context, string) error {
				asked++
				if asked == 1 {
					return nil
				}
				return runnerwire.Refuse("this run may not start its agent: the organisation contained it")
			}
			d, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			h.d = d
			_, err = h.call(t, method, h.release("fake-ref"))
			var we *runnerwire.Error
			if !errors.As(err, &we) || we.Code != runnerwire.CodeRefused || !strings.Contains(we.Message, "may already be released") || !strings.Contains(we.Message, "organisation contained") {
				t.Fatalf("%s = %v; want a plain refusal saying the release may have applied", method, err)
			}
			if asked != 2 || len(sub.released)+len(sub.awaited) != 1 {
				t.Fatalf("CheckRelease asked %d times, substrate called %d times; want 2 and 1", asked, len(sub.released)+len(sub.awaited))
			}
		})
	}
}
