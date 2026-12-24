// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/runneragent"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/google/uuid"
)

// lateStopSub is the manager's substrate whose generation-aware stop is held at its start until release is closed,
// as a stop that has inspected the run's proxy and is still on its way, and whose replace succeeds.
type lateStopSub struct {
	*localSub
	stopping chan struct{} // receives once each stop starts
	release  chan struct{}
}

func (s lateStopSub) StopProxyAt(context.Context, string, int) error {
	s.stopping <- struct{}{}
	<-s.release
	return nil
}
func (s lateStopSub) EndSandboxAt(context.Context, string, int) error    { return nil }
func (s lateStopSub) CanReplaceProxy(context.Context, string) error      { return nil }
func (s lateStopSub) EnsureProxyImage(context.Context) error             { return nil }
func (s lateStopSub) ReplaceProxy(context.Context, string, []byte) error { return nil }
func (s lateStopSub) ReplaceProxyHashedAt(context.Context, string, []byte, int) (string, error) {
	return "", nil
}

// A stop_proxy still on its way when a replace_proxy revives the run's proxy, and answered after it, records no
// ProxyStoppedAt: it may have stopped only the proxy the revive replaced, and the record would say the revived one is
// stopped, so the lapse check would leave it running. A stop_proxy sent after the revive records it (#4656).
func TestALateStopAfterAReviveLeavesTheRevivedProxyLive(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
		t.Fatal(err)
	}
	s := lateStopSub{localSub: sub, stopping: make(chan struct{}, 2), release: make(chan struct{})}
	runnerID := uuid.NewString()
	d, err := runneragent.New(runneragent.Config{
		RunnerID: runnerID, Substrate: s, HoldsSandbox: m.HoldsSandbox, Covered: m.CoversRef,
		BeforeCreate: m.BeforeCreate, Created: m.Created, CreateFailed: m.CreateFailed,
		BeforeRefCall: m.BeforeRefCall, AfterRefCall: m.AfterRefCall, CheckSelftest: m.CheckSelftest,
		MutationFinished: m.MutationFinished, ExecutionResult: m.ExecutionResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := placement.RunnerRefPrefix(runnerID) + id.String()
	a, b := runnerwire.Loopback()
	defer b.Close()
	peer := runnerwire.NewPeer(a, runnerwire.PeerConfig{})
	defer peer.Close()
	call := func(callID uint32, method string, args any) error {
		data, err := runnerwire.Marshal(args)
		if err != nil {
			return err
		}
		_, err = d.Call(t.Context(), peer, callID, method, data)
		return err
	}
	stopped := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.state.Runs[id].ProxyStoppedAt != nil
	}
	late := make(chan error, 1)
	go func() { late <- call(1, runnerwire.MethodStopProxy, runnerwire.RefArgs{Ref: ref, PolicyGeneration: 2}) }()
	<-s.stopping
	revive := runnerwire.ReplaceProxyArgs{Ref: ref, CfgJSON: []byte(`{"run_id":"` + id.String() + `"}`), PolicyGeneration: 3}
	if err := call(2, runnerwire.MethodReplaceProxy, revive); err != nil {
		t.Fatalf("replace_proxy = %v", err)
	}
	close(s.release)
	if err := <-late; err != nil {
		t.Fatalf("the late stop_proxy = %v", err)
	}
	if stopped() {
		t.Fatal("a stop_proxy answered after the revive recorded the revived proxy as stopped")
	}
	if err := call(3, runnerwire.MethodStopProxy, runnerwire.RefArgs{Ref: ref, PolicyGeneration: 3}); err != nil {
		t.Fatalf("stop_proxy after the revive = %v", err)
	}
	if !stopped() {
		t.Fatal("a stop_proxy sent after the revive recorded no ProxyStoppedAt")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.mutationsDrained(id) || len(m.overtaken) != 0 {
		t.Fatalf("drained %v, overtaken %v; want no mutation and no mark left", m.mutationsDrained(id), m.overtaken)
	}
}

// The mark is the overtaken stop's own: a stop_proxy admitted after the revive, while the overtaken one is still in
// flight, records ProxyStoppedAt, whichever of the two is answered first.
func TestAStopAfterAReviveRecordsItsOwnStopBesideAnOvertakenOne(t *testing.T) {
	for name, lateFirst := range map[string]bool{"the overtaken stop answers first": true, "the later stop answers first": false} {
		t.Run(name, func(t *testing.T) {
			m, _, _, org := managerFixture(t)
			id := createLocal(t, m, org)
			if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
				t.Fatal(err)
			}
			ref := id.String()
			begin := func(method string) context.Context {
				ctx := runner.WithCallID(t.Context())
				if err := m.BeforeRefCall(ctx, method, ref, uuid.Nil); err != nil {
					t.Fatalf("%s: %v", method, err)
				}
				return ctx
			}
			stopped := func() bool { return m.state.Runs[id].ProxyStoppedAt != nil }
			finish := func(ctx context.Context, method string) {
				if err := m.AfterRefCall(ctx, method, ref, "", uuid.Nil); err != nil {
					t.Fatalf("%s: %v", method, err)
				}
				if err := m.MutationFinished(ctx, method, ref, uuid.Nil, uuid.Nil, nil); err != nil {
					t.Fatalf("%s: %v", method, err)
				}
			}
			late, revive := begin(runnerwire.MethodStopProxy), begin(runnerwire.MethodReplaceProxy)
			finish(revive, runnerwire.MethodReplaceProxy)
			after := begin(runnerwire.MethodStopProxy)
			if lateFirst {
				finish(late, runnerwire.MethodStopProxy)
				if stopped() {
					t.Fatal("the overtaken stop recorded the revived proxy as stopped")
				}
			}
			finish(after, runnerwire.MethodStopProxy)
			if !stopped() {
				t.Fatal("the stop sent after the revive recorded no ProxyStoppedAt")
			}
			if !lateFirst {
				finish(late, runnerwire.MethodStopProxy)
			}
			if !m.mutationsDrained(id) || len(m.overtaken) != 0 {
				t.Fatalf("overtaken %v; want no mutation and no mark left", m.overtaken)
			}
		})
	}
}
