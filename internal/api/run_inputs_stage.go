// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runInputStageTimeout bounds the staging exec and its wait, so a hung sandbox cannot hold the dispatch forever.
var runInputStageTimeout = 2 * time.Minute

// runInputsDir is the folder the staging writes the run's inputs into, in the run's own memory volume
// (runner.InputsMount): a name the server picks for the run, so a reused home or a caller's name never decides it.
func runInputsDir(run types.AgentRun) string { return runner.InputsMount + "/" + run.ID.String() }

// applyRunInputsEnv names the inputs folder for a run created with inputs. The value is a path, not metadata. It reads
// the count dispatch took once before anything was claimed (runInputsPlaceable), never the store again.
func (s *Server) applyRunInputsEnv(env map[string]string, run types.AgentRun) {
	if run.InputCount > 0 {
		env["WARDYN_INPUTS_DIR"] = runInputsDir(run)
	}
}

// runInputsPlaceable reads the run's durable input count once, before anything is claimed, and keeps it, with the
// inputs' total size, on run for the environment, the sandbox's volume and the staging to use. It ends the run, and
// reports false, when the count or the rows cannot be read, or when the run is placed where its inputs cannot be
// staged: a registered runner that does not advertise staging, or a local substrate that is neither Docker nor
// Kubernetes, or that cannot be named. It is the backstop of the create gate for a run that was queued or placed
// before the gate knew.
func (s *Server) runInputsPlaceable(ctx context.Context, run *types.AgentRun) bool {
	ris, ok := s.runInputStore()
	if !ok {
		return true
	}
	n, err := ris.RunInputCount(ctx, run.ID)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: the run's input count could not be read", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.failRunInputStage(context.WithoutCancel(ctx), *run, "", types.RunPending, "count", -1, "", "the run's inputs could not be read")
		return false
	}
	run.InputCount = n
	if n == 0 {
		return true
	}
	rows, err := ris.ListRunInputs(ctx, run.ID)
	if err != nil || len(rows) < n {
		s.failRunInputStage(context.WithoutCancel(ctx), *run, "", types.RunPending, "rows", -1, "", "the run's inputs are no longer kept (deleted, erased or expired); start a new run")
		return false
	}
	run.InputBytes = 0
	for _, in := range rows {
		run.InputBytes += in.Size
	}
	if run.RunnerID != nil {
		if facts, known := s.runnerFacts(*run.RunnerID); known && facts.StagesInputs {
			return true
		}
	} else if name, err := s.substrateName(ctx, run.RunnerPoolExecutor, s.runLaunchClass(ctx, *run)); err == nil && runner.SubstrateStagesInputs(name) {
		run.InputSubstrate = name // the screen's answer, carried to staging
		return true
	}
	s.failRunInputStage(context.WithoutCancel(ctx), *run, "", types.RunPending, "runner", -1, "", s.runInputsNoStager(*run))
	return false
}

// runInputsNoStagerSentence is what a run says when its target cannot stage inputs, though placement admitted it: the
// target changed between the two.
const runInputsNoStagerSentence = "This run's sandbox cannot take run inputs: they need a Docker or Kubernetes sandbox, or a runner that supports them"

// runInputsNoStager is runInputsNoStagerSentence, plus why the run's runner withholds inputs for its proxy image where
// its facts say so (TargetFacts.InputsWithheld), the same hint a placement refusal carries (withInputsHint).
func (s *Server) runInputsNoStager(run types.AgentRun) string {
	if run.RunnerID != nil {
		if facts, known := s.runnerFacts(*run.RunnerID); known && facts.InputsWithheld != "" && !facts.StagesInputs {
			return runInputsNoStagerSentence + ". Inputs are withheld on this run's runner: " + facts.InputsWithheld
		}
	}
	return runInputsNoStagerSentence
}

// failRunInputStage is the one way staging ends a run: an audit row naming the step, the sandbox stopped, the run FAILED.
// A run on a runner names it in the row, so a compromised runner maps to the runs it staged inputs for. class is the
// class of a staging that reached no exit code (a runner.StageError's, or one of runInputStageErrorClass), the only
// cause text a row carries; "" for any other step.
func (s *Server) failRunInputStage(ctx context.Context, run types.AgentRun, ref string, from types.RunState, step string, code int, class, sentence string) bool {
	data := map[string]any{"exit_code": code, "step": step}
	if class != "" {
		data["class"] = class
	}
	if run.RunnerID != nil {
		data["runner_id"] = run.RunnerID.String()
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.input.stage", run.ID.String(), "failure", mustJSON(data)))
	s.stopSandboxOrAudit(ctx, run.ID, ref, "run.input.stage")
	s.failAndRevokeNeverStarted(ctx, run.ID, from, sentence)
	return false
}

// stageRunInputs gives a run created with inputs its files before its task starts, and reports false once it failed
// the run. It is the server's, not the launcher's: an older launcher, a custom image or a prewrapped one cannot skip
// it, and a count that outlives the rows fails closed rather than starting the task without them. It works from the
// count dispatch read once (runInputsPlaceable); a run with none takes no exec. The staging is its own exec session
// on the exact sandbox ref, unrecorded and with both streams discarded (runner.StageViaExecStream, or the runner's own
// call, which runs the same), so nothing the image prints reaches the task's output, replay or recording, and the
// task's Exec stays the sandbox's first and only one on a Kubernetes sandbox. A run on a registered runner rides
// the task's issued, unspent Exec generation (execution), which the call never spends.
func (s *Server) stageRunInputs(ctx context.Context, run types.AgentRun, ref string, execution runnerExecution) bool {
	n := run.InputCount
	if n == 0 {
		return true
	}
	ris, ok := s.runInputStore()
	if !ok {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "count", -1, "", "the run's inputs could not be read")
	}
	if !s.stagesOnItsSubstrate(ctx, run, ref) {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "runner", -1, "", s.runInputsNoStager(run))
	}
	rows, err := ris.ListRunInputs(ctx, run.ID)
	if err != nil || len(rows) < n {
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, "rows", -1, "", "the run's inputs are no longer kept (deleted, erased or expired); start a new run")
	}
	var total int64
	for _, in := range rows {
		total += in.Size
	}
	// The timeout bounds the exec and its wait only: failing the run after it runs on the caller's own context.
	execCtx, cancel := context.WithTimeout(ctx, runInputStageTimeout)
	defer cancel()
	if run.RunnerID != nil {
		execCtx = execution.stageInputs().bind(execCtx)
	}
	code, xerr := s.stageInputsCall(execCtx, ref, run.ID, n)
	if xerr != nil || code != 0 {
		class := ""
		if xerr != nil {
			code = -1
			var sentence string
			class, sentence = runInputStageErrorClass(xerr)
			slog.ErrorContext(ctx, "wardynd: staging a run's inputs failed", slog.String("run_id", run.ID.String()), slog.String("class", class))
			return s.failRunInputStage(ctx, run, ref, types.RunRunning, "exec", code, class, sentence)
		}
		step, sentence := runInputStageFailure(code)
		return s.failRunInputStage(ctx, run, ref, types.RunRunning, step, code, "", sentence)
	}
	if err := ris.MarkRunInputsStaged(ctx, run.ID); err != nil {
		if err = ris.MarkRunInputsStaged(ctx, run.ID); err != nil {
			return s.failRunInputStage(ctx, run, ref, types.RunRunning, "mark", 0, "", "the run's inputs were staged but could not be recorded")
		}
	}
	data := map[string]any{"count": n, "bytes": total}
	if run.RunnerID != nil {
		data["runner_id"] = run.RunnerID.String()
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.input.stage", run.ID.String(), "success", mustJSON(data)))
	return true
}

// stagesOnItsSubstrate reports whether the run's own placement can still stage its inputs: the runner it is bound to
// advertises it now, or the substrate that holds the sandbox it was given is the one it was placed on and stages. It is
// asked again at staging, since a runner that reconnected with older caps, or a reroute to another substrate, is refused
// here and never reached.
func (s *Server) stagesOnItsSubstrate(ctx context.Context, run types.AgentRun, ref string) bool {
	if run.RunnerID != nil {
		facts, known := s.runnerFacts(*run.RunnerID)
		return known && facts.StagesInputs && !s.inputsExecLess(ctx, run)
	}
	return s.refStagesInputs(ctx, run, ref) && !s.inputsExecLess(ctx, run)
}

// inputsExecLess reports whether the run's runtime is exec-less (krun): its container is the agent, so nothing can
// be staged beside it. For a run on a registered runner it reads the classes that runner advertised as exec-less; for a
// run on a local substrate it reads the facts of the one executor the run is bound to (the substrate placement named, or
// the one its class routes to), never the deployment's aggregate, whose first answer for a class can be another
// substrate's. A lookup that fails answers true: where the runtime cannot be established, nothing is staged.
func (s *Server) inputsExecLess(ctx context.Context, run types.AgentRun) bool {
	class := s.runLaunchClass(ctx, run) // the runtime the sandbox is created on
	if run.RunnerID != nil {
		facts, known := s.runnerFacts(*run.RunnerID)
		return !known || slices.Contains(facts.ExecLessClasses, class)
	}
	name := run.InputSubstrate
	if name == "" {
		var err error
		if name, err = s.substrateName(ctx, run.RunnerPoolExecutor, class); err != nil {
			return true
		}
	}
	facts, known := s.executorFacts(ctx, name)
	return !known || slices.Contains(facts.ExecLessClasses, class)
}

// stageInputsCall stages through the wired runner's own call when it has one (the orchestrator's, which forwards a
// registered runner's generation-bound call or runs the exec stream on the local driver), else through the exec stream
// of the one driver that is wired.
func (s *Server) stageInputsCall(ctx context.Context, ref string, runID uuid.UUID, n int) (int, error) {
	if st, ok := s.cfg.Runner.(runner.InputStager); ok {
		return st.StageInputs(ctx, ref, runID, n)
	}
	return runner.StageViaExecStream(ctx, s.cfg.Runner, ref, runID, n)
}

// runInputStageErrorClass is the class and the run's sentence for a staging that reached no exit code. Only a fixed
// class or a runner's own fixed refusal sentence is kept: a runtime's error text can carry what the image wrote, so
// neither it nor any exec output reaches the log, the audit row or the run's hint.
func runInputStageErrorClass(err error) (class, sentence string) {
	const generic = "Run inputs could not be staged"
	var se *runner.StageError
	var we *runnerwire.Error
	switch {
	case errors.As(err, &se):
		return se.Class, generic + ": " + se.Class
	case errors.Is(err, runner.ErrRunnerOffline):
		return "runner_offline", "the run's runner went offline before its inputs were staged"
	case errors.As(err, &we) && we.Code == runnerwire.CodeRefused && fixedStageRefusal(we.Message):
		return "refused", we.Message
	}
	return "exec_failed", generic
}

// fixedStageRefusal reports whether msg is one of the sentences the staging's refusals are built from
// (remote.StageInputsUnsupportedMsg and the runner's own), never text from a runtime.
func fixedStageRefusal(msg string) bool {
	if msg == remote.StageInputsUnsupportedMsg || msg == "this sandbox owes no input staging" || msg == "this runner cannot stage run inputs" || msg == "a run has one to four inputs" {
		return true
	}
	class, ok := strings.CutPrefix(msg, "run inputs could not be staged: ")
	return ok && (class == "timeout" || class == "sandbox_gone" || class == "exec_unsupported" || class == "exec_failed")
}

// runInputStageFailure is the step and the sentence for the staging script's exit code.
func runInputStageFailure(code int) (step, sentence string) {
	switch code {
	case 10:
		return "tools", "the image has no curl or sha256sum, which run inputs need"
	case 11:
		return "tmpfs", "the sandbox has no memory-backed volume for run inputs"
	case 12:
		return "dir", "the run's input folder already existed"
	case 13:
		return "fetch", "a run input could not be fetched"
	case 14:
		return "manifest", "the run's input list did not match"
	case 15:
		return "verify", "a run input did not match its size or sha256"
	}
	return "exec", "Run inputs could not be staged"
}
