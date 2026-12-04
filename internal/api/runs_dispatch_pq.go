// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// egressPostureUnreadSentence is the failure hint of a run refused by refuseUnreadEgressPosture.
const egressPostureUnreadSentence = "This run was not launched: the organisation's site configuration could not be read, " +
	"so its post-quantum egress setting is unknown. Launch it again."

// refuseUnreadEgressPosture fails a run whose site configuration could not be read, on every placement (the
// default, remote and a runner's), before any network-capable spec is built: egress.tls.post_quantum lives
// there, and read as absent it would launch the run's proxy, and its MCP sandboxes' proxies, under report
// whatever the organisation set. A run.dispatch failure row names roster_unreadable. True when it refused.
func (s *Server) refuseUnreadEgressPosture(ctx context.Context, run types.AgentRun, siteCfgErr error) bool {
	if siteCfgErr == nil {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure",
		mustJSON(map[string]any{"reason": reasonRosterUnreadable})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunStarting, egressPostureUnreadSentence)
	return true
}
