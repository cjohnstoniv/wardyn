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

func (r *sealingRunner) Exec(ctx context.Context, ref string, argv []string) (string, error) {
	if slices.Equal(argv, runner.SelftestArgv()) {
		if _, err := r.pg.SealRecording(ctx, r.runID, 1); err != nil {
			return "", err
		}
	} else {
		_, found, err := r.pg.RecordingSealedPart(ctx, r.runID)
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
	parts := 1
	row := store.RunOutput{Source: recordingOutputSource, CapturedAt: &deadline, Incomplete: true, RecordingPartsRead: &parts}
	if _, found, err := e.pg.RecordingSealedPart(context.Background(), run.ID); err != nil || found {
		t.Fatalf("seal after the task started: %v %v", found, err)
	}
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
	_, s.sealed, s.readFail = s.pg.RecordingSealedPart(ctx, s.runID)
	s.started = true
	return nil
}

// A revive or a resume starts the run's agent again, whose recorder begins a new cast: the stopped agent's seal is
// removed before the start.
func TestStartRevivedAgent_RemovesTheStoppedAgentsSeal(t *testing.T) {
	e := newInputsEnv(t, false)
	run := e.seeded("tester", types.RunRunning, "x")
	run.SandboxRef = "ref"
	if _, err := e.pg.SealRecording(context.Background(), run.ID, 3); err != nil {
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
