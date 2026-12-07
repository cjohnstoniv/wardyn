// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestRunStateCell(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name string
		run  types.AgentRun
		want string
	}{
		{"running", types.AgentRun{State: types.RunRunning}, "RUNNING"},
		{"paused for every reason", types.AgentRun{State: types.RunRunning, PausedAt: &at, PausedReason: types.PauseStopped}, "RUNNING (paused: stopped)"},
		{"paused, no reason recorded", types.AgentRun{State: types.RunRunning, PausedAt: &at}, "RUNNING (paused)"},
		{"lost is not paused", types.AgentRun{State: types.RunRunning, PausedAt: &at, PausedReason: types.PauseIdle, LostReason: types.LostReboot}, "RUNNING"},
		{"ended keeps its own word", types.AgentRun{State: types.RunKilled, PausedAt: &at, PausedReason: types.PauseManual}, "KILLED"},
	} {
		if got := runStateCell(tc.run); got != tc.want {
			t.Errorf("%s: runStateCell = %q, want %q", tc.name, got, tc.want)
		}
	}
}
