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

// checkInputBytes refuses a spec that asks for a run-inputs volume on a runner that does not advertise StageInputs:
// an older runner would drop the field and start the run without the volume.
func (s *Substrate) checkInputBytes(spec runner.SandboxSpec) error {
	if spec.InputBytes == 0 {
		return nil
	}
	if c, ok := s.Caps(); !ok || !c.StageInputs {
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
