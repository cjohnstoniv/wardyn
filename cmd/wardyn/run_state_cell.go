// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runStateCell is a run's STATE column. A paused run keeps state RUNNING and the pause is the paused_at and
// paused_reason beside it, written before the pause answers, so a RUNNING run with a pause on record reads
// "RUNNING (paused: stopped)". A lost run is never paused (the console's rule), and any other state is its own word.
func runStateCell(run types.AgentRun) string {
	if run.State != types.RunRunning || run.PausedAt == nil || run.LostReason != "" {
		return string(run.State)
	}
	if run.PausedReason == "" {
		return fmt.Sprintf("%s (paused)", run.State)
	}
	return fmt.Sprintf("%s (paused: %s)", run.State, run.PausedReason)
}
