// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gatedCalls records what a stand-in runner was asked: the method and raw args of each call, in order.
type gatedCalls struct {
	mu    sync.Mutex
	items []gatedCall
}

type gatedCall struct {
	method string
	args   json.RawMessage
}

func (c *gatedCalls) add(method string, args json.RawMessage) {
	c.mu.Lock()
	c.items = append(c.items, gatedCall{method, args})
	c.mu.Unlock()
}

func (c *gatedCalls) all() []gatedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]gatedCall(nil), c.items...)
}

// gatedCaps are the caps of a runner that offers CC1, and holds an agent when gated.
func gatedCaps(gated bool, vm *runnerwire.VMCaps) json.RawMessage {
	data, _ := json.Marshal(runnerwire.Caps{Version: "0.11.0", ProxySettings: runnerwire.ProxySettings, LinuxVM: vm,
		Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}, GatedStart: gated}})
	return data
}

// gatedOnCall answers one call of a stand-in runner. rp is the runner's own peer, for events.
type gatedOnCall func(ctx context.Context, rp *runnerwire.Peer, call uint32, method string, args json.RawMessage) (any, error)

// gatedOrg is the organisation's substrate for runnerID, connected over a loopback to a stand-in runner
// that records each call in calls and answers it with answer.
func gatedOrg(t *testing.T, runnerID string, caps json.RawMessage, calls *gatedCalls, answer gatedOnCall) *remote.Substrate {
	t.Helper()
	link := &remote.Link{}
	org := remote.New(runnerID, link, remote.Options{})
	org.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: caps})
	orgEnd, runEnd := runnerwire.Loopback()
	op := link.Attach(t.Context(), orgEnd)
	var rp *runnerwire.Peer
	rp = runnerwire.NewPeer(runEnd, runnerwire.PeerConfig{OnCall: func(ctx context.Context, call uint32, method string, raw json.RawMessage) (any, error) {
		calls.add(method, raw)
		return answer(ctx, rp, call, method, raw)
	}})
	go rp.Run(t.Context())
	t.Cleanup(func() { rp.Close(); op.Close() })
	return org
}

func gatedHoldSpec(mut func(*runner.SandboxSpec)) runner.SandboxSpec {
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, GateAgent: true}
	if mut != nil {
		mut(&spec)
	}
	return spec
}

func gatedRelease() runner.GateRelease {
	return runner.GateRelease{Ref: placement.RunnerRefPrefix(rid) + "pod-1", PodUID: "uid-1", PolicyGeneration: 4}
}

func gatedNeverAnswer(context.Context, *runnerwire.Peer, uint32, string, json.RawMessage) (any, error) {
	return nil, errors.New("the stand-in runner was not meant to be called")
}

// A runner whose caps do not say it holds an agent is sent no held create: the organisation refuses
// before anything reaches the wire, with caps that say nothing at all as well.
func TestGatedCreateIsRefusedWithoutTheRunnersCaps(t *testing.T) {
	for name, caps := range map[string]json.RawMessage{"without GatedStart": gatedCaps(false, nil), "no caps": nil} {
		t.Run(name, func(t *testing.T) {
			var calls gatedCalls
			org := gatedOrg(t, rid, caps, &calls, gatedNeverAnswer)
			_, err := org.CreateSandbox(ctxT(t), gatedHoldSpec(nil))
			if err == nil || (caps != nil && !errors.Is(err, runner.ErrGatedStartUnsupported)) {
				t.Fatalf("held create = %v; want a refusal (ErrGatedStartUnsupported when caps are known)", err)
			}
			if got := calls.all(); len(got) != 0 {
				t.Fatalf("the refused create reached the runner: %v", got)
			}
		})
	}
}

// With the runner's caps, a held create goes under its own method, so a runner that predates it refuses
// it; a create that holds nothing stays create_sandbox.
func TestGatedCreateIsItsOwnMethod(t *testing.T) {
	for _, held := range []bool{true, false} {
		var calls gatedCalls
		org := gatedOrg(t, rid, gatedCaps(true, nil), &calls, func(_ context.Context, _ *runnerwire.Peer, _ uint32, _ string, _ json.RawMessage) (any, error) {
			return runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(rid) + "pod-1", GateUID: "uid-1"}}, nil
		})
		sb, err := org.CreateSandbox(ctxT(t), gatedHoldSpec(func(s *runner.SandboxSpec) { s.GateAgent = held }))
		if err != nil {
			t.Fatal(err)
		}
		got := calls.all()
		want := map[bool]string{true: runnerwire.MethodCreateGated, false: runnerwire.MethodCreateSandbox}[held]
		if len(got) != 1 || got[0].method != want {
			t.Fatalf("GateAgent %v went as %v; want one %s", held, got, want)
		}
		var sent runnerwire.CreateSandboxArgs
		if err := json.Unmarshal(got[0].args, &sent); err != nil || sent.Spec.GateAgent != held {
			t.Fatalf("GateAgent %v arrived as %v (%v)", held, sent.Spec.GateAgent, err)
		}
		if sb.GateUID != "uid-1" {
			t.Fatalf("the held pod's UID did not come back: %+v", sb)
		}
	}
}

// A runner that offers VMs and holds an agent is still never sent a held VM create.
func TestGatedCreateForAVMIsRefused(t *testing.T) {
	var calls gatedCalls
	vm := &runnerwire.VMCaps{MachineType: "pc-q35-10.0", CPUModel: "Haswell-v4", QEMUVersion: "10.0.13"}
	org := gatedOrg(t, rid, gatedCaps(true, vm), &calls, gatedNeverAnswer)
	_, err := org.CreateSandbox(ctxT(t), gatedHoldSpec(func(s *runner.SandboxSpec) { s.MachineKind = types.MachineKind("linux_vm") }))
	if !errors.Is(err, runner.ErrGatedStartUnsupported) {
		t.Fatalf("held VM create = %v; want ErrGatedStartUnsupported", err)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("the refused VM create reached the runner: %v", got)
	}
}

// A runner of another id owns no ref the organisation holds: neither verb is sent for it.
func TestGatedReleaseVerbsRefuseAForeignRef(t *testing.T) {
	var calls gatedCalls
	org := gatedOrg(t, rid, gatedCaps(true, nil), &calls, gatedNeverAnswer)
	rel := gatedRelease()
	rel.Ref = placement.RunnerRefPrefix(uuid.NewString()) + "pod-1"
	if err := org.ReleaseGate(ctxT(t), rel); !errors.Is(err, remote.ErrForeignRef) || errors.Is(err, runner.ErrGateNotReleased) {
		t.Fatalf("release of a foreign ref = %v; want ErrForeignRef only", err)
	}
	if _, err := org.AwaitGatedStart(ctxT(t), rel, nil); !errors.Is(err, remote.ErrForeignRef) {
		t.Fatalf("await of a foreign ref = %v; want ErrForeignRef", err)
	}
	if got := calls.all(); len(got) != 0 {
		t.Fatalf("a foreign ref reached the runner: %v", got)
	}
}

// Only the runner's gate_not_released answer, which its substrate certified, says the release did not
// apply. A generic refusal (what an older runner answers too), the other verb's code, a plain error, an
// offline answer and the caller's deadline all leave the outcome unknown, so none of them is
// ErrGateNotReleased.
func TestGatedReleaseErrorsKeepWhatIsKnown(t *testing.T) {
	cases := []struct {
		name       string
		answer     error
		wait       time.Duration // the caller's deadline; zero for the test's own
		notRelease bool
	}{
		{"the substrate certified it", &runnerwire.Error{Code: runnerwire.CodeGateNotReleased, Message: "the gate was removed"}, 0, true},
		{"a generic refusal", runnerwire.Refuse("not a pod this runner holds"), 0, false},
		{"a refusal of the call layer", runnerwire.Refuse("runner connection has too many pending calls; reconnect to clear abandoned calls"), 0, false},
		{"the await's code", &runnerwire.Error{Code: runnerwire.CodeGateGone, Message: "gone"}, 0, false},
		{"a failure on the runner", errors.New("the patch's answer did not arrive"), 0, false},
		{"the runner's offline answer", runner.ErrRunnerOffline, 0, false},
		{"the caller's deadline", nil, 50 * time.Millisecond, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls gatedCalls
			org := gatedOrg(t, rid, gatedCaps(true, nil), &calls, func(ctx context.Context, _ *runnerwire.Peer, _ uint32, _ string, _ json.RawMessage) (any, error) {
				if c.answer == nil {
					select {
					case <-ctx.Done():
					case <-time.After(time.Second):
					}
					return nil, errors.New("the runner answered late")
				}
				return nil, c.answer
			})
			ctx := ctxT(t)
			if c.wait > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.wait)
				defer cancel()
			}
			err := org.ReleaseGate(ctx, gatedRelease())
			if err == nil || errors.Is(err, runner.ErrGateNotReleased) != c.notRelease {
				t.Fatalf("release = %v; ErrGateNotReleased=%v want %v", err, errors.Is(err, runner.ErrGateNotReleased), c.notRelease)
			}
			got := calls.all()
			var sent runner.GateRelease
			if len(got) != 1 || got[0].method != runnerwire.MethodReleaseGate || json.Unmarshal(got[0].args, &sent) != nil || sent != gatedRelease() {
				t.Fatalf("the runner was sent %v; want one release_gate for %+v", got, gatedRelease())
			}
		})
	}
}

// A release the runner applied answers nil.
func TestGatedReleaseAnswersNilWhenTheRunnerApplied(t *testing.T) {
	var calls gatedCalls
	org := gatedOrg(t, rid, gatedCaps(true, nil), &calls, func(context.Context, *runnerwire.Peer, uint32, string, json.RawMessage) (any, error) {
		return nil, nil
	})
	if err := org.ReleaseGate(ctxT(t), gatedRelease()); err != nil {
		t.Fatalf("release = %v", err)
	}
}

// AwaitGatedStart reports where the runner says the containers run and hands each waiting detail to the
// caller in order. Only the runner's gate_gone answer is ErrGateGone; a generic refusal and any other
// error are not.
func TestGatedAwaitReportsWhereAndMapsOnlyItsOwnCode(t *testing.T) {
	var calls gatedCalls
	answers := make(chan error, 5)
	org := gatedOrg(t, rid, gatedCaps(true, nil), &calls, func(ctx context.Context, rp *runnerwire.Peer, call uint32, method string, _ json.RawMessage) (any, error) {
		if err := <-answers; err != nil {
			return nil, err
		}
		for _, detail := range []string{"waiting for the proxy", "waiting for the agent"} {
			data, _ := runnerwire.Marshal(runnerwire.Waiting{Detail: detail})
			if err := rp.Event(ctx, runnerwire.Event{Kind: runnerwire.EventWaiting, Call: call, Data: data}); err != nil {
				return nil, err
			}
		}
		return runnerwire.AwaitGatedStartResult{Where: &runner.SandboxWhere{Node: "node-a"}}, nil
	})
	answers <- nil
	var details []string
	where, err := org.AwaitGatedStart(ctxT(t), gatedRelease(), func(d string) { details = append(details, d) })
	if err != nil || where == nil || where.Node != "node-a" {
		t.Fatalf("await = %+v, %v", where, err)
	}
	if len(details) != 2 || details[0] != "waiting for the proxy" || details[1] != "waiting for the agent" {
		t.Fatalf("waiting details = %v", details)
	}
	for name, c := range map[string]struct {
		answer error
		gone   bool
	}{
		"the substrate's gate_gone":   {&runnerwire.Error{Code: runnerwire.CodeGateGone, Message: "no released pod"}, true},
		"a generic refusal":           {runnerwire.Refuse("this runner cannot release a held sandbox"), false},
		"a refusal of the call layer": {runnerwire.Refuse("runner connection has too many pending calls; reconnect to clear abandoned calls"), false},
		"the release's code":          {&runnerwire.Error{Code: runnerwire.CodeGateNotReleased, Message: "x"}, false},
		"a failure on the runner":     {errors.New("the pod never became ready"), false},
	} {
		answers <- c.answer
		_, err := org.AwaitGatedStart(ctxT(t), gatedRelease(), nil)
		if err == nil || errors.Is(err, runner.ErrGateGone) != c.gone || errors.Is(err, runner.ErrGateNotReleased) {
			t.Fatalf("%s: await = %v; ErrGateGone=%v want %v, and never ErrGateNotReleased", name, err, errors.Is(err, runner.ErrGateGone), c.gone)
		}
	}
	for _, c := range calls.all() {
		if c.method != runnerwire.MethodAwaitGatedStart {
			t.Fatalf("an await sent %s", c.method)
		}
	}
}
