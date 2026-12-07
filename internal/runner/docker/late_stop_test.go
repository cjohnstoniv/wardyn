// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"slices"
	"testing"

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
