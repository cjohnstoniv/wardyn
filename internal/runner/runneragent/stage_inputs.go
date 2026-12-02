// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// The org asks the runner to stage a run's inputs into its sandbox before the task (internal/api/run_inputs_stage.go)
// and reads the staging's exit code alone. The runner runs only its own script (runner.StageInputsArgv), for the run
// its own binding names, so the call carries neither an argv nor a run id. The image's output reaches no log.

// stageInputsTimeout bounds a staging on the runner, as the org bounds its call.
var stageInputsTimeout = 2 * time.Minute

// awaitStage marks a sandbox created with a run-inputs volume as owed its one staging (stageInputs).
func (d *Dispatcher) awaitStage(ref string, spec runner.SandboxSpec) {
	if spec.InputBytes > 0 {
		d.stages.Store(ref, struct{}{})
	}
}

// StagesInputs reports whether this runner serves runnerwire.MethodStageInputs, for its caps' StageInputs: it can
// run an exec stream and has the check that binds the call to the task's generation.
func (d *Dispatcher) StagesInputs() bool {
	return d.cfg.Substrate != nil && d.cfg.CheckStageInputs != nil
}

// stageInputs runs ref's one awaited staging, under the task's unattempted generation, with its exit code in the
// reply. It is not an Exec: it spends no generation, and its exit is never recorded as the run's.
func (d *Dispatcher) stageInputs(ctx context.Context, args json.RawMessage) (any, error) {
	var a runnerwire.StageInputsArgs
	if err := runnerwire.Unmarshal(args, &a); err != nil {
		return nil, err
	}
	if a.Count < 1 || a.Count > 4 {
		return nil, runnerwire.Refuse("a run has one to four inputs")
	}
	ref, err := d.local(a.Ref)
	if err != nil {
		return nil, err
	}
	if err := d.owned(ctx, ref); err != nil {
		return nil, err
	}
	if d.cfg.CheckStageInputs == nil {
		return nil, runnerwire.Refuse("this runner cannot stage run inputs")
	}
	runID, err := d.cfg.CheckStageInputs(ctx, ref, a.ExecutionGeneration)
	if err != nil {
		return nil, err
	}
	if _, owed := d.stages.LoadAndDelete(ref); !owed {
		return nil, runnerwire.Refuse("this sandbox owes no input staging")
	}
	ctx, cancel := context.WithTimeout(ctx, stageInputsTimeout)
	defer cancel()
	code, err := runner.StageViaExecStream(ctx, d.cfg.Substrate, ref, runID, a.Count)
	if err != nil {
		class := "exec_failed"
		var se *runner.StageError
		if errors.As(err, &se) {
			class = se.Class
		}
		slog.Info("run inputs not staged", slog.String("ref", ref), slog.String("class", class))
		return nil, runnerwire.Refuse("run inputs could not be staged: %s", class)
	}
	return runnerwire.StageInputsResult{ExitCode: code}, nil
}
