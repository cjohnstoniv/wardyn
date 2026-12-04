// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "github.com/cjohnstoniv/wardyn/internal/types"

// Status reports observed sandbox state.
type Status struct {
	State    types.RunState
	ExitCode *int
	Message  string
	// GateState is "held" or "released" for an agent pod created held (SandboxSpec.GateAgent); empty otherwise and from older runners.
	GateState string `json:",omitempty"`
	// FailureHint is a sentence for the run's person saying why the run ended; a run finalized from
	// this status records it as its failure hint. Filled by the Kubernetes driver (an agent-sandbox pod that was
	// replaced or is being deleted, and a task exec that failed). It never travels between a runner and the
	// server (`json:"-"`): runner-supplied text never becomes a person-facing reason. The part of it that does
	// travel is ExitReason, a closed word the server words itself.
	FailureHint string `json:"-"`
	// ExitReason is how the driver read a failed agent exit, as a closed word (OOMKilled, or a non-zero exit); empty
	// for an exit 0, an unknown reason, and every driver but Kubernetes. A runner's observer copies it into the
	// agent's exit receipt (runnerwire.AgentExit.Reason); Status itself does not carry it.
	ExitReason types.AgentExitReason `json:"-"`
}
