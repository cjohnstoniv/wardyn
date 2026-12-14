// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
	"github.com/google/uuid"
)

// The run launch, split at the run row. POST /api/v1/runs used to hold the request open through the image build and dispatchRun.
// imageBuildTimeout is 30 minutes and CreateSandbox blocks as long as the substrate needs, while the console's launch deadline is
// 5 minutes: a bring-your-own-image launch that took longer was answered with the unreachable-daemon sentence while the run went
// on without anyone holding its id.
//
// The split point is the run row. Every refusal (4xx, 422, and the 500s the abort compensator covers) is answered by
// handleCreateRun before it writes the 201, so no refusal can become a failed run. What is left can only build, dispatch, or fail
// the run itself: finishCreateRunLaunch, on a context.WithoutCancel so the client's disconnect cannot strand a half-provisioned
// sandbox (as harnesscred_launch.go does). A kill landing during the build or pull is safe: dispatchRun claims PENDING->STARTING
// with a CAS (runs_dispatch.go), so a winning POST /runs/{id}/kill makes dispatch ABORT rather than resurrect the run, and a
// failed build CASes from PENDING too, so it cannot clobber a KILLED run.

// createRunLaunch is what handleCreateRun resolved and the detached tail still
// needs. The ceiling travels already translated — the handler passes
// ceilingForDispatch(ceiling), never a re-resolution here: resolveDispatchCeiling
// memoizes per request and effectiveCeiling keys on OIDC claims, so the
// handler's resolution is the only one this run gets.
type createRunLaunch struct {
	req          createRunRequest
	spec         types.RunPolicySpec
	ceiling      dispatchCeiling
	gw           grantWiring
	wsRefs       []types.Workspace
	driveMounts  []types.DriveMount
	memberDrives map[uuid.UUID]string
	// portalDrives maps each drive that came through the run's issuer portal to that portal (portalDriveMounts).
	portalDrives  map[uuid.UUID]uuid.UUID
	ephemeralDirs []string
	// startFolder is the run's one working directory (stepWorkspaces): "" keeps
	// the sandbox's own choice.
	startFolder string
	// agentConfigDirs is WARDYN_AGENT_CONFIG_DIRS for this run (agentConfigDirs), "" for none.
	agentConfigDirs string
	runToken        string
	created         types.AgentRun
	// comps is the component gate's decision; dispatch takes its own half of it.
	comps runComponents
	// overridden: the run's person edited the New Run cards (policy_source.overrides_diff).
	overridden bool
	// provenance: which layer set each value of the run's policy (policy_source.knobs).
	provenance knobProvenance
	// localFolderLayers: each local_folders wall's layer (policy_source's in-memory localFolderLayers).
	localFolderLayers map[string]types.LocalFolderWallLayer
	// pushSets are the run's push rules per SCM entry (pushRuleSetsFor).
	pushSets []types.PushRuleSet
	// harnessRules are the run's tool rules per included harness (applyHarnessToolRules).
	harnessRules []types.HarnessToolRules
	// harnesses is the run's harness set as create authorised it, in tools[]
	// order, each with the model provider it was granted (the run_harnesses rows).
	harnesses []types.RunHarness
	// mainDrive is the main drive the fold decided (stepMainDrive); dispatch writes its size and
	// treats it as soft unless the run's policy wrote it.
	mainDrive *mainDriveDecision
	// signinImageUngranted is the fold's (runFold.signinImageUngranted).
	signinImageUngranted bool
	// machine is the fold's kept machine plan (runFold.machine).
	machine *keptMachinePlan
	// holdImposed is holdImposedBy over the fold: what, other than the person, put the run on the hold lane.
	holdImposed string
}

// launch is what both doors hand finishCreateRunLaunch for a run the fold admitted: create, and the pool
// queue's start replaying the fold. Built in one place from the fold, so the two cannot launch different
// runs. spec is the fold's spec with the run's egress unioned in; created is the run row as started.
func (f *runFold) launch(req createRunRequest, spec types.RunPolicySpec, ceiling governanceCeiling, gw grantWiring,
	runToken string, created types.AgentRun) createRunLaunch {
	spec, harnessRules := applyHarnessToolRules(spec, req.Tools, toolLaneDefault(req))
	return createRunLaunch{
		req: req, spec: spec, ceiling: ceilingForDispatch(ceiling, f.adoGrade, f.bedrockGrade), gw: gw,
		wsRefs: f.wsRefs, driveMounts: f.driveMounts, memberDrives: memberDriveOwners(f.drives), portalDrives: portalDriveMounts(f.drives, created.CreatedVia), ephemeralDirs: f.ephemeralDirs, startFolder: f.startFolder, agentConfigDirs: agentConfigDirs(f.drives),
		runToken: runToken, created: created, comps: f.comps, overridden: f.source.overridden(), provenance: f.source.knobs, localFolderLayers: f.source.localFolderLayers, pushSets: f.pushSets,
		harnessRules: harnessRules, harnesses: f.harnesses, mainDrive: f.mainDrive.decision(),
		signinImageUngranted: f.signinImageUngranted, machine: f.machine, holdImposed: holdImposedBy(req, f.spec, f.ceiling, f.source, f.autonomy.Level),
	}
}

// The run's failure_hint when the detached launch
// PANICS. The caller already holds a 201, so the run itself has to carry the
// reason. Names the class and where the detail is, since a panic's own text is
// a stack trace nobody should read off a console banner.
const createRunInternalError = "This run hit an internal error while starting — try again; if it repeats, check the daemon log."

// finishCreateRunLaunch is the part of the launch that can block: the sandbox
// image build, then dispatchRun. It runs detached, after the caller already
// holds a 201 and a run id. With no runner wired the run stays PENDING, as it
// always has.
func (s *Server) finishCreateRunLaunch(ctx context.Context, l createRunLaunch) {
	runID := l.created.ID
	// The workspace image this launch selects stays held until its dispatch returns (runner.HoldImages).
	ctx, releaseImages := runner.HoldImages(ctx)
	defer releaseImages()
	// Contain a panic so a launch bug cannot take the daemon down. Fail from the
	// run's CURRENT state: by the time anything can realistically panic,
	// dispatchRun has CASed PENDING->STARTING, and failAndRevoke's non-applied
	// path is silent — see finishHarnessLoginLaunch for the full argument.
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(ctx, "wardynd: run launch panicked",
				slog.String("run_id", runID.String()), slog.Any("panic", rec))
			from := types.RunPending
			if got, gerr := s.cfg.Store.GetRun(ctx, runID); gerr == nil && !isTerminalRunState(got.State) {
				from = got.State
			}
			s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.dispatch",
				runID.String(), "failure", mustJSON(map[string]any{
					"note": "the detached run launch panicked; the run is failed rather than left non-terminal",
				})))
			s.failAndRevoke(ctx, runID, from, createRunInternalError)
		}
	}()

	drives, memberDrives := l.driveMounts, l.memberDrives
	if l.req.KeepWorkFolder {
		mount, id, owner, ok := s.keptWorkFolderMount(ctx, l.created)
		if !ok {
			return
		}
		drives = append(slices.Clone(drives), mount)
		memberDrives = maps.Clone(memberDrives)
		if memberDrives == nil {
			memberDrives = map[uuid.UUID]string{}
		}
		memberDrives[id] = owner
	}

	// Resolve the sandbox image (BYOI wrap > devcontainer build > workspace
	// profile > convention image) and persist it for provenance. A failed
	// BYOI/devcontainer build has already marked the run FAILED.
	image, arches, failed := s.launchRunImage(ctx, l.req, l.created, l.wsRefs)
	if failed {
		return
	}
	l.created.ImageArches = arches

	// Dispatch the sandbox if a runner is wired; otherwise stay PENDING.
	if s.cfg.Runner != nil {
		// The dispatch-time deny re-assertion's inputs (runs_dispatch_ceiling.go).
		// A create-time deny alone is not enough — the artifact-redirect phase INSIDE
		// dispatch adds corporate hosts and authors token injections for them, AFTER
		// the handler's clamp ran — so the profile's walls are re-asserted there.
		s.dispatchRun(ctx, l.created, l.ceiling, dispatchParams{
			RunToken:           l.runToken,
			Image:              image,
			Policy:             l.spec,
			FirstGitHubGrantID: l.gw.firstGitHubGrantID,
			GitGrants:          l.gw.gitGrants,
			GitPushWithheld:    l.gw.gitPushWithheld,
			GitPATGrants:       l.gw.gitPATGrants,
			SSHGrants:          l.gw.sshGrants,
			Injections:         l.gw.injections,
			Interactive:        l.req.Interactive,
			ADOLaneRepo:        l.req.Repo,
			TaskMode:           l.req.TaskMode,
			InteractiveStart:   l.req.InteractiveStart,
			SeedAutoTools:      l.req.SeedAutoTools,
			ToolApprovals:      l.req.ToolApprovals,
			HoldImposed:        l.holdImposed,
			EphemeralDirs:      l.ephemeralDirs,
			ExtraEnv:           l.extraEnv(),
			Toolchains:         runToolchainNeeds(l.wsRefs),
			// The member's own persistent storage, already resolved and narrowed
			// at create (stepDrive) — empty unless this run asked for it.
			// Carried rather than re-resolved for the reason the ceiling is:
			// resolution keys on the caller's OIDC claims, which the run row does
			// not hold. See user_drives_run.go's own note.
			Drives:       drives,
			MemberDrives: memberDrives,
			PortalDrives: l.portalDrives,
			// The zero posture unless this run attaches a MEMBER-OWNED workspace, in
			// which case the driver re-checks that member's own binds against these
			// roots immediately before ContainerCreate (userMountPosture,
			// workspace_refs.go).
			UserMounts:       s.userMountPosture(l.wsRefs),
			Components:       l.comps.dispatchWith(l.gw.githubAPI),
			PolicyOverridden: l.overridden,
			Provenance:       l.provenance, LocalFolderLayers: l.localFolderLayers,
			PushRuleSets:     l.pushSets,
			HarnessToolRules: l.harnessRules,
			Harnesses:        l.harnesses,
			MainDrive:        l.mainDrive,
			// SigninImageUngranted keeps a person's own desktop image (desktopSigninDispatch).
			SigninImageUngranted: l.signinImageUngranted,
			DesktopWindowAtStart: l.req.DesktopWindow == client.DesktopWindowAtStart,
			Machine:              l.machine,
		})
	}
}
