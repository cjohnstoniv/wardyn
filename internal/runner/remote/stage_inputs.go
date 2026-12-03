// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// StageInputsUnsupportedMsg is what a create or a staging says to a runner that does not advertise Caps.StageInputs.
const StageInputsUnsupportedMsg = "this runner does not support run inputs; upgrade it"

// InputsWithheld is why a runner with caps c withholds run inputs for its proxy image, or "". Such a runner reports
// neither stage_inputs nor run_inputs: wardyn-runnerd names both only while its proxy image is its own release's
// (runInputsProxyImage), so the cause is inferred as NewProxySettingError infers it, from a release that names
// run_inputs naming other settings but not it. Its dispatcher always serves the staging call (Dispatcher.StagesInputs
// holds on every wardyn-runnerd that reports proxy settings), so no other cause hides behind the proxy image; a runner
// that names no proxy settings, or predates run_inputs, is never told.
func InputsWithheld(c runnerwire.Caps) string {
	if e := NewProxySettingError(c, runnerwire.ProxySettingRunInputs); e.ProxyImage {
		return e.Error()
	}
	return ""
}

// checkInputBytes refuses a spec that asks for a run-inputs volume on a runner that does not advertise StageInputs:
// an older runner would drop the field and start the run without the volume.
func checkInputBytes(c runnerwire.Caps, spec runner.SandboxSpec) error {
	if spec.InputBytes == 0 {
		return nil
	}
	if !c.StageInputs {
		return runnerwire.Refuse(StageInputsUnsupportedMsg)
	}
	return nil
}

// StageInputs stages the run's inputs in the runner's sandbox, under the task's issued generation, which the
// runner checks and does not spend. The call carries the count and neither an argv nor the run id: the runner runs its
// own staging for the run its binding names. A runner that does not advertise it is refused here, so staging is
// never skipped. runID is the org's own bookkeeping and is not sent.
func (s *Substrate) StageInputs(ctx context.Context, ref string, _ uuid.UUID, count int) (int, error) {
	if err := s.own(ref); err != nil {
		return 0, err
	}
	if c, ok := s.Caps(); !ok || !c.StageInputs {
		return 0, runnerwire.Refuse(StageInputsUnsupportedMsg)
	}
	generation, err := s.executionGeneration(ctx, runnerwire.MethodStageInputs, ref)
	if err != nil {
		return 0, err
	}
	var res runnerwire.StageInputsResult
	if err := s.call(ctx, runnerwire.MethodStageInputs, runnerwire.StageInputsArgs{ExecutionGeneration: generation, Ref: ref, Count: count}, &res); err != nil {
		return 0, err
	}
	return res.ExitCode, nil
}

var _ runner.InputStager = (*Substrate)(nil)
