// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gatedSub is a fake substrate that can hold an agent and answers the release verbs as it is told. Any
// verb it does not implement panics, so a call that should not have been made is loud.
type gatedSub struct {
	substrate.Substrate
	holds      bool
	mu         sync.Mutex
	created    []runner.SandboxSpec
	releaseErr error
	awaitErr   error
	released   []runner.GateRelease
	awaited    []runner.GateRelease
}

func newGatedSub(holds bool) *gatedSub { return &gatedSub{holds: holds} }

func (g *gatedSub) Name() string { return "gated-fake" }

func (g *gatedSub) Classes(context.Context) (substrate.ClassSupport, error) {
	return substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}, GatedStart: g.holds}, nil
}

func (g *gatedSub) CreateSandbox(_ context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.created = append(g.created, spec)
	return runner.Sandbox{Ref: "fake-" + spec.RunID.String()}, nil
}

func (g *gatedSub) ReleaseGate(_ context.Context, rel runner.GateRelease) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.released = append(g.released, rel)
	return g.releaseErr
}

func (g *gatedSub) AwaitGatedStart(_ context.Context, rel runner.GateRelease, onWaiting func(string)) (*runner.SandboxWhere, error) {
	g.mu.Lock()
	g.awaited = append(g.awaited, rel)
	err := g.awaitErr
	g.mu.Unlock()
	onWaiting("waiting for the agent")
	if err != nil {
		return nil, err
	}
	return &runner.SandboxWhere{Node: "node-a"}, nil
}

// gatedNoRelease is the same substrate seen only as a substrate.Substrate: it cannot release.
type gatedNoRelease struct{ substrate.Substrate }

// gatedHarness is a dispatcher over a substrate, counting the calls that reach its durable journal.
type gatedHarness struct {
	d       *Dispatcher
	peer    *runnerwire.Peer
	id      string
	journal int
	refCall int
}

func newGatedHarness(t *testing.T, sub substrate.Substrate) *gatedHarness {
	t.Helper()
	h := &gatedHarness{id: uuid.NewString()}
	d, err := newTestDispatcher(Config{RunnerID: h.id, Substrate: sub, LinuxVM: true,
		BeforeCreate: func(context.Context, runner.SandboxSpec) error { h.journal++; return nil },
		Created:      func(context.Context, runner.SandboxSpec, string) error { return nil },
		HoldsSandbox: func(ref string) bool { return ref != "not-held" }})
	if err != nil {
		t.Fatal(err)
	}
	cfg := d.cfg
	cfg.BeforeRefCall = func(context.Context, string, string, uuid.UUID) error { h.refCall++; return nil }
	if d, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	h.d = d
	a, b := runnerwire.Loopback()
	t.Cleanup(func() { b.Close() })
	h.peer = runnerwire.NewPeer(a, runnerwire.PeerConfig{})
	t.Cleanup(h.peer.Close)
	return h
}

func (h *gatedHarness) call(t *testing.T, method string, args any) (any, error) {
	t.Helper()
	data, err := runnerwire.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return h.d.Call(context.Background(), h.peer, 2, method, json.RawMessage(data))
}

func (h *gatedHarness) release(local string) runner.GateRelease {
	return runner.GateRelease{Ref: placement.RunnerRefPrefix(h.id) + local, PodUID: "uid-1", PolicyGeneration: 3}
}

func gatedRefused(err error) bool {
	var re *runnerwire.Error
	return errors.As(err, &re) && re.Code == runnerwire.CodeRefused
}

// The dispatcher starts a held agent only for create_gated, and refuses every other pairing before
// anything is recorded or created.
func TestGatedCreateIsAcceptedOnlyUnderCreateGated(t *testing.T) {
	vm := func(s *runner.SandboxSpec) { s.MachineKind = types.MachineKind("linux_vm") }
	plain := func(s *runner.SandboxSpec) { s.GateAgent = false }
	cases := []struct {
		name   string
		method string
		holds  bool
		mut    func(*runner.SandboxSpec)
		refuse bool
		held   bool // the substrate was asked to hold
	}{
		{"create_sandbox with GateAgent", runnerwire.MethodCreateSandbox, true, nil, true, false},
		{"create_vm with GateAgent", runnerwire.MethodCreateVM, true, vm, true, false},
		{"create_gated without GateAgent", runnerwire.MethodCreateGated, true, plain, true, false},
		{"create_gated for a VM", runnerwire.MethodCreateGated, true, vm, true, false},
		{"create_gated on a substrate that cannot hold", runnerwire.MethodCreateGated, false, nil, true, false},
		{"create_gated valid", runnerwire.MethodCreateGated, true, nil, false, true},
		{"create_sandbox without GateAgent", runnerwire.MethodCreateSandbox, false, plain, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sub := newGatedSub(c.holds)
			h := newGatedHarness(t, sub)
			spec := runner.SandboxSpec{RunID: uuid.New(), RunnerID: h.id, GateAgent: true}
			if c.mut != nil {
				c.mut(&spec)
			}
			_, err := h.call(t, c.method, runnerwire.CreateSandboxArgs{Spec: spec})
			if c.refuse {
				if !gatedRefused(err) {
					t.Fatalf("%s = %v; want a refusal", c.method, err)
				}
				if len(sub.created) != 0 || h.journal != 0 {
					t.Fatalf("a refused create reached the substrate (%d) or the journal (%d)", len(sub.created), h.journal)
				}
				return
			}
			if err != nil || len(sub.created) != 1 || sub.created[0].GateAgent != c.held || h.journal != 1 {
				t.Fatalf("%s = %v; substrate saw %+v, journal %d", c.method, err, sub.created, h.journal)
			}
		})
	}
}

// A substrate whose classes cannot be read is no reason to start the pod unheld.
func TestGatedCreateRefusedWhenTheClassesCannotBeRead(t *testing.T) {
	inner := newGatedSub(true)
	h := newGatedHarness(t, &gatedClassesErr{inner})
	spec := runner.SandboxSpec{RunID: uuid.New(), RunnerID: h.id, GateAgent: true}
	if _, err := h.call(t, runnerwire.MethodCreateGated, runnerwire.CreateSandboxArgs{Spec: spec}); err == nil || len(inner.created) != 0 || h.journal != 0 {
		t.Fatalf("create_gated = %v; created %d, journal %d", err, len(inner.created), h.journal)
	}
}

type gatedClassesErr struct{ substrate.Substrate }

func (gatedClassesErr) Classes(context.Context) (substrate.ClassSupport, error) {
	return substrate.ClassSupport{}, errors.New("classes unreadable")
}

// release_gate and await_gated_start reach only a ref this runner holds, and only on a substrate that
// can release; the substrate sees the runner's own ref, and neither verb touches the mutation journal.
func TestGatedReleaseVerbsCheckTheRefAndTheSubstrate(t *testing.T) {
	for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
		t.Run(method+" unowned", func(t *testing.T) {
			sub := newGatedSub(true)
			h := newGatedHarness(t, sub)
			for _, rel := range []runner.GateRelease{
				h.release("not-held"),
				{Ref: placement.RunnerRefPrefix(uuid.NewString()) + "fake-ref", PodUID: "uid-1"},
				{Ref: "fake-ref", PodUID: "uid-1"},
			} {
				if _, err := h.call(t, method, rel); !gatedRefused(err) {
					t.Fatalf("%s for %q = %v; want a refusal", method, rel.Ref, err)
				}
			}
			if len(sub.released)+len(sub.awaited) != 0 {
				t.Fatal("an unowned ref reached the substrate")
			}
		})
		t.Run(method+" substrate without GateReleaser", func(t *testing.T) {
			h := newGatedHarness(t, gatedNoRelease{newGatedSub(true)})
			if _, err := h.call(t, method, h.release("fake-ref")); !gatedRefused(err) {
				t.Fatalf("%s = %v; want a refusal", method, err)
			}
		})
		t.Run(method+" reaches the substrate", func(t *testing.T) {
			sub := newGatedSub(true)
			h := newGatedHarness(t, sub)
			res, err := h.call(t, method, h.release("fake-ref"))
			if err != nil || len(sub.released)+len(sub.awaited) != 1 {
				t.Fatalf("%s = %v; substrate saw %d releases, %d awaits", method, err, len(sub.released), len(sub.awaited))
			}
			want := runner.GateRelease{Ref: "fake-ref", PodUID: "uid-1", PolicyGeneration: 3}
			got := append(sub.released, sub.awaited...)[0]
			if got != want {
				t.Fatalf("substrate saw %+v; want %+v", got, want)
			}
			if r, ok := res.(runnerwire.AwaitGatedStartResult); method == runnerwire.MethodAwaitGatedStart && (!ok || r.Where == nil || r.Where.Node != "node-a") {
				t.Fatalf("await answered %+v", res)
			}
			if h.journal != 0 || h.refCall != 0 {
				t.Fatalf("a gate verb reached the journal (%d) or the ref hooks (%d)", h.journal, h.refCall)
			}
		})
	}
}

func gatedCode(err error) runnerwire.Code {
	var re *runnerwire.Error
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

// Only a substrate's own ErrGateNotReleased (release) and ErrGateGone (await) leave under their dedicated
// codes. Everything else, a substrate error of any other kind and the other verb's sentinel included, is not
// a certified outcome: it leaves as an ordinary error, or as an internal one when it still carries a gate
// sentinel, so that no gate code is picked from it by the wire.
func TestGatedSubstrateErrorsMapToTheWire(t *testing.T) {
	plainErr := errors.New("the patch's answer did not arrive")
	cases := []struct {
		name   string
		method string
		err    error
		code   runnerwire.Code // "" for an error that is not a *runnerwire.Error at all
	}{
		{"release not released", runnerwire.MethodReleaseGate, runner.ErrGateNotReleased, runnerwire.CodeGateNotReleased},
		{"release wrapped not released", runnerwire.MethodReleaseGate, errors.Join(errors.New("patch refused"), runner.ErrGateNotReleased), runnerwire.CodeGateNotReleased},
		{"release other error", runnerwire.MethodReleaseGate, plainErr, ""},
		{"release gone is not certified for a release", runnerwire.MethodReleaseGate, runner.ErrGateGone, runnerwire.CodeInternal},
		{"await gone", runnerwire.MethodAwaitGatedStart, runner.ErrGateGone, runnerwire.CodeGateGone},
		{"await other error", runnerwire.MethodAwaitGatedStart, plainErr, ""},
		{"await not released is not certified for an await", runnerwire.MethodAwaitGatedStart, runner.ErrGateNotReleased, runnerwire.CodeInternal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sub := newGatedSub(true)
			sub.releaseErr, sub.awaitErr = c.err, c.err
			h := newGatedHarness(t, sub)
			_, err := h.call(t, c.method, h.release("fake-ref"))
			if err == nil || gatedCode(err) != c.code {
				t.Fatalf("%s = %v with code %q; want code %q", c.method, err, gatedCode(err), c.code)
			}
			if c.code == "" && !errors.Is(err, c.err) { // a plain error keeps its identity
				t.Fatalf("a plain error lost its identity: %v", err)
			}
			// What the organisation reads from the wire form of the answer.
			wire := runnerwire.ErrorFor(err).Err()
			if got := errors.Is(wire, runner.ErrGateNotReleased); got != (c.code == runnerwire.CodeGateNotReleased) {
				t.Fatalf("org reads ErrGateNotReleased = %v for code %q", got, c.code)
			}
			if got := errors.Is(wire, runner.ErrGateGone); got != (c.code == runnerwire.CodeGateGone) {
				t.Fatalf("org reads ErrGateGone = %v for code %q", got, c.code)
			}
		})
	}
}

// A refusal the runner makes without asking the substrate about the pod is a generic refusal on both
// verbs: an unowned ref, a journal record that is not there, and a substrate that cannot release.
func TestGatedGenericRefusalsKeepTheRefusedCode(t *testing.T) {
	for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
		sub := newGatedSub(true)
		h := newGatedHarness(t, sub)
		_, unowned := h.call(t, method, h.release("not-held"))
		h2 := newGatedHarness(t, gatedNoRelease{newGatedSub(true)})
		_, noReleaser := h2.call(t, method, h2.release("fake-ref"))
		for name, err := range map[string]error{"unowned ref": unowned, "no GateReleaser": noReleaser} {
			if gatedCode(err) != runnerwire.CodeRefused {
				t.Errorf("%s, %s = %v with code %q; want %q", method, name, err, gatedCode(err), runnerwire.CodeRefused)
			}
		}
	}
}

// A method the dispatcher does not know is refused with no substrate call.
func TestGatedUnknownMethodIsRefusedWithoutASubstrateCall(t *testing.T) {
	sub := newGatedSub(true)
	h := newGatedHarness(t, sub)
	_, err := h.call(t, "release_gate_twice", h.release("fake-ref"))
	if !gatedRefused(err) || len(sub.released)+len(sub.awaited)+len(sub.created) != 0 {
		t.Fatalf("unknown method = %v; substrate saw %v", err, sub.created)
	}
}
