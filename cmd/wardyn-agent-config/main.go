// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// Command wardyn-agent-config installs the agent config of the drives WARDYN_AGENT_CONFIG_DIRS names under what
// the image and the repository provide (internal/agentconfig). agent-run's layer_agent_config runs it after
// resolve_workdir, with the start folder as its one argument. It always exits 0: a run never fails over its
// agent config.
package main

import (
	"os"

	"github.com/cjohnstoniv/wardyn/internal/agentconfig"
)

func main() {
	start := ""
	if len(os.Args) > 1 {
		start = os.Args[1]
	}
	agentconfig.Run(agentconfig.Options{
		Home:   os.Getenv("HOME"),
		Drives: os.Getenv("WARDYN_AGENT_CONFIG_DIRS"),
		Claude: os.Getenv("CLAUDE_CONFIG_DIR"),
		Codex:  os.Getenv("CODEX_HOME"),
		Start:  start,
		Run:    os.Getenv("WARDYN_RUN_ID"),
		Out:    os.Stderr,
	})
}
