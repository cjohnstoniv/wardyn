// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sharedExtrasRecordingMsg is the sentence of shared extras refused because src makes the run's recording a minimum.
func sharedExtrasRecordingMsg(src types.RecordingFloorSource) string {
	const tail = ": what the agent and such a container exchange is not recorded. Set `network` to `proxied`."
	switch src {
	case types.RecordingFloorCeiling:
		return "Extra containers that share the agent's sandbox are not available where your governance profile sets a recording level" + tail
	case types.RecordingFloorWalls:
		return "Extra containers that share the agent's sandbox are not available where your walls set a recording level" + tail
	}
	return "Extra containers are not available where your organisation requires recording: what the agent and an extra container exchange inside the sandbox is not recorded."
}

// sharedExtrasLevelMsg is the sentence of shared extras refused because the run's recording level resolves above off
// with no floor behind it; why is a result of chosenRecordingLevel.
func sharedExtrasLevelMsg(why string) string {
	const lead = "Extra containers that share the agent's sandbox are not available where "
	const notRecorded = ": what the agent and such a container exchange is not recorded. Set `network` to `proxied`, "
	switch why {
	case chosenLevelPolicy:
		return lead + "this run's policy sets a session recording level above off" + notRecorded + "or set recording to off in the policy."
	case chosenLevelOrgDefaultMember:
		return lead + "your organisation's default session recording level is above off and a member's own policy cannot go under it" + notRecorded + "or use a governance profile that chooses a level."
	}
	return lead + "your organisation's default session recording level is above off" + notRecorded + "or set recording to off in the policy."
}

// stepContainersNetwork refuses a ui_apps port that is a proxied extra container's: the console reaches only apps
// in the agent's sandbox.
func (s *Server) stepContainersNetwork(f *runFold, _ *foldRecorder) bool {
	for _, c := range f.req.Containers {
		if c.Network != types.ExtraNetworkProxied {
			continue
		}
		for _, app := range f.spec.UIApps {
			if slices.Contains(c.Ports, app.Port) {
				ref := runError(http.StatusUnprocessableEntity, reasonRequestFieldUnavailable,
					fmt.Sprintf("ui_apps: port %d is a proxied extra container's; the console reaches only apps in the agent's sandbox.", app.Port))
				ref.body.Field = "ui_apps"
				return !ref.write(s, f.w, f.r)
			}
		}
	}
	return true
}

// sharedExtrasRecordingRefused fails the run when it has a shared extra and a layer, read now, makes its recording a
// minimum: the create refused it, so only a change since then reaches this. true: the run failed, with its row.
func (s *Server) sharedExtrasRecordingRefused(ctx context.Context, run *types.AgentRun, spec *runner.SandboxSpec, choice types.RecordingChoice) bool {
	if !slices.ContainsFunc(spec.Containers, func(c runner.ExtraContainer) bool { return !c.Proxied() }) {
		return false
	}
	_, choice.Required, _ = s.recordingRequired(ctx, *run) // a requirement that cannot be read counts as one
	fail := func(msg string, data map[string]any) bool {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, msg)
		data["error"] = msg
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure", mustJSON(data)))
		return true
	}
	if src := choice.FloorSource(); src != "" {
		return fail(sharedExtrasRecordingMsg(src), map[string]any{"reason": "recording_floor", "recording_floor": string(src)})
	}
	if why := chosenRecordingLevel(choice); why != "" && s.cfg.RecordingStore != nil {
		return fail(sharedExtrasLevelMsg(why), map[string]any{"reason": "recording_level", "recording_level": string(choice.Resolve())})
	}
	return false
}
