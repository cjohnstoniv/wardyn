// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// workloadSweepStore is the in-memory store with the two workload calls the status sweep makes; every other
// workload call is unset and would panic.
type workloadSweepStore struct {
	*authzStore
	store.WorkloadStore

	mu     sync.Mutex
	views  []store.WorkloadView
	pushed map[uuid.UUID]string
	// recoveryCalls counts the run end and launch reads; endedCalls those that arrived with a context already over.
	recoveryCalls, endedCalls int
	// endsErr fails the run end read.
	endsErr error
}

func (f *workloadSweepStore) noteRecoveryRead(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recoveryCalls++
	if ctx.Err() != nil {
		f.endedCalls++
	}
}

func (f *workloadSweepStore) ListDueWorkloadRunEnds(ctx context.Context, _ time.Duration, after *store.WorkloadRunEndKey, _ int) ([]store.WorkloadRunEnd, *store.WorkloadRunEndKey, error) {
	f.noteRecoveryRead(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, after, f.endsErr
}

func (f *workloadSweepStore) ListLapsedK8sWorkloadLaunches(ctx context.Context, _ int) ([]store.Workload, error) {
	f.noteRecoveryRead(ctx)
	return nil, nil
}

func (f *workloadSweepStore) ListK8sWorkloadStatuses(context.Context) ([]store.WorkloadView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.WorkloadView(nil), f.views...), nil
}

func (f *workloadSweepStore) SetWorkloadStatusPushed(_ context.Context, id uuid.UUID, hash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushed[id] = hash
	return nil
}

func newWorkloadSweepServer(t *testing.T) (*Server, *workloadSweepStore) {
	t.Helper()
	f := &workloadSweepStore{authzStore: newAuthzStore(), pushed: map[uuid.UUID]string{}}
	return New(baseTestConfig(newHarness(t), f)), f
}

// k8sView is a custom resource's workload reported by runner, its current run in state.
func k8sView(name string, runner uuid.UUID, state types.RunState) store.WorkloadView {
	run, gen := uuid.New(), int64(4)
	return store.WorkloadView{Workload: store.Workload{ID: uuid.New(), Owner: "service:ci-bot", Name: name, Source: store.WorkloadSourceK8s,
		SourceNamespace: "team-a", SourceRunnerID: &runner, K8sGeneration: &gen, K8sUID: "uid-" + name, Generation: 2, CurrentGeneration: 2, CurrentRunID: &run},
		RunState: state}
}

// A workload event outside the wire's shape is refused for good, before any store call.
func TestWorkloadFromRunner_RefusesAReportOutsideItsShape(t *testing.T) {
	srv, _ := newWorkloadSweepServer(t)
	run := uuid.New()
	good := `{"op":"apply","namespace":"team-a","name":"web","uid":"u1","generation":1,"spec":{}}`
	for name, ev := range map[string]runnerwire.Event{
		"names a run":    {Kind: runnerwire.EventWorkload, RunID: &run, Data: json.RawMessage(good)},
		"unknown field":  {Kind: runnerwire.EventWorkload, Data: json.RawMessage(`{"op":"apply","namespace":"team-a","name":"web","uid":"u1","generation":1,"spec":{},"pool":"p"}`)},
		"trailing data":  {Kind: runnerwire.EventWorkload, Data: json.RawMessage(good + `{}`)},
		"unknown op":     {Kind: runnerwire.EventWorkload, Data: json.RawMessage(`{"op":"patch","namespace":"team-a","name":"web","uid":"u1"}`)},
		"bad namespace":  {Kind: runnerwire.EventWorkload, Data: json.RawMessage(`{"op":"sync","namespace":"Team_A"}`)},
		"apply, no spec": {Kind: runnerwire.EventWorkload, Data: json.RawMessage(`{"op":"apply","namespace":"team-a","name":"web","uid":"u1","generation":1}`)},
		"oversize": {Kind: runnerwire.EventWorkload, Data: json.RawMessage(`{"op":"sync","namespace":"team-a","names":["` +
			strings.Repeat("a", maxWorkloadReportBytes) + `"]}`)},
	} {
		if err := srv.WorkloadFromRunner(context.Background(), uuid.New(), "sess-1", ev); !errors.Is(err, errRunnerEventShape) {
			t.Errorf("%s: %v, want a shape refusal", name, err)
		}
	}
}

var statusNow = time.Now().UTC()

// The status a stored workload reads as: a refusal of its current spec first, then its run's state.
func TestWorkloadStatusOf(t *testing.T) {
	runner := uuid.New()
	refused := k8sView("web", runner, types.RunRunning)
	refused.Generation = 3
	refused.LastRefusal = &store.WorkloadRefusal{Generation: 3, Reason: "policy_ceiling_exceeded", Message: strings.Repeat("é", 400)}
	inactive := k8sView("web", runner, types.RunRunning)
	inactive.Generation = 3
	inactive.LastRefusal = &store.WorkloadRefusal{Generation: 3, Reason: reasonWorkloadBindingInactive}
	oldRefusal := k8sView("web", runner, types.RunRunning)
	oldRefusal.LastRefusal = &store.WorkloadRefusal{Generation: 1, Reason: "policy_ceiling_exceeded"}
	unhealthy := k8sView("web", runner, types.RunRunning)
	unhealthy.ServiceHealth, unhealthy.ServiceObservedAt = string(types.ServiceHealthUnhealthy), &statusNow
	owed := k8sView("web", runner, types.RunRunning)
	owed.Generation = 3
	noRun := k8sView("web", runner, "")
	noRun.CurrentRunID = nil
	for _, tc := range []struct {
		name  string
		v     store.WorkloadView
		phase string
	}{
		{"refused", refused, runnerwire.WorkloadPhaseRefused},
		{"binding inactive", inactive, runnerwire.WorkloadPhaseBindingInactive},
		{"a refusal of an older spec", oldRefusal, runnerwire.WorkloadPhaseRunning},
		{"unhealthy", unhealthy, runnerwire.WorkloadPhaseUnhealthy},
		{"spec ahead of its run", owed, runnerwire.WorkloadPhasePending},
		{"no run", noRun, runnerwire.WorkloadPhasePending},
		{"queued", k8sView("web", runner, types.RunQueued), runnerwire.WorkloadPhaseQueued},
		{"starting", k8sView("web", runner, types.RunStarting), runnerwire.WorkloadPhasePending},
		{"running", k8sView("web", runner, types.RunRunning), runnerwire.WorkloadPhaseRunning},
		{"completed", k8sView("web", runner, types.RunCompleted), runnerwire.WorkloadPhaseCompleted},
		{"killed", k8sView("web", runner, types.RunKilled), runnerwire.WorkloadPhaseEnded},
	} {
		a := workloadStatusOf(tc.v, statusNow)
		if a.Phase != tc.phase {
			t.Errorf("%s: phase %q, want %q", tc.name, a.Phase, tc.phase)
		}
		if err := a.Validate(); err != nil {
			t.Errorf("%s: %+v does not fit the wire: %v", tc.name, a, err)
		}
		if a.ObservedGeneration != 4 || a.Namespace != "team-a" || a.Name != "web" || a.UID != "uid-web" {
			t.Errorf("%s: status %+v, want team-a/web (uid-web) at observed generation 4", tc.name, a)
		}
	}
}

// A run's health reads in the status as the run routes serve it: one not observed lately, or a paused run's,
// is unknown, so the phase is never the health it last had, and the message says when it was last seen. A
// fresh observation says nothing, so the sweep does not push on every refresh.
func TestWorkloadStatusOf_HealthIsCurrent(t *testing.T) {
	runner := uuid.New()
	seen := statusNow.Add(-2 * serviceStatusStale)
	withHealth := func(health types.ServiceHealthState, at time.Time) store.WorkloadView {
		v := k8sView("web", runner, types.RunRunning)
		v.ServiceHealth, v.ServiceObservedAt = string(health), &at
		return v
	}
	paused := withHealth(types.ServiceHealthHealthy, statusNow)
	paused.RunPausedAt = &seen
	for _, tc := range []struct {
		name    string
		v       store.WorkloadView
		phase   string
		message string
	}{
		{"healthy and fresh", withHealth(types.ServiceHealthHealthy, statusNow), runnerwire.WorkloadPhaseRunning, ""},
		{"unhealthy and fresh", withHealth(types.ServiceHealthUnhealthy, statusNow), runnerwire.WorkloadPhaseUnhealthy, ""},
		{"healthy, not observed lately", withHealth(types.ServiceHealthHealthy, seen), runnerwire.WorkloadPhaseRunning,
			"service health unknown (unreachable): last checked " + seen.Format(time.RFC3339)},
		{"unhealthy, not observed lately", withHealth(types.ServiceHealthUnhealthy, seen), runnerwire.WorkloadPhaseRunning,
			"service health unknown (unreachable): last checked " + seen.Format(time.RFC3339)},
		{"paused", paused, runnerwire.WorkloadPhaseRunning, "service health unknown (paused): last checked " + statusNow.Format(time.RFC3339)},
	} {
		a := workloadStatusOf(tc.v, statusNow)
		if a.Phase != tc.phase || a.Message != tc.message {
			t.Errorf("%s: phase %q message %q, want %q %q", tc.name, a.Phase, a.Message, tc.phase, tc.message)
		}
	}
	// The same observation, a minute on, is the same status: the sweep stays quiet.
	stale := withHealth(types.ServiceHealthHealthy, seen)
	if workloadStatusOf(stale, statusNow) != workloadStatusOf(stale, statusNow.Add(time.Minute)) {
		t.Error("a stale health's status moved with the clock")
	}
}

// The sweep pushes a status only when it moved since it was last sent, and only to a runner whose session
// this replica holds; a READY runner gets every status of its resources again.
func TestWorkloadStatusSweep_PushesWhatMovedToItsOnlineRunner(t *testing.T) {
	srv, f := newWorkloadSweepServer(t)
	online, offline := uuid.New(), uuid.New()
	srv.cfg.RunnerOnline = func(id uuid.UUID) bool { return id == online }
	srv.runnerStreams.heldHere = srv.runnerOnline // one replica: online is held here
	fake := runnertest.NewFake()
	attachRunner(t, srv, online, fake)

	moved := k8sView("moved", online, types.RunRunning)
	same := k8sView("same", online, types.RunRunning)
	same.StatusPushed = workloadStatusHash(workloadStatusOf(same, time.Now()))
	away := k8sView("away", offline, types.RunRunning)
	unnamed := k8sView("unnamed", online, types.RunRunning)
	unnamed.K8sUID = "" // recorded before the uid column: waits for its resource's next report
	f.views = []store.WorkloadView{moved, same, away, unnamed}

	if err := srv.sweepWorkloadStatuses(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := fake.WorkloadStatuses()
	if len(got) != 1 || got[0] != workloadStatusOf(moved, time.Now()) {
		t.Fatalf("the sweep sent %+v, want only %q's status", got, moved.Name)
	}
	if f.pushed[moved.ID] != workloadStatusHash(got[0]) {
		t.Fatalf("pushed hash %q, want the hash of what was sent", f.pushed[moved.ID])
	}
	if _, ok := f.pushed[away.ID]; ok {
		t.Fatal("a status for a runner held elsewhere was recorded as sent")
	}
	if _, ok := f.pushed[unnamed.ID]; ok {
		t.Fatal("a status with no resource uid was recorded as sent")
	}

	srv.pushRunnerWorkloadStatuses(context.Background(), online)
	if got := fake.WorkloadStatuses(); len(got) != 3 || got[1].Name != "moved" || got[2].Name != "same" {
		t.Fatalf("after READY the runner holds %+v, want both of its statuses sent again", got)
	}
}

// stalledStatuses is a runner whose workload_status calls do not answer until release closes.
type stalledStatuses struct {
	*runnertest.Fake
	release chan struct{}
}

func (r *stalledStatuses) WorkloadStatus(context.Context, runnerwire.WorkloadStatusArgs) error {
	<-r.release
	return nil
}

// Status pushes that never answer cost the sweep its own budget and no more: the run end and launch reads still
// get live contexts in every pass, and each pass resumes after the workload the last one pushed to, so a healthy
// workload late in the id order is reached within a few passes.
func TestWorkloadSweeper_StalledStatusesStarveNeitherRecoveryNorLaterWorkloads(t *testing.T) {
	srv, f := newWorkloadSweepServer(t)
	stalled, healthy := uuid.New(), uuid.New()
	srv.cfg.RunnerOnline = func(uuid.UUID) bool { return true }
	srv.runnerStreams.heldHere = srv.runnerOnline
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	attachRunner(t, srv, stalled, &stalledStatuses{Fake: runnertest.NewFake(), release: release})
	fake := runnertest.NewFake()
	attachRunner(t, srv, healthy, fake)
	for i := range 4 {
		v := k8sView(fmt.Sprintf("down-%d", i), stalled, types.RunRunning)
		v.ID = uuid.UUID{byte(i + 1)}
		f.views = append(f.views, v)
	}
	late := k8sView("late", healthy, types.RunRunning)
	late.ID = uuid.UUID{0xf0}
	f.views = append(f.views, late)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); srv.workloadStatusSweeper(ctx, 200*time.Millisecond) }()
	defer func() { stop(); <-done }()
	for deadline := time.Now().Add(10 * time.Second); len(fake.WorkloadStatuses()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the healthy workload behind four stalled ones was never sent its status")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recoveryCalls == 0 || f.endedCalls != 0 {
		t.Errorf("%d run end and launch reads, %d of them with a context already over; want every read live", f.recoveryCalls, f.endedCalls)
	}
}

// The workload recovery sweep is registered where a runner and a workload store exist, records each pass as a
// tick, and reads stale once its passes stop finishing the run end and launch sweeps; a follower's pass is an
// attempt only.
func TestWorkloadRecoverySweep_ReportsItsTicksAndReadsStaleWhenPassesStopCompleting(t *testing.T) {
	srv, f := newWorkloadSweepServer(t)
	if got := srv.HealthSweeps(); slices.ContainsFunc(got, func(sw sweephealth.Sweep) bool { return sw.Name == sweephealth.WorkloadRecovery }) {
		t.Fatalf("registered with no runner: %v", got)
	}
	srv.cfg.Runner = &fakeRunner{}
	var registered []sweephealth.Sweep
	for _, sw := range srv.HealthSweeps() {
		if sw.Name == sweephealth.WorkloadRecovery {
			registered = append(registered, sw)
		}
	}
	if len(registered) != 1 || registered[0].Interval != workloadStatusEvery {
		t.Fatalf("registered %v, want the workload recovery sweep at %v", registered, workloadStatusEvery)
	}

	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	ticks := sweephealth.NewMemStore()
	tr := sweephealth.New(ticks, "r1", now)
	tr.Register(registered...)
	srv.cfg.SweepHealth = tr
	read := func() sweephealth.Status {
		t.Helper()
		st, err := tr.Status(context.Background())
		if err != nil || len(st) != 1 {
			t.Fatalf("status %v, %v", st, err)
		}
		return st[0]
	}
	runUntil := func(done func(sweephealth.Status) bool) {
		t.Helper()
		ctx, stop := context.WithCancel(t.Context())
		finished := make(chan struct{})
		go func() { defer close(finished); srv.workloadStatusSweeper(ctx, 10*time.Millisecond) }()
		defer func() { stop(); <-finished }()
		for deadline := time.Now().Add(10 * time.Second); !done(read()); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the sweep never reached the expected record: %+v", read())
			}
		}
	}

	runUntil(func(st sweephealth.Status) bool { return !st.SucceededAt.IsZero() })
	if st := read(); st.Stale || st.AttemptedAt.IsZero() {
		t.Fatalf("after finished passes: %+v, want an attempt and not stale", st)
	}
	succeeded := read().SucceededAt

	f.mu.Lock()
	f.endsErr = errors.New("the store is down")
	f.mu.Unlock()
	clockMu.Lock()
	clock = clock.Add((sweephealth.StaleAfterIntervals + 1) * workloadStatusEvery)
	clockMu.Unlock()
	attemptAfter := now()
	runUntil(func(st sweephealth.Status) bool { return !st.AttemptedAt.Before(attemptAfter) })
	if st := read(); !st.Stale || !st.SucceededAt.Equal(succeeded) {
		t.Fatalf("after passes that fail: %+v, want stale with the success left at %v", st, succeeded)
	}

	f.mu.Lock()
	f.endsErr = nil
	f.mu.Unlock()
	srv.cfg.SweeperLease = &fakeLease{lead: false, termCtx: context.Background(), current: func(int64) bool { return true }}
	followers := sweephealth.NewMemStore()
	var after uuid.UUID
	if err := sweephealth.New(followers, "follower", nil).Tick(context.Background(), sweephealth.WorkloadRecovery, func(ctx context.Context) error {
		return srv.workloadSweepPass(ctx, time.Second, &after)
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := followers.Ticks(context.Background())
	if tk := got[sweephealth.WorkloadRecovery]; tk.AttemptedAt.IsZero() || !tk.SucceededAt.IsZero() {
		t.Errorf("a follower's pass recorded %+v, want an attempt and no success", tk)
	}
}

// standingFaultStore is the in-memory store whose identity check cannot be answered, with one launch claim
// that ClaimWorkloadLaunch takes and then holds until released, and the binding always still there; every
// other workload call is unset and would panic.
type standingFaultStore struct {
	*authzStore
	store.WorkloadStore

	mu            sync.Mutex
	held          bool
	claims, reads int
}

func (f *standingFaultStore) ClaimWorkloadLaunch(_ context.Context, id uuid.UUID) (store.Workload, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims++
	if f.held {
		return store.Workload{}, false, nil
	}
	f.held = true
	return store.Workload{ID: id, Owner: "service:ci-bot", Name: "web", Source: store.WorkloadSourceK8s, Generation: 2,
		CurrentGeneration: 1, ClaimToken: uuid.New()}, true, nil
}

func (f *standingFaultStore) GetWorkloadBinding(_ context.Context, id uuid.UUID) (store.WorkloadBinding, error) {
	return store.WorkloadBinding{ID: id}, nil
}

func (f *standingFaultStore) IdentityBlocked(context.Context, string, int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return false, errors.New("connection refused")
}

// A launch whose binding's standing cannot be read takes its claim first, so the lapsed-launch sweep's
// passes while the claim is held read nothing: the standing is read once a claim, as the CHANGELOG bounds it.
func TestLaunchUnderBinding_AnUnreadableStandingIsReadOnceAClaim(t *testing.T) {
	f := &standingFaultStore{authzStore: newAuthzStore()}
	srv := New(baseTestConfig(newHarness(t), f))
	si := types.ServiceIdentity{Name: "ci-bot", Sponsor: "sponsor-sub"}
	b := store.WorkloadBinding{ID: uuid.New(), PoolID: uuid.New(), Namespace: "team-a", Service: si.Name, Sponsor: si.Sponsor}
	wl := store.Workload{ID: uuid.New(), Owner: "service:ci-bot", Name: "web", Source: store.WorkloadSourceK8s, Generation: 2, CurrentGeneration: 1}
	sr, cancel, err := serviceLaunchRequest(si, b.Sponsor)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()

	if _, err := srv.launchUnderBinding(sr, f, b, true, si, wl); err == nil {
		t.Fatal("a launch whose standing cannot be read succeeded")
	}
	for pass := 0; pass < 3; pass++ { // the sweep's passes while the claim is still held
		if launch, err := srv.launchUnderBinding(sr, f, b, true, si, wl); err != nil || launch.State != client.WorkloadNoLaunch {
			t.Fatalf("pass %d under a held claim = %+v, %v; want no launch and no error", pass, launch, err)
		}
	}
	if f.claims != 4 || f.reads != 1 {
		t.Fatalf("claims/standing reads = %d/%d, want 4/1: one read for the one claim taken", f.claims, f.reads)
	}
	f.held = false // the claim lapses: the next retry takes it and reads the standing again
	if _, err := srv.launchUnderBinding(sr, f, b, true, si, wl); err == nil || f.reads != 2 {
		t.Fatalf("after the claim lapsed: err %v, %d standing reads; want the error and a second read", err, f.reads)
	}
}
