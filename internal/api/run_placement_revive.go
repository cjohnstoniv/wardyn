// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// refreshLocalDeploymentConfig must run before any operator secret resolution.
// Revive reuses the actual-spec classifier and today's owner profile; a stale
// rendered network configuration cannot supply authority. The revived run is
// re-leased, and a stopped agent started under a fresh generation, by
// reviveRunProxy (renewRunnerLease, startRunOnRunner).
func (s *Server) refreshLocalDeploymentConfig(ctx context.Context, run types.AgentRun, sc types.SiteConfig, cfg *proxy.Config) error {
	if run.Placement != types.PlacementLocal {
		return &placement.Refusal{Reason: placement.ReasonPlacementUnavailable, Field: "placement", Detail: "unclassified stored run placement"}
	}
	if cfg == nil || cfg.RunID != run.ID {
		return fmt.Errorf("stored proxy config does not belong to the run")
	}
	// A runner_resident git_pat was admitted with the PAT broker off; with it on
	// now, the broker would mint that PAT proxy-side, so the proxy never revives
	// with the resident answer.
	if !s.cfg.DisableGitPATBroker && slices.ContainsFunc(cfg.ResidentMints, func(m proxy.ResidentMint) bool { return m.Kind == types.GrantGitPAT }) {
		return &placement.Refusal{Reason: placement.ReasonPlacementCredential, Field: "ProxyConfig.ResidentMints", Detail: residentPATBrokered}
	}
	profile, denied := s.ownerUnit(ctx, run)
	if denied != nil {
		return fmt.Errorf("owner profile does not admit local revive")
	}
	p, err := s.localResolvedPlan(ctx, run, profile != nil && profile.Limits.LocalSelfDefinedComponents, sc, localStoredSpec(*cfg), nil, llmTransport{})
	if err != nil {
		return err
	}
	if err := s.trustChangedRefusal(ctx, run, p.Trust); err != nil {
		return err
	}
	stripped, ref := placement.LocalEligibility(p)
	if ref != nil {
		return ref
	}
	cfg.Policy, cfg.MITMHosts = stripped.ProxyConfig.Policy, stripped.ProxyConfig.MITMHosts
	cfg.ADOGrant = laptopADOGate(cfg, stripped.ProxyConfig.ADOGrant)
	// "" for every run here (a person's runner, or No network), recorded as a dispatch records it; no secret is read.
	upstream, refused := s.resolveRunUpstreamProxy(ctx, run.ID, sc, nil, upstreamNoHopReason(run))
	if refused != nil {
		return refused
	}
	cfg.UpstreamProxyURL = upstream
	cfg.TrustedCAPEM = ""
	cfg.UpstreamProxyNoProxy = nil
	cfg.InternalHosts = currentInternalHosts(cfg.InternalHosts, sc)
	return nil
}

// laptopADOGate is the Azure DevOps gate a refreshed laptop copy carries: the re-classified copy's, which drops a
// via_org run's gate (the stored row keeps it), unless cfg still holds the Azure DevOps token injection. Such a copy
// keeps its stored gate: the token never reaches a runner without its gate.
func laptopADOGate(cfg *proxy.Config, classified *proxy.ADOGrantConfig) *proxy.ADOGrantConfig {
	if slices.ContainsFunc(cfg.Injection, func(in proxy.InjectionConfig) bool { return isADOLaneRule(in.InjectionRule) }) {
		return cfg.ADOGrant
	}
	return classified
}

func localStoredSpec(c proxy.Config) runner.SandboxSpec {
	pc := runner.ProxyConfig{
		RunToken: c.RunToken, ControlPlaneURL: c.ControlPlaneURL, ControlPlaneCAPEM: c.ControlPlaneCAPEM,
		Policy: c.Policy, MITMCACertPEM: c.MITMCACertPEM, MITMCAKeyPEM: c.MITMCAKeyPEM,
		MITMHosts: c.MITMHosts, MITMLLM: c.MITMLLM, GitGrants: c.GitGrants, GitReadRefs: c.GitReadRefs, GitPushWithheld: c.GitPushWithheld, PATGrants: c.PATGrants,
		BrokeredPATGrantIDs: c.BrokeredPATGrantIDs, ResidentMints: c.ResidentMints, ADOGrant: c.ADOGrant, AzureGates: c.AzureGates, GitHubAPI: c.GitHubAPI, AzureARM: c.AzureARM, AWSSigV4: c.AWSSigV4, KubeAPI: c.KubeAPI,
		UpstreamProxyURL: c.UpstreamProxyURL, TrustedCAPEM: c.TrustedCAPEM, InternalHosts: c.InternalHosts,
		UpstreamProxyNoProxy: c.UpstreamProxyNoProxy, LLMUpstreams: c.LLMUpstreams,
		LLMHeaders: c.LLMHeaders, LLMSecretHeaders: c.LLMSecretHeaders, LLMLaptopGateways: c.LLMLaptopGateways, LLMChannelHosts: c.LLMChannelHosts, LLMUnavailableDetail: c.LLMUnavailableDetail, LocalModels: c.LocalModels, GatewayIdentity: c.GatewayIdentity,
		ModelLimit: runner.ModelLimitOf(c.AllowedModels, c.BedrockRoutes), ProviderModels: c.ProviderModels, InferencePaths: c.InferencePaths, ProviderDeployments: runner.ProviderDeploymentsOf(c.ProviderDeployments), ProviderNames: runner.ProviderNamesFor(c.ProviderNames, runner.ProviderDeploymentsOf(c.ProviderDeployments)), Unattended: c.Unattended,
		AliasOrigins: c.AliasOrigins, ScrubResponses: c.ScrubResponses, CanonicalPushRepos: c.CanonicalPushRepos, PushHoldRemovals: c.PushHoldRemovals, RunInputs: c.RunInputs, Attribution: c.Attribution,
		PushRuleSets: c.PushRuleSets, PushRuleBase: c.PushRuleBase, ForgeHosts: c.ForgeHosts, HarnessToolRules: c.HarnessToolRules, HarnessCredentials: c.HarnessCredentials, ViaOrgRoutes: c.ViaOrgRoutes,
		MCPServers: c.MCPServers, MCPBindings: c.MCPBindings, MCPApproveEach: c.MCPApproveEach, ActivityIgnoreHosts: c.ActivityIgnoreHosts,
		GuestSensorToken: c.GuestSensorToken, GuestSensorProxyKey: c.GuestSensorProxyKey,
		VM: c.VM, PortRule: c.PortRule, EgressCandidate: c.EgressCandidate, DesktopSignins: c.SigninListen != "", NoNetwork: c.NoNetwork, Outage: c.Outage, ModelBudget: c.ModelBudget,
		TLSPostQuantum: c.TLSPostQuantum,
	}
	for _, in := range c.Injection {
		pc.Injection = append(pc.Injection, runner.InjectionGrant{GrantID: in.GrantID, Rule: in.InjectionRule})
	}
	return runner.SandboxSpec{RunID: c.RunID, ProxyConfig: pc}
}

// lockRevive takes the run's lock for a revive. For a run on a runner it first takes the runner owner's
// one revive slot, waiting at most leaseWait: runners that stop answering hold at most one lock connection
// for their owner's revives, whatever number of runners that person claims and of their runs are revived.
// Either one busy is lock_unavailable.
func (s *Server) lockRevive(ctx context.Context, run types.AgentRun) (context.Context, func(), *reviveError) {
	busy := reviveRefused(http.StatusServiceUnavailable, reasonLockUnavailable, lockUnavailableMsg)
	releaseSlot := func() {}
	if caps, stale := s.runnerNeedsUpdateToRevive(run); stale {
		machine := caps.MachineName
		if machine == "" {
			machine = "its computer"
		}
		return ctx, nil, reviveRefused(http.StatusConflict, reasonReviveRunnerUpdateNeeded,
			fmt.Sprintf("update the runner on %s to revive this run", machine))
	}
	if run.RunnerID != nil {
		release, ok := s.runnerOwnerSlots(run.CreatedBy).acquireRevive(ctx, leaseWait)
		if !ok {
			return ctx, nil, busy
		}
		releaseSlot = release
	}
	lctx, unlock, err := s.lockRunOp(ctx, run.ID)
	if err != nil {
		releaseSlot()
		return ctx, nil, busy
	}
	return lctx, func() {
		defer releaseSlot()
		unlock()
	}, nil
}

type moveRefusalKey struct{}

// withMoveRefusal marks ctx as a move's judgement of a destination, which reads the owner's ceiling as a revive does:
// the run.revive denied rows it writes then say a move was refused (reviveDeniedData).
func withMoveRefusal(ctx context.Context) context.Context {
	return context.WithValue(ctx, moveRefusalKey{}, true)
}

// reviveDeniedData is the data of a run.revive denied row, with move_refused when a move's judgement wrote it.
func reviveDeniedData(ctx context.Context, data map[string]any) json.RawMessage {
	if moved, _ := ctx.Value(moveRefusalKey{}).(bool); moved {
		data["move_refused"] = true
	}
	return mustJSON(data)
}

// narrowingAdmissionWalls names, in the run.revive row's admission_walls_skipped, the walls a narrowing edit's
// fallback revive does not apply (reviveCeilingAdmittingFor): the ceiling's re-assertion is not among them.
var narrowingAdmissionWalls = []string{"placement", "deny_lists", "boundary_floor", "recording_output"}

// narrowingFallbackOf is whether edits are one egress edit's fallback revive that only narrows
// (liveEgressEdit.narrowingFallback). No other revive, a move's included, takes it.
func narrowingFallbackOf(edits []liveEgressEdit) bool {
	return len(edits) > 0 && !slices.ContainsFunc(edits, func(e liveEgressEdit) bool { return !e.narrowingFallback })
}

// reviveCeilingAdmitting is the owner's ceiling, once it still admits the run where it is.
func (s *Server) reviveCeilingAdmitting(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string) (ownerCeiling, *reviveError) {
	return s.reviveCeilingAdmittingFor(ctx, run, actorType, actor, false)
}

// reviveCeilingAdmittingFor is reviveCeilingAdmitting; narrowing (narrowingFallbackOf) skips the four walls a
// narrowing edit cannot widen (narrowingAdmissionWalls), since refusing it would leave the run on its wider egress.
// The ceiling itself is still read, and its re-assertion still narrows.
func (s *Server) reviveCeilingAdmittingFor(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string, narrowing bool) (ownerCeiling, *reviveError) {
	c, rerr := s.reviveCeiling(ctx, run, actorType, actor)
	if rerr != nil || narrowing {
		return c, rerr
	}
	if rerr = s.revivePlacementDenied(ctx, run, c, actorType, actor); rerr == nil {
		rerr = s.reviveDenyLists(ctx, run, c, actorType, actor)
	}
	if rerr == nil {
		rerr = s.reviveBelowBoundaryFloor(ctx, run, actorType, actor)
	}
	if rerr == nil {
		rerr = s.reviveBelowRecordingOutput(ctx, run, c, actorType, actor)
	}
	return c, rerr
}

// revivePlacementDenied refuses a revive of a run whose placement the owner's profile now denies, with
// the create doors' reason and sentence: a profile changed after create stops the run's next revive.
func (s *Server) revivePlacementDenied(ctx context.Context, run types.AgentRun, c ownerCeiling, actorType types.ActorType, actor string) *reviveError {
	p, denied := deniedRunPlacement(run, c.denyPlacements)
	msg := placementDeniedMsg(p, c.profile)
	if !denied {
		// allowed_macos_bases binds a live run as deny_placements does (MAC-B09).
		if msg = macOSBaseDeniedMsg(run, c.profile, c.allowedMacOSBases); msg == "" {
			return nil
		}
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
		reviveDeniedData(ctx, map[string]any{"subject": run.CreatedBy, "reason": placement.ReasonPlacementDenied})))
	return reviveRefused(placement.ReasonPlacementDenied.Status(), string(placement.ReasonPlacementDenied), msg)
}

// deniedRunPlacement is the run's placement and whether deny (a profile's deny_placements) bars it. A
// managed-harness sign-in (a server-set task no request can name) is exempt, as at create.
func deniedRunPlacement(run types.AgentRun, deny []types.Placement) (types.Placement, bool) {
	p := run.Placement
	if remotePlacement(p) {
		p = types.PlacementRemote
	}
	return p, run.Task != harnessLoginTask && slices.Contains(deny, p)
}

// ownerCeiling is the part of the owner's profile a revive re-asserts: its
// denies, and its name for the audit row.
type ownerCeiling struct {
	deny    []string
	profile string
	// denyPlacements is the profile's deny_placements, judged against where the run already is.
	denyPlacements []types.Placement
	// allowedMacOSBases are the non-empty allowed_macos_bases lists that bind the owner, each of which must
	// allow the base a macOS VM run is on.
	allowedMacOSBases [][]string
	// restrictionIDs are the restrictions the revived run is held to (reviveRestrictions), re-captured on
	// the run before it is sealed.
	restrictionIDs []uuid.UUID
	// requiredImageSigners are the image signers the profile and the restrictions require, which a revive's
	// image admission holds the run's pinned image to.
	requiredImageSigners []string
	// denyComponents and denyModelProviders are the profile's and the restrictions' deny lists, unioned,
	// which a revive holds the run's stored components and model providers to (reviveDenyLists).
	denyComponents, denyModelProviders []string
	// recordingOutput is the profile's recording_output floor, which the run's kept mode must meet (reviveBelowRecordingOutput).
	recordingOutput types.RecordingOutput
}

// reviveCeiling is the OWNER's current ceiling: the profile captured on the
// run at create, as it stands now. It is not a dispatch lane's ceiling (no
// principal is resolved; the run row names the profile). No captured profile
// (an unassigned or super-admin owner) has no profile denies, as at dispatch.
// A captured profile that no longer exists is refused: its walls cannot be
// known.
func (s *Server) reviveCeiling(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string) (ownerCeiling, *reviveError) {
	// The run's organisation components are answered as the owner re-check answers them (reviveOwnerRecheck), before
	// ownerUnit reads them again: a deleted one is component_gone, and a snapshot or component that cannot be read
	// refuses as an unreadable owner authority.
	comps, err := s.runComponentSnapshot(ctx, run.ID)
	var gone *ownerRefusal
	if err == nil {
		gone, err = s.componentGoneRefusal(ctx, comps)
	}
	if err != nil {
		return ownerCeiling{}, reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable, loggedMsg(ctx, "re-check the run owner's authority", err))
	}
	if gone != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			reviveDeniedData(ctx, map[string]any{"subject": run.CreatedBy, "reason": gone.reason})))
		return ownerCeiling{}, reviveRefused(gone.status, gone.reason, gone.msg)
	}
	p, ref := s.ownerUnit(ctx, run)
	if ref != nil && ref.reason == reasonOwnerUnverifiable {
		// A workspace or component the run records could not be read.
		return ownerCeiling{}, reviveRefused(ref.status, reasonReviveOwnerAuthorityUnreadable, ref.msg)
	}
	if ref != nil && (ref.reason == reasonUnitMembershipGone || ref.reason == reasonOwnerComponentGone) {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			reviveDeniedData(ctx, map[string]any{"subject": run.CreatedBy, "reason": ref.reason, "unit_id": run.UnitID, "arm": ref.arm})))
	}
	switch {
	case ref != nil:
		return ownerCeiling{}, reviveRefused(ref.status, ref.reason, ref.msg)
	}
	var c ownerCeiling
	if p != nil {
		c = ownerCeiling{deny: p.Ceiling.DeniedDomains, profile: p.Name, denyPlacements: p.Limits.DenyPlacements,
			requiredImageSigners: p.Limits.RequiredImageSigners, denyComponents: p.Limits.DenyComponents, denyModelProviders: p.Limits.DenyModelProviders,
			recordingOutput: p.Ceiling.RecordingOutput}
		if len(p.Limits.AllowedMacOSBases) > 0 {
			c.allowedMacOSBases = [][]string{p.Limits.AllowedMacOSBases}
		}
	}
	// The restrictions bind the revive whatever the unit (governance_restrictions.go).
	list, err := s.reviveIdentityRestrictions(ctx, run)
	if errors.Is(err, errGroupsSnapshotStale) {
		return ownerCeiling{}, reviveRefused(http.StatusForbidden, reasonGroupsSnapshotStale, groupsSnapshotStaleMsg)
	}
	if errors.Is(err, errUserTypeUnknown) {
		return ownerCeiling{}, reviveRefused(http.StatusForbidden, string(authz.ReasonUserTypeUnknown), userTypeUnknownMsg)
	}
	if err != nil {
		return ownerCeiling{}, reviveRefused(http.StatusServiceUnavailable, reasonOwnerUnitUnreadable, loggedMsg(ctx, "read the owner's restrictions", err))
	}
	return s.sponsorCapRevive(ctx, run, c.withRevivedRestrictions(list))
}
