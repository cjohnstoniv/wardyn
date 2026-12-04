// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reason of kernel.enforce's dispatch refusal (run_kernel_enforce.go).
const (
	reasonKernelEnforceRefused = "kernel_enforce_refused" // kernel.enforce: on cannot be honoured where the run would start; it was not started
)
