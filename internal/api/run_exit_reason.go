// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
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

// runExitCodeSetter is the optional store write of a run's agent exit code (store.PG.SetRunExitCode).
type runExitCodeSetter interface {
	SetRunExitCode(ctx context.Context, id uuid.UUID, code int) (bool, error)
}

// noteAgentExitCode stores the agent's exit code on a run this process just ended. Only the end that won the
// run's terminal transition calls it, so a kill, a lost race or an earlier incarnation never writes one. A
// negative code is a driver's stand-in for an exit never seen (Kubernetes reports -1 for a pod that vanished),
// not the agent's. Best-effort, like the hint beside it.
func (s *Server) noteAgentExitCode(ctx context.Context, runID uuid.UUID, code int) {
	setter, ok := s.cfg.Store.(runExitCodeSetter)
	if !ok || code < 0 {
		return
	}
	if _, err := setter.SetRunExitCode(ctx, runID, code); err != nil {
		slog.WarnContext(ctx, "wardynd: could not persist the run's agent exit code",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}
