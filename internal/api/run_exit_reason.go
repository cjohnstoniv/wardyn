// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stampAgentExitHint gives a run whose agent exited non-zero the driver's reason for it (an out-of-memory kill, or the
// exit code), as its failure hint. The hint is the driver's: a status whose exit code is not the one Wait returned
// describes some other exit, and a hint the run already has (a model-access line from its recording) is kept.
func (s *Server) stampAgentExitHint(ctx context.Context, runID uuid.UUID, ref, agentExecID string, exitCode int) {
	if s.cfg.Store == nil {
		return
	}
	st, err := s.probeAgent(ctx, ref, agentExecID)
	if err != nil && ctx.Err() == nil {
		// One probe that failed or timed out leaves the run with no reason for good, so it is asked once more.
		st, err = s.probeAgent(ctx, ref, agentExecID)
	}
	if err != nil || st.FailureHint == "" || st.ExitCode == nil || *st.ExitCode != exitCode {
		return
	}
	if cur, err := s.getRunHeld(ctx, runID); err != nil || cur.FailureHint != "" {
		return
	}
	if err := s.cfg.Store.SetRunFailureHint(ctx, runID, st.FailureHint); err != nil {
		slog.WarnContext(ctx, "wardynd: could not persist the agent exit failure hint",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// runStateExitUpdater is the optional store write that ends a run and stores the agent's exit code in the same
// statement (store.PG.UpdateRunStateIfExit).
type runStateExitUpdater interface {
	UpdateRunStateIfExit(ctx context.Context, id uuid.UUID, from, to types.RunState, exit *int) (bool, error)
}

// updateRunStateIfExit is Store.UpdateRunStateIf that carries the agent's exit code, when there is one and the store
// can write it with the move. A store that cannot is UpdateRunStateIf: the run then reads no exit code.
func (s *Server) updateRunStateIfExit(ctx context.Context, runID uuid.UUID, from, to types.RunState, exit *int) (bool, error) {
	if up, ok := s.cfg.Store.(runStateExitUpdater); ok && exit != nil {
		return up.UpdateRunStateIfExit(ctx, runID, from, to, exit)
	}
	return s.cfg.Store.UpdateRunStateIf(ctx, runID, from, to)
}

// kernelVerdict is what a run's end says of its kernel policy: kernelEnforceNone (nothing was lost), kernelEnforceLostVerdict
// (the run's policy was lost) or kernelEnforceUnknown (the run's sandbox spec record could not be read, so it cannot be said).
type kernelVerdict int

const (
	kernelEnforceNone kernelVerdict = iota
	kernelEnforceLostVerdict
	kernelEnforceUnknown
)

// reason is the run.complete reason a verdict is recorded under, or "" for none.
func (v kernelVerdict) reason() string {
	switch v {
	case kernelEnforceLostVerdict:
		return reasonKernelEnforceLost
	case kernelEnforceUnknown:
		return reasonKernelEnforceUnknown
	}
	return ""
}

// agentExitOf is the exit code a run's end may store, and what the end says of the run's kernel policy.
// Only an exit the agent's own process made is stored. A negative code is a driver's stand-in for an exit never seen
// (Kubernetes reports -1 for a pod that vanished). kernelEnforceLostExit is Wardyn's own code for a lost policy on a
// run with kernel.enforce on, and the agent's only on one without: the run's sandbox spec record says which, and a
// record that cannot be read proves neither, so such an exit is stored as no code and the end is kernelEnforceUnknown.
// Any other code is the agent's.
func (s *Server) agentExitOf(ctx context.Context, runID uuid.UUID, code int) (exit *int, verdict kernelVerdict) {
	switch {
	case code < 0:
		return nil, kernelEnforceNone
	case code != kernelEnforceLostExit:
		return &code, kernelEnforceNone
	}
	var rec runSandboxSpecRecord
	var err error
	heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { rec, err = s.loadRunSandboxSpec(ctx, runID) })
	switch {
	case err != nil:
		return nil, kernelEnforceUnknown
	case rec.KernelEnforce:
		return nil, kernelEnforceLostVerdict
	}
	return &code, kernelEnforceNone
}
