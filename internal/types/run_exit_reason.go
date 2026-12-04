// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "fmt"

// AgentExitReason is a closed word for how a driver read the end of a failed agent process. A driver on a runner
// sends the word, never a sentence: the server words the run's failure hint itself (Hint), so runner-supplied text
// never becomes a person-facing reason.
type AgentExitReason string

const (
	// ExitOOMKilled is a process the container runtime killed for memory: Kubernetes' own OOMKilled reason, and
	// nothing else.
	ExitOOMKilled AgentExitReason = "oom_killed"
	// ExitNonZero is a process that exited non-zero for no reason the runtime named.
	ExitNonZero AgentExitReason = "exit_code"
)

// Hint is the sentence a run reads for this reason and the agent's exit code, in the Docker runner's words (it says
// "OOM killed" and "exit code N") plus the signal for 137. "" for an unknown reason, and for ExitNonZero with exit 0.
func (r AgentExitReason) Hint(code int) string {
	switch {
	case r == ExitOOMKilled:
		return "OOM killed"
	case r == ExitNonZero && code == 137:
		return "exit code 137 (killed by signal 9)"
	case r == ExitNonZero && code != 0:
		return fmt.Sprintf("exit code %d", code)
	}
	return ""
}

// IsDriverExitHint reports whether hint is one the driver's exit reason worded as a bare exit code. Such a hint says
// only that the agent exited non-zero, so a later reason that names the cause (a model refusal, an Azure DevOps
// sign-in) replaces it. "OOM killed" is itself the cause and is kept.
func IsDriverExitHint(hint string) bool {
	return len(hint) > len("exit code ") && hint[:len("exit code ")] == "exit code "
}
