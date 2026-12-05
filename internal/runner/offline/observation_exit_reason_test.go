// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The agent's exit receipt carries the driver's closed reason for a failed exit, as a word and never a sentence,
// and none for an exit the driver gave no reason for.
func TestAgentExitCarriesTheDriversClosedReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		state  types.RunState
		reason types.AgentExitReason
	}{
		{"a memory kill", 137, types.RunFailed, types.ExitOOMKilled},
		{"a non-zero exit", 3, types.RunFailed, types.ExitNonZero},
		{"a clean exit", 0, types.RunStopped, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, sub, _, org := managerFixture(t)
			id := createLocal(t, m, org)
			ctx := context.Background()
			generation := executionIntent(t, m, id, org, runnerwire.MethodExec)
			if err := m.AfterRefCall(ctx, runnerwire.MethodExec, id.String(), "exec-1", generation); err != nil {
				t.Fatal(err)
			}
			code := tc.code
			sub.agent = runner.Status{State: tc.state, ExitCode: &code, ExitReason: tc.reason, FailureHint: "text that stays on the runner"}
			if _, err := allState(ctx, m); err != nil {
				t.Fatal(err)
			}
			got := m.state.Runs[id].Exit
			if got == nil || got.Code != tc.code || got.Reason != tc.reason {
				t.Fatalf("exit receipt = %+v, want code %d and reason %q", got, tc.code, tc.reason)
			}
		})
	}
}
