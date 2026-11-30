// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/runneragent"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
)

// gatedHeldSub is the runner's substrate: a held pod's release and await answer as the test says, and
// every release, await and kill that reaches it is counted.
type gatedHeldSub struct {
	*runnertest.Fake
	release func(ctx context.Context, rel runner.GateRelease) error
	await   func(ctx context.Context, rel runner.GateRelease) (*runner.SandboxWhere, error)
	// releases counts ReleaseGate calls that reached the substrate; kills counts KillSandbox calls.
	releases atomic.Int32
	kills    atomic.Int32
}

func (g *gatedHeldSub) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	g.releases.Add(1)
	return g.release(ctx, rel)
}

func (g *gatedHeldSub) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, _ func(string)) (*runner.SandboxWhere, error) {
	return g.await(ctx, rel)
}

func (g *gatedHeldSub) KillSandbox(ctx context.Context, ref string) error {
	g.kills.Add(1)
	return g.Fake.KillSandbox(ctx, ref)
}

func newGatedHeldSub() *gatedHeldSub {
	g := &gatedHeldSub{Fake: runnertest.NewFake()}
	g.Support.GatedStart = true
	g.release = func(context.Context, runner.GateRelease) error { return nil }
	g.await = func(context.Context, runner.GateRelease) (*runner.SandboxWhere, error) {
		return &runner.SandboxWhere{}, nil
	}
	return g
}

// gatedPeerRig is the real organisation substrate against a real runner dispatcher over a loopback link
// that the test can drop and reconnect, or move to a fresh dispatcher (a restarted runner).
type gatedPeerRig struct {
	t   *testing.T
	org *remote.Substrate
	lnk *remote.Link

	mu     sync.Mutex
	conn   *runnerwire.LoopConn // the organisation's end of the current link
	closes []func()
}

func newGatedPeerRig(t *testing.T) *gatedPeerRig {
	t.Helper()
	r := &gatedPeerRig{t: t, lnk: &remote.Link{}}
	r.org = remote.New(rid, r.lnk, remote.Options{})
	r.org.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: gatedCaps(true, nil)})
	t.Cleanup(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, c := range r.closes {
			c()
		}
	})
	return r
}

// connect starts a session between the organisation and a new dispatcher over sub.
func (r *gatedPeerRig) connect(sub *gatedHeldSub) {
	r.t.Helper()
	d, err := runneragent.New(runneragent.Config{RunnerID: rid, Substrate: sub,
		HoldsSandbox:     func(string) bool { return true },
		BeforeCreate:     func(context.Context, runner.SandboxSpec) error { return nil },
		Created:          func(context.Context, runner.SandboxSpec, string) error { return nil },
		CreateFailed:     func(context.Context, runner.SandboxSpec) error { return nil },
		BeforeRefCall:    func(context.Context, string, string, uuid.UUID) error { return nil },
		AfterRefCall:     func(context.Context, string, string, string, uuid.UUID) error { return nil },
		MutationFinished: func(context.Context, string, string, uuid.UUID, uuid.UUID, error) error { return nil },
		ExecutionResult: func(context.Context, string, uuid.UUID) (runnerwire.ExecutionResult, error) {
			return runnerwire.ExecutionResult{}, runnerwire.Refuse("no execution recovery in this fixture")
		}})
	if err != nil {
		r.t.Fatal(err)
	}
	orgEnd, runEnd := runnerwire.Loopback()
	op := r.lnk.Attach(r.t.Context(), orgEnd)
	var rp *runnerwire.Peer
	rp = runnerwire.NewPeer(runEnd, runnerwire.PeerConfig{OnCall: func(ctx context.Context, call uint32, method string, raw json.RawMessage) (any, error) {
		return d.Call(ctx, rp, call, method, raw)
	}})
	go rp.Run(r.t.Context())
	r.mu.Lock()
	r.conn = orgEnd
	r.closes = append(r.closes, rp.Close, func() { op.Close() })
	r.mu.Unlock()
}

// drop takes the current link down, as a lost connection does for both ends.
func (r *gatedPeerRig) drop() {
	r.mu.Lock()
	c := r.conn
	r.mu.Unlock()
	c.Drop()
}

func gatedWaitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// The registered-runner peer cases of a held start's release, with the real organisation substrate and
// the real dispatcher: what the organisation may conclude from each answer, and that a stop afterwards
// still reaches the runner's substrate exactly once.
func TestGatedReleaseOverTheRealPeer(t *testing.T) {
	ref := placement.RunnerRefPrefix(rid) + "fake-pod"
	rel := runner.GateRelease{Ref: ref, PodUID: "uid-1", PolicyGeneration: 2}

	t.Run("the runner applies it and the link drops before the reply", func(t *testing.T) {
		rig := newGatedPeerRig(t)
		sub := newGatedHeldSub()
		var applied atomic.Bool
		sub.release = func(context.Context, runner.GateRelease) error {
			applied.Store(true)
			rig.drop()
			return nil
		}
		rig.connect(sub)
		err := rig.org.ReleaseGate(ctxT(t), rel)
		if err == nil || errors.Is(err, runner.ErrGateNotReleased) || !applied.Load() {
			t.Fatalf("release = %v (applied=%v); want an error that is not ErrGateNotReleased", err, applied.Load())
		}
		rig.connect(sub)
		if err := rig.org.KillSandbox(ctxT(t), ref); err != nil {
			t.Fatalf("kill after reconnect = %v", err)
		}
		if sub.kills.Load() != 1 || sub.releases.Load() != 1 {
			t.Fatalf("the runner's substrate saw %d kills, %d releases; want 1 and 1", sub.kills.Load(), sub.releases.Load())
		}
	})

	t.Run("the caller's deadline ends the call and the runner applies it after", func(t *testing.T) {
		rig := newGatedPeerRig(t)
		sub := newGatedHeldSub()
		hold, applied := make(chan struct{}), make(chan struct{})
		sub.release = func(context.Context, runner.GateRelease) error {
			<-hold
			close(applied)
			return nil
		}
		rig.connect(sub)
		ctx, cancel := context.WithTimeout(ctxT(t), 100*time.Millisecond)
		defer cancel()
		err := rig.org.ReleaseGate(ctx, rel)
		if err == nil || errors.Is(err, runner.ErrGateNotReleased) {
			t.Fatalf("release past the caller's deadline = %v; want an error that is not ErrGateNotReleased", err)
		}
		close(hold)
		select {
		case <-applied:
		case <-time.After(5 * time.Second):
			t.Fatal("the runner never applied the release")
		}
		if err := rig.org.KillSandbox(ctxT(t), ref); err != nil {
			t.Fatalf("kill after the late release = %v", err)
		}
		gatedWaitFor(t, "the kill to reach the substrate", func() bool { return sub.kills.Load() >= 1 })
		if sub.kills.Load() != 1 {
			t.Fatalf("the substrate saw %d kills; want 1", sub.kills.Load())
		}
	})

	t.Run("the runner refuses", func(t *testing.T) {
		rig := newGatedPeerRig(t)
		sub := newGatedHeldSub()
		sub.release = func(context.Context, runner.GateRelease) error {
			return errors.Join(errors.New("the gate was removed by another writer"), runner.ErrGateNotReleased)
		}
		rig.connect(sub)
		if err := rig.org.ReleaseGate(ctxT(t), rel); !errors.Is(err, runner.ErrGateNotReleased) {
			t.Fatalf("release = %v; want ErrGateNotReleased", err)
		}
		if sub.releases.Load() != 1 {
			t.Fatalf("the substrate saw %d releases; want 1", sub.releases.Load())
		}
	})

	t.Run("the runner restarts", func(t *testing.T) {
		rig := newGatedPeerRig(t)
		first := newGatedHeldSub()
		rig.connect(first)
		// A restarted runner has no record of the held pod: its substrate answers an error that is not a
		// refusal for a release, and no released pod under the identity for an await.
		restarted := newGatedHeldSub()
		restarted.release = func(context.Context, runner.GateRelease) error { return errors.New("no record of this pod here") }
		restarted.await = func(context.Context, runner.GateRelease) (*runner.SandboxWhere, error) {
			return nil, runner.ErrGateGone
		}
		rig.drop()
		rig.connect(restarted)
		if err := rig.org.ReleaseGate(ctxT(t), rel); err == nil || errors.Is(err, runner.ErrGateNotReleased) {
			t.Fatalf("release on a restarted runner = %v; want an error that is not ErrGateNotReleased", err)
		}
		if _, err := rig.org.AwaitGatedStart(ctxT(t), rel, nil); !errors.Is(err, runner.ErrGateGone) {
			t.Fatalf("await on a restarted runner = %v; want ErrGateGone", err)
		}
		if first.releases.Load() != 0 || restarted.releases.Load() != 1 {
			t.Fatalf("releases: first runner %d, restarted %d; want 0 and 1", first.releases.Load(), restarted.releases.Load())
		}
	})
}
