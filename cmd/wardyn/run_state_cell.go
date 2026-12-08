// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runStateCell is a run's STATE column. A paused run reads "PAUSED (stopped)", from a 0.11.2 server, which answers
// state PAUSED, and from an older one, which answers RUNNING with the pause in paused_at and paused_reason. A lost run
// is never paused (the console's rule), and any other state is its own word.
func runStateCell(run types.AgentRun) string {
	if !pausedRun(run) {
		return string(run.State)
	}
	if run.PausedReason == "" {
		return string(types.RunPaused)
	}
	return fmt.Sprintf("%s (%s)", types.RunPaused, run.PausedReason)
}

// pausedRun reports whether a run read shows a pause: PAUSED from a 0.11.2 server, RUNNING with paused_at from an older one.
func pausedRun(run types.AgentRun) bool {
	return run.PausedAt != nil && run.LostReason == "" && (run.State == types.RunRunning || run.State == types.RunPaused)
}
