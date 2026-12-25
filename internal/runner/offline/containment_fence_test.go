// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

func pendingContainment(m *Manager, id uuid.UUID, kind types.RunnerActionKind) runnerwire.PendingAction {
	return runnerwire.PendingAction{ID: uuid.New(), RunID: id, Ref: placement.RunnerRefPrefix(m.runnerID.String()) + id.String(), Kind: kind}
}

func TestPendingKillFencesLateMutationAfterReconnect(t *testing.T) {
	for _, create := range []bool{false, true} {
		t.Run(map[bool]string{false: "replace", true: "create"}[create], func(t *testing.T) {
			m, sub, _, org := managerFixture(t)
			id := createLocal(t, m, org)
			if !create {
				if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
					t.Fatal(err)
				}
				if err := m.BeforeRefCall(t.Context(), runnerwire.MethodReplaceProxy, id.String(), uuid.Nil); err != nil {
					t.Fatal(err)
				}
			}
			m.Offline(t.Context())
			a := pendingContainment(m, id, types.RunnerActionKill)
			result, err := m.apply(t.Context(), a)
			if err != nil || result.Outcome != "deferred" {
				t.Fatalf("inflight kill falsely settled: %+v %v", result, err)
			}
			if err := m.BeforeReady(t.Context(), &runnerwire.Peer{}, true); err != nil {
				t.Fatal(err)
			}
			var late, finish error
			if create {
				late = m.Created(t.Context(), runner.SandboxSpec{RunID: id}, id.String())
				finish = m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, late)
			} else {
				late = m.AfterRefCall(t.Context(), runnerwire.MethodReplaceProxy, id.String(), "", uuid.Nil)
				finish = m.MutationFinished(t.Context(), runnerwire.MethodReplaceProxy, id.String(), uuid.Nil, uuid.Nil, late)
			}
			if late == nil || finish == nil || m.state.Runs[id].ProxyStoppedAt == nil || !m.mutationsDrained(id) {
				t.Fatal("late mutation bypassed kill disposition")
			}
			if replay, err := m.apply(t.Context(), a); err != nil || replay != result {
				t.Fatal("deferred action changed on retry")
			}
			a.ID = uuid.New()
			if settled, err := m.apply(t.Context(), a); err != nil || settled.Outcome != "success" || sub.kills != 2 {
				t.Fatalf("fresh exact kill not settled: %+v %v", settled, err)
			}
			r := m.state.Runs[id]
			recover := pendingContainment(m, id, types.RunnerActionRecoverContainment)
			recover.Recovery = r.Containment
			if res, err := m.apply(t.Context(), recover); err != nil || res.Outcome != types.RunnerActionRefused {
				t.Fatalf("terminal kill recovery = %+v %v, want refused", res, err)
			}
			if err := m.Lease(t.Context(), runnerwire.Lease{RunID: id, TokenRenewedAt: org.Add(time.Second)}); err == nil {
				t.Fatal("terminal kill admitted fresh lease")
			}
		})
	}
}

func TestRenewableContainmentRequiresExactRecoveryAndFreshLease(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
		t.Fatal(err)
	}
	a := pendingContainment(m, id, types.RunnerActionStopProxy)
	restore := failStateSave(t, m)
	if _, err := m.apply(t.Context(), a); err == nil || sub.stops != 0 {
		t.Fatal("containment preceded durable fence")
	}
	restore()
	if result, err := m.apply(t.Context(), a); err != nil || result.Outcome != "success" {
		t.Fatalf("stop not settled: %+v %v", result, err)
	}
	if err := m.Lease(t.Context(), runnerwire.Lease{RunID: id, TokenRenewedAt: org.Add(time.Second)}); err == nil {
		t.Fatal("lease alone cleared disposition")
	}
	recover := pendingContainment(m, id, types.RunnerActionRecoverContainment)
	proof := *m.state.Runs[id].Containment
	recover.Recovery = &proof
	cross := recover
	cross.Kind = types.RunnerActionRecoverMutation
	if _, err := m.apply(t.Context(), cross); err == nil {
		t.Fatal("containment proof used as mutation recovery")
	}
	wrong := recover
	wrong.ID = uuid.New()
	bad := proof
	bad.ID = uuid.New()
	wrong.Recovery = &bad
	if res, err := m.apply(t.Context(), wrong); err != nil || res.Outcome != types.RunnerActionRefused {
		t.Fatalf("wrong containment proof = %+v %v, want refused", res, err)
	}
	result, err := m.apply(t.Context(), recover)
	if err != nil || result.Outcome != "success" {
		t.Fatalf("exact recovery: %+v %v", result, err)
	}
	if err := m.BeforeRefCall(t.Context(), runnerwire.MethodReplaceProxy, id.String(), uuid.Nil); err == nil {
		t.Fatal("old monotonic deadline survived recovery")
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(m.dir, m.runnerID, sub, uuid.UUID.String, noOutput, noErase)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if replay, err := reopened.apply(t.Context(), recover); err != nil || replay != result {
		t.Fatal("recovery receipt lost on restart")
	}
	if err := reopened.Clock(runnerwire.Hello{ServerTime: org}, reopened.now()); err != nil {
		t.Fatal(err)
	}
	if err := reopened.BeforeReady(t.Context(), &runnerwire.Peer{}, false); err != nil {
		t.Fatal(err)
	}
	for _, renewed := range []time.Time{org.Add(-time.Second), org} {
		if err := reopened.Lease(t.Context(), runnerwire.Lease{RunID: id, TokenRenewedAt: renewed}); err == nil {
			t.Fatal("replayed/rollback lease bypassed persisted floor")
		}
	}
	if err := reopened.Lease(t.Context(), runnerwire.Lease{RunID: id, TokenRenewedAt: org.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.BeforeRefCall(t.Context(), runnerwire.MethodReplaceProxy, id.String(), uuid.Nil); err != nil {
		t.Fatal(err)
	}
}

// A matching recovery met while a mutation of the run is in flight is deferred, not refused: the cause
// passes, and a fresh action for the same marker recovers the run once the mutation finishes.
func TestContainmentRecoveryDefersWhileAMutationIsInFlight(t *testing.T) {
	m, _, _, org := managerFixture(t)
	id := createLocal(t, m, org)
	if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
		t.Fatal(err)
	}
	if result, err := m.apply(t.Context(), pendingContainment(m, id, types.RunnerActionStopProxy)); err != nil || result.Outcome != "success" {
		t.Fatalf("stop not settled: %+v %v", result, err)
	}
	key := mutationKey{method: runnerwire.MethodReplaceProxy, ref: m.expectedRef(id)}
	m.beginMutation(key)
	recover := pendingContainment(m, id, types.RunnerActionRecoverContainment)
	proof := *m.state.Runs[id].Containment
	recover.Recovery = &proof
	deferred, err := m.apply(t.Context(), recover)
	if err != nil || deferred.Outcome != "deferred" || m.state.Runs[id].Containment == nil {
		t.Fatalf("recovery with a mutation in flight = %+v %v, want deferred with the marker kept", deferred, err)
	}
	if replay, err := m.apply(t.Context(), recover); err != nil || replay != deferred {
		t.Fatalf("deferred recovery replay = %+v %v", replay, err)
	}
	m.finishMutation(key)
	fresh := recover
	fresh.ID = uuid.New()
	if result, err := m.apply(t.Context(), fresh); err != nil || result.Outcome != "success" || m.state.Runs[id].Containment != nil {
		t.Fatalf("fresh recovery after the mutation drained = %+v %v, want success", result, err)
	}
}

type endingSub struct{ *localSub }

func (s endingSub) EndSandbox(ctx context.Context, ref string) error { return s.KillSandbox(ctx, ref) }

func TestContainmentSupersessionIsMonotone(t *testing.T) {
	for _, pair := range [][2]types.RunnerActionKind{
		{types.RunnerActionStopProxy, types.RunnerActionEnd},
		{types.RunnerActionEnd, types.RunnerActionStopProxy},
		{types.RunnerActionKill, types.RunnerActionStopProxy},
		{types.RunnerActionKill, types.RunnerActionEnd},
	} {
		t.Run(string(pair[0])+"-"+string(pair[1]), func(t *testing.T) {
			m, sub, _, org := managerFixture(t)
			m.sub = endingSub{sub}
			id := createLocal(t, m, org)
			if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
				t.Fatal(err)
			}
			first := pendingContainment(m, id, pair[0])
			if result, err := m.apply(t.Context(), first); err != nil || result.Outcome != "success" {
				t.Fatalf("first: %+v %v", result, err)
			}
			original := *m.state.Runs[id].Containment
			second := pendingContainment(m, id, pair[1])
			if result, err := m.apply(t.Context(), second); err != nil || result.Outcome != "success" {
				t.Fatalf("second permanently deferred: %+v %v", result, err)
			}
			marker := m.state.Runs[id].Containment
			if containmentRank(pair[1]) > containmentRank(pair[0]) {
				if marker.ID != second.ID || marker.Operation != string(pair[1]) {
					t.Fatal("stronger action did not replace exact marker")
				}
				recover := pendingContainment(m, id, types.RunnerActionRecoverContainment)
				recover.Recovery = &original
				if res, err := m.apply(t.Context(), recover); err != nil || res.Outcome != types.RunnerActionRefused {
					t.Fatalf("superseded recovery marker = %+v %v, want refused", res, err)
				}
			} else if *marker != original {
				t.Fatal("weaker action downgraded stronger containment")
			}
		})
	}
}

// A stop the organisation repeats for a run it already contained is not a late change: it succeeds, so the organisation
// stops asking, and records no failure that would keep a recovered run from getting a new proxy. A failed one still counts.
func TestARepeatedStopOfAContainedRunSucceeds(t *testing.T) {
	call := func(m *Manager, method, ref string, cause error) error {
		if err := m.BeforeRefCall(t.Context(), method, ref, uuid.Nil); err != nil {
			t.Fatalf("%s: BeforeRefCall = %v", method, err)
		}
		if cause == nil { // as dispatch does, only after a call that worked
			cause = m.AfterRefCall(t.Context(), method, ref, "", uuid.Nil)
		}
		return m.MutationFinished(t.Context(), method, ref, uuid.Nil, uuid.Nil, cause)
	}
	contained := func(t *testing.T, kind types.RunnerActionKind) (*Manager, uuid.UUID, time.Time) {
		m, sub, _, org := managerFixture(t)
		m.sub = endingSub{sub}
		id := createLocal(t, m, org)
		if err := m.MutationFinished(t.Context(), runnerwire.MethodCreateSandbox, "", id, uuid.Nil, nil); err != nil {
			t.Fatal(err)
		}
		if res, err := m.apply(t.Context(), pendingContainment(m, id, kind)); err != nil || res.Outcome != "success" {
			t.Fatalf("queued %s = %+v, %v", kind, res, err)
		}
		return m, id, org
	}
	for _, method := range []string{runnerwire.MethodStop, runnerwire.MethodKill, runnerwire.MethodEnd, runnerwire.MethodStopProxy} {
		m, id, _ := contained(t, types.RunnerActionKill)
		if err := call(m, method, id.String(), nil); err != nil || m.state.Runs[id].MutationFailure != nil || m.state.Runs[id].Containment == nil {
			t.Errorf("%s after a kill = %v, failure %v, containment %v; want success, none, kept", method, err, m.state.Runs[id].MutationFailure, m.state.Runs[id].Containment)
		}
		if err := call(m, method, id.String(), errors.New("engine busy")); err == nil || m.state.Runs[id].MutationFailure == nil {
			t.Errorf("a failed %s after a kill = %v; want it reported and recorded", method, err)
		}
	}

	// A stop failure an earlier runner saved for a contained run is dropped, and logged, when the state loads. Any other
	// is kept, as is one of another generation or of a run whose own execution is not known.
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	gen := uuid.New()
	for name, tc := range map[string]struct {
		by    types.RunnerActionKind
		op    string
		saved func(*localRun, *types.RunnerMutationFailure)
		kept  bool
	}{
		"proxy stop":              {types.RunnerActionStopProxy, runnerwire.MethodStopProxy, nil, false},
		"other":                   {types.RunnerActionEnd, runnerwire.MethodReplaceProxy, nil, true},
		"stop after an end":       {types.RunnerActionEnd, runnerwire.MethodStop, nil, false},
		"end after an end":        {types.RunnerActionEnd, runnerwire.MethodEnd, nil, false},
		"kill after an end":       {types.RunnerActionEnd, runnerwire.MethodKill, nil, true},
		"stop after a proxy stop": {types.RunnerActionStopProxy, runnerwire.MethodStop, nil, true},
		"end after a proxy stop":  {types.RunnerActionStopProxy, runnerwire.MethodEnd, nil, true},
		"started": {types.RunnerActionStopProxy, runnerwire.MethodStopProxy, func(r *localRun, f *types.RunnerMutationFailure) {
			r.Generation, f.Generation, r.ExecID = gen, gen, "exec"
			r.Executions = map[uuid.UUID]string{gen: runnerwire.MethodStart}
		}, false},
		"other generation": {types.RunnerActionStopProxy, runnerwire.MethodStopProxy, func(_ *localRun, f *types.RunnerMutationFailure) { f.Generation = gen }, true},
		"unknown execution": {types.RunnerActionStopProxy, runnerwire.MethodStopProxy, func(r *localRun, f *types.RunnerMutationFailure) {
			r.Generation, f.Generation = gen, gen
			r.Executions = map[uuid.UUID]string{gen: runnerwire.MethodStart}
		}, true},
	} {
		logged.Reset()
		m, id, _ := contained(t, tc.by)
		r := m.state.Runs[id]
		failure := types.RunnerMutationFailure{ID: uuid.New(), Generation: r.Generation, Operation: tc.op, Contained: true}
		if tc.saved != nil {
			tc.saved(&r, &failure)
		}
		r.MutationFailure = &failure
		m.state.Runs[id] = r
		if err := m.save(); err != nil {
			t.Fatal(err)
		}
		if err := m.load(); err != nil {
			t.Fatal(err)
		}
		got := m.state.Runs[id]
		if (got.MutationFailure != nil) != tc.kept || (tc.kept && *got.MutationFailure != failure) || got.Containment == nil {
			t.Errorf("%s: a saved %s failure loads as %v, containment %v; want kept=%v and the containment", name, tc.op, got.MutationFailure, got.Containment, tc.kept)
		}
		if strings.Contains(logged.String(), "failure_id="+failure.ID.String()+" operation="+tc.op) == tc.kept {
			t.Errorf("%s: log = %q, want the failure named only when it is dropped", name, logged.String())
		}
	}

	m, id, org := contained(t, types.RunnerActionStopProxy)
	if err := call(m, runnerwire.MethodStopProxy, id.String(), nil); err != nil {
		t.Fatalf("a repeated proxy stop = %v", err)
	}
	recover := pendingContainment(m, id, types.RunnerActionRecoverContainment)
	proof := *m.state.Runs[id].Containment
	recover.Recovery = &proof
	if res, err := m.apply(t.Context(), recover); err != nil || res.Outcome != "success" {
		t.Fatalf("recovery = %+v, %v", res, err)
	}
	if err := m.Lease(t.Context(), runnerwire.Lease{RunID: id, TokenRenewedAt: org.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := m.BeforeRefCall(t.Context(), runnerwire.MethodReplaceProxy, id.String(), uuid.Nil); err != nil {
		t.Fatalf("a recovered run is refused a new proxy: %v", err)
	}
}
