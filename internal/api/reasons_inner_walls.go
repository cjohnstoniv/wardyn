// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

const (
	reasonRunnerWallsUnenforced = "runner_walls_unenforced" // 422: walls for a runner name a knob the seal does not enforce
	reasonRunnerWallsHost       = "runner_walls_host"       // 403: an egress approval would admit a host the run's runner walls deny
	reasonRunnerWallsConflict   = "runner_walls_conflict"   // 409: the version is not the stored one
	reasonAgentRulesHost        = "agent_rules_host"        // 403: an egress approval would admit a host an agent rule of the run denies
)
