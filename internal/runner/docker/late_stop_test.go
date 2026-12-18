// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
)

// laptopPorts is the laptop local model port the tests below admit a proxy to.
var laptopPorts = []uint16{11434}

// A stop that acts for a generation, inspected the run's proxy, and finishes after a revive replaced that proxy leaves
// the revive's proxy as it found it: running, its key live and never drained, and its local model admission open.
// The proxy the stop found was started with its key's label, or by an older runnerd without it, or was already gone
// (#4656). The revive's admission is opened as its own start opens it, for the container id it started.
func TestALateStopLeavesTheRevivedProxy(t *testing.T) {
	for _, found := range []string{"labelled", "unlabelled", "gone"} {
		t.Run(found, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			sink, relay := newFakeSink(), &fakeModelRelay{}
			d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
				DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}, LocalModelRelay: relay})
			ctx := context.Background()
			spec := testSpec()
			sb, err := d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			name := proxyContainerName(spec.RunID)
			f.mu.Lock()
			old := f.containers[name]
			old.id = "old-proxy" // a daemon's container id is its own, never the name
			f.containers[old.id] = old
			switch found {
			case "unlabelled":
				delete(old.cfg.Labels, labelSinkKey)
			case "gone":
				old.removed = true
			}
			f.mu.Unlock()
			if found != "gone" {
				if err := d.openLocalModels(ctx, spec.RunID, old.id, laptopPorts); err != nil {
					t.Fatal(err)
				}
			}
			runID, cid, producer, err := d.checkStopGeneration(ctx, sb.Ref, 1) // the stop's inspect
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2); err != nil {
				t.Fatalf("the revive: %v", err)
			}
			if err := d.openLocalModels(ctx, spec.RunID, name, laptopPorts); err != nil { // the revive's admission
				t.Fatal(err)
			}
			admitted := relay.open[spec.RunID]
			if err := d.stopProxyAt(ctx, runID, cid, producer); err != nil { // the stop's late rest
				t.Fatal(err)
			}
			if got, open := relay.open[spec.RunID]; !open || !slices.Equal(got, admitted) {
				t.Errorf("after the late stop the relay admits %v (open %v); want the revived proxy's %v", got, open, admitted)
			}
			sink.mu.Lock()
			defer sink.mu.Unlock()
			keys := sink.succeeded[spec.RunID]
			if k, ok := sink.current(spec.RunID); !ok || k != keys[len(keys)-1] || slices.Contains(sink.drained, k) {
				t.Errorf("after the late stop the revived proxy's key is live %v, drained %v; want live and never drained",
					ok, slices.Contains(sink.drained, k))
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if c := f.containers[name]; c == nil || c == old || c.removed {
				t.Error("the late stop removed the revived proxy")
			}
		})
	}
}

// A stop that finds no proxy ends the run's local model admission when the proxy container it was opened for is
// gone, whose addresses another container can get. It leaves the admission while that container is there: the
// proxy a revive started, and opened it for, after the stop's inspect (#4656).
func TestAStopThatFindsNoProxyEndsOnlyAGoneProxysAdmission(t *testing.T) {
	for _, recorded := range []string{"gone", "present"} {
		t.Run(recorded, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			relay := &fakeModelRelay{}
			d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
				DecisionSink: newFakeSink(), Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}, LocalModelRelay: relay})
			ctx := context.Background()
			spec := testSpec()
			sb, err := d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			name := proxyContainerName(spec.RunID)
			f.mu.Lock()
			old := f.containers[name]
			old.id = "old-proxy"
			f.containers[old.id] = old
			f.mu.Unlock()
			if err := d.openLocalModels(ctx, spec.RunID, old.id, laptopPorts); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			old.removed = true // removed out of band, its admission still open
			f.mu.Unlock()
			runID, cid, producer, err := d.checkStopGeneration(ctx, sb.Ref, 1) // the stop's inspect finds no proxy
			if err != nil || cid != "" {
				t.Fatalf("the stop's inspect = %q, %v; want no proxy", cid, err)
			}
			if recorded == "present" {
				if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2); err != nil {
					t.Fatalf("the revive: %v", err)
				}
				if err := d.openLocalModels(ctx, spec.RunID, name, laptopPorts); err != nil { // the revive's admission
					t.Fatal(err)
				}
			}
			if err := d.stopProxyAt(ctx, runID, cid, producer); err != nil {
				t.Fatal(err)
			}
			if _, open := relay.open[spec.RunID]; open != (recorded == "present") {
				t.Errorf("the relay admits the run %v after a stop that found no proxy; want %v", open, recorded == "present")
			}
		})
	}
}

// reviveAfterRemoveDocker runs revive once, right after the first removal of a container by the name it watches: a
// revive that lands between a stop's removal by name and that stop's settlement.
type reviveAfterRemoveDocker struct {
	*fakeDocker
	name   string
	revive func()
}

func (s *reviveAfterRemoveDocker) ContainerRemove(ctx context.Context, id string, o client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	res, err := s.fakeDocker.ContainerRemove(ctx, id, o)
	if revive := s.revive; id == s.name && revive != nil {
		s.revive = nil
		revive()
	}
	return res, err
}

// A stop by name drains and settles only the producer of the proxy its name held when it started. A revive that hands
// the run a new key after the stop removed its proxy, and before the stop settled it, keeps that key live and
// undrained, its proxy running and its local model admission open (#4656).
func TestAStopByNameSettlesOnlyTheProxyItFound(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink, relay := newFakeSink(), &fakeModelRelay{}
	runID := testSpec().RunID
	w := &reviveAfterRemoveDocker{fakeDocker: f, name: proxyContainerName(runID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
		DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}, LocalModelRelay: relay})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	var revived error
	w.revive = func() {
		if _, revived = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 0); revived == nil {
			revived = d.openLocalModels(ctx, runID, w.name, laptopPorts) // the revive's admission
		}
	}
	if err := d.StopProxy(ctx, sb.Ref); err != nil {
		t.Fatalf("StopProxy: %v", err)
	}
	if w.revive != nil || revived != nil {
		t.Fatalf("the revive inside the stop ran %v and answered %v; want it run, and nil", w.revive == nil, revived)
	}
	if _, open := relay.open[runID]; !open {
		t.Error("the stop ended the revived proxy's local model admission")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys := sink.succeeded[runID]
	if k, ok := sink.current(runID); len(keys) != 2 || !ok || k != keys[1] || slices.Contains(sink.drained, k) {
		t.Fatalf("%d keys; the revived proxy's live %v, drained %v; want two keys, the second live and never drained",
			len(keys), ok, slices.Contains(sink.drained, k))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[w.name]; c == nil || c.removed {
		t.Error("the stop removed the revived proxy")
	}
}

// TestProxyMAC_ARefusedStartOnARunnerSettlesItsOwnKey: a start that names the MAC and is refused settles the key its
// attempt was handed, by that key, before the second attempt takes a key of its own. A settlement of whatever producer
// the run has (the zero hash) could reach a proxy another revive started in between (#4656).
func TestProxyMAC_ARefusedStartOnARunnerSettlesItsOwnKey(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	refused := 0
	m := macRefusingDocker{fakeDocker: f, atStart: true, refused: &refused, named: map[string]bool{}}
	sink := newFakeSink()
	d := newWithClient(m, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal",
		RunnerID: "runner-1", DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}})
	ctx := context.Background()
	spec := testSpec()
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.ReplaceProxy(ctx, sb.Ref, renderedTestConfig(t, "fresh")); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	// In order: the create's refused start's key, the replaced proxy's, and the replace's refused start's key.
	keys := sink.succeeded[spec.RunID]
	if refused != 2 || len(keys) != 4 || !slices.Equal(sink.gone, keys[:3]) || !sink.live[spec.RunID] {
		t.Fatalf("%d refusals, %d keys, settled %x, live %v; want each refused start's key and the replaced proxy's settled by key, and the last key live",
			refused, len(keys), sink.gone, sink.live[spec.RunID])
	}
}

// On a runner, the proxy that refused allowed_peers is removed and the key it was started with settled, by that key,
// before the retry takes one of its own (#4656).
func TestProxyPeersOnly_ARefusingProxyOnARunnerSettlesItsOwnKey(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.olderProxyRefuses = "allowed_peers"
	sink := newFakeSink()
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", ProxyPeersOnlyByDefault: true,
		RunnerID: "runner-1", DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}})
	spec := testSpec()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys := sink.succeeded[spec.RunID]
	if len(keys) != 2 || !slices.Equal(sink.gone, keys[:1]) || !sink.live[spec.RunID] {
		t.Fatalf("%d keys, settled %x, live %v; want the refusing proxy's key settled by key and the retry's live",
			len(keys), sink.gone, sink.live[spec.RunID])
	}
}

// Two revives of one run never overlap in the driver. A revive that comes while another has handed the run its key,
// and not yet created the proxy for it, waits for that one, so it never settles that key while no container carries
// it. Given up while it waits, it touches nothing; run after, it replaces the first one's proxy and settles that
// proxy's key by the key (#4712).
func TestOverlappingRevivesOfOneRunDoNotSettleEachOthersKey(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink := newFakeSink()
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
		DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}})
	ctx := context.Background()
	spec := testSpec()
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	name := proxyContainerName(spec.RunID)
	var second error
	f.mu.Lock()
	f.onCreate = func(n string) {
		if n != name {
			return
		}
		f.mu.Lock()
		f.onCreate = nil
		f.mu.Unlock()
		// The first revive has handed the run its key, and its proxy does not exist yet.
		wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, second = d.ReplaceProxyHashedAt(wctx, sb.Ref, renderedTestConfig(t, "second"), 0)
	}
	f.mu.Unlock()
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "first"), 0); err != nil {
		t.Fatalf("the first revive: %v", err)
	}
	if !errors.Is(second, context.DeadlineExceeded) {
		t.Fatalf("the overlapping revive answered %v; want it to wait for the first, until its context ended", second)
	}
	sink.mu.Lock()
	keys := slices.Clone(sink.succeeded[spec.RunID])
	k, live := sink.current(spec.RunID)
	sink.mu.Unlock()
	if len(keys) != 2 || !live || k != keys[1] {
		t.Fatalf("%d keys, live %v; want the create's and the first revive's, the first revive's live", len(keys), live)
	}
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "second"), 0); err != nil {
		t.Fatalf("the second revive, after the first: %v", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys = sink.succeeded[spec.RunID]
	if len(keys) != 3 || !sink.live[spec.RunID] || len(sink.gone) == 0 || sink.gone[len(sink.gone)-1] != keys[1] {
		t.Fatalf("%d keys, live %v, settled %x; want the first revive's key settled by that key and the second's live",
			len(keys), sink.live[spec.RunID], sink.gone)
	}
}

// reviveBeforeStopDocker runs revive once, right before the first stop of a container by the name it watches: a revive
// that lands after a stop read the proxy it stops, so the stop and removal by name take the revived proxy.
type reviveBeforeStopDocker struct {
	*fakeDocker
	name   string
	revive func()
}

func (s *reviveBeforeStopDocker) ContainerStop(ctx context.Context, id string, o client.ContainerStopOptions) (client.ContainerStopResult, error) {
	if revive := s.revive; id == s.name && revive != nil {
		s.revive = nil
		revive()
	}
	return s.fakeDocker.ContainerStop(ctx, id, o)
}

// A stop by name that removes a proxy a revive started after the stop read the one it stops settles the revived proxy's
// key at the removal, by that key, and ends its local model admission. Containment still removes the proxy (#4712).
func TestAStopByNameSettlesARevivedProxyItRemoved(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink, relay := newFakeSink(), &fakeModelRelay{}
	runID := testSpec().RunID
	w := &reviveBeforeStopDocker{fakeDocker: f, name: proxyContainerName(runID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
		DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}, LocalModelRelay: relay})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	var revived error
	w.revive = func() {
		if _, revived = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 0); revived == nil {
			revived = d.openLocalModels(ctx, runID, w.name, laptopPorts) // the revive's admission
		}
	}
	if err := d.StopProxy(ctx, sb.Ref); err != nil {
		t.Fatalf("StopProxy: %v", err)
	}
	if w.revive != nil || revived != nil {
		t.Fatalf("the revive inside the stop ran %v and answered %v; want it run, and nil", w.revive == nil, revived)
	}
	if _, open := relay.open[runID]; open {
		t.Error("the relay still admits the removed proxy's addresses")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys := sink.succeeded[runID]
	if len(keys) != 2 || sink.live[runID] || len(sink.gone) == 0 || sink.gone[len(sink.gone)-1] != keys[1] {
		t.Fatalf("%d keys, live %v, settled %x; want two keys, the revived proxy's settled by its key",
			len(keys), sink.live[runID], sink.gone)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[w.name]; c == nil || !c.removed {
		t.Error("the stop left the revived proxy")
	}
}

// stopAfterInspectDocker runs stop once, right after the first inspect of the container id it watches answers.
type stopAfterInspectDocker struct {
	*fakeDocker
	id   string
	stop func()
}

func (s *stopAfterInspectDocker) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	res, err := s.fakeDocker.ContainerInspect(ctx, id, o)
	if stop := s.stop; id == s.id && stop != nil {
		s.stop = nil
		stop()
	}
	return res, err
}

// A stop by name that removes the proxy after its start read the proxy's addresses for the local model relay, and
// before the admission opened, leaves no admission for the removed container's addresses: the start ends it and
// fails (#4712).
func TestAProxyRemovedBeforeItsRelayAdmissionOpensIsNotAdmitted(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	relay := &fakeModelRelay{}
	runID := testSpec().RunID
	w := &stopAfterInspectDocker{fakeDocker: f, id: proxyContainerName(runID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1",
		DecisionSink: newFakeSink(), Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}, LocalModelRelay: relay})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	stopped := errors.New("the stop did not run")
	w.stop = func() { stopped = d.StopProxy(ctx, sb.Ref) }
	if err := d.openLocalModels(ctx, runID, w.id, laptopPorts); err == nil {
		t.Error("the start opened the relay for a proxy removed under it; want an error")
	}
	if stopped != nil {
		t.Fatalf("the stop inside the start's inspect: %v", stopped)
	}
	if _, open := relay.open[runID]; open {
		t.Error("the relay admits the removed proxy's addresses; want the admission ended")
	}
}
