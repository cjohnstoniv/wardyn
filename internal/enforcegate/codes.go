// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package enforcegate

// Exit codes. An agent's own exit of ExitLost is reported as 1, but ExitLost does not prove a loss: a check that
// cannot run (an agent of the same user lowering this process's open-file limit, say) counts as one, which fails
// closed.
const (
	ExitAttached    = 0
	ExitFailed      = 1
	ExitUsage       = 2
	ExitNotAttached = 3
	ExitLost        = 99
)

// QualifiedArch is the one architecture the hosted qualification proves the policy on; elsewhere nothing is checked
// and the run is refused.
const QualifiedArch = "amd64"

// BinaryName is the name check installs the binary under, for gate to run in the agent's container.
const BinaryName = "wardyn-enforce"
