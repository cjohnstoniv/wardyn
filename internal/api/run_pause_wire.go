// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "github.com/cjohnstoniv/wardyn/internal/types"

// wireRunState is the state a run read answers: PAUSED for a RUNNING run whose pause has answered and that is
// not lost, the stored state otherwise. paused_at and paused_reason still carry the pause and its reason.
func wireRunState(run types.AgentRun) types.RunState {
	if run.State == types.RunRunning && run.PausedAt != nil && run.LostReason == "" {
		return types.RunPaused
	}
	return run.State
}

// projectPauseState sets each listed run's wire state. It runs last, after every projection that reads State.
func projectPauseState(runs []types.AgentRun) {
	for i := range runs {
		runs[i].State = wireRunState(runs[i])
	}
}
