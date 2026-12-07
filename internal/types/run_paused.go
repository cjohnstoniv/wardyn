// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

// RunPaused is the state a run read answers for a RUNNING run whose pause has answered (paused_at set, not
// lost). It is never stored, never a transition's target and not in NonTerminalRunStates: the row stays RUNNING.
const RunPaused = RunState("PAUSED")
