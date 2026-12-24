// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Generated: one dispatch method per store.PG method that a test double overrides. Each asks the double for
// that one method and otherwise calls the real store. Regenerate it from the names in pgOverDispatched (pgover_test.go).

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func (p pgOver) AssistantSessionsToSweep(ctx context.Context, before time.Time, after store.AssistantSweepCursor, limit int) ([]types.AssistantSession, error) {
	if o, ok := p.o.(interface {
		AssistantSessionsToSweep(context.Context, time.Time, store.AssistantSweepCursor, int) ([]types.AssistantSession, error)
	}); ok {
		return o.AssistantSessionsToSweep(ctx, before, after, limit)
	}
	return p.PG.AssistantSessionsToSweep(ctx, before, after, limit)
}

func (p pgOver) BeatControlPlane(ctx context.Context, gapOver time.Duration) (*store.OutageWindow, error) {
	if o, ok := p.o.(interface {
		BeatControlPlane(context.Context, time.Duration) (*store.OutageWindow, error)
	}); ok {
		return o.BeatControlPlane(ctx, gapOver)
	}
	return p.PG.BeatControlPlane(ctx, gapOver)
}

func (p pgOver) BeginKeptMachineDeleteForKill(ctx context.Context, id uuid.UUID, at time.Time) (store.KeptMachineDeletion, error) {
	if o, ok := p.o.(interface {
		BeginKeptMachineDeleteForKill(context.Context, uuid.UUID, time.Time) (store.KeptMachineDeletion, error)
	}); ok {
		return o.BeginKeptMachineDeleteForKill(ctx, id, at)
	}
	return p.PG.BeginKeptMachineDeleteForKill(ctx, id, at)
}

func (p pgOver) BeginMemberDriveTakeover(ctx context.Context, id uuid.UUID) (types.UserDrive, time.Time, error) {
	if o, ok := p.o.(interface {
		BeginMemberDriveTakeover(context.Context, uuid.UUID) (types.UserDrive, time.Time, error)
	}); ok {
		return o.BeginMemberDriveTakeover(ctx, id)
	}
	return p.PG.BeginMemberDriveTakeover(ctx, id)
}

func (p pgOver) BlankRunTaskByID(ctx context.Context, runID uuid.UUID) error {
	if o, ok := p.o.(interface {
		BlankRunTaskByID(context.Context, uuid.UUID) error
	}); ok {
		return o.BlankRunTaskByID(ctx, runID)
	}
	return p.PG.BlankRunTaskByID(ctx, runID)
}

func (p pgOver) BlankRunTasks(ctx context.Context, createdBy string) (int, error) {
	if o, ok := p.o.(interface {
		BlankRunTasks(context.Context, string) (int, error)
	}); ok {
		return o.BlankRunTasks(ctx, createdBy)
	}
	return p.PG.BlankRunTasks(ctx, createdBy)
}

func (p pgOver) ClaimInvitation(ctx context.Context, c store.InvitationClaim) (store.InvitationClaimed, error) {
	if o, ok := p.o.(interface {
		ClaimInvitation(context.Context, store.InvitationClaim) (store.InvitationClaimed, error)
	}); ok {
		return o.ClaimInvitation(ctx, c)
	}
	return p.PG.ClaimInvitation(ctx, c)
}

func (p pgOver) ClaimSuspensionKillAt(ctx context.Context, identity uuid.UUID, k store.JobKey, at time.Time, kill store.RunKill) (store.KillClaim, error) {
	if o, ok := p.o.(interface {
		ClaimSuspensionKillAt(context.Context, uuid.UUID, store.JobKey, time.Time, store.RunKill) (store.KillClaim, error)
	}); ok {
		return o.ClaimSuspensionKillAt(ctx, identity, k, at, kill)
	}
	return p.PG.ClaimSuspensionKillAt(ctx, identity, k, at, kill)
}

func (p pgOver) ClearRunCreateResponseOfRun(ctx context.Context, runID uuid.UUID) error {
	if o, ok := p.o.(interface {
		ClearRunCreateResponseOfRun(context.Context, uuid.UUID) error
	}); ok {
		return o.ClearRunCreateResponseOfRun(ctx, runID)
	}
	return p.PG.ClearRunCreateResponseOfRun(ctx, runID)
}

func (p pgOver) ClearRunPaused(ctx context.Context, id uuid.UUID) (bool, error) {
	if o, ok := p.o.(interface {
		ClearRunPaused(context.Context, uuid.UUID) (bool, error)
	}); ok {
		return o.ClearRunPaused(ctx, id)
	}
	return p.PG.ClearRunPaused(ctx, id)
}

func (p pgOver) ClearTeardownOwed(ctx context.Context, id uuid.UUID) error {
	if o, ok := p.o.(interface {
		ClearTeardownOwed(context.Context, uuid.UUID) error
	}); ok {
		return o.ClearTeardownOwed(ctx, id)
	}
	return p.PG.ClearTeardownOwed(ctx, id)
}

func (p pgOver) CreateExchangedToken(ctx context.Context, trust types.InboundTrust, t types.APIToken, raw string, replay *store.ExchangeReplay) (types.APIToken, error) {
	if o, ok := p.o.(interface {
		CreateExchangedToken(context.Context, types.InboundTrust, types.APIToken, string, *store.ExchangeReplay) (types.APIToken, error)
	}); ok {
		return o.CreateExchangedToken(ctx, trust, t, raw, replay)
	}
	return p.PG.CreateExchangedToken(ctx, trust, t, raw, replay)
}

func (p pgOver) CreateQueuedRun(ctx context.Context, r types.AgentRun, e store.RunQueueEntry, maxPerOwner int) (types.AgentRun, error) {
	if o, ok := p.o.(interface {
		CreateQueuedRun(context.Context, types.AgentRun, store.RunQueueEntry, int) (types.AgentRun, error)
	}); ok {
		return o.CreateQueuedRun(ctx, r, e, maxPerOwner)
	}
	return p.PG.CreateQueuedRun(ctx, r, e, maxPerOwner)
}

func (p pgOver) CreateRun(ctx context.Context, r types.AgentRun) (types.AgentRun, error) {
	if o, ok := p.o.(interface {
		CreateRun(context.Context, types.AgentRun) (types.AgentRun, error)
	}); ok {
		return o.CreateRun(ctx, r)
	}
	return p.PG.CreateRun(ctx, r)
}

func (p pgOver) CreateRunUnderCap(ctx context.Context, r types.AgentRun, limit int) (types.AgentRun, error) {
	if o, ok := p.o.(interface {
		CreateRunUnderCap(context.Context, types.AgentRun, int) (types.AgentRun, error)
	}); ok {
		return o.CreateRunUnderCap(ctx, r, limit)
	}
	return p.PG.CreateRunUnderCap(ctx, r, limit)
}

func (p pgOver) CreateServiceToken(ctx context.Context, name string, sponsor string, maxLive int, t types.APIToken, raw string) (types.APIToken, error) {
	if o, ok := p.o.(interface {
		CreateServiceToken(context.Context, string, string, int, types.APIToken, string) (types.APIToken, error)
	}); ok {
		return o.CreateServiceToken(ctx, name, sponsor, maxLive, t, raw)
	}
	return p.PG.CreateServiceToken(ctx, name, sponsor, maxLive, t, raw)
}

func (p pgOver) DBClientSessions(ctx context.Context) ([]store.DBClientSession, error) {
	if o, ok := p.o.(interface {
		DBClientSessions(context.Context) ([]store.DBClientSession, error)
	}); ok {
		return o.DBClientSessions(ctx)
	}
	return p.PG.DBClientSessions(ctx)
}

func (p pgOver) DecideGovernanceChange(ctx context.Context, id uuid.UUID, d store.GovernanceDecision, fn store.GovernanceDecideFunc) (types.GovernanceChange, error) {
	if o, ok := p.o.(interface {
		DecideGovernanceChange(context.Context, uuid.UUID, store.GovernanceDecision, store.GovernanceDecideFunc) (types.GovernanceChange, error)
	}); ok {
		return o.DecideGovernanceChange(ctx, id, d, fn)
	}
	return p.PG.DecideGovernanceChange(ctx, id, d, fn)
}

func (p pgOver) DeleteCapabilityGrant(ctx context.Context, id uuid.UUID) (types.CapabilityGrant, error) {
	if o, ok := p.o.(interface {
		DeleteCapabilityGrant(context.Context, uuid.UUID) (types.CapabilityGrant, error)
	}); ok {
		return o.DeleteCapabilityGrant(ctx, id)
	}
	return p.PG.DeleteCapabilityGrant(ctx, id)
}

func (p pgOver) DeleteWorkload(ctx context.Context, owner string, name string) (store.Workload, error) {
	if o, ok := p.o.(interface {
		DeleteWorkload(context.Context, string, string) (store.Workload, error)
	}); ok {
		return o.DeleteWorkload(ctx, owner, name)
	}
	return p.PG.DeleteWorkload(ctx, owner, name)
}

func (p pgOver) DropWorkloadRunEndIfHeld(ctx context.Context, owner string, name string, runID uuid.UUID) (bool, bool, error) {
	if o, ok := p.o.(interface {
		DropWorkloadRunEndIfHeld(context.Context, string, string, uuid.UUID) (bool, bool, error)
	}); ok {
		return o.DropWorkloadRunEndIfHeld(ctx, owner, name, runID)
	}
	return p.PG.DropWorkloadRunEndIfHeld(ctx, owner, name, runID)
}

func (p pgOver) DryRunGovernance(ctx context.Context, fn func(q store.Querier) error) error {
	if o, ok := p.o.(interface {
		DryRunGovernance(context.Context, func(q store.Querier) error) error
	}); ok {
		return o.DryRunGovernance(ctx, fn)
	}
	return p.PG.DryRunGovernance(ctx, fn)
}

func (p pgOver) EndUnstartedRun(ctx context.Context, id uuid.UUID, fromState types.RunState, toState types.RunState) (bool, error) {
	if o, ok := p.o.(interface {
		EndUnstartedRun(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error)
	}); ok {
		return o.EndUnstartedRun(ctx, id, fromState, toState)
	}
	return p.PG.EndUnstartedRun(ctx, id, fromState, toState)
}

func (p pgOver) EnsureDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string, keys []store.JobKey) error {
	if o, ok := p.o.(interface {
		EnsureDeprovisionJobs(context.Context, uuid.UUID, string, []store.JobKey) error
	}); ok {
		return o.EnsureDeprovisionJobs(ctx, identityID, kind, keys)
	}
	return p.PG.EnsureDeprovisionJobs(ctx, identityID, kind, keys)
}

func (p pgOver) FailDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k store.JobKey, cause error) error {
	if o, ok := p.o.(interface {
		FailDeprovisionJob(context.Context, uuid.UUID, string, store.JobKey, error) error
	}); ok {
		return o.FailDeprovisionJob(ctx, identityID, kind, k, cause)
	}
	return p.PG.FailDeprovisionJob(ctx, identityID, kind, k, cause)
}

func (p pgOver) FinishDeprovisionJob(ctx context.Context, identityID uuid.UUID, kind string, k store.JobKey, detail map[string]int) error {
	if o, ok := p.o.(interface {
		FinishDeprovisionJob(context.Context, uuid.UUID, string, store.JobKey, map[string]int) error
	}); ok {
		return o.FinishDeprovisionJob(ctx, identityID, kind, k, detail)
	}
	return p.PG.FinishDeprovisionJob(ctx, identityID, kind, k, detail)
}

func (p pgOver) FinishSuspensionJobAt(ctx context.Context, identity uuid.UUID, k store.JobKey, detail map[string]int, at time.Time) error {
	if o, ok := p.o.(interface {
		FinishSuspensionJobAt(context.Context, uuid.UUID, store.JobKey, map[string]int, time.Time) error
	}); ok {
		return o.FinishSuspensionJobAt(ctx, identity, k, detail, at)
	}
	return p.PG.FinishSuspensionJobAt(ctx, identity, k, detail, at)
}

func (p pgOver) GetDelegateByID(ctx context.Context, id uuid.UUID) (types.Delegate, error) {
	if o, ok := p.o.(interface {
		GetDelegateByID(context.Context, uuid.UUID) (types.Delegate, error)
	}); ok {
		return o.GetDelegateByID(ctx, id)
	}
	return p.PG.GetDelegateByID(ctx, id)
}

func (p pgOver) GetIdentity(ctx context.Context, id uuid.UUID) (store.PrincipalIdentity, error) {
	if o, ok := p.o.(interface {
		GetIdentity(context.Context, uuid.UUID) (store.PrincipalIdentity, error)
	}); ok {
		return o.GetIdentity(ctx, id)
	}
	return p.PG.GetIdentity(ctx, id)
}

func (p pgOver) GetInvitation(ctx context.Context, id uuid.UUID, target string) (types.Invitation, error) {
	if o, ok := p.o.(interface {
		GetInvitation(context.Context, uuid.UUID, string) (types.Invitation, error)
	}); ok {
		return o.GetInvitation(ctx, id, target)
	}
	return p.PG.GetInvitation(ctx, id, target)
}

func (p pgOver) GetKeptMachineByRun(ctx context.Context, runID uuid.UUID) (types.KeptMachine, error) {
	if o, ok := p.o.(interface {
		GetKeptMachineByRun(context.Context, uuid.UUID) (types.KeptMachine, error)
	}); ok {
		return o.GetKeptMachineByRun(ctx, runID)
	}
	return p.PG.GetKeptMachineByRun(ctx, runID)
}

func (p pgOver) GetPortalGrantByID(ctx context.Context, id uuid.UUID, now time.Time) (types.PortalGrant, error) {
	if o, ok := p.o.(interface {
		GetPortalGrantByID(context.Context, uuid.UUID, time.Time) (types.PortalGrant, error)
	}); ok {
		return o.GetPortalGrantByID(ctx, id, now)
	}
	return p.PG.GetPortalGrantByID(ctx, id, now)
}

func (p pgOver) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	if o, ok := p.o.(interface {
		GetRun(context.Context, uuid.UUID) (types.AgentRun, error)
	}); ok {
		return o.GetRun(ctx, id)
	}
	return p.PG.GetRun(ctx, id)
}

func (p pgOver) GetRunOutput(ctx context.Context, runID uuid.UUID) (store.RunOutput, bool, error) {
	if o, ok := p.o.(interface {
		GetRunOutput(context.Context, uuid.UUID) (store.RunOutput, bool, error)
	}); ok {
		return o.GetRunOutput(ctx, runID)
	}
	return p.PG.GetRunOutput(ctx, runID)
}

func (p pgOver) GetRunSchedule(ctx context.Context, id uuid.UUID) (store.RunSchedule, error) {
	if o, ok := p.o.(interface {
		GetRunSchedule(context.Context, uuid.UUID) (store.RunSchedule, error)
	}); ok {
		return o.GetRunSchedule(ctx, id)
	}
	return p.PG.GetRunSchedule(ctx, id)
}

func (p pgOver) GetRunner(ctx context.Context, id uuid.UUID) (types.Runner, error) {
	if o, ok := p.o.(interface {
		GetRunner(context.Context, uuid.UUID) (types.Runner, error)
	}); ok {
		return o.GetRunner(ctx, id)
	}
	return p.PG.GetRunner(ctx, id)
}

func (p pgOver) GetRunnerPool(ctx context.Context, id uuid.UUID) (types.RunnerPool, error) {
	if o, ok := p.o.(interface {
		GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error)
	}); ok {
		return o.GetRunnerPool(ctx, id)
	}
	return p.PG.GetRunnerPool(ctx, id)
}

func (p pgOver) GetRunnerPoolOrgDefaults(ctx context.Context) (types.RunnerPoolDefaults, error) {
	if o, ok := p.o.(interface {
		GetRunnerPoolOrgDefaults(context.Context) (types.RunnerPoolDefaults, error)
	}); ok {
		return o.GetRunnerPoolOrgDefaults(ctx)
	}
	return p.PG.GetRunnerPoolOrgDefaults(ctx)
}

func (p pgOver) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	if o, ok := p.o.(interface {
		GetServiceIdentity(context.Context, string) (types.ServiceIdentity, error)
	}); ok {
		return o.GetServiceIdentity(ctx, name)
	}
	return p.PG.GetServiceIdentity(ctx, name)
}

func (p pgOver) GetSignInRecord(ctx context.Context, principal string) (store.SignInRecord, error) {
	if o, ok := p.o.(interface {
		GetSignInRecord(context.Context, string) (store.SignInRecord, error)
	}); ok {
		return o.GetSignInRecord(ctx, principal)
	}
	return p.PG.GetSignInRecord(ctx, principal)
}

func (p pgOver) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	if o, ok := p.o.(interface {
		GetSiteConfig(context.Context) (types.SiteConfig, error)
	}); ok {
		return o.GetSiteConfig(ctx)
	}
	return p.PG.GetSiteConfig(ctx)
}

func (p pgOver) GetUserType(ctx context.Context, id string) (types.UserType, error) {
	if o, ok := p.o.(interface {
		GetUserType(context.Context, string) (types.UserType, error)
	}); ok {
		return o.GetUserType(ctx, id)
	}
	return p.PG.GetUserType(ctx, id)
}

func (p pgOver) GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error) {
	if o, ok := p.o.(interface {
		GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error)
	}); ok {
		return o.GetWorkspace(ctx, id)
	}
	return p.PG.GetWorkspace(ctx, id)
}

func (p pgOver) HealRunnerLinkWindows(ctx context.Context) (int, error) {
	if o, ok := p.o.(interface {
		HealRunnerLinkWindows(context.Context) (int, error)
	}); ok {
		return o.HealRunnerLinkWindows(ctx)
	}
	return p.PG.HealRunnerLinkWindows(ctx)
}

func (p pgOver) HeldEmails(ctx context.Context, id uuid.UUID, principals []string, emails []string) ([]string, error) {
	if o, ok := p.o.(interface {
		HeldEmails(context.Context, uuid.UUID, []string, []string) ([]string, error)
	}); ok {
		return o.HeldEmails(ctx, id, principals, emails)
	}
	return p.PG.HeldEmails(ctx, id, principals, emails)
}

func (p pgOver) IdentityAliasValues(ctx context.Context, id uuid.UUID) ([]string, error) {
	if o, ok := p.o.(interface {
		IdentityAliasValues(context.Context, uuid.UUID) ([]string, error)
	}); ok {
		return o.IdentityAliasValues(ctx, id)
	}
	return p.PG.IdentityAliasValues(ctx, id)
}

func (p pgOver) IdentityBlocked(ctx context.Context, principal string, epoch int64) (bool, error) {
	if o, ok := p.o.(interface {
		IdentityBlocked(context.Context, string, int64) (bool, error)
	}); ok {
		return o.IdentityBlocked(ctx, principal, epoch)
	}
	return p.PG.IdentityBlocked(ctx, principal, epoch)
}

func (p pgOver) InsertPendingRunOutput(ctx context.Context, runID uuid.UUID) error {
	if o, ok := p.o.(interface {
		InsertPendingRunOutput(context.Context, uuid.UUID) error
	}); ok {
		return o.InsertPendingRunOutput(ctx, runID)
	}
	return p.PG.InsertPendingRunOutput(ctx, runID)
}

func (p pgOver) IssueMemberDriveDelete(ctx context.Context, id uuid.UUID, started time.Time, n int) (int, error) {
	if o, ok := p.o.(interface {
		IssueMemberDriveDelete(context.Context, uuid.UUID, time.Time, int) (int, error)
	}); ok {
		return o.IssueMemberDriveDelete(ctx, id, started, n)
	}
	return p.PG.IssueMemberDriveDelete(ctx, id, started, n)
}

func (p pgOver) LapseCensus(ctx context.Context, life time.Duration, window time.Duration) (store.LapseCensus, error) {
	if o, ok := p.o.(interface {
		LapseCensus(context.Context, time.Duration, time.Duration) (store.LapseCensus, error)
	}); ok {
		return o.LapseCensus(ctx, life, window)
	}
	return p.PG.LapseCensus(ctx, life, window)
}

func (p pgOver) ListAPITokens(ctx context.Context) ([]types.APIToken, error) {
	if o, ok := p.o.(interface {
		ListAPITokens(context.Context) ([]types.APIToken, error)
	}); ok {
		return o.ListAPITokens(ctx)
	}
	return p.PG.ListAPITokens(ctx)
}

func (p pgOver) ListAPITokensByIdentity(ctx context.Context, name string) ([]types.APIToken, error) {
	if o, ok := p.o.(interface {
		ListAPITokensByIdentity(context.Context, string) ([]types.APIToken, error)
	}); ok {
		return o.ListAPITokensByIdentity(ctx, name)
	}
	return p.PG.ListAPITokensByIdentity(ctx, name)
}

func (p pgOver) ListCapabilityRestrictions(ctx context.Context) (map[string]map[string]bool, error) {
	if o, ok := p.o.(interface {
		ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error)
	}); ok {
		return o.ListCapabilityRestrictions(ctx)
	}
	return p.PG.ListCapabilityRestrictions(ctx)
}

func (p pgOver) ListComponents(ctx context.Context, owner string) ([]types.Component, error) {
	if o, ok := p.o.(interface {
		ListComponents(context.Context, string) ([]types.Component, error)
	}); ok {
		return o.ListComponents(ctx, owner)
	}
	return p.PG.ListComponents(ctx, owner)
}

func (p pgOver) ListDeprovisionJobs(ctx context.Context, identityID uuid.UUID, kind string) ([]store.DeprovisionJob, error) {
	if o, ok := p.o.(interface {
		ListDeprovisionJobs(context.Context, uuid.UUID, string) ([]store.DeprovisionJob, error)
	}); ok {
		return o.ListDeprovisionJobs(ctx, identityID, kind)
	}
	return p.PG.ListDeprovisionJobs(ctx, identityID, kind)
}

func (p pgOver) ListGovernanceChanges(ctx context.Context, state string) ([]types.GovernanceChange, error) {
	if o, ok := p.o.(interface {
		ListGovernanceChanges(context.Context, string) ([]types.GovernanceChange, error)
	}); ok {
		return o.ListGovernanceChanges(ctx, state)
	}
	return p.PG.ListGovernanceChanges(ctx, state)
}

func (p pgOver) ListGrantsByRun(ctx context.Context, runID uuid.UUID) ([]types.CredentialGrant, error) {
	if o, ok := p.o.(interface {
		ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error)
	}); ok {
		return o.ListGrantsByRun(ctx, runID)
	}
	return p.PG.ListGrantsByRun(ctx, runID)
}

func (p pgOver) ListLaunchPresets(ctx context.Context) ([]types.LaunchPreset, error) {
	if o, ok := p.o.(interface {
		ListLaunchPresets(context.Context) ([]types.LaunchPreset, error)
	}); ok {
		return o.ListLaunchPresets(ctx)
	}
	return p.PG.ListLaunchPresets(ctx)
}

func (p pgOver) ListMemberDrivesOf(ctx context.Context, owner string) ([]types.UserDrive, error) {
	if o, ok := p.o.(interface {
		ListMemberDrivesOf(context.Context, string) ([]types.UserDrive, error)
	}); ok {
		return o.ListMemberDrivesOf(ctx, owner)
	}
	return p.PG.ListMemberDrivesOf(ctx, owner)
}

func (p pgOver) ListMemberDrivesOfWithHeld(ctx context.Context, owner string) ([]types.UserDrive, map[uuid.UUID]bool, error) {
	if o, ok := p.o.(interface {
		ListMemberDrivesOfWithHeld(context.Context, string) ([]types.UserDrive, map[uuid.UUID]bool, error)
	}); ok {
		return o.ListMemberDrivesOfWithHeld(ctx, owner)
	}
	return p.PG.ListMemberDrivesOfWithHeld(ctx, owner)
}

func (p pgOver) ListMembershipsFor(ctx context.Context, userSubjects []string, groups []string, userType string) ([]store.MembershipMatch, error) {
	if o, ok := p.o.(interface {
		ListMembershipsFor(context.Context, []string, []string, string) ([]store.MembershipMatch, error)
	}); ok {
		return o.ListMembershipsFor(ctx, userSubjects, groups, userType)
	}
	return p.PG.ListMembershipsFor(ctx, userSubjects, groups, userType)
}

func (p pgOver) ListNonTerminalRunsBy(ctx context.Context, createdBy string) ([]types.AgentRun, error) {
	if o, ok := p.o.(interface {
		ListNonTerminalRunsBy(context.Context, string) ([]types.AgentRun, error)
	}); ok {
		return o.ListNonTerminalRunsBy(ctx, createdBy)
	}
	return p.PG.ListNonTerminalRunsBy(ctx, createdBy)
}

func (p pgOver) ListRemoteRunners(ctx context.Context) ([]store.RemoteRunnerRow, error) {
	if o, ok := p.o.(interface {
		ListRemoteRunners(context.Context) ([]store.RemoteRunnerRow, error)
	}); ok {
		return o.ListRemoteRunners(ctx)
	}
	return p.PG.ListRemoteRunners(ctx)
}

func (p pgOver) ListRoleMappings(ctx context.Context) ([]types.RoleMapping, error) {
	if o, ok := p.o.(interface {
		ListRoleMappings(context.Context) ([]types.RoleMapping, error)
	}); ok {
		return o.ListRoleMappings(ctx)
	}
	return p.PG.ListRoleMappings(ctx)
}

func (p pgOver) ListRunMCPSandboxes(ctx context.Context, runID uuid.UUID) ([]store.RunMCPSandbox, error) {
	if o, ok := p.o.(interface {
		ListRunMCPSandboxes(context.Context, uuid.UUID) ([]store.RunMCPSandbox, error)
	}); ok {
		return o.ListRunMCPSandboxes(ctx, runID)
	}
	return p.PG.ListRunMCPSandboxes(ctx, runID)
}

func (p pgOver) ListRunnerPoolMembers(ctx context.Context, id uuid.UUID) ([]types.RunnerPoolMember, error) {
	if o, ok := p.o.(interface {
		ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error)
	}); ok {
		return o.ListRunnerPoolMembers(ctx, id)
	}
	return p.PG.ListRunnerPoolMembers(ctx, id)
}

func (p pgOver) ListRunners(ctx context.Context) ([]types.Runner, error) {
	if o, ok := p.o.(interface {
		ListRunners(context.Context) ([]types.Runner, error)
	}); ok {
		return o.ListRunners(ctx)
	}
	return p.PG.ListRunners(ctx)
}

func (p pgOver) ListRunnersByOwner(ctx context.Context, owner string) ([]types.Runner, error) {
	if o, ok := p.o.(interface {
		ListRunnersByOwner(context.Context, string) ([]types.Runner, error)
	}); ok {
		return o.ListRunnersByOwner(ctx, owner)
	}
	return p.PG.ListRunnersByOwner(ctx, owner)
}

func (p pgOver) ListRunsToEndBy(ctx context.Context, createdBy string) ([]types.AgentRun, error) {
	if o, ok := p.o.(interface {
		ListRunsToEndBy(context.Context, string) ([]types.AgentRun, error)
	}); ok {
		return o.ListRunsToEndBy(ctx, createdBy)
	}
	return p.PG.ListRunsToEndBy(ctx, createdBy)
}

func (p pgOver) ListUnitDeciders(ctx context.Context) ([]types.UnitDeciders, error) {
	if o, ok := p.o.(interface {
		ListUnitDeciders(context.Context) ([]types.UnitDeciders, error)
	}); ok {
		return o.ListUnitDeciders(ctx)
	}
	return p.PG.ListUnitDeciders(ctx)
}

func (p pgOver) ListUserDrives(ctx context.Context) ([]types.UserDriveListItem, error) {
	if o, ok := p.o.(interface {
		ListUserDrives(context.Context) ([]types.UserDriveListItem, error)
	}); ok {
		return o.ListUserDrives(ctx)
	}
	return p.PG.ListUserDrives(ctx)
}

func (p pgOver) ListWorkspaces(ctx context.Context) ([]types.Workspace, error) {
	if o, ok := p.o.(interface {
		ListWorkspaces(context.Context) ([]types.Workspace, error)
	}); ok {
		return o.ListWorkspaces(ctx)
	}
	return p.PG.ListWorkspaces(ctx)
}

func (p pgOver) MarkEndedRunUsageNoReading(ctx context.Context, id uuid.UUID, readable []string) (bool, error) {
	if o, ok := p.o.(interface {
		MarkEndedRunUsageNoReading(context.Context, uuid.UUID, []string) (bool, error)
	}); ok {
		return o.MarkEndedRunUsageNoReading(ctx, id, readable)
	}
	return p.PG.MarkEndedRunUsageNoReading(ctx, id, readable)
}

func (p pgOver) MarkPortalIdentityPurged(ctx context.Context, id uuid.UUID, mode store.PortalPurgeMode) (bool, error) {
	if o, ok := p.o.(interface {
		MarkPortalIdentityPurged(context.Context, uuid.UUID, store.PortalPurgeMode) (bool, error)
	}); ok {
		return o.MarkPortalIdentityPurged(ctx, id, mode)
	}
	return p.PG.MarkPortalIdentityPurged(ctx, id, mode)
}

func (p pgOver) MarkRunInputsStaged(ctx context.Context, runID uuid.UUID) error {
	if o, ok := p.o.(interface {
		MarkRunInputsStaged(context.Context, uuid.UUID) error
	}); ok {
		return o.MarkRunInputsStaged(ctx, runID)
	}
	return p.PG.MarkRunInputsStaged(ctx, runID)
}

func (p pgOver) MarkRunUsageNoReading(ctx context.Context, id uuid.UUID, ref string) (bool, error) {
	if o, ok := p.o.(interface {
		MarkRunUsageNoReading(context.Context, uuid.UUID, string) (bool, error)
	}); ok {
		return o.MarkRunUsageNoReading(ctx, id, ref)
	}
	return p.PG.MarkRunUsageNoReading(ctx, id, ref)
}

func (p pgOver) MarkTeardownOwed(ctx context.Context, id uuid.UUID) error {
	if o, ok := p.o.(interface {
		MarkTeardownOwed(context.Context, uuid.UUID) error
	}); ok {
		return o.MarkTeardownOwed(ctx, id)
	}
	return p.PG.MarkTeardownOwed(ctx, id)
}

func (p pgOver) MatchInboundTrust(ctx context.Context, issuer string, audience string, subject string) (types.InboundTrust, error) {
	if o, ok := p.o.(interface {
		MatchInboundTrust(context.Context, string, string, string) (types.InboundTrust, error)
	}); ok {
		return o.MatchInboundTrust(ctx, issuer, audience, subject)
	}
	return p.PG.MatchInboundTrust(ctx, issuer, audience, subject)
}

func (p pgOver) MemberDriveOwnerStarting(ctx context.Context, owner string, leaseFresh time.Duration) (bool, error) {
	if o, ok := p.o.(interface {
		MemberDriveOwnerStarting(context.Context, string, time.Duration) (bool, error)
	}); ok {
		return o.MemberDriveOwnerStarting(ctx, owner, leaseFresh)
	}
	return p.PG.MemberDriveOwnerStarting(ctx, owner, leaseFresh)
}

func (p pgOver) MintAttachTicket(ctx context.Context, token string, t store.AttachTicket, now time.Time, expiresAt time.Time) error {
	if o, ok := p.o.(interface {
		MintAttachTicket(context.Context, string, store.AttachTicket, time.Time, time.Time) error
	}); ok {
		return o.MintAttachTicket(ctx, token, t, now, expiresAt)
	}
	return p.PG.MintAttachTicket(ctx, token, t, now, expiresAt)
}

func (p pgOver) MintDelegatedToken(ctx context.Context, t types.DelegatedToken, raw string, now time.Time) (types.DelegatedToken, error) {
	if o, ok := p.o.(interface {
		MintDelegatedToken(context.Context, types.DelegatedToken, string, time.Time) (types.DelegatedToken, error)
	}); ok {
		return o.MintDelegatedToken(ctx, t, raw, now)
	}
	return p.PG.MintDelegatedToken(ctx, t, raw, now)
}

func (p pgOver) NarrowPrincipalGroups(ctx context.Context, principal string, portal string, groups []string, truncated bool, issuedAt time.Time) error {
	if o, ok := p.o.(interface {
		NarrowPrincipalGroups(context.Context, string, string, []string, bool, time.Time) error
	}); ok {
		return o.NarrowPrincipalGroups(ctx, principal, portal, groups, truncated, issuedAt)
	}
	return p.PG.NarrowPrincipalGroups(ctx, principal, portal, groups, truncated, issuedAt)
}

func (p pgOver) NextRunOutputCapture(ctx context.Context, runID uuid.UUID) (int64, error) {
	if o, ok := p.o.(interface {
		NextRunOutputCapture(context.Context, uuid.UUID) (int64, error)
	}); ok {
		return o.NextRunOutputCapture(ctx, runID)
	}
	return p.PG.NextRunOutputCapture(ctx, runID)
}

func (p pgOver) PendingGroupRemovals(ctx context.Context, issuer string, tenant string, idleFor time.Duration, limit int) ([]store.PendingGroupRemoval, error) {
	if o, ok := p.o.(interface {
		PendingGroupRemovals(context.Context, string, string, time.Duration, int) ([]store.PendingGroupRemoval, error)
	}); ok {
		return o.PendingGroupRemovals(ctx, issuer, tenant, idleFor, limit)
	}
	return p.PG.PendingGroupRemovals(ctx, issuer, tenant, idleFor, limit)
}

func (p pgOver) PendingLeavers(ctx context.Context, issuer string, tenant string, idleFor time.Duration, limit int) ([]store.PendingLeaver, error) {
	if o, ok := p.o.(interface {
		PendingLeavers(context.Context, string, string, time.Duration, int) ([]store.PendingLeaver, error)
	}); ok {
		return o.PendingLeavers(ctx, issuer, tenant, idleFor, limit)
	}
	return p.PG.PendingLeavers(ctx, issuer, tenant, idleFor, limit)
}

func (p pgOver) PersonRunIDs(ctx context.Context, createdBy string) ([]uuid.UUID, []uuid.UUID, error) {
	if o, ok := p.o.(interface {
		PersonRunIDs(context.Context, string) ([]uuid.UUID, []uuid.UUID, error)
	}); ok {
		return o.PersonRunIDs(ctx, createdBy)
	}
	return p.PG.PersonRunIDs(ctx, createdBy)
}

func (p pgOver) PinPortalEvent(ctx context.Context, identity uuid.UUID, kind string, k store.JobKey, id uuid.UUID, at time.Time, payload []byte, bound *time.Time) (store.PinnedEvent, error) {
	if o, ok := p.o.(interface {
		PinPortalEvent(context.Context, uuid.UUID, string, store.JobKey, uuid.UUID, time.Time, []byte, *time.Time) (store.PinnedEvent, error)
	}); ok {
		return o.PinPortalEvent(ctx, identity, kind, k, id, at, payload, bound)
	}
	return p.PG.PinPortalEvent(ctx, identity, kind, k, id, at, payload, bound)
}

func (p pgOver) PromoteRunQueue(ctx context.Context, pass store.PromotePass, admit store.QueueAdmit) ([]store.PromotedRun, []store.QueueHeld, error) {
	if o, ok := p.o.(interface {
		PromoteRunQueue(context.Context, store.PromotePass, store.QueueAdmit) ([]store.PromotedRun, []store.QueueHeld, error)
	}); ok {
		return o.PromoteRunQueue(ctx, pass, admit)
	}
	return p.PG.PromoteRunQueue(ctx, pass, admit)
}

func (p pgOver) PruneOutageWindows(ctx context.Context, olderThan time.Duration) (int, error) {
	if o, ok := p.o.(interface {
		PruneOutageWindows(context.Context, time.Duration) (int, error)
	}); ok {
		return o.PruneOutageWindows(ctx, olderThan)
	}
	return p.PG.PruneOutageWindows(ctx, olderThan)
}

func (p pgOver) PutPrincipalGroups(ctx context.Context, principal string, portal string, email string, groups []string, truncated bool, issuedAt time.Time) error {
	if o, ok := p.o.(interface {
		PutPrincipalGroups(context.Context, string, string, string, []string, bool, time.Time) error
	}); ok {
		return o.PutPrincipalGroups(ctx, principal, portal, email, groups, truncated, issuedAt)
	}
	return p.PG.PutPrincipalGroups(ctx, principal, portal, email, groups, truncated, issuedAt)
}

func (p pgOver) PutRunHarnesses(ctx context.Context, runID uuid.UUID, hs []types.RunHarness) error {
	if o, ok := p.o.(interface {
		PutRunHarnesses(context.Context, uuid.UUID, []types.RunHarness) error
	}); ok {
		return o.PutRunHarnesses(ctx, runID, hs)
	}
	return p.PG.PutRunHarnesses(ctx, runID, hs)
}

func (p pgOver) PutRunnerPoolOrgDefaults(ctx context.Context, d types.RunnerPoolDefaults, by string) (types.RunnerPoolDefaults, types.RunnerPoolDefaults, error) {
	if o, ok := p.o.(interface {
		PutRunnerPoolOrgDefaults(context.Context, types.RunnerPoolDefaults, string) (types.RunnerPoolDefaults, types.RunnerPoolDefaults, error)
	}); ok {
		return o.PutRunnerPoolOrgDefaults(ctx, d, by)
	}
	return p.PG.PutRunnerPoolOrgDefaults(ctx, d, by)
}

func (p pgOver) QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	if o, ok := p.o.(interface {
		QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error)
	}); ok {
		return o.QueryAuditEvents(ctx, runID, limit)
	}
	return p.PG.QueryAuditEvents(ctx, runID, limit)
}

func (p pgOver) QueueOwnerEntries(ctx context.Context, owner string) ([]store.RunQueueEntry, error) {
	if o, ok := p.o.(interface {
		QueueOwnerEntries(context.Context, string) ([]store.RunQueueEntry, error)
	}); ok {
		return o.QueueOwnerEntries(ctx, owner)
	}
	return p.PG.QueueOwnerEntries(ctx, owner)
}

func (p pgOver) QueueRecordingRunOutput(ctx context.Context, runID uuid.UUID, retention time.Duration, retryAfter time.Duration, newRecording bool) error {
	if o, ok := p.o.(interface {
		QueueRecordingRunOutput(context.Context, uuid.UUID, time.Duration, time.Duration, bool) error
	}); ok {
		return o.QueueRecordingRunOutput(ctx, runID, retention, retryAfter, newRecording)
	}
	return p.PG.QueueRecordingRunOutput(ctx, runID, retention, retryAfter, newRecording)
}

func (p pgOver) ReadEgressListsSnapshot(ctx context.Context, fn func(q store.Querier) error) error {
	if o, ok := p.o.(interface {
		ReadEgressListsSnapshot(context.Context, func(q store.Querier) error) error
	}); ok {
		return o.ReadEgressListsSnapshot(ctx, fn)
	}
	return p.PG.ReadEgressListsSnapshot(ctx, fn)
}

func (p pgOver) RecordProxyPauses(ctx context.Context, start store.ProxyStart, pauses bool) (bool, error) {
	if o, ok := p.o.(interface {
		RecordProxyPauses(context.Context, store.ProxyStart, bool) (bool, error)
	}); ok {
		return o.RecordProxyPauses(ctx, start, pauses)
	}
	return p.PG.RecordProxyPauses(ctx, start, pauses)
}

func (p pgOver) RecordRunSchedule(ctx context.Context, r store.RunScheduleRecord) (bool, bool, error) {
	if o, ok := p.o.(interface {
		RecordRunSchedule(context.Context, store.RunScheduleRecord) (bool, bool, error)
	}); ok {
		return o.RecordRunSchedule(ctx, r)
	}
	return p.PG.RecordRunSchedule(ctx, r)
}

func (p pgOver) MoveRecordingSeal(ctx context.Context, q store.Querier, runID uuid.UUID, was *store.RecordingSeal, part int) (store.RecordingSeal, bool, error) {
	if o, ok := p.o.(interface {
		MoveRecordingSeal(context.Context, store.Querier, uuid.UUID, *store.RecordingSeal, int) (store.RecordingSeal, bool, error)
	}); ok {
		return o.MoveRecordingSeal(ctx, q, runID, was, part)
	}
	return p.PG.MoveRecordingSeal(ctx, q, runID, was, part)
}

func (p pgOver) RecordingSeal(ctx context.Context, q store.Querier, runID uuid.UUID) (store.RecordingSeal, bool, error) {
	if o, ok := p.o.(interface {
		RecordingSeal(context.Context, store.Querier, uuid.UUID) (store.RecordingSeal, bool, error)
	}); ok {
		return o.RecordingSeal(ctx, q, runID)
	}
	return p.PG.RecordingSeal(ctx, q, runID)
}

func (p pgOver) RefreshRunOutputClaim(ctx context.Context, runID uuid.UUID) error {
	if o, ok := p.o.(interface {
		RefreshRunOutputClaim(context.Context, uuid.UUID) error
	}); ok {
		return o.RefreshRunOutputClaim(ctx, runID)
	}
	return p.PG.RefreshRunOutputClaim(ctx, runID)
}

func (p pgOver) ReleaseLegacyMacDrives(ctx context.Context, runnerID uuid.UUID) (int64, error) {
	if o, ok := p.o.(interface {
		ReleaseLegacyMacDrives(context.Context, uuid.UUID) (int64, error)
	}); ok {
		return o.ReleaseLegacyMacDrives(ctx, runnerID)
	}
	return p.PG.ReleaseLegacyMacDrives(ctx, runnerID)
}

func (p pgOver) ReleaseServiceImageCheckWork(ctx context.Context, attempt uuid.UUID) error {
	if o, ok := p.o.(interface {
		ReleaseServiceImageCheckWork(context.Context, uuid.UUID) error
	}); ok {
		return o.ReleaseServiceImageCheckWork(ctx, attempt)
	}
	return p.PG.ReleaseServiceImageCheckWork(ctx, attempt)
}

func (p pgOver) RequeuePromotedRun(ctx context.Context, e store.RunQueueEntry, detail string) (bool, error) {
	if o, ok := p.o.(interface {
		RequeuePromotedRun(context.Context, store.RunQueueEntry, string) (bool, error)
	}); ok {
		return o.RequeuePromotedRun(ctx, e, detail)
	}
	return p.PG.RequeuePromotedRun(ctx, e, detail)
}

func (p pgOver) ResumeRunSchedule(ctx context.Context, id uuid.UUID, authority json.RawMessage, authorityAt time.Time, next func(cur store.RunSchedule) time.Time) (store.RunSchedule, bool, error) {
	if o, ok := p.o.(interface {
		ResumeRunSchedule(context.Context, uuid.UUID, json.RawMessage, time.Time, func(cur store.RunSchedule) time.Time) (store.RunSchedule, bool, error)
	}); ok {
		return o.ResumeRunSchedule(ctx, id, authority, authorityAt, next)
	}
	return p.PG.ResumeRunSchedule(ctx, id, authority, authorityAt, next)
}

func (p pgOver) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	if o, ok := p.o.(interface {
		RevokeAPIToken(context.Context, uuid.UUID, string, time.Time) (types.APIToken, error)
	}); ok {
		return o.RevokeAPIToken(ctx, id, principal, now)
	}
	return p.PG.RevokeAPIToken(ctx, id, principal, now)
}

func (p pgOver) RunContainers(ctx context.Context, runID uuid.UUID) ([]types.RunExtraContainer, error) {
	if o, ok := p.o.(interface {
		RunContainers(context.Context, uuid.UUID) ([]types.RunExtraContainer, error)
	}); ok {
		return o.RunContainers(ctx, runID)
	}
	return p.PG.RunContainers(ctx, runID)
}

func (p pgOver) RunInputCount(ctx context.Context, runID uuid.UUID) (int, error) {
	if o, ok := p.o.(interface {
		RunInputCount(context.Context, uuid.UUID) (int, error)
	}); ok {
		return o.RunInputCount(ctx, runID)
	}
	return p.PG.RunInputCount(ctx, runID)
}

func (p pgOver) RunLostCutPending(ctx context.Context, id uuid.UUID) (bool, error) {
	if o, ok := p.o.(interface {
		RunLostCutPending(context.Context, uuid.UUID) (bool, error)
	}); ok {
		return o.RunLostCutPending(ctx, id)
	}
	return p.PG.RunLostCutPending(ctx, id)
}

func (p pgOver) RunModelUsage(ctx context.Context, runID uuid.UUID) (store.ModelUsageSummary, error) {
	if o, ok := p.o.(interface {
		RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error)
	}); ok {
		return o.RunModelUsage(ctx, runID)
	}
	return p.PG.RunModelUsage(ctx, runID)
}

func (p pgOver) RunTasksErased(ctx context.Context, runID uuid.UUID) (bool, error) {
	if o, ok := p.o.(interface {
		RunTasksErased(context.Context, uuid.UUID) (bool, error)
	}); ok {
		return o.RunTasksErased(ctx, runID)
	}
	return p.PG.RunTasksErased(ctx, runID)
}

func (p pgOver) RunTokenLineage(ctx context.Context, id uuid.UUID) (bool, string, string, error) {
	if o, ok := p.o.(interface {
		RunTokenLineage(context.Context, uuid.UUID) (bool, string, string, error)
	}); ok {
		return o.RunTokenLineage(ctx, id)
	}
	return p.PG.RunTokenLineage(ctx, id)
}

func (p pgOver) RunTreeLedger(ctx context.Context, root uuid.UUID) (int64, bool, error) {
	if o, ok := p.o.(interface {
		RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error)
	}); ok {
		return o.RunTreeLedger(ctx, root)
	}
	return p.PG.RunTreeLedger(ctx, root)
}

func (p pgOver) RunUsageAggregates(ctx context.Context) ([]types.RunUsageAggregate, error) {
	if o, ok := p.o.(interface {
		RunUsageAggregates(context.Context) ([]types.RunUsageAggregate, error)
	}); ok {
		return o.RunUsageAggregates(ctx)
	}
	return p.PG.RunUsageAggregates(ctx)
}

func (p pgOver) RunnerPoolSlotCounts(ctx context.Context, poolIDs []uuid.UUID) (map[uuid.UUID]store.PoolCounts, error) {
	if o, ok := p.o.(interface {
		RunnerPoolSlotCounts(context.Context, []uuid.UUID) (map[uuid.UUID]store.PoolCounts, error)
	}); ok {
		return o.RunnerPoolSlotCounts(ctx, poolIDs)
	}
	return p.PG.RunnerPoolSlotCounts(ctx, poolIDs)
}

func (p pgOver) RunnerUsage(ctx context.Context, runners []uuid.UUID, remotes []string, except uuid.UUID) (map[string]types.RunnerTally, error) {
	if o, ok := p.o.(interface {
		RunnerUsage(context.Context, []uuid.UUID, []string, uuid.UUID) (map[string]types.RunnerTally, error)
	}); ok {
		return o.RunnerUsage(ctx, runners, remotes, except)
	}
	return p.PG.RunnerUsage(ctx, runners, remotes, except)
}

func (p pgOver) RunsInsertedAfter(ctx context.Context, identity uuid.UUID, ids []uuid.UUID, at time.Time) (map[uuid.UUID]bool, error) {
	if o, ok := p.o.(interface {
		RunsInsertedAfter(context.Context, uuid.UUID, []uuid.UUID, time.Time) (map[uuid.UUID]bool, error)
	}); ok {
		return o.RunsInsertedAfter(ctx, identity, ids, at)
	}
	return p.PG.RunsInsertedAfter(ctx, identity, ids, at)
}

func (p pgOver) SaveFinalRunOutput(ctx context.Context, a1 store.RunOutput) (bool, error) {
	if o, ok := p.o.(interface {
		SaveFinalRunOutput(context.Context, store.RunOutput) (bool, error)
	}); ok {
		return o.SaveFinalRunOutput(ctx, a1)
	}
	return p.PG.SaveFinalRunOutput(ctx, a1)
}

func (p pgOver) SaveGapRunOutput(ctx context.Context, runID uuid.UUID, source string, mine string, maskScope string, limit int) (store.GapRow, error) {
	if o, ok := p.o.(interface {
		SaveGapRunOutput(context.Context, uuid.UUID, string, string, string, int) (store.GapRow, error)
	}); ok {
		return o.SaveGapRunOutput(ctx, runID, source, mine, maskScope, limit)
	}
	return p.PG.SaveGapRunOutput(ctx, runID, source, mine, maskScope, limit)
}

func (p pgOver) SaveRecordingRunOutput(ctx context.Context, claim store.RecordingOutputClaim, a2 store.RunOutput, retention time.Duration, chunkScope string, limit int) (store.RecordingSaved, error) {
	if o, ok := p.o.(interface {
		SaveRecordingRunOutput(context.Context, store.RecordingOutputClaim, store.RunOutput, time.Duration, string, int) (store.RecordingSaved, error)
	}); ok {
		return o.SaveRecordingRunOutput(ctx, claim, a2, retention, chunkScope, limit)
	}
	return p.PG.SaveRecordingRunOutput(ctx, claim, a2, retention, chunkScope, limit)
}

func (p pgOver) ServiceImageCheckLive(ctx context.Context, c store.ServiceImageCheck, startBy time.Duration) (bool, error) {
	if o, ok := p.o.(interface {
		ServiceImageCheckLive(context.Context, store.ServiceImageCheck, time.Duration) (bool, error)
	}); ok {
		return o.ServiceImageCheckLive(ctx, c, startBy)
	}
	return p.PG.ServiceImageCheckLive(ctx, c, startBy)
}

func (p pgOver) SetKeptMachineDeleteIntent(ctx context.Context, runID uuid.UUID, by string, killer string) (store.KeptMachineDeletion, error) {
	if o, ok := p.o.(interface {
		SetKeptMachineDeleteIntent(context.Context, uuid.UUID, string, string) (store.KeptMachineDeletion, error)
	}); ok {
		return o.SetKeptMachineDeleteIntent(ctx, runID, by, killer)
	}
	return p.PG.SetKeptMachineDeleteIntent(ctx, runID, by, killer)
}

func (p pgOver) SetRunProxyPauses(ctx context.Context, id uuid.UUID, pauses bool) error {
	if o, ok := p.o.(interface {
		SetRunProxyPauses(context.Context, uuid.UUID, bool) error
	}); ok {
		return o.SetRunProxyPauses(ctx, id, pauses)
	}
	return p.PG.SetRunProxyPauses(ctx, id, pauses)
}

func (p pgOver) SetWorkloadRun(ctx context.Context, id uuid.UUID, claim uuid.UUID, generation int64, runID uuid.UUID) (*uuid.UUID, error) {
	if o, ok := p.o.(interface {
		SetWorkloadRun(context.Context, uuid.UUID, uuid.UUID, int64, uuid.UUID) (*uuid.UUID, error)
	}); ok {
		return o.SetWorkloadRun(ctx, id, claim, generation, runID)
	}
	return p.PG.SetWorkloadRun(ctx, id, claim, generation, runID)
}

func (p pgOver) StalePromotedRuns(ctx context.Context, staleAfter time.Duration) ([]types.AgentRun, error) {
	if o, ok := p.o.(interface {
		StalePromotedRuns(context.Context, time.Duration) ([]types.AgentRun, error)
	}); ok {
		return o.StalePromotedRuns(ctx, staleAfter)
	}
	return p.PG.StalePromotedRuns(ctx, staleAfter)
}

func (p pgOver) StartGroupRemoval(ctx context.Context, groupID uuid.UUID, identityID uuid.UUID) error {
	if o, ok := p.o.(interface {
		StartGroupRemoval(context.Context, uuid.UUID, uuid.UUID) error
	}); ok {
		return o.StartGroupRemoval(ctx, groupID, identityID)
	}
	return p.PG.StartGroupRemoval(ctx, groupID, identityID)
}

func (p pgOver) SuspendIdentity(ctx context.Context, a1 store.SuspendPlan) (store.SuspendResult, error) {
	if o, ok := p.o.(interface {
		SuspendIdentity(context.Context, store.SuspendPlan) (store.SuspendResult, error)
	}); ok {
		return o.SuspendIdentity(ctx, a1)
	}
	return p.PG.SuspendIdentity(ctx, a1)
}

func (p pgOver) UnitScope(ctx context.Context, unit uuid.UUID, users []string, groups []string, strict bool) (bool, error) {
	if o, ok := p.o.(interface {
		UnitScope(context.Context, uuid.UUID, []string, []string, bool) (bool, error)
	}); ok {
		return o.UnitScope(ctx, unit, users, groups, strict)
	}
	return p.PG.UnitScope(ctx, unit, users, groups, strict)
}

func (p pgOver) UntaggedClientSessions(ctx context.Context) ([]types.ClientSession, error) {
	if o, ok := p.o.(interface {
		UntaggedClientSessions(context.Context) ([]types.ClientSession, error)
	}); ok {
		return o.UntaggedClientSessions(ctx)
	}
	return p.PG.UntaggedClientSessions(ctx)
}

func (p pgOver) UpdateRunStateIf(ctx context.Context, id uuid.UUID, fromState types.RunState, toState types.RunState) (bool, error) {
	if o, ok := p.o.(interface {
		UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error)
	}); ok {
		return o.UpdateRunStateIf(ctx, id, fromState, toState)
	}
	return p.PG.UpdateRunStateIf(ctx, id, fromState, toState)
}

func (p pgOver) WorkloadHoldsRun(ctx context.Context, owner string, name string, runID uuid.UUID) (bool, bool, error) {
	if o, ok := p.o.(interface {
		WorkloadHoldsRun(context.Context, string, string, uuid.UUID) (bool, bool, error)
	}); ok {
		return o.WorkloadHoldsRun(ctx, owner, name, runID)
	}
	return p.PG.WorkloadHoldsRun(ctx, owner, name, runID)
}

func (p pgOver) WriteGovernance(ctx context.Context, fn func(q store.Querier) error) error {
	if o, ok := p.o.(interface {
		WriteGovernance(context.Context, func(q store.Querier) error) error
	}); ok {
		return o.WriteGovernance(ctx, fn)
	}
	return p.PG.WriteGovernance(ctx, fn)
}
