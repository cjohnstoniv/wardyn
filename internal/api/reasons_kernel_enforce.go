// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of kernel.enforce: its dispatch refusal, its loss mid-run and an end that cannot say (run_kernel_enforce.go).
const (
	reasonKernelEnforceRefused = "kernel_enforce_refused" // kernel.enforce: on cannot be honoured where the run would start; it was not started
	reasonKernelEnforceLost    = "kernel_enforce_lost"    // the run's enforcement check was lost and its pod deleted: fail-closed evidence, not proof the policy was removed
	reasonKernelEnforceUnknown = "kernel_enforce_unknown" // the agent exited with the lost-enforcement code and the run's policy record could not be read: whether enforcement was lost is not known, and no exit code is stored
)
