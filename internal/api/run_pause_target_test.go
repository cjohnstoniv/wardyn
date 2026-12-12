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

// TestPausePerson_JudgesFreezeByTheTargetNotTheLocalMap: a person's pause of a Linux VM on a registered runner takes no
// freeze attempt although the deployment's own map freezes its class (a registered runner's facts carry no freeze), so
// a VM is refused as one with no runtime to freeze it; a run on a pool's executor that freezes, and a local run,
// are frozen.
func TestPausePerson_JudgesFreezeByTheTargetNotTheLocalMap(t *testing.T) {
	rid := uuid.New()
	for _, tc := range []struct {
		name   string
		set    func(r *types.AgentRun)
		frozen bool
	}{
		{"VM on a registered runner", func(r *types.AgentRun) {
			r.MachineKind, r.ConfinementClass, r.RunnerID = types.MachineLinuxVM, types.CC3, &rid
		}, false},
		{"container on a registered runner", func(r *types.AgentRun) { r.RunnerID = &rid }, false},
		{"run on a freezing executor", func(r *types.AgentRun) { r.RunnerPoolExecutor = "pool-exec" }, true},
		{"local run", func(*types.AgentRun) {}, true},
	} {
		f := newStopFixture(t)
		f.sr.freeze = map[types.ConfinementClass]bool{types.CC1: true, types.CC3: true}
		f.srv.cfg.Runner = stopTargets{f.sr, targetFacts{runnerID: rid, execFr: map[types.ConfinementClass]bool{types.CC1: true}}}
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		tc.set(&run)
		_, err := f.srv.pausePerson(context.Background(), run, types.ActorHuman, pauseOwner, false)
		if froze := f.log.has("freeze"); froze != tc.frozen {
			t.Errorf("%s: froze %v (calls %v, err %v), want %v", tc.name, froze, f.log.snapshot(), err, tc.frozen)
		}
		if !tc.frozen && f.log.has("freeze-refused") {
			t.Errorf("%s: a freeze was attempted: %v", tc.name, f.log.snapshot())
		}
		var refused *errResumeRefused
		if tc.name == "VM on a registered runner" && (!errors.As(err, &refused) || refused.ref.reason != reasonRunPauseUnsupported) {
			t.Errorf("%s: %v, want a refusal %s", tc.name, err, reasonRunPauseUnsupported)
		}
	}
}

// TestRunPause_SweepJudgesFreezeByTheTarget: the idle sweep never freezes a run on a registered runner, VM or container,
// although the deployment's own map freezes its class; a run on a freezing executor and a local run are frozen.
func TestRunPause_SweepJudgesFreezeByTheTarget(t *testing.T) {
	rid := uuid.New()
	for _, tc := range []struct {
		name   string
		set    func(r *types.AgentRun)
		frozen bool
	}{
		{"VM on a registered runner", func(r *types.AgentRun) {
			r.MachineKind, r.ConfinementClass, r.RunnerID = types.MachineLinuxVM, types.CC3, &rid
		}, false},
		{"container on a registered runner", func(r *types.AgentRun) { r.RunnerID = &rid }, false},
		{"run on a freezing executor", func(r *types.AgentRun) { r.RunnerPoolExecutor = "pool-exec" }, true},
		{"local run", func(*types.AgentRun) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
			f.st.open, f.st.waiting = true, true
			f.rn.freeze = map[types.ConfinementClass]bool{types.CC1: true, types.CC3: true}
			tc.set(&f.st.run)
			f.srv.cfg.Runner = pauseTargets{f.rn, targetFacts{runnerID: rid, execFr: map[types.ConfinementClass]bool{types.CC1: true}}}
			f.sweep(t)
			if freezes, _ := f.rn.counts(); (freezes == 1) != tc.frozen || freezes > 1 {
				t.Fatalf("freezes = %d, want frozen %v", freezes, tc.frozen)
			}
		})
	}
}
