// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"log/slog"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// readEgressCandidateOrFail reads the unit's candidate allowlist. False when the read failed, which has failed the run.
func (s *Server) readEgressCandidateOrFail(ctx context.Context, run types.AgentRun) (*store.UnitEgressCandidate, bool) {
	candidate, err := s.runEgressCandidate(ctx, run)
	if err != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepReadEgressCandidate, err, slog.String("run_id", run.ID.String()))})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: its unit's candidate allowlist could not be read. Launch it again.")
		return nil, false
	}
	return candidate, true
}

// resolveAgentPolicyFiles builds the run's agent-side policy, Codex's sandbox files and the browser lockdown files.
// False when any of the three failed, which has failed the run.
func (s *Server) resolveAgentPolicyFiles(ctx context.Context, run types.AgentRun, p dispatchParams, ceiling dispatchCeiling,
	sandboxEnv map[string]string) (agentPolicy runAgentPolicy, codexFiles, browserFiles []runner.ManagedFile, ok bool) {
	agentPolicy, apErr := s.agentPolicyFor(ctx, run, p.Harnesses, p.holdLane(), ceiling.agentGuardrailLocks, p.attendedToolRules(), p.HoldImposed)
	// Codex's own sandbox, when the run's walls froze one (#2822).
	codexFiles, cxErr := s.codexSandbox(ctx, run, sandboxEnv)
	browserFiles, brErr := s.browserLockdown(ctx, run)
	if apErr = cmp.Or(apErr, cxErr, brErr); apErr != nil {
		// apErr wraps s.cfg.Runner.Capabilities' own error, which can carry
		// driver/substrate text (a Docker daemon socket error, a k8s API
		// error) — logged here for the operator, never handed to the member
		// as their FailureHint (the #445 class SD-4's guard exists to catch).
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": agentPolicyAuditError(ctx, run.ID, apErr)})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, agentPolicyFailureHint(apErr, run.AutonomyLevel, p.holdLane(), ceiling.agentGuardrailLocks))
		return agentPolicy, codexFiles, browserFiles, false
	}
	return agentPolicy, codexFiles, browserFiles, true
}

// resolveGatewayAndHarnessCreds adds the MCP routes to the gateway identity routes and makes the started harness's
// approval credential. False when either was refused, which has failed the run.
func (s *Server) resolveGatewayAndHarnessCreds(ctx context.Context, run types.AgentRun, p dispatchParams,
	planRoutes []proxy.GatewayIdentityRoute, mcp mcpDispatch) (gatewayRoutes []proxy.GatewayIdentityRoute, harnessCreds []types.HarnessCredential, credFiles []runner.ManagedFile, ok bool) {
	gatewayRoutes, gatewayRefusal := gatewayMCPRoutesOf(planRoutes, mcp)
	if gatewayRefusal != "" {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, gatewayRefusal)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure", mustJSON(map[string]any{"error": gatewayRefusal})))
		return nil, nil, nil, false
	}
	harnessCreds, credFiles, merr := s.holdLaneHarnessCredentials(ctx, run, p)
	if merr != nil {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "the run's tool-approval credential could not be made")
		return nil, nil, nil, false
	}
	return gatewayRoutes, harnessCreds, credFiles, true
}

// confineBrokerEgressAndAudit makes the broker route the only route to the managed host names, and records the hosts
// it removed from the run's egress. A child run whose broker serves nothing denies the hosts its parent's confinement
// denied (childRunCreate.denyUnbrokered), recorded on the same row.
func (s *Server) confineBrokerEgressAndAudit(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec, p dispatchParams, sandboxEnv map[string]string) {
	confined := confineBrokerEgress(policy, p, sandboxEnv)
	confined = append(confined, childRunFrom(ctx).denyUnbrokered(policy, p.GitGrants)...)
	if len(confined) > 0 {
		slog.InfoContext(ctx, "wardynd: broker-managed hosts confined to the /wardyn/gh/ route, or denied where the run has no broker route",
			slog.String("run_id", run.ID.String()), slog.Any("hosts", confined))
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.egress.confine",
			run.ID.String(), "success", mustJSON(map[string]any{"hosts": confined})))
	}
}

// withUnstartedEndOnMacOSVM marks both contexts of a macOS VM run with the end its unstarted cleanup finishes; any
// other run's contexts come back as they went in.
func withUnstartedEndOnMacOSVM(ctx, createCtx context.Context, run types.AgentRun) (context.Context, context.Context) {
	if run.MachineKind.IsMacOSVM() {
		unstarted := &unstartedEnd{}
		return withUnstartedEnd(ctx, unstarted), withUnstartedEnd(createCtx, unstarted)
	}
	return ctx, createCtx
}

// advanceToRunningOrStop advances STARTING->RUNNING conditionally. False when it did not apply (the run was killed or
// stopped mid-dispatch, or the store failed), after freeing the sandbox just created.
func (s *Server) advanceToRunningOrStop(ctx context.Context, runID uuid.UUID, sandboxRef string) bool {
	applied, uerr := s.casRunState(ctx, runID, types.RunStarting, types.RunRunning)
	if uerr != nil || !applied {
		// Killed/stopped mid-dispatch (or a store error). Free the orphaned
		// sandbox and bail without resurrecting the run.
		s.stopSandboxOrAudit(ctx, runID, sandboxRef, "run.dispatch")
		s.auditLostStart(ctx, runID, sandboxRef, uerr)
		return false
	}
	return true
}
