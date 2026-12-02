// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gatedFake is a fakeSubstrate that says whether it can hold an agent, and releases as it is told.
type gatedFake struct {
	*fakeSubstrate
	holds      bool
	refusal    string // why it does not hold, as ClassSupport.GatedStartRefusal
	releaseErr error
	awaitErr   error

	gmu      sync.Mutex
	released []runner.GateRelease
	awaited  []runner.GateRelease
}

func newGatedFake(name string, holds bool) *gatedFake {
	return &gatedFake{fakeSubstrate: &fakeSubstrate{name: name, classes: []types.ConfinementClass{types.CC1}, extras: true}, holds: holds}
}

func (g *gatedFake) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	cs, err := g.fakeSubstrate.Classes(ctx)
	cs.GatedStart, cs.GatedStartRefusal = g.holds, g.refusal
	return cs, err
}

func (g *gatedFake) ReleaseGate(_ context.Context, rel runner.GateRelease) error {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	g.released = append(g.released, rel)
	return g.releaseErr
}

func (g *gatedFake) AwaitGatedStart(_ context.Context, rel runner.GateRelease, onWaiting func(string)) (*runner.SandboxWhere, error) {
	g.gmu.Lock()
	g.awaited = append(g.awaited, rel)
	err := g.awaitErr
	g.gmu.Unlock()
	onWaiting(g.name)
	return &runner.SandboxWhere{Node: g.name}, err
}

func (g *gatedFake) calls() (released, awaited int) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return len(g.released), len(g.awaited)
}

func gatedHoldSpec() runner.SandboxSpec {
	spec := specFor(types.CC1)
	spec.GateAgent = true
	return spec
}

// GatedStart is the conjunction over the local substrates, as ExtraContainers is, and the two do not
// affect each other.
func TestOrchestrator_GatedStartIsAnAndOverSubstrates(t *testing.T) {
	cases := []struct {
		name string
		subs []substrate.Substrate
		want bool
	}{
		{"none", nil, false},
		{"one that holds", []substrate.Substrate{newGatedFake("a", true)}, true},
		{"one that does not", []substrate.Substrate{newGatedFake("a", false)}, false},
		{"all hold", []substrate.Substrate{newGatedFake("a", true), newGatedFake("b", true)}, true},
		{"the first does not", []substrate.Substrate{newGatedFake("a", false), newGatedFake("b", true)}, false},
		{"the last does not", []substrate.Substrate{newGatedFake("a", true), newGatedFake("b", true), newGatedFake("c", false)}, false},
		{"one plain substrate", []substrate.Substrate{newGatedFake("a", true), &fakeSubstrate{name: "b", classes: []types.ConfinementClass{types.CC1}, extras: true}}, false},
	}
	for _, c := range cases {
		caps, err := New(c.subs...).Capabilities(context.Background())
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if caps.GatedStart != c.want {
			t.Errorf("%s: GatedStart = %v, want %v", c.name, caps.GatedStart, c.want)
		}
		if wantExtras := len(c.subs) > 0; caps.ExtraContainers != wantExtras {
			t.Errorf("%s: ExtraContainers = %v, want %v (not changed by GatedStart)", c.name, caps.ExtraContainers, wantExtras)
		}
	}
}

// A spec that holds its agent is created only on a substrate that can: a refusal makes no create, on any
// route, and no other substrate takes its place.
func TestOrchestrator_GateAgentIsRefusedByASubstrateThatCannotHold(t *testing.T) {
	cannot, can := newGatedFake("first", false), newGatedFake("second", true)
	r := newGatedFake(substrate.RemotePrefix+"r1", false)
	r.refPrefix = substrate.RemotePrefix + "r1/"
	o := New(cannot, can)
	o.Add(r)
	ctx := context.Background()

	routes := map[string]func(runner.SandboxSpec) (runner.Sandbox, error){
		"class routing": func(s runner.SandboxSpec) (runner.Sandbox, error) { return o.CreateSandbox(ctx, s) },
		"an executor":   func(s runner.SandboxSpec) (runner.Sandbox, error) { return o.CreateSandboxOn(ctx, "first", s) },
		"a runner": func(s runner.SandboxSpec) (runner.Sandbox, error) {
			s.RunnerID = "r1"
			return o.CreateSandbox(ctx, s)
		},
	}
	for name, create := range routes {
		if _, err := create(gatedHoldSpec()); !errors.Is(err, runner.ErrGatedStartUnsupported) {
			t.Errorf("%s: %v, want ErrGatedStartUnsupported", name, err)
		}
	}
	if len(cannot.created)+len(can.created)+len(r.created) != 0 {
		t.Fatalf("a refused create reached a substrate: first=%d second=%d runner=%d", len(cannot.created), len(can.created), len(r.created))
	}

	// The same specs without the flag are created as before, and one that holds goes where it can.
	if _, err := o.CreateSandboxOn(ctx, "first", specFor(types.CC1)); err != nil || len(cannot.created) != 1 || cannot.created[0].GateAgent {
		t.Fatalf("plain create on first: err=%v created=%d", err, len(cannot.created))
	}
	sb, err := o.CreateSandboxOn(ctx, "second", gatedHoldSpec())
	if err != nil || len(can.created) != 1 || !can.created[0].GateAgent || sb.Ref == "" {
		t.Fatalf("held create on second: err=%v created=%d", err, len(can.created))
	}
}

// A runner whose classes cannot be read is not asked to hold anything: a runner placement reads no classes
// before the create, so the refusal is the one that reads them.
func TestOrchestrator_GateAgentIsRefusedWhenClassesCannotBeRead(t *testing.T) {
	g := &gatedClassesError{newGatedFake(substrate.RemotePrefix+"r1", true)}
	o := New()
	o.Add(g)
	spec := gatedHoldSpec()
	spec.RunnerID = "r1"
	if _, err := o.CreateSandbox(context.Background(), spec); err == nil || errors.Is(err, runner.ErrGatedStartUnsupported) || len(g.created) != 0 {
		t.Fatalf("create = %v, created %d; want the classes error and no create", err, len(g.created))
	}
	spec.GateAgent = false
	if _, err := o.CreateSandbox(context.Background(), spec); err != nil || len(g.created) != 1 {
		t.Fatalf("a create that holds nothing reads no classes: %v, created %d", err, len(g.created))
	}
}

// gatedClassesError cannot report its classes.
type gatedClassesError struct{ *gatedFake }

func (g *gatedClassesError) Classes(context.Context) (substrate.ClassSupport, error) {
	return substrate.ClassSupport{}, errors.New("classes unreadable")
}

// The release and the wait go to the substrate that holds the ref, and what it answers comes back as it is.
func TestOrchestrator_ReleaseGateRoutesToTheSubstrateHoldingTheRef(t *testing.T) {
	a, b := newGatedFake("a", true), newGatedFake("b", true)
	o := New(a, b)
	ctx := context.Background()
	sa, err := o.CreateSandboxOn(ctx, "a", gatedHoldSpec())
	if err != nil {
		t.Fatal(err)
	}
	sb, err := o.CreateSandboxOn(ctx, "b", gatedHoldSpec())
	if err != nil {
		t.Fatal(err)
	}

	relB := runner.GateRelease{Ref: sb.Ref, PodUID: "uid-b", PolicyGeneration: 2}
	if err := o.ReleaseGate(ctx, relB); err != nil {
		t.Fatalf("release: %v", err)
	}
	var waited []string
	where, err := o.AwaitGatedStart(ctx, relB, func(d string) { waited = append(waited, d) })
	if err != nil || where == nil || where.Node != "b" || len(waited) != 1 || waited[0] != "b" {
		t.Fatalf("await = %+v, %v, waiting %v", where, err, waited)
	}
	if ra, aa := a.calls(); ra+aa != 0 {
		t.Fatalf("the other substrate was asked: %d releases, %d awaits", ra, aa)
	}
	if len(b.released) != 1 || b.released[0] != relB || len(b.awaited) != 1 || b.awaited[0] != relB {
		t.Fatalf("the holder saw releases %+v, awaits %+v", b.released, b.awaited)
	}

	relA := runner.GateRelease{Ref: sa.Ref, PodUID: "uid-a", PolicyGeneration: 1}
	if err := o.ReleaseGate(ctx, relA); err != nil {
		t.Fatalf("release: %v", err)
	}
	if ra, _ := a.calls(); ra != 1 {
		t.Fatalf("a's releases = %d, want 1", ra)
	}
	if rb, _ := b.calls(); rb != 1 {
		t.Fatalf("b's releases = %d, want 1 (a's release must not reach b)", rb)
	}
}

// A ref no substrate holds is refused with no substrate call.
func TestOrchestrator_ReleaseGateOfAnUntrackedRefIsRefused(t *testing.T) {
	a, b := newGatedFake("a", true), newGatedFake("b", true)
	o := New(a, b)
	rel := runner.GateRelease{Ref: "nobody-holds-this", PodUID: "uid", PolicyGeneration: 1}
	if err := o.ReleaseGate(context.Background(), rel); !errors.Is(err, errRefUntracked) {
		t.Fatalf("release = %v, want errRefUntracked", err)
	}
	if _, err := o.AwaitGatedStart(context.Background(), rel, func(string) {}); !errors.Is(err, errRefUntracked) {
		t.Fatalf("await = %v, want errRefUntracked", err)
	}
	ra, aa := a.calls()
	rb, ab := b.calls()
	if ra+aa+rb+ab != 0 {
		t.Fatal("an untracked ref reached a substrate")
	}
}

// A substrate that is no GateReleaser is refused as unable to hold, with no call to it.
func TestOrchestrator_ReleaseGateOnASubstrateWithoutGateReleaserIsRefused(t *testing.T) {
	plain := &fakeSubstrate{name: "plain", classes: []types.ConfinementClass{types.CC1}}
	o := New(plain)
	ctx := context.Background()
	sb, err := o.CreateSandbox(ctx, specFor(types.CC1))
	if err != nil {
		t.Fatal(err)
	}
	rel := runner.GateRelease{Ref: sb.Ref, PodUID: "uid", PolicyGeneration: 1}
	if err := o.ReleaseGate(ctx, rel); !errors.Is(err, runner.ErrGatedStartUnsupported) || errors.Is(err, runner.ErrGateNotReleased) {
		t.Fatalf("release = %v, want ErrGatedStartUnsupported only", err)
	}
	if _, err := o.AwaitGatedStart(ctx, rel, func(string) {}); !errors.Is(err, runner.ErrGatedStartUnsupported) {
		t.Fatalf("await = %v, want ErrGatedStartUnsupported", err)
	}
}

// ErrGateNotReleased, ErrGateGone and a plain error each come back as the very error the substrate gave.
func TestOrchestrator_GateErrorsPassThroughUnchanged(t *testing.T) {
	plain := errors.New("the patch's answer did not arrive")
	wrapped := errors.Join(errors.New("the gate was removed"), runner.ErrGateNotReleased)
	for name, err := range map[string]error{"not released": runner.ErrGateNotReleased, "wrapped not released": wrapped, "gone": runner.ErrGateGone, "plain": plain} {
		g := newGatedFake("a", true)
		g.releaseErr, g.awaitErr = err, err
		o := New(g)
		sb, cerr := o.CreateSandbox(context.Background(), gatedHoldSpec())
		if cerr != nil {
			t.Fatal(cerr)
		}
		rel := runner.GateRelease{Ref: sb.Ref, PodUID: "uid", PolicyGeneration: 1}
		if got := o.ReleaseGate(context.Background(), rel); got != err {
			t.Errorf("%s: release answered %v, want the substrate's own error", name, got)
		}
		if _, got := o.AwaitGatedStart(context.Background(), rel, func(string) {}); got != err {
			t.Errorf("%s: await answered %v, want the substrate's own error", name, got)
		}
	}
}

// A substrate's reason it cannot hold reaches the aggregate with its name; a holding substrate adds none.
func TestCapabilities_GatedStartRefusalJoined(t *testing.T) {
	a, b, c := newGatedFake("a", false), newGatedFake("b", true), newGatedFake("c", false)
	a.refusal, c.refusal = "no pods: patch", "Kubernetes 1.29"
	caps, err := New(a, b, c).Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.GatedStart || caps.GatedStartRefusal != "a: no pods: patch; c: Kubernetes 1.29" {
		t.Errorf("GatedStart = %v, reason %q; want false and %q", caps.GatedStart, caps.GatedStartRefusal, "a: no pods: patch; c: Kubernetes 1.29")
	}
	caps, err = New(newGatedFake("x", true)).Capabilities(context.Background())
	if err != nil || caps.GatedStartRefusal != "" {
		t.Errorf("a holding substrate: reason %q (err %v), want none", caps.GatedStartRefusal, err)
	}
}

// A substrate's change shows in Capabilities only after the cache's TTL: the lag a grant or a revocation adds to the
// create-time refusal is at most capsCacheTTL.
func TestCapabilities_GatedStartLagBoundedByCache(t *testing.T) {
	g := newGatedFake("k8s", true)
	o := New(g)
	clock := time.Unix(1_000_000, 0)
	o.now = func() time.Time { return clock }
	caps, err := o.Capabilities(context.Background())
	if err != nil || !caps.GatedStart {
		t.Fatalf("first read: GatedStart = %v (err %v), want true", caps.GatedStart, err)
	}
	g.holds, g.refusal = false, "this service account may not patch pods"
	clock = clock.Add(capsCacheTTL - time.Millisecond)
	if caps, _ = o.Capabilities(context.Background()); !caps.GatedStart || caps.GatedStartRefusal != "" {
		t.Errorf("inside the TTL: GatedStart = %v, reason %q; want the old answer", caps.GatedStart, caps.GatedStartRefusal)
	}
	clock = clock.Add(time.Millisecond)
	if caps, _ = o.Capabilities(context.Background()); caps.GatedStart || caps.GatedStartRefusal != "k8s: this service account may not patch pods" {
		t.Errorf("after the TTL: GatedStart = %v, reason %q; want the new answer", caps.GatedStart, caps.GatedStartRefusal)
	}
}
