// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stampAgentExitHint gives a run whose agent exited non-zero the driver's reason for it (an out-of-memory kill, or the
// exit code), as its failure hint. The hint is the driver's: a status whose exit code is not the one Wait returned
// describes some other exit, and a hint the run already has (a model-access line from its recording) is kept.
func (s *Server) stampAgentExitHint(ctx context.Context, runID uuid.UUID, ref, agentExecID string, exitCode int) {
	setter, ok := s.cfg.Store.(runFailureHintSetter)
	if !ok {
		return
	}
	st, err := s.probeAgent(ctx, ref, agentExecID)
	if err != nil || st.FailureHint == "" || st.ExitCode == nil || *st.ExitCode != exitCode {
		return
	}
	if cur, err := s.getRunHeld(ctx, runID); err != nil || cur.FailureHint != "" {
		return
	}
	if err := setter.SetRunFailureHint(ctx, runID, st.FailureHint); err != nil {
		slog.WarnContext(ctx, "wardynd: could not persist the agent exit failure hint",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// runExitCode is the exit code the agent ended with, as the run's run.complete row records it: nil for a run still
// going, one that never ran its agent, or one whose end carried no code of the agent's own (a Wait error, a kill, a driver's negative stand-in). The newest row that
// carries a code wins, so a revived run reads its last exit.
func (s *Server) runExitCode(ctx context.Context, run types.AgentRun) *int {
	if !run.State.IsTerminal() {
		return nil
	}
	f := store.AuditFilter{Action: "run.complete"}
	var rows []types.AuditEvent
	if p, ok := s.cfg.Store.(store.Pager); ok {
		var err error
		if rows, err = p.QueryAuditEventsFilteredPage(ctx, &run.ID, f, store.Page{Limit: 5, Newest: true}); err != nil {
			return nil
		}
	} else {
		all, err := s.cfg.Store.QueryAuditEvents(ctx, run.ID, 0)
		if err != nil {
			return nil
		}
		rows = f.Keep(all)
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
	}
	for _, ev := range rows {
		// *int: a run.complete row with no exit_code key must not read as a clean exit 0.
		var d struct {
			ExitCode *int `json:"exit_code"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.ExitCode != nil {
			// A negative code is a driver's stand-in for "the process was never seen to exit" (Kubernetes reports
			// -1 for a pod that vanished), not an exit of the agent's.
			if *d.ExitCode < 0 {
				return nil
			}
			return d.ExitCode
		}
	}
	return nil
}
