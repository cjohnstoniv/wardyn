// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"slices"
	"strings"
)

// agentConfigDirsEnv names, comma-separated and in the run's drive order, the in-sandbox paths of the drives
// whose agent config the sandbox's launcher installs under the harness's own (cmd/wardyn-agent-config, which
// agent-run's layer_agent_config runs; the macOS guest's AgentRun.layerAgentConfig). Container paths: a macOS
// VM's driver moves them to the guest's (macGuestEnv).
const agentConfigDirsEnv = "WARDYN_AGENT_CONFIG_DIRS"

// driveAgentConfigOffMsg is drive_agent_config_off's sentence.
const driveAgentConfigOffMsg = "This organisation does not let a run take agent config from a drive. Run without agent_config, or ask an admin to allow it."

// agentConfigRefusal refuses a run whose drives ask for their agent config while the organisation's
// storage.user_drive.no_agent_config is on: a 422 like drives_disabled, an org switch with no authz.denied row.
// stepDrive asks it after the drives themselves are authorized, so a drive the caller cannot attach answers as it
// always has, and at every door: create, the preview, and the queue's start, which replays the fold as the owner.
// Whoever may attach a drive may ask for its agent config, a preset, a template, a portal or a service included:
// the preview's attachments, the kept launch intent and run.create say which drives asked. It reads the site
// config only when a drive asks.
func (s *Server) agentConfigRefusal(r *http.Request, drives []runDrive) *runRefusal {
	if !slices.ContainsFunc(drives, func(d runDrive) bool { return d.agentConfig }) {
		return nil
	}
	provider, err := s.userDriveProvider(r.Context())
	if err != nil {
		return runServerError("get site config", err)
	}
	if provider.NoAgentConfig {
		return runError(http.StatusUnprocessableEntity, reasonDriveAgentConfigOff, driveAgentConfigOffMsg)
	}
	return nil
}

// agentConfigDirs is agentConfigDirsEnv's value for the run's drives: the container path of each drive whose
// attachment asked for agent config, "" for none.
func agentConfigDirs(drives []runDrive) string {
	var dirs []string
	for _, d := range drives {
		if d.agentConfig {
			dirs = append(dirs, d.target)
		}
	}
	return strings.Join(dirs, ",")
}

// extraEnv is the env the launch adds to the sandbox's: the start folder (startFolderEnv) and the drives whose
// agent config the run takes.
func (l createRunLaunch) extraEnv() map[string]string {
	env := startFolderEnv(l.startFolder)
	if l.agentConfigDirs == "" {
		return env
	}
	if env == nil {
		env = map[string]string{}
	}
	env[agentConfigDirsEnv] = l.agentConfigDirs
	return env
}

// stampAgentConfigAudit records on run.create the paths (the guest's on a macOS VM run) of the drives the run
// asked to take agent config from, legacy drive and drives[] alike; absent when none. What each gave is
// run.agent_config.load's (run_agent_config_status.go).
func stampAgentConfigAudit(data map[string]any, drives []runDrive) {
	var asked []string
	for _, d := range drives {
		if d.agentConfig {
			asked = append(asked, d.shownTarget())
		}
	}
	if asked != nil {
		data["agent_config_requested"] = asked
	}
}
