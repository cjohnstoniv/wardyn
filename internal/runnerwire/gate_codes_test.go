// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The held-start sentinels come back only from their own codes. A generic refusal, an internal error, a code
// from a newer peer and a reply with no code, which is all an older peer can say, match neither.
func TestGateCodesAreTheOnlyWayToTheGateSentinels(t *testing.T) {
	cases := []struct {
		name        string
		err         *Error
		notReleased bool
		gone        bool
	}{
		{"gate_not_released", &Error{Code: CodeGateNotReleased, Message: "x"}, true, false},
		{"gate_gone", &Error{Code: CodeGateGone, Message: "x"}, false, true},
		{"refused", Refuse("not a sandbox this runner created"), false, false},
		{"internal", ErrorFor(errors.New("boom")), false, false},
		{"a code from a newer peer", &Error{Code: "gate_released_elsewhere", Message: "x"}, false, false},
		{"no code", &Error{Message: "x"}, false, false},
	}
	for _, c := range cases {
		b, err := json.Marshal(Reply{Error: c.err})
		if err != nil {
			t.Fatal(err)
		}
		var rep Reply
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatal(err)
		}
		got := rep.Error.Err()
		if errors.Is(got, runner.ErrGateNotReleased) != c.notReleased || errors.Is(got, runner.ErrGateGone) != c.gone {
			t.Errorf("%s: ErrGateNotReleased=%v ErrGateGone=%v, want %v and %v", c.name, errors.Is(got, runner.ErrGateNotReleased), errors.Is(got, runner.ErrGateGone), c.notReleased, c.gone)
		}
	}
}

// A call the caller's own peer refuses at the pending-call cap is a generic refusal, made before any call id
// exists and before any runner sees it, so it can never read as a certified gate outcome.
func TestCallCapRefusalIsNotAGateOutcome(t *testing.T) {
	a, b := Loopback()
	defer b.Close()
	p := NewPeer(a, PeerConfig{Org: true})
	defer p.Close()
	p.mu.Lock()
	for i := range MaxCalls {
		p.calls[uint32(i*2+1)] = &pendingCall{}
	}
	p.mu.Unlock()
	for _, method := range []string{MethodReleaseGate, MethodAwaitGatedStart} {
		err := p.Call(context.Background(), method, runner.GateRelease{Ref: "runner:x/pod", PodUID: "u", PolicyGeneration: 1}, nil)
		var we *Error
		if !errors.As(err, &we) || we.Code != CodeRefused {
			t.Fatalf("%s at the cap = %v; want a CodeRefused error", method, err)
		}
		if errors.Is(err, runner.ErrGateNotReleased) || errors.Is(err, runner.ErrGateGone) {
			t.Fatalf("%s at the cap reads as a gate outcome: %v", method, err)
		}
	}
}
