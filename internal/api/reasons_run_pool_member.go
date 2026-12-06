// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The runner-pool membership reason of a paused or lost run's resume and revive, kept beside run_pool_member.go so
// reasons.go stays under scripts/check-file-size.sh's 1000-line gate. reasonsGoFiles lists this file.

// POST /runs/{id}/resume and POST /runs/{id}/revive (run_pool_member.go).
const (
	reasonRunnerLeftPool = "run_runner_left_pool" // the run's runner is no longer a member of the pool the run was placed in
)
