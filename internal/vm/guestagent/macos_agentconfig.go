// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import "github.com/cjohnstoniv/wardyn/internal/agentconfig"

// layerAgentConfig is agent-run-lib.sh's layer_agent_config for the macOS guest: the same installer
// (internal/agentconfig), run in process. start is the folder the task starts in.
func (a *AgentRun) layerAgentConfig(home, start string) {
	if dirs := a.Env["WARDYN_AGENT_CONFIG_DIRS"]; dirs != "" {
		agentconfig.Run(agentconfig.Options{Home: home, Drives: dirs, Claude: a.Env["CLAUDE_CONFIG_DIR"],
			Codex: a.Env["CODEX_HOME"], Start: start, Run: a.Env["WARDYN_RUN_ID"], Out: a.Stderr})
	}
}
