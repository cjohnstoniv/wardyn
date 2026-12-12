// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// targetFacts answers per-target facts (runner.TargetInspector) from a fixed table: the registered runner and the
// executor "pool-exec", each with the freeze map it advertises.
type targetFacts struct {
	runnerID uuid.UUID
	runnerFr map[types.ConfinementClass]bool
	execFr   map[types.ConfinementClass]bool
}

func (r targetFacts) RunnerFacts(id string) (runner.TargetFacts, bool) {
	if id != r.runnerID.String() {
		return runner.TargetFacts{}, false
	}
	return runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC3}, Freeze: r.runnerFr}, true
}

func (r targetFacts) ExecutorFacts(_ context.Context, name string) (runner.TargetFacts, bool) {
	if name != "pool-exec" {
		return runner.TargetFacts{}, false
	}
	return runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC3}, Freeze: r.execFr}, true
}

// stopTargets and pauseTargets are the two fixtures' runtimes with those facts added.
type stopTargets struct {
	*stopRunner
	targetFacts
}

type pauseTargets struct {
	*pauseRunner
	targetFacts
}

// freezeCases are the placements both pause paths judge. The deployment's own map freezes CC1 and CC3 unless a case
// says it does not; a run frozen is one the target it is on advertises a freeze for.
var freezeCases = func() []freezeCase {
	rid := uuid.New()
	cc1 := map[types.ConfinementClass]bool{types.CC1: true}
	both := map[types.ConfinementClass]bool{types.CC1: true, types.CC3: true}
	return []freezeCase{
		{"VM on a registered runner", rid, both, nil, func(r *types.AgentRun) {
			r.MachineKind, r.ConfinementClass, r.RunnerID = types.MachineLinuxVM, types.CC3, &rid
		}, false},
		{"container on a registered runner", rid, both, nil, func(r *types.AgentRun) { r.RunnerID = &rid }, false},
		{"executor with no freeze, local map freezes", rid, both, nil, func(r *types.AgentRun) { r.RunnerPoolExecutor = "pool-exec" }, false},
		{"executor that freezes, local map does not", rid, nil, cc1, func(r *types.AgentRun) { r.RunnerPoolExecutor = "pool-exec" }, true},
		{"unknown executor", rid, both, cc1, func(r *types.AgentRun) { r.RunnerPoolExecutor = "nowhere" }, false},
		{"a registered runner's id as the executor", rid, both, cc1, func(r *types.AgentRun) { r.RunnerPoolExecutor = rid.String() }, false},
		{"local run", rid, both, nil, func(*types.AgentRun) {}, true},
	}
}()

type freezeCase struct {
	name   string
	rid    uuid.UUID
	local  map[types.ConfinementClass]bool // the deployment's own freeze map
	execFr map[types.ConfinementClass]bool // what "pool-exec" advertises
	set    func(r *types.AgentRun)
	frozen bool
}

// TestPausePerson_JudgesFreezeByTheTargetNotTheLocalMap: a person's pause freezes a run only when the target it is on
// advertises a freeze for its class. Any other run is refused with no call into a sandbox: its runtime does not keep a
// stopped sandbox to start again, and a VM has no such stop at all.
func TestPausePerson_JudgesFreezeByTheTargetNotTheLocalMap(t *testing.T) {
	for _, tc := range freezeCases {
		f := newStopFixture(t)
		f.sr.freeze = tc.local
		f.srv.cfg.Runner = stopTargets{f.sr, targetFacts{runnerID: tc.rid, execFr: tc.execFr}}
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		tc.set(&run)
		_, err := f.srv.pausePerson(context.Background(), run, types.ActorHuman, pauseOwner, false)
		if tc.frozen {
			if err != nil || !f.log.has("freeze") {
				t.Errorf("%s: err %v calls %v, want a freeze", tc.name, err, f.log.snapshot())
			}
			continue
		}
		var refused *errResumeRefused
		if !errors.As(err, &refused) || refused.ref.reason != reasonRunPauseUnsupported {
			t.Errorf("%s: %v, want a refusal %s", tc.name, err, reasonRunPauseUnsupported)
		}
		if calls := f.log.snapshot(); len(calls) != 0 {
			t.Errorf("%s: calls %v, want none: no freeze, flush or end", tc.name, calls)
		}
	}
}

// TestRunPause_SweepJudgesFreezeByTheTarget: the idle sweep freezes a waiting run only when the target it is on
// advertises a freeze for its class, whatever the deployment's own map says.
func TestRunPause_SweepJudgesFreezeByTheTarget(t *testing.T) {
	for _, tc := range freezeCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
			f.st.open, f.st.waiting = true, true
			f.rn.freeze = tc.local
			tc.set(&f.st.run)
			f.srv.cfg.Runner = pauseTargets{f.rn, targetFacts{runnerID: tc.rid, execFr: tc.execFr}}
			f.sweep(t)
			freezes, _ := f.rn.counts()
			pausedAt, _ := f.st.paused()
			if tc.frozen && (freezes != 1 || pausedAt == nil) {
				t.Fatalf("freezes = %d, paused = %v; want the run frozen and marked", freezes, pausedAt)
			}
			if !tc.frozen && (freezes != 0 || pausedAt != nil) {
				t.Fatalf("freezes = %d, paused = %v; want no freeze attempt", freezes, pausedAt)
			}
		})
	}
}
