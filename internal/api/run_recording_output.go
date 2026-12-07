// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The sentences a recording-only run fails at dispatch with (recordingOnlyRefusal).
const (
	recordingOnlyUnrecordedMsg = "This run's policy keeps its output in the run's recording only, and the run would not be recorded, so it didn't start."
	recordingOnlyMachineMsg    = "This run's policy keeps its output in the run's recording only, which only a container on Kubernetes can do, so it didn't start."
	recordingOnlyTargetMsg     = "This run's policy keeps its output in the run's recording only, and the runner it would start on can't: it isn't Kubernetes, doesn't record, or is older than this setting. It didn't start."
	recordingOnlyReviveMsg     = "The run owner's policy now keeps a run's output in its recording only, and this run's sandbox copies it to its container log, so it can't be revived. Start a new run."
)

// errRecordingOnlyRestart is a recording-only run's revive refused at its restart: its runner no longer says it keeps
// the run's output out of every container log (a downgraded runner, or one restarted with recording off).
//
//lint:ignore ST1005 the text is the sentence the refused person reads, as the dispatch refusal's is
var errRecordingOnlyRestart = errors.New(recordingOnlyTargetMsg)

// reviveBelowRecordingOutput refuses, before anything restarts, the revive of a run whose kept mode is below its owner's
// current recording_output floor: a profile tightened to recording-only after the run started streaming. Its sandbox
// was made streaming (no wardyn.record-output label, which is stamped from the same dispatch decision as the stored
// mode), so it would go on copying its output to the container log.
func (s *Server) reviveBelowRecordingOutput(ctx context.Context, run types.AgentRun, c ownerCeiling, actorType types.ActorType, actor string) *reviveError {
	if run.RecordingOutput.AtLeast(c.recordingOutput) == run.RecordingOutput {
		return nil
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
		reviveDeniedData(ctx, map[string]any{"subject": run.CreatedBy, "reason": reasonRecordingOnlyRefused})))
	return reviveRefused(http.StatusConflict, reasonRecordingOnlyRefused, recordingOnlyReviveMsg)
}

// recordingOnlyRestart is ctx for a revive's restart of run, or errRecordingOnlyRestart: a recording-only run on a
// runner restarts only where its target still says it keeps the output in the recording alone (targetRecordsOnly),
// and the runner's own session is judged again at the send (runner.WithRecordingOnly).
func (s *Server) recordingOnlyRestart(ctx context.Context, run types.AgentRun) (context.Context, error) {
	if run.RecordingOutput != types.RecordingOutputOnly || (run.RunnerID == nil && run.RunnerPoolExecutor == "") {
		return ctx, nil
	}
	if !s.targetRecordsOnly(ctx, run) {
		return ctx, errRecordingOnlyRestart
	}
	return runner.WithRecordingOnly(ctx), nil
}

// recordingOnlyCall is ctx for a call to run's runner that acts for it (its agent Exec, its selftest): marked for a
// recording-only run, so the runner's own session is judged again at the send (runner.WithRecordingOnly).
func recordingOnlyCall(ctx context.Context, run types.AgentRun) context.Context {
	if run.RecordingOutput != types.RecordingOutputOnly {
		return ctx
	}
	return runner.WithRecordingOnly(ctx)
}

// applyRecordingOutput resolves, once at dispatch, where the run's terminal output is kept: its policy's choice,
// raised to recording-only where its ceiling binds it and asks for that (the ceiling may have changed since the
// create). A recording-only run that cannot be honoured where it would start fails here, before anything is created
// (recordingOnlyRefusal); one that can is sent with SandboxSpec.RecordingOnly and its choice stored first, so every
// later read of its output, a restarted server's included, takes the recording (execOutputCapture). false: the run
// failed, with its audit row. Runs after applyRunRecording, whose decision it reads.
func (s *Server) applyRecordingOutput(ctx context.Context, run *types.AgentRun, spec *runner.SandboxSpec, policy types.RunPolicySpec, c dispatchCeiling) bool {
	var floor types.RecordingOutput
	if c.recordingBound {
		floor = c.recordingOutput
	}
	out := policy.RecordingOutput.AtLeast(floor) // an unknown value reads as recording-only
	if out != types.RecordingOutputOnly {
		return true
	}
	run.RecordingOutput = out
	why := s.recordingOnlyRefusal(ctx, *run)
	if why == "" && !s.keepRunRecordingOutput(ctx, *run) {
		why = createRunInternalError
	}
	if why != "" {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"reason": reasonRecordingOnlyRefused})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, why)
		return false
	}
	spec.RecordingOnly = true
	return true
}

// recordingOnlyDemand is whether placement holds a run to targets that take recording-only: its policy asks, or its
// ceiling binds it (a member's) and asks, as applyRecordingOutput resolves it at dispatch.
func recordingOnlyDemand(policy types.RunPolicySpec, c governanceCeiling) bool {
	var floor types.RecordingOutput
	if !c.Operator {
		floor = c.Spec.RecordingOutput
	}
	return policy.RecordingOutput.AtLeast(floor) == types.RecordingOutputOnly
}

// recordingOnlyRefusal is why the recording-only run cannot start where it is placed, "" when it can: it must be
// recorded, a container, and on a target whose facts say it keeps the output out of every container log
// (targetRecordsOnly). The Docker substrate, a VM and a runner older than the setting never say so.
func (s *Server) recordingOnlyRefusal(ctx context.Context, run types.AgentRun) string {
	switch {
	case run.NotRecorded != "" || run.RecordingLevel == types.RecordingOff:
		return recordingOnlyUnrecordedMsg
	case run.MachineKind != "":
		return recordingOnlyMachineMsg
	case !s.targetRecordsOnly(ctx, run):
		return recordingOnlyTargetMsg
	}
	return ""
}

// targetRecordsOnly is whether the run's target takes a recording-only run (runner.TargetFacts.RecordingOnly), read
// as targetRecords reads Records but fail-closed: a target whose facts cannot be read now does not.
func (s *Server) targetRecordsOnly(ctx context.Context, run types.AgentRun) bool {
	switch {
	case run.RunnerID != nil:
		f, ok := s.runnerFacts(*run.RunnerID)
		return ok && f.RecordingOnly
	case run.RunnerPoolExecutor != "":
		f, ok := s.executorFacts(ctx, run.RunnerPoolExecutor)
		return ok && f.RecordingOnly
	case s.cfg.Runner != nil:
		caps, err := s.cfg.Runner.Capabilities(ctx)
		return err == nil && caps.RecordingOnly
	}
	return false
}

// keepRunRecordingOutput stores the run's recording-only choice, reporting whether it did. Unlike the level it is
// not best-effort: a run whose choice is not stored would have its output read as a stream it never makes.
func (s *Server) keepRunRecordingOutput(ctx context.Context, run types.AgentRun) bool {
	st, ok := s.cfg.Store.(interface {
		SetRunRecordingOutput(context.Context, uuid.UUID, types.RecordingOutput) error
	})
	if !ok {
		return false
	}
	if err := st.SetRunRecordingOutput(ctx, run.ID, run.RecordingOutput); err != nil {
		slog.ErrorContext(ctx, "wardynd: keep a run's recording output; the run is refused", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return false
	}
	return true
}
