// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// remotePlacement is the one test for "keeps today's remote behaviour": an
// empty placement (a run stored before placements existed) or remote. Any
// other value is local or unknown, and a layer that cannot handle it refuses.
func remotePlacement(p types.Placement) bool { return p == "" || p == types.PlacementRemote }

// unsupportedLocalDispatch closes every dispatch lane, before its CAS, renewal,
// grant authoring or mask-manifest writes, to a run create did not bind to a
// runner: a placement this server does not know, or a local run with no runner.
// A bound local run goes on to the actual-spec classifier (classifyLocalDispatch)
// after the final spec writer, and to its runner only (createSandboxAtTarget).
func (s *Server) unsupportedLocalDispatch(ctx context.Context, run types.AgentRun) bool {
	if remotePlacement(run.Placement) || (run.Placement == types.PlacementLocal && run.RunnerID != nil) {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure", mustJSON(map[string]any{"reason": placement.ReasonPlacementUnavailable})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending, "Your own runner is not available: this run is not bound to one of your runners.")
	return true
}

// boundFolderOffItsRunner fails, before anything is claimed or written, a run with a workspace folder
// bound to a runner that is not dispatched to that runner: the organisation's executor never binds such a
// folder, whatever placement the run row says, and neither does another runner.
func (s *Server) boundFolderOffItsRunner(ctx context.Context, run types.AgentRun, p dispatchParams) bool {
	for _, m := range buildRunMounts(p.Policy, p.UserMounts) {
		rid, err := uuid.Parse(m.BoundRunner)
		if m.BoundRunner == "" || (err == nil && run.Placement == types.PlacementLocal && run.RunnerID != nil && *run.RunnerID == rid) {
			continue
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure", mustJSON(map[string]any{"reason": placement.ReasonPlacementLocalPath})))
		msg := "This run's folder is bound to a runner it was not sent to, so it was not started."
		if err == nil {
			msg = boundFolderElsewhereMsg(rid)
		}
		s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending, msg)
		return true
	}
	return false
}

// dispatchStartable is dispatchAdmitted, then boundFolderOffItsRunner, then kernelEnforceRefused, then runInputsUnplaceable: every refusal made
// before anything is claimed or written. A run that passes them carries the trace its runner can (dispatchTraceDrop);
// its run.trace.drop row waits for the claim (runTraceStart).
func (s *Server) dispatchStartable(ctx context.Context, run *types.AgentRun, ceiling dispatchCeiling, p dispatchParams) bool {
	if !s.dispatchAdmitted(ctx, *run, ceiling) || s.boundFolderOffItsRunner(ctx, *run, p) || s.kernelEnforceRefused(ctx, *run, p) || !s.runInputsPlaceable(ctx, run) {
		return false
	}
	run.TraceDropCause = s.dispatchTraceDrop(*run)
	return true
}

// dispatchPlacementDenied fails, before anything is claimed or written, a run whose placement its
// dispatch ceiling's deny_placements denies: a lane that did not pass the create doors, or a profile that
// changed between create and dispatch.
func (s *Server) dispatchPlacementDenied(ctx context.Context, run types.AgentRun, c dispatchCeiling) bool {
	p := run.Placement
	if remotePlacement(p) {
		p = types.PlacementRemote
	}
	if !slices.Contains(c.denyPlacements, p) {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure", mustJSON(map[string]any{"reason": placement.ReasonPlacementDenied})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending, placementDeniedMsg(p, c.profile))
	return true
}

// placementExempt is c for a run Wardyn authors itself, a managed-harness sign-in or a site-config probe,
// which deny_placements does not bind at dispatch, as at create (harnesscred.go): no workspace content,
// and the only way to do what it does. At revive only the sign-in is exempt (revivePlacementDenied): a
// probe run carries no server-set marker, so its revive stays held to the deny list.
func (c dispatchCeiling) placementExempt() dispatchCeiling {
	c.denyPlacements = nil
	return c
}

// createSandboxAtTarget creates the run's sandbox on the exact target it was admitted against, the one
// persisted on its row, and nowhere else. A pool is only the label the run was admitted under: the pool's
// members, a revoked runner and anyone's defaults can change after admission, and none of that reroutes a
// run, a retry or a revive. A pooled run whose row names no target fails; it is never handed to the
// first substrate that can enforce its class.
func (s *Server) createSandboxAtTarget(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec) (runner.Sandbox, error) {
	executor, err := s.fillSandboxTarget(ctx, run, &spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	if exact, ok := s.cfg.Runner.(runner.ExactExecutor); ok && executor != "" {
		return exact.CreateSandboxOn(ctx, executor, spec)
	}
	if run.RunnerID == nil && run.RunnerPoolID == nil {
		s.stampServerRun(ctx, run, spec)
	}
	return s.cfg.Runner.CreateSandbox(ctx, spec)
}

// fillSandboxTarget applies create's target rules to spec for run: the architectures recorded on the run, the
// provider sign-in that is never placed on a runner, the run's runner with its run limit, architecture and
// organisation namespace, and the pool's executor. It answers the executor a pooled run is created on ("" for
// any other run). A move's destination is targeted by the same rules (createMoveDestination).
func (s *Server) fillSandboxTarget(ctx context.Context, run types.AgentRun, spec *runner.SandboxSpec) (string, error) {
	// A prewrapped image is placed by the architectures recorded on the run when its image resolved, never
	// by the catalog, which may have changed since (design final §3).
	if run.ImageArches != nil {
		if run.MachineKind == types.MachineMacOSVM {
			return "", &prewrappedPlatformError{reasonPrewrappedPlatformMismatch, "a prewrapped image is a Linux image and never runs in a macOS VM."}
		}
		spec.ImageArches = run.ImageArches
	}
	if err := placedDriveTargetErr(run, *spec); err != nil { // a drive kept on a runner is created there or nowhere
		return "", err
	}
	switch {
	case run.RunnerID != nil && run.Task == harnessLoginTask:
		// A provider sign-in runs on the server's own substrate, never a person's computer: it holds the
		// sign-in's credentials. No code path binds one to a runner, so a bound one is refused outright.
		return "", fmt.Errorf("%w: a provider sign-in is never placed on a runner", runner.ErrExecutorUnavailable)
	case run.RunnerID != nil:
		spec.RunnerID = run.RunnerID.String()
		if rs, ok := s.cfg.Store.(store.RunnerStore); ok {
			row, err := rs.GetRunner(ctx, *run.RunnerID)
			if err != nil {
				return "", fmt.Errorf("read the run's runner: %w", err)
			}
			spec.RunnerMaxRuns = row.MaxRuns
			if err := prewrappedRunnerArch(spec.ImageArches, row.Arch); err != nil {
				return "", err
			}
			if row.OwnerKind == types.RunnerOwnerOrg {
				ns, err := s.orgRunnerNamespace(ctx, run)
				if err != nil {
					return "", err
				}
				spec.Namespace = ns
			}
		} else if len(spec.ImageArches) > 0 {
			return "", prewrappedRunnerArch(spec.ImageArches, "")
		}
	case run.RunnerPoolID != nil:
		if run.RunnerPoolExecutor == "" {
			return "", fmt.Errorf("%w: the run's pool binding names no executor", runner.ErrExecutorUnavailable)
		}
		if _, ok := s.cfg.Runner.(runner.ExactExecutor); !ok && s.cfg.Runner.Name() != run.RunnerPoolExecutor {
			return "", fmt.Errorf("%w: %q is not an executor of this deployment", runner.ErrExecutorUnavailable, run.RunnerPoolExecutor)
		}
		return run.RunnerPoolExecutor, nil
	}
	if err := placedDriveNamespaceErr(*spec); err != nil {
		return "", err
	}
	return "", nil
}

// orgRunnerNamespace is the runs namespace the run's pool has its organization runner serve it in, read
// from the (pool, runner) membership as it stands at dispatch ("" is the runner's default namespace). A
// membership that is gone refuses the create: the run would otherwise land in a namespace nobody chose. So
// does a namespace the runner, as it last advertised, does not serve (placement's servesRunsNamespace): a
// membership removed and added again under another namespace would otherwise fail the run late, on the
// runner. A runner whose facts are unknown (offline) is left to the create, which fails on it as offline.
func (s *Server) orgRunnerNamespace(ctx context.Context, run types.AgentRun) (string, error) {
	if run.RunnerPoolID == nil {
		return "", nil
	}
	ps, ok := s.cfg.Store.(store.RunnerPoolStore)
	if !ok {
		return "", fmt.Errorf("%w: the run's pool membership cannot be read", runner.ErrExecutorUnavailable)
	}
	members, err := ps.ListRunnerPoolMembers(ctx, *run.RunnerPoolID)
	if err != nil {
		return "", fmt.Errorf("read the run's pool membership: %w", err)
	}
	for _, m := range members {
		if m.RunnerID == nil || *m.RunnerID != *run.RunnerID {
			continue
		}
		if facts, known := s.runnerFacts(*run.RunnerID); known && !(poolTarget{facts: facts, runsNamespace: m.RunsNamespace}).servesRunsNamespace() {
			return "", fmt.Errorf("%w: the runner does not serve the runs namespace %q its pool membership names", runner.ErrExecutorUnavailable, m.RunsNamespace)
		}
		return m.RunsNamespace, nil
	}
	return "", fmt.Errorf("%w: the runner is no longer a member of the run's pool", runner.ErrExecutorUnavailable)
}

// prewrappedPlatformError refuses a prewrapped image where it cannot run; reason is its audit reason.
type prewrappedPlatformError struct{ reason, msg string }

func (e *prewrappedPlatformError) Error() string { return e.msg }

// prewrappedRunnerArch holds a runner-bound run of a prewrapped image (accepted is its accepted set,
// empty for any other image) to the architecture the runner reports on its own row: never the
// operator's image variants, which a runner with none would not consult.
func prewrappedRunnerArch(accepted []string, arch string) error {
	switch {
	case len(accepted) == 0:
		return nil
	case arch == "":
		return &prewrappedPlatformError{reasonPrewrappedPlatformUnknown,
			"this runner reports no architecture (it predates 0.9.1), so a prewrapped image cannot be matched to it. Update the runner."}
	case !slices.Contains(accepted, arch):
		return &prewrappedPlatformError{reasonPrewrappedPlatformMismatch, fmt.Sprintf(
			"this prewrapped image was checked on %s, and this runner is %s.", strings.Join(accepted, ", "), arch)}
	}
	return nil
}

// serverRunStamper records where a run Wardyn launched itself goes (store.PG.StampServerRun).
type serverRunStamper interface {
	StampServerRun(ctx context.Context, id uuid.UUID, remote string, reserved types.RunnerAmounts) error
}

// stampServerRun counts a run Wardyn launched itself (a sign-in, a probe, a source scan), which no pool
// placed, in the In use of the remote-hosted runner it goes to: the one substrate CreateSandbox picks
// when this deployment runs exactly one. It is exempt from that runner's limits, as it is from
// deny_placements, but never uncounted, so people's runs there are not over-admitted beside it. A
// failed write is logged: the run is not refused for its own accounting.
func (s *Server) stampServerRun(ctx context.Context, run types.AgentRun, spec runner.SandboxSpec) {
	st, ok := s.cfg.Store.(serverRunStamper)
	remote := s.cfg.Runner.Name()
	if !ok || !types.ValidRemoteRunnerID(remote) || !s.remoteRunnerConfigured(remote) {
		return
	}
	size := runner.EffectiveResources(spec.Resources)
	reserved := types.RunnerAmounts{CPUMillis: size.AgentCPULimitMillis, MemoryMiB: size.AgentMemoryLimitMiB, DiskMiB: max(0, spec.Resources.DiskMiB)}
	if err := st.StampServerRun(ctx, run.ID, remote, reserved); err != nil {
		slog.WarnContext(ctx, "wardynd: count a server run on its remote-hosted runner", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
}
