// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sealingRunner is the stage runner whose selftest exec seals the run's recording at part 1, as the selftest's
// recorder does with its marked upload, and which notes whether a seal stood when the task exec started.
type sealingRunner struct {
	*stageRunner
	pg            store.PG
	runID         uuid.UUID
	sealAtTask    bool
	taskExecs     int
	sealReadError error
}

// sealRecordingAt seals runID's recording at part over whatever seal it has, as a marked upload's commit does.
func sealRecordingAt(ctx context.Context, pg store.PG, runID uuid.UUID, part int) error {
	cur, found, err := pg.RecordingSeal(ctx, nil, runID)
	if err != nil {
		return err
	}
	var was *store.RecordingSeal
	if found {
		was = &cur
	}
	_, _, err = pg.MoveRecordingSeal(ctx, nil, runID, was, part)
	return err
}

// recordingSealed is whether runID's recording is sealed now.
func recordingSealed(ctx context.Context, pg store.PG, runID uuid.UUID) (bool, error) {
	seal, _, err := pg.RecordingSeal(ctx, nil, runID)
	return seal.Part > 0, err
}

func (r *sealingRunner) Exec(ctx context.Context, ref string, argv []string) (string, error) {
	if slices.Equal(argv, runner.SelftestArgv()) {
		if err := sealRecordingAt(ctx, r.pg, r.runID, 1); err != nil {
			return "", err
		}
	} else {
		found, err := recordingSealed(ctx, r.pg, r.runID)
		r.stageRunner.mu.Lock()
		r.sealAtTask, r.sealReadError = found, err
		r.taskExecs++
		r.stageRunner.mu.Unlock()
	}
	return r.stageRunner.Exec(ctx, ref, argv)
}

// A BYOI run's selftest seals the recording at part 1 before the task starts. The task's exec starts with no seal, so
// output read from the recording before the task's own part 1 lands is never flushed on the selftest's mark.
func TestStartAgents_TaskExecStartsWithNoSealFromTheSelftest(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunRunning, "x")
	run.Task = "do the work"
	sr := &sealingRunner{stageRunner: e.sr, pg: e.pg, runID: run.ID}
	e.srv.cfg.Runner = sr
	e.srv.startAgentsOrIdle(context.Background(), run, nil, "ref", "wardyn-byoi/img", false, runnerExecution{}, nil, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		sr.stageRunner.mu.Lock()
		n := sr.taskExecs
		sr.stageRunner.mu.Unlock()
		if n >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	sr.stageRunner.mu.Lock()
	defer sr.stageRunner.mu.Unlock()
	if sr.taskExecs != 1 || sr.sealReadError != nil {
		t.Fatalf("task execs %d, seal read error %v; want one task exec", sr.taskExecs, sr.sealReadError)
	}
	if sr.sealAtTask {
		t.Fatal("the task exec started while the selftest's seal stood")
	}
	seal, found, err := e.pg.RecordingSeal(context.Background(), nil, run.ID)
	if err != nil || !found || seal.Part != 0 {
		t.Fatalf("seal after the task started: %+v %v %v, want an open cast", seal, found, err)
	}
	selftest := uuid.New()
	row := store.RunOutput{Source: recordingOutputSource, CapturedAt: &deadline, Incomplete: true, ReadUnderSeal: &selftest}
	if runOutputFlushed(row) {
		t.Fatal("selftest-only output read as flushed")
	}
}

// recordingStarter is a SandboxStarter that notes whether the run's recording was sealed when it was asked to start.
type recordingStarter struct {
	pg       store.PG
	runID    uuid.UUID
	sealed   bool
	started  bool
	readFail error
}

func (s *recordingStarter) StartSandbox(ctx context.Context, _ string) error {
	s.sealed, s.readFail = recordingSealed(ctx, s.pg, s.runID)
	s.started = true
	return nil
}

// A revive or a resume starts the run's agent again, whose recorder begins a new cast: the stopped agent's seal is
// removed before the start.
func TestStartRevivedAgent_RemovesTheStoppedAgentsSeal(t *testing.T) {
	e := newInputsEnv(t, false)
	run := e.seeded("tester", types.RunRunning, "x")
	run.SandboxRef = "ref"
	if err := sealRecordingAt(context.Background(), e.pg, run.ID, 3); err != nil {
		t.Fatal(err)
	}
	st := &recordingStarter{pg: e.pg, runID: run.ID}
	if err := e.srv.startRevivedAgent(context.Background(), st, run); err != nil {
		t.Fatal(err)
	}
	if !st.started || st.readFail != nil || st.sealed {
		t.Fatalf("started %v, seal read error %v, sealed at the start %v", st.started, st.readFail, st.sealed)
	}
}
