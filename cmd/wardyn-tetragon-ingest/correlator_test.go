// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type fakeLister struct {
	containers []managedContainer
	calls      int
}

func (f *fakeLister) managedContainers(ctx context.Context) ([]managedContainer, error) {
	f.calls++
	return f.containers, nil
}

// fakeWatcher stands in for the `docker events` stream: it announces a fixed
// set of containers, then blocks until ctx is done (as the real stream does).
type fakeWatcher struct {
	announce []managedContainer
	seen     chan struct{}
}

func (f *fakeWatcher) watchContainers(ctx context.Context, add func(managedContainer)) error {
	for _, mc := range f.announce {
		add(mc)
	}
	if f.seen != nil {
		close(f.seen)
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestDockerCorrelator_FullAndShortID(t *testing.T) {
	run := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	full := "0123456789abcdef0123456789abcdef" // 32 chars
	lister := &fakeLister{containers: []managedContainer{{ID: full, RunID: run}}}
	c := newDockerCorrelator(lister, nil, time.Minute)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	if r, ok := c.RunForContainer(full); !ok || r != run {
		t.Errorf("full id: got %v/%v, want %v", r, ok, run)
	}
	if r, ok := c.RunForContainer(full[:12]); !ok || r != run {
		t.Errorf("short id: got %v/%v, want %v", r, ok, run)
	}
	// A longer-than-short prefix Tetragon might emit.
	if r, ok := c.RunForContainer(full[:20]); !ok || r != run {
		t.Errorf("prefix id: got %v/%v, want %v", r, ok, run)
	}
	if _, ok := c.RunForContainer("ffffffffffff"); ok {
		t.Error("unknown id should not resolve")
	}
	if _, ok := c.RunForContainer(""); ok {
		t.Error("empty id should not resolve")
	}
}

func TestDockerCorrelator_OnMissRefreshThrottled(t *testing.T) {
	run := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	lister := &fakeLister{} // starts empty
	c := newDockerCorrelator(lister, nil, time.Hour)
	_ = c.Refresh(context.Background())
	callsAfterFirst := lister.calls

	// A miss should NOT trigger a refresh because the throttle gap is huge.
	if _, ok := c.RunForContainer("newcontainer"); ok {
		t.Error("should miss on empty index")
	}
	if lister.calls != callsAfterFirst {
		t.Errorf("on-miss refresh should be throttled; calls went %d -> %d", callsAfterFirst, lister.calls)
	}

	// Now make the container available and use a zero throttle: a miss should
	// refresh and then resolve.
	lister.containers = []managedContainer{{ID: "newcontainer000000000000", RunID: run}}
	c2 := newDockerCorrelator(lister, nil, 0)
	_ = c2.Refresh(context.Background())
	lister.containers = []managedContainer{{ID: "appears-later-00000000000", RunID: run}}
	if r, ok := c2.RunForContainer("appears-later-00000000000"); !ok || r != run {
		t.Errorf("on-miss refresh should pick up a new container: got %v/%v", r, ok)
	}
}

// TestDockerListerReadsLabelsByKey: docker's Labels column is a comma-joined
// list; the keys the index needs are read as their own fields. The fake docker
// answers each format the way docker does: the joined column or the per-key
// fields.
func TestDockerListerReadsLabelsByKey(t *testing.T) {
	const own, other = "33333333-3333-3333-3333-333333333333", "44444444-4444-4444-4444-444444444444"
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"*'.Label \"wardyn.run-id\"'*) printf '%s\\n' '{\"ID\":\"c1\",\"Component\":\"agent\",\"RunID\":\"" + own + "\"}' ;;\n" +
		"*) printf '%s\\n' '{\"ID\":\"c1\",\"Labels\":\"wardyn.run-id=" + own +
		",wardyn.component=agent,wardyn.managed=true,wardyn.agent=x,wardyn.run-id=" + other + "\"}' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, err := cliDockerLister{}.managedContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "c1" || got[0].RunID.String() != own {
		t.Fatalf("managed = %+v, want c1 attributed to its own run %s", got, own)
	}
}

// Unmapped host-wide events must not leak

// fakeGTCorrelator implements groundtruth.Correlator with a single known
// mapping, so a synthetic exec line can be made to resolve (or not) without
// pulling in the docker-CLI/index-refresh machinery exercised above.
type fakeGTCorrelator struct {
	id  string
	run uuid.UUID
}

func (f fakeGTCorrelator) RunForContainer(id string) (uuid.UUID, bool) {
	if id == f.id {
		return f.run, true
	}
	return uuid.Nil, false
}

// TestUnmappedHostEventNotForwardedByDefault pins the default gate. Tetragon
// is a host sensor and observes every process on the box, not only Wardyn's.
// An exec event from a container the docker correlator does not recognise (a
// non-Wardyn container, or a bare host process) must not reach the control
// plane's undeletable audit log / SIEM fanout with run_id NULL +
// correlation=unmapped — that would leak secrets and PII of workloads Wardyn
// does not own. A processLine without gatedMapper forwards the unmapped
// event, and this assertion fails.
func TestUnmappedHostEventNotForwardedByDefault(t *testing.T) {
	run := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	corr := fakeGTCorrelator{id: "wardyncontainerid0000", run: run}

	var (
		mu     sync.Mutex
		bodies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	sink := newEventSink(srv.URL, "tok", 64, 8, 20*time.Millisecond, srv.Client())

	// The real production wiring (run() in main.go): gatedMapper around the
	// Tetragon mapper, allowUnmapped left at its zero value (false) — secure
	// by default, no opt-in flag set.
	mapper := &gatedMapper{inner: groundtruth.NewMapper(corr)}

	const unmappedBin = "/usr/bin/nonwardyn-marker"
	const mappedBin = "/usr/bin/wardyn-marker"
	unmappedLine := []byte(`{"process_exec":{"process":{"binary":"` + unmappedBin + `","docker":"othercontainerid0000"}}}`)
	mappedLine := []byte(`{"process_exec":{"process":{"binary":"` + mappedBin + `","docker":"wardyncontainerid0000"}}}`)

	processLine(unmappedLine, mapper, sink)
	processLine(mappedLine, mapper, sink)

	// processLine is synchronous; close() drains + flushes the buffered batch
	// and blocks until the worker exits, so no polling is needed.
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sink.close(closeCtx)

	bodyContains := func(want string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, b := range bodies {
			if strings.Contains(b, want) {
				return true
			}
		}
		return false
	}
	if bodyContains(unmappedBin) {
		t.Error("unmapped host-wide event was forwarded to the audit sink by default (W24-S1-1 regression)")
	}
	if !bodyContains(mappedBin) {
		t.Error("run-mapped event must still be forwarded")
	}
}

// TestGatedMapper_ForwardsUnmappedWhenOptedIn proves the escape hatch: with
// allowUnmapped set (-forward-unmapped-host-events /
// WARDYN_GROUNDTRUTH_FORWARD_UNMAPPED_HOST_EVENTS=true in main.go's run()),
// an unmapped event is forwarded exactly as before this fix — full-host
// detection coverage remains available to an operator who explicitly wants
// it, visible (run_id NULL, correlation=unmapped) rather than silently
// dropped.
func TestGatedMapper_ForwardsUnmappedWhenOptedIn(t *testing.T) {
	mapper := &gatedMapper{inner: groundtruth.NewMapper(nil), allowUnmapped: true}
	line := []byte(`{"process_exec":{"process":{"binary":"/usr/bin/nonwardyn","docker":"unknown0000"}}}`)
	ev, ok := mapper.MapLine(line)
	if !ok {
		t.Fatal("unmapped event must still be emitted when opted in")
	}
	if ev.RunID != nil {
		t.Errorf("run id = %v, want nil for an unmapped event", ev.RunID)
	}
}

// Short-lived containers must keep moving the counters

// TestDockerCorrelator_ResolvesAfterContainerExits is half of the frozen-counter
// guard. If Refresh replaced the index with the current `docker ps` snapshot,
// then the moment a run's container exited (and teardown removed it) every
// kernel event still coming down the lagging Tetragon tail would resolve
// unmapped, be gated, and move no counter at all. Entries outlive their
// container by containerRetention.
func TestDockerCorrelator_ResolvesAfterContainerExits(t *testing.T) {
	run := uuid.MustParse("55555555-5555-5555-5555-555555555555")
	full := "aaaabbbbccccddddeeeeffff00001111"
	lister := &fakeLister{containers: []managedContainer{{ID: full, RunID: run}}}
	c := newDockerCorrelator(lister, nil, time.Minute)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The container exits and teardown removes it: it is gone from the listing.
	lister.containers = nil
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r, ok := c.RunForContainer(full); !ok || r != run {
		t.Errorf("exited container must still correlate within the retention window: got %v/%v, want %v", r, ok, run)
	}
	if r, ok := c.RunForContainer(full[:31]); !ok || r != run { // the id form this Tetragon build emits
		t.Errorf("truncated id after exit: got %v/%v, want %v", r, ok, run)
	}

	// Past the retention window the entry is swept, so the index cannot grow
	// without bound.
	c.retain = 0
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.RunForContainer(full); ok {
		t.Error("entry must be swept once it is older than the retention window")
	}
}

// TestDockerCorrelator_WatchLearnsShortLivedContainer is the other half: a
// container that starts and exits BETWEEN two polls is never in any snapshot at
// all (reproduced live, one-shot). Only the docker event
// stream can bind it, and it must be bound without any successful listing.
func TestDockerCorrelator_WatchLearnsShortLivedContainer(t *testing.T) {
	run := uuid.MustParse("66666666-6666-6666-6666-666666666666")
	full := "1111222233334444555566667777888"
	w := &fakeWatcher{
		announce: []managedContainer{{ID: full, RunID: run}},
		seen:     make(chan struct{}),
	}
	// The lister NEVER reports the container — as `docker ps` never did.
	c := newDockerCorrelator(&fakeLister{}, w, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); c.Watch(ctx) }()
	select {
	case <-w.seen:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher never ran")
	}

	if r, ok := c.RunForContainer(full[:12]); !ok || r != run {
		t.Errorf("event-stream container must correlate: got %v/%v, want %v", r, ok, run)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not return on context cancellation")
	}
}

// TestManagedFromDockerEventLine pins the `docker events --format '{{json .}}'`
// shape the watcher parses: the labels ride on Actor.Attributes, so a create
// event alone carries everything the index needs (no follow-up inspect, which
// would race the container's removal). Non-agent containers stay out.
func TestManagedFromDockerEventLine(t *testing.T) {
	const line = `{"status":"create","id":"c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00",` +
		`"Type":"container","Action":"create","Actor":{"ID":"c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00",` +
		`"Attributes":{"image":"wardyn/agent","wardyn.managed":"true","wardyn.component":"agent",` +
		`"wardyn.run-id":"77777777-7777-7777-7777-777777777777"}},"scope":"local"}`
	var row dockerEventLine
	if err := json.Unmarshal([]byte(line), &row); err != nil {
		t.Fatal(err)
	}
	mc, ok := managedFromLabels(row.ID, row.Actor.Attributes)
	if !ok {
		t.Fatal("agent container event must yield an index entry")
	}
	if mc.RunID != uuid.MustParse("77777777-7777-7777-7777-777777777777") {
		t.Errorf("run id = %v", mc.RunID)
	}
	if mc.ID != row.Actor.ID {
		t.Errorf("container id = %q", mc.ID)
	}

	// The proxy sidecar's own kernel events are not the agent's behaviour.
	row.Actor.Attributes["wardyn.component"] = "proxy"
	if _, ok := managedFromLabels(row.ID, row.Actor.Attributes); ok {
		t.Error("proxy container must not enter the index")
	}
}

// TestGatedMapper_CountsUnmappedDrops is the visibility half: a gated event used
// to move NO counter (not observed, not dropped), so "the sensor saw nothing"
// and "the sensor saw plenty and correlated none" were the same
// observed_total==0 on /healthz. The gate must count what it refuses.
func TestGatedMapper_CountsUnmappedDrops(t *testing.T) {
	run := uuid.MustParse("88888888-8888-8888-8888-888888888888")
	mapper := &gatedMapper{inner: groundtruth.NewMapper(fakeGTCorrelator{id: "knowncontainerid0000", run: run})}

	if _, ok := mapper.MapLine([]byte(`{"process_exec":{"process":{"binary":"/bin/sh","docker":"unknowncontainer0000"}}}`)); ok {
		t.Fatal("unmapped event must still be gated")
	}
	if got := mapper.droppedUnmappedCount(); got != 1 {
		t.Errorf("dropped_unmapped = %d, want 1 after one gated event", got)
	}

	if _, ok := mapper.MapLine([]byte(`{"process_exec":{"process":{"binary":"/bin/sh","docker":"knowncontainerid0000"}}}`)); !ok {
		t.Fatal("correlated event must be forwarded")
	}
	if got := mapper.droppedUnmappedCount(); got != 1 {
		t.Errorf("dropped_unmapped = %d, want 1 — a correlated event is not a drop", got)
	}

	// An unrecorded event KIND is not a correlation failure and must not inflate
	// the counter.
	if _, ok := mapper.MapLine([]byte(`{"process_exit":{"process":{"binary":"/bin/sh"}}}`)); ok {
		t.Fatal("unrecorded kind must not map")
	}
	if got := mapper.droppedUnmappedCount(); got != 1 {
		t.Errorf("dropped_unmapped = %d, want 1 — an unrecorded kind is not a gated drop", got)
	}
}

// A failed refresh counts as the attempt: the misses that follow it within minRefreshGap start no further Docker
// query, so a wedged daemon costs one dockerRefreshTimeout and not one per missing id.
func TestMaybeRefreshThrottlesAfterAFailedAttempt(t *testing.T) {
	lister := &failingLister{}
	c := newDockerCorrelator(lister, nil, time.Hour)
	for _, id := range []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"} {
		if _, ok := c.RunForContainer(id); ok {
			t.Fatal("an unknown container resolved")
		}
	}
	if n := lister.calls.Load(); n != 1 {
		t.Errorf("%d docker queries for three misses after a failure, want 1", n)
	}
}

type failingLister struct{ calls atomic.Int32 }

func (f *failingLister) managedContainers(context.Context) ([]managedContainer, error) {
	f.calls.Add(1)
	return nil, errors.New("docker is down")
}

// gateLister answers a docker query only once release is closed, or fails it when the query's context ends, counting
// the queries and signalling the first.
type gateLister struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	list    []managedContainer
}

func newGateLister(list ...managedContainer) *gateLister {
	return &gateLister{entered: make(chan struct{}), release: make(chan struct{}), list: list}
}

func (g *gateLister) managedContainers(ctx context.Context) ([]managedContainer, error) {
	if g.calls.Add(1) == 1 {
		close(g.entered)
	}
	select {
	case <-g.release:
		return g.list, nil
	case <-ctx.Done(): // as a real docker query is killed with its context
		return nil, ctx.Err()
	}
}

func awaitJoined(t *testing.T, c *dockerCorrelator, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.joined.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d caller(s) joined the running refresh, want %d", c.joined.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// A host event that misses while another caller (the gVisor bind or sweep) already runs the refresh that lists its
// container waits for that refresh and is attributed: one docker query, one mapped event, none dropped as unmapped.
func TestDockerCorrelator_HostEventMissDuringARunningRefreshWaitsForIt(t *testing.T) {
	run := uuid.New()
	id := strings.Repeat("a", 64)
	lister := newGateLister(managedContainer{ID: id, RunID: run})
	c := newDockerCorrelator(lister, nil, time.Hour)
	mapper := &gatedMapper{inner: groundtruth.NewMapper(c)}
	type result struct {
		run uuid.UUID
		ok  bool
	}
	first := make(chan result, 1)
	go func() { r, ok := c.RunForContainerCtx(context.Background(), id); first <- result{r, ok} }()
	select {
	case <-lister.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first caller never started the query")
	}
	second := make(chan types.AuditEvent, 1)
	go func() {
		ev, _ := mapper.MapLine([]byte(`{"process_exec":{"process":{"binary":"/bin/x","docker":"` + id + `"}}}`))
		second <- ev
	}()
	awaitJoined(t, c, 1)
	close(lister.release)
	if r := <-first; !r.ok || r.run != run {
		t.Errorf("the first caller: %+v", r)
	}
	select {
	case ev := <-second:
		if ev.RunID == nil || *ev.RunID != run {
			t.Errorf("the host event was not attributed to the run: %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host event never returned")
	}
	if n := lister.calls.Load(); n != 1 {
		t.Errorf("%d docker queries, want 1", n)
	}
	if n := mapper.droppedUnmappedCount(); n != 0 {
		t.Errorf("%d events dropped as unmapped, want 0", n)
	}
}

// A caller that gives up while it waits, the one that started the refresh included, does not cancel it for the others.
func TestDockerCorrelator_CancelingAWaiterDoesNotCancelTheRefreshForTheOthers(t *testing.T) {
	run := uuid.New()
	id := strings.Repeat("b", 64)
	lister := newGateLister(managedContainer{ID: id, RunID: run})
	c := newDockerCorrelator(lister, nil, time.Hour)
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	defer cancelLeader()
	defer cancelWaiter()
	type result struct{ ok bool }
	leader, waiter, patient := make(chan result, 1), make(chan result, 1), make(chan result, 1)
	go func() { _, ok := c.RunForContainerCtx(leaderCtx, id); leader <- result{ok} }()
	select {
	case <-lister.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the leader never started the query")
	}
	go func() { _, ok := c.RunForContainerCtx(waiterCtx, id); waiter <- result{ok} }()
	go func() { _, ok := c.RunForContainerCtx(context.Background(), id); patient <- result{ok} }()
	awaitJoined(t, c, 2)
	cancelLeader()
	cancelWaiter()
	for name, ch := range map[string]chan result{"the leader": leader, "the canceled waiter": waiter} {
		select {
		case r := <-ch:
			if r.ok {
				t.Errorf("%s resolved the container before the query finished", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not return on its own cancellation", name)
		}
	}
	close(lister.release)
	select {
	case r := <-patient:
		if !r.ok {
			t.Error("the waiter that stayed lost the container: the refresh was canceled with the others")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter that stayed never returned")
	}
	if n := lister.calls.Load(); n != 1 {
		t.Errorf("%d docker queries, want 1", n)
	}
}

// A valid event line of exactly dockerEventLineMax bytes, its newline included and far past the scanner's 64 KiB
// default, is read; a line past it then ends the watch with an error at once, so Watch re-attaches, instead of
// leaving `docker events` blocked on a pipe nobody reads.
func TestCLIWatchContainersReadsLongLinesAndEndsOnAnOverlongOne(t *testing.T) {
	bin := t.TempDir()
	runID := uuid.New()
	head := `{"id":"c1","Actor":{"ID":"c1","Attributes":{"wardyn.component":"agent","wardyn.run-id":"` + runID.String() + `","pad":"`
	tail := `"}}}`
	line := head + strings.Repeat("p", dockerEventLineMax-1-len(head)-len(tail)) + tail + "\n"
	if len(line) != dockerEventLineMax {
		t.Fatalf("long line is %d bytes, want %d", len(line), dockerEventLineMax)
	}
	if err := os.WriteFile(filepath.Join(bin, "long.json"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat '" + filepath.Join(bin, "long.json") + "'\nhead -c 2000000 /dev/zero | tr '\\0' a\necho\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var added []managedContainer
	done := make(chan error, 1)
	go func() {
		done <- (cliDockerLister{}).watchContainers(context.Background(), func(mc managedContainer) { added = append(added, mc) })
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("an overlong event line ended the watch with no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch hung on an overlong event line")
	}
	if len(added) != 1 || added[0].RunID != runID {
		t.Fatalf("added %+v, want the long line's container for run %s", added, runID)
	}
}
