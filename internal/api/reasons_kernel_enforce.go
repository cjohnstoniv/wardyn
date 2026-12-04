// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of kernel.enforce: its dispatch refusal and its loss mid-run (run_kernel_enforce.go).
const (
	reasonKernelEnforceRefused = "kernel_enforce_refused" // kernel.enforce: on cannot be honoured where the run would start; it was not started
	reasonKernelEnforceLost    = "kernel_enforce_lost"    // the run's enforcement check was lost and its pod deleted: fail-closed evidence, not proof the policy was removed
)
