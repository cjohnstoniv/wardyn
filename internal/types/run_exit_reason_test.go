// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

func TestAgentExitReason_Hint(t *testing.T) {
	for _, tc := range []struct {
		reason AgentExitReason
		code   int
		want   string
	}{
		{ExitOOMKilled, 137, "OOM killed"},
		{ExitOOMKilled, 1, "OOM killed"},
		{ExitNonZero, 3, "exit code 3"},
		{ExitNonZero, 137, "exit code 137 (killed by signal 9)"},
		{ExitNonZero, 143, "exit code 143"},
		{ExitNonZero, 0, ""},
		{"", 3, ""},
		{"a sentence from a runner", 3, ""},
	} {
		if got := tc.reason.Hint(tc.code); got != tc.want {
			t.Errorf("%q.Hint(%d) = %q, want %q", tc.reason, tc.code, got, tc.want)
		}
	}
}

func TestIsDriverExitHint(t *testing.T) {
	for hint, want := range map[string]bool{
		"exit code 3":                        true,
		"exit code 137 (killed by signal 9)": true,
		"OOM killed":                         false,
		"":                                   false,
		"exit code ":                         false,
		"The agent's last output before it exited reported a model-access problem": false,
	} {
		if got := IsDriverExitHint(hint); got != want {
			t.Errorf("IsDriverExitHint(%q) = %v, want %v", hint, got, want)
		}
	}
}
