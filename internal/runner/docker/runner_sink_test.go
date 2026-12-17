// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// fakeSink is the decision sink as the driver drives it. Succeed refuses a run whose last proxy is not
// settled, and Drain and ProducerGone reach only the run's current producer (any, for the zero hash), as
// runnerd's sink does. A drained producer admits no more decisions.
type fakeSink struct {
	mu         sync.Mutex
	live       map[uuid.UUID]bool
	succeeded  map[uuid.UUID][][32]byte
	registered map[uuid.UUID][32]byte
	gone       [][32]byte // the producer each ProducerGone named
	drained    [][32]byte // the producer each drain reached, a drain that reached none left out
	calls      []string
}

// current is the run's live producer, false for none; s.mu is held.
func (s *fakeSink) current(id uuid.UUID) ([32]byte, bool) {
	keys := s.succeeded[id]
	if !s.live[id] || len(keys) == 0 {
		return [32]byte{}, false
	}
	return keys[len(keys)-1], true
}

func newFakeSink() *fakeSink {
	return &fakeSink{live: map[uuid.UUID]bool{}, succeeded: map[uuid.UUID][][32]byte{}, registered: map[uuid.UUID][32]byte{}}
}

func (s *fakeSink) NewKey() (string, [32]byte, error) {
	var k [32]byte
	_, _ = rand.Read(k[:])
	return hex.EncodeToString(k[:]), sha256.Sum256(k[:]), nil
}

func (s *fakeSink) Register(id uuid.UUID, h [32]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registered[id] = h
	return nil
}

func (s *fakeSink) Succeed(id uuid.UUID, h [32]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live[id] {
		return errors.New("the run's last proxy is not settled")
	}
	s.live[id] = true
	s.succeeded[id] = append(s.succeeded[id], h)
	s.calls = append(s.calls, "succeed")
	return nil
}

func (s *fakeSink) ProxyConfig(key string) any {
	return proxy.DecisionSinkConfig{URL: "tls://host.docker.internal:7000", SPKISHA256: strings.Repeat("ab", 32), Key: key}
}

func (s *fakeSink) Drain(_ context.Context, id uuid.UUID, h [32]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k, ok := s.current(id); ok && (h == ([32]byte{}) || h == k) {
		s.drained = append(s.drained, k)
	}
	s.calls = append(s.calls, "drain")
	return nil
}

func (s *fakeSink) ProducerGone(_ context.Context, id uuid.UUID, h [32]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if keys := s.succeeded[id]; h == ([32]byte{}) || (len(keys) > 0 && keys[len(keys)-1] == h) {
		s.live[id] = false
	}
	s.gone = append(s.gone, h)
	s.calls = append(s.calls, "gone")
	return nil
}

// memEvidence is the runner's record store in memory.
type memEvidence struct {
	mu sync.Mutex
	m  map[uuid.UUID][]byte
}

func (e *memEvidence) LoadEvidence(id uuid.UUID) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.m[id], nil
}

func (e *memEvidence) SaveEvidence(id uuid.UUID, b []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.m[id] = b
	return nil
}

// proxyStdinConfig is the last config the proxy name read on stdin.
func proxyStdinConfig(t *testing.T, f *fakeDocker, name string) map[string]json.RawMessage {
	t.Helper()
	var last map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(f.stdinOf(name)))
	for {
		var c map[string]json.RawMessage
		if err := dec.Decode(&c); errors.Is(err, io.EOF) {
			return last
		} else if err != nil {
			t.Fatal(err)
		}
		last = c
	}
}

// Every proxy the driver creates on a runner, at a run's create and at a revive's replace, mounts nothing
// from the host and sends its decisions to runnerd's sink with a key of its own: the key's hash is in the
// run's record and was handed to the sink, after the old proxy was drained, removed and settled. A
// decision_spool_dir that arrives in a received config never survives, on a runner or on the
// organisation's own substrate, which gets no sink either.
func TestEveryProxyMountsNothingAndRunnerProxiesSendToTheSink(t *testing.T) {
	for _, tc := range []struct {
		name   string
		runner bool
	}{{"a runner", true}, {"the organisation's own substrate", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			sink, ev := newFakeSink(), &memEvidence{m: map[uuid.UUID][]byte{}}
			cfg := Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal"}
			if tc.runner {
				cfg.RunnerID, cfg.DecisionSink, cfg.Evidence = "runner-1", sink, ev
			}
			d := newWithClient(f, cfg)
			ctx := context.Background()
			spec := testSpec()
			name := proxyContainerName(spec.RunID)
			check := func(step string, n int) {
				t.Helper()
				f.mu.Lock()
				host := f.containers[name].host
				f.mu.Unlock()
				if len(host.Mounts) != 0 || len(host.Binds) != 0 {
					t.Fatalf("%s: the proxy mounts %v %v; a proxy shares no directory with the host", step, host.Mounts, host.Binds)
				}
				c := proxyStdinConfig(t, f, name)
				if _, ok := c["decision_spool_dir"]; ok {
					t.Fatalf("%s: decision_spool_dir survived: %s", step, c["decision_spool_dir"])
				}
				raw, ok := c["decision_sink"]
				if !tc.runner {
					if ok {
						t.Fatalf("%s: the organisation's substrate gave its proxy a decision_sink %s", step, raw)
					}
					return
				}
				var ds proxy.DecisionSinkConfig
				if err := json.Unmarshal(raw, &ds); err != nil || ds.Key == "" {
					t.Fatalf("%s: decision_sink %s (%v); want the run's sink with a key", step, raw, err)
				}
				key, _ := hex.DecodeString(ds.Key)
				h := sha256.Sum256(key)
				var kept sinkEvidence
				_ = json.Unmarshal(ev.m[spec.RunID], &kept)
				if got := sink.succeeded[spec.RunID]; len(got) != n || got[n-1] != h || kept.SinkKeyHash != hex.EncodeToString(h[:]) {
					t.Fatalf("%s: sink got %d keys, record keeps %q; want key %d of this proxy in both", step, len(got), kept.SinkKeyHash, n)
				}
			}
			sb, err := d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			check("create", 1)
			received := withSpoolDir(t, renderedTestConfig(t, "fresh"))
			if err := d.ReplaceProxy(ctx, sb.Ref, received); err != nil {
				t.Fatal(err)
			}
			check("replace", 2)
			if err := d.StopProxy(ctx, sb.Ref); err != nil {
				t.Fatal(err)
			}
			if want := "succeed drain gone succeed drain gone"; tc.runner && strings.Join(sink.calls, " ") != want {
				t.Fatalf("sink calls %q, want %q: drain before each remove, settle once it is gone, a new key after", strings.Join(sink.calls, " "), want)
			}
			if !tc.runner {
				return
			}
			if err := newWithClient(f, cfg).ReregisterSinks([]uuid.UUID{spec.RunID}); err != nil || sink.registered[spec.RunID] != sink.succeeded[spec.RunID][1] {
				t.Fatalf("a restart registered %x (%v), want the current proxy's key hash", sink.registered[spec.RunID], err)
			}
		})
	}
}

// A stop that acts for a generation drains and settles the producer of the proxy it inspected. When a revive hands
// the run to a new proxy while that stop is still on its way, the stop's late drain and completion name the old
// producer, which the revive already drained and settled, and leave the new one live and admitting: its key is in
// the new proxy's label, and the old one's in the old proxy's.
func TestALateStopCompletionLeavesTheNextProducer(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink, ev := newFakeSink(), &memEvidence{m: map[uuid.UUID][]byte{}}
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal",
		RunnerID: "runner-1", DecisionSink: sink, Evidence: ev})
	ctx := context.Background()
	spec := testSpec()
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	name := proxyContainerName(spec.RunID)
	// A daemon's container ids are its own, never the name: the old proxy's id stays its own after the revive.
	f.mu.Lock()
	old := f.containers[name]
	old.id = "old-proxy"
	f.containers[old.id] = old
	f.mu.Unlock()
	runID, cid, producer, err := d.checkStopGeneration(ctx, sb.Ref, 1) // the stop's inspect
	first := sink.succeeded[spec.RunID][0]
	if err != nil || cid != old.id || producer != hex.EncodeToString(first[:]) {
		t.Fatalf("the stop saw %q with producer %q (%v); want the old proxy and its own key", cid, producer, err)
	}
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2); err != nil {
		t.Fatal(err)
	}
	if err := d.stopProxyAt(ctx, runID, cid, producer); err != nil { // the stop's late rest
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys := sink.succeeded[spec.RunID]
	if len(keys) != 2 || !sink.live[spec.RunID] || len(sink.gone) != 2 || sink.gone[0] != first || sink.gone[1] != first {
		t.Fatalf("succeeded %d keys, live %v, settled %x; want the old producer settled twice and the new one live",
			len(keys), sink.live[spec.RunID], sink.gone)
	}
	if !slices.Equal(sink.drained, [][32]byte{first}) {
		t.Fatalf("the drains reached %x; want the old producer's at the revive, and none for the new one", sink.drained)
	}
	if k, ok := sink.current(spec.RunID); !ok || k != keys[1] || slices.Contains(sink.drained, k) {
		t.Fatal("the new proxy no longer admits a decision after the old stop's late drain")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[name]; c == old || c.removed || c.cfg.Labels[labelSinkKey] != hex.EncodeToString(keys[1][:]) {
		t.Fatalf("the new proxy was removed (%v) or carries %q; want it running with its own key", c.removed, c.cfg.Labels[labelSinkKey])
	}
}

// takenNameDocker models a revive that lost the proxy's name to another revive's proxy, started under another key:
// the first proxy create after it is armed finds that proxy under the name.
type takenNameDocker struct {
	*fakeDocker
	name  string
	taker *createdContainer
}

func (s *takenNameDocker) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if s.taker != nil && o.Name == s.name {
		s.mu.Lock()
		s.containers[s.name], s.containers[s.taker.id] = s.taker, s.taker
		s.mu.Unlock()
		s.taker = nil
		return client.ContainerCreateResult{}, fakeConflict{msg: "Conflict. The container name \"/" + s.name + "\" is already in use"}
	}
	return s.fakeDocker.ContainerCreate(ctx, o)
}

// A revive whose create finds the name taken settles the key it was handed, which no proxy runs under, so its retry,
// which removes the proxy that took the name, can hand the run to a key of its own and start the run's proxy.
func TestAReviveRetryAfterANameConflictStartsTheProxy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink, ev := newFakeSink(), &memEvidence{m: map[uuid.UUID][]byte{}}
	w := &takenNameDocker{fakeDocker: f, name: proxyContainerName(testSpec().RunID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal",
		RunnerID: "runner-1", DecisionSink: sink, Evidence: ev})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("cd", 32) // the other revive's key, which the sink already settled
	w.taker = &createdContainer{name: w.name, id: "other-proxy",
		cfg:   &container.Config{Labels: map[string]string{labelSinkKey: other}},
		host:  &container.HostConfig{NetworkMode: container.NetworkMode(internalNetName(testSpec().RunID))},
		state: &container.State{Status: "running", Running: true}}
	taker := w.taker
	if _, err := d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2); err != nil {
		t.Fatalf("a revive whose first create found the name taken = %v; want its retry to start the proxy", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	keys := sink.succeeded[testSpec().RunID]
	if len(keys) != 3 || !sink.live[testSpec().RunID] || !slices.Contains(sink.gone, keys[1]) {
		t.Fatalf("succeeded %d keys, live %v, settled %x; want the conflicted key settled and the retry's live",
			len(keys), sink.live[testSpec().RunID], sink.gone)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[w.name]; !taker.removed || c == taker || c.removed || c.cfg.Labels[labelSinkKey] != hex.EncodeToString(keys[2][:]) {
		t.Fatalf("the other proxy removed %v; the run's proxy carries %q; want the retry's proxy under its own key",
			taker.removed, c.cfg.Labels[labelSinkKey])
	}
}

// unsettlingSink refuses to settle a run's newest key once the run has had another, as a sink whose disk refuses the
// write would.
type unsettlingSink struct{ *fakeSink }

func (s unsettlingSink) ProducerGone(ctx context.Context, id uuid.UUID, h [32]byte) error {
	s.mu.Lock()
	keys := s.succeeded[id]
	newest := len(keys) > 1 && keys[len(keys)-1] == h
	s.mu.Unlock()
	if newest {
		return errors.New("sink: the settlement was not written")
	}
	return s.fakeSink.ProducerGone(ctx, id, h)
}

// A revive whose create finds the name taken, and whose own key then cannot be settled, fails with that settlement's
// error. It is no name conflict to retry: a retry could not hand the run a key of its own, and the proxy that took
// the name is left alone.
func TestAReviveWhoseKeyIsNotSettledIsNoNameConflict(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	sink := unsettlingSink{newFakeSink()}
	w := &takenNameDocker{fakeDocker: f, name: proxyContainerName(testSpec().RunID)}
	d := newWithClient(w, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal",
		RunnerID: "runner-1", DecisionSink: sink, Evidence: &memEvidence{m: map[uuid.UUID][]byte{}}})
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatal(err)
	}
	w.taker = &createdContainer{name: w.name, id: "other-proxy",
		cfg:   &container.Config{Labels: map[string]string{labelSinkKey: strings.Repeat("cd", 32)}},
		host:  &container.HostConfig{NetworkMode: container.NetworkMode(internalNetName(testSpec().RunID))},
		state: &container.State{Status: "running", Running: true}}
	taker := w.taker
	_, err = d.ReplaceProxyHashedAt(ctx, sb.Ref, renderedTestConfig(t, "fresh"), 2)
	if !errors.Is(err, runner.ErrProxyReplaceFailed) || !errors.Is(err, errKeyUnsettled) || !strings.Contains(err.Error(), "not written") {
		t.Fatalf("a revive whose key was not settled = %v; want ErrProxyReplaceFailed with the settlement's error", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if keys := sink.succeeded[testSpec().RunID]; len(keys) != 2 || taker.removed {
		t.Fatalf("%d keys handed out, the other proxy removed %v; want no retry", len(keys), taker.removed)
	}
}

// withSpoolDir adds the decision_spool_dir an organisation might send.
func withSpoolDir(t *testing.T, b []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["decision_spool_dir"] = "/org/chosen/spool"
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A runner's driver without the sink refuses to start a proxy, and leaves none behind.
func TestRunnerProxyRefusedWithoutTheSink(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", InternalNetwork: "wardyn-internal", RunnerID: "runner-1"})
	if _, err := d.CreateSandbox(context.Background(), testSpec()); !errors.Is(err, errDecisionSinkUnwired) {
		t.Fatalf("CreateSandbox = %v, want %v", err, errDecisionSinkUnwired)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[proxyContainerName(testSpec().RunID)]; c != nil && !c.removed {
		t.Fatal("a refused create left a proxy behind")
	}
}

// failingDrainSink is a sink whose drain fails, as when no proxy session came back inside its bound.
type failingDrainSink struct{ *fakeSink }

func (failingDrainSink) Drain(context.Context, uuid.UUID, [32]byte) error {
	return errors.New("no live session")
}

// A drain that fails is logged with the run, and the stop it precedes goes on.
func TestDrainSinkLogsAFailedDrain(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	d := newWithClient(newFakeDocker(), Config{RunnerID: "runner-1", DecisionSink: failingDrainSink{newFakeSink()}})
	id := uuid.New()
	d.drainSink(context.Background(), id, "")
	if out := buf.String(); !strings.Contains(out, "not drained") || !strings.Contains(out, id.String()) || !strings.Contains(out, "no live session") {
		t.Fatalf("a failed drain left the log %q; want the run and the cause", out)
	}
}

// A teardown and a revive's replace each stop the run's proxy with the stop timeout before they remove it, so a
// proxy on a runner can end its decision sink session with a TLS close instead of being killed by the removal.
func TestEveryProxyRemovalStopsTheProxyFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(*testing.T, *Driver, string) error
	}{
		{"teardown", func(t *testing.T, d *Driver, ref string) error { return d.StopSandbox(t.Context(), ref) }},
		{"a revive's replace", func(t *testing.T, d *Driver, ref string) error {
			return d.ReplaceProxy(t.Context(), ref, renderedTestConfig(t, "fresh"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"], f.images["wardyn-proxy:dev"] = true, true
			var log []string
			r := recordingDocker{fakeDocker: f, log: &log, mu: &sync.Mutex{}}
			d := newWithClient(r, Config{ProxyImage: "wardyn-proxy:dev"})
			sb, err := d.CreateSandbox(t.Context(), testSpec())
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			r.mu.Lock()
			log = nil
			r.mu.Unlock()
			if err := tc.act(t, d, sb.Ref); err != nil {
				t.Fatal(err)
			}
			name := proxyContainerName(testSpec().RunID)
			r.mu.Lock()
			defer r.mu.Unlock()
			stop := slices.Index(log, "stop "+name+" "+strconv.Itoa(int(stopTimeout.Seconds())))
			if remove := slices.Index(log, "remove "+name); stop < 0 || remove < stop {
				t.Fatalf("calls = %q; want the proxy stopped with the stop timeout before its removal", log)
			}
		})
	}
}
