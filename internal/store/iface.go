// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Store is the abstract persistence seam the control plane talks to. The
// default Postgres implementation is PG (query bodies in store.go); a future
// pure-Go SQLite backend satisfies this same interface unchanged.
//
// Out of scope on purpose: transactional surfaces (broker mint FOR UPDATE,
// identity revocation) need a real transaction and stay on the pool directly.
//
// SECURITY: several method groups below are deliberately part of this
// interface, not a type-asserted optional seam, because they run on a
// request-path authz decision — a test double that doesn't implement them
// would be a compile error instead of a silent fail-open degrade. Each such
// group is marked SECURITY below with its specific failure mode.
type Store interface {
	// AgentRun.
	CreateRun(ctx context.Context, r types.AgentRun) (types.AgentRun, error)
	GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error)
	ListRuns(ctx context.Context) ([]types.AgentRun, error)
	// CountActiveRunsBy counts one creator's non-terminal runs — the governance quota's read
	// (GovernanceLimits.MaxConcurrentRuns). Called only when an assigned profile sets a cap.
	CountActiveRunsBy(ctx context.Context, createdBy string) (int, error)
	UpdateRunStateIf(ctx context.Context, id uuid.UUID, fromState, toState types.RunState) (bool, error)
	UpdateRunStateIfIdle(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, notAfter time.Time) (bool, error)
	SetSandboxRef(ctx context.Context, id uuid.UUID, ref string) error
	SetRunImage(ctx context.Context, id uuid.UUID, image string) error
	SetRunImageArches(ctx context.Context, id uuid.UUID, arches []string) error
	SetRunImageAdmission(ctx context.Context, id uuid.UUID, v *types.ImageAdmissionVerdict) error
	SetRunDiskMiB(ctx context.Context, id uuid.UUID, mib int) error
	// SetRunAgentExecID records the started agent's exec id; ErrNotFound for a run that has ended.
	SetRunAgentExecID(ctx context.Context, id uuid.UUID, execID string) error
	TouchRun(ctx context.Context, id uuid.UUID) error
	// SetRunFailureHint scoped-writes ONLY failure_hint, the one-line reason a run FAILED. Best-effort
	// at every call site; ErrNotFound when no row matched.
	SetRunFailureHint(ctx context.Context, id uuid.UUID, hint string) error
	// SetRunStatusDetail scoped-writes ONLY status_detail, what a STARTING run is waiting on or the
	// control plane's own `image: Building` line. It does not bump updated_at.
	SetRunStatusDetail(ctx context.Context, id uuid.UUID, detail string) error
	// SetRunSizing scoped-writes ONLY the dispatch-time sizing columns; the record is not activity.
	SetRunSizing(ctx context.Context, id uuid.UUID, z RunSizing) error
	// KillRunAtLifetimeIf is the lifetime kill's compare-and-set: RUNNING to KILLED with status_detail
	// written in the same statement, only while the reason still holds at now. False with a nil error
	// is a no-op for the caller.
	KillRunAtLifetimeIf(ctx context.Context, id uuid.UUID, reason types.RunEndReason, detail string, now time.Time) (bool, error)
	// RunAgentStopped reports whether a kept run's agent stop was persisted (agent_stopped_at is set).
	RunAgentStopped(ctx context.Context, id uuid.UUID) (bool, error)
	// RunCapacity reads the fleet's configured reservations from the non-terminal rows in one query.
	RunCapacity(ctx context.Context, o RunCapacityOpts) (RunCapacity, error)
	// The run-watcher lease is NOT here on purpose — see RunWatcherLeaser
	// (store_watcher.go), which follows Pager's type-assert seam.

	// RunPolicy.
	CreatePolicy(ctx context.Context, p types.RunPolicy) (types.RunPolicy, error)
	GetPolicy(ctx context.Context, id uuid.UUID) (types.RunPolicy, error)
	ListPolicies(ctx context.Context) ([]types.RunPolicy, error)
	// UpdatePolicy writes only while updated_at equals seen, the updated_at the caller read
	// (ErrPolicyStale otherwise), so a save from an older copy cannot undo a later one.
	UpdatePolicy(ctx context.Context, id uuid.UUID, seen time.Time, name string, spec types.RunPolicySpec) (types.RunPolicy, error)
	DeletePolicy(ctx context.Context, id uuid.UUID) error

	// Workspace.
	CreateWorkspace(ctx context.Context, ws types.Workspace) (types.Workspace, error)
	GetWorkspace(ctx context.Context, id uuid.UUID) (types.Workspace, error)
	ListWorkspaces(ctx context.Context) ([]types.Workspace, error)
	// UpdateWorkspace writes the full column set, CARRYING ws.EgressEditedAt rather than stamping
	// it, or ReconcileWorkspaceEgressDecisions could re-widen a list the operator just cleared.
	// stampEgressEdit lets the ONE caller that clears the list say so, stamped by the DATABASE like
	// every other writer of that column.
	UpdateWorkspace(ctx context.Context, id uuid.UUID, ws types.Workspace, stampEgressEdit bool) (types.Workspace, error)
	// SetWorkspaceApprovedEgress replaces the approved-egress list and stamps EgressEditedAt: the
	// documented undo for an `always` decision, stopping the boot heal from re-adding a removed host.
	SetWorkspaceApprovedEgress(ctx context.Context, id uuid.UUID, domains []string) (types.Workspace, error)
	// AddWorkspaceEgressDecision records one `always`-scoped decision: on allow, host moves into
	// approved_egress (capped, deduped) and out of denied_egress; on deny the mirror. ErrConflict
	// (not ErrNotFound) when the cap refuses the write. Does NOT stamp EgressEditedAt — a decision
	// isn't an operator override of itself.
	AddWorkspaceEgressDecision(ctx context.Context, id uuid.UUID, host string, allow bool, maxApprovedEgress int) (types.Workspace, error)
	// SetWorkspaceDeniedEgress mirrors SetWorkspaceApprovedEgress for denied-egress: pass the FULL
	// desired list, replacing rather than merging.
	SetWorkspaceDeniedEgress(ctx context.Context, id uuid.UUID, domains []string) (types.Workspace, error)
	SetWorkspaceLLMCred(ctx context.Context, id uuid.UUID, cred *types.WorkspaceLLMCred) (types.Workspace, error)
	// SetWorkspaceOwner replaces ONLY owned_by (offboarding: reassign a departed member's workspace
	// to the operator via owner ""). Scoped and separate from UpdateWorkspace so no ordinary edit
	// can move ownership or race a concurrent async scan.
	SetWorkspaceOwner(ctx context.Context, id uuid.UUID, owner string) (types.Workspace, error)
	// SetWorkspaceOwningUnit replaces ONLY owning_unit_id (nil unpins): the pin's one writer, scoped
	// as SetWorkspaceOwner is, so UpdateWorkspace can never move it. ErrNotFound for an unknown workspace or unit.
	SetWorkspaceOwningUnit(ctx context.Context, id uuid.UUID, unit *uuid.UUID) (types.Workspace, error)
	SetWorkspaceRequirements(ctx context.Context, id uuid.UUID, reqs map[string]types.WorkspaceRequirement) (types.Workspace, error)
	SetWorkspaceRecordResult(ctx context.Context, id uuid.UUID, taskKey string, result json.RawMessage, onlyIfStatus string, onlyIfRunID uuid.UUID) (types.Workspace, bool, error)
	ClaimWorkspaceActiveRun(ctx context.Context, id, runID uuid.UUID, expected *uuid.UUID) (types.Workspace, bool, error)
	ClearWorkspaceActiveRun(ctx context.Context, id, runID uuid.UUID) (bool, error)
	// SetWorkspaceBuiltImage writes image_ref, built_profile_hash and the build record by one compare-and-swap
	// on observedRef and owner, the workspace as the build read it; applied=false means another build moved
	// image_ref first, or the workspace changed owner.
	SetWorkspaceBuiltImage(ctx context.Context, id uuid.UUID, owner, observedRef, imageRef, builtHash string, rec *types.ImageBuild) (applied bool, err error)
	// SetWorkspaceImportState advances the scan pipeline. FENCED: applies only while the import-step
	// slot still holds expectedActive; applied=false means the caller must re-read, not retry blindly.
	SetWorkspaceImportState(ctx context.Context, id uuid.UUID, status types.WorkspaceStatus, activeRunID *uuid.UUID, expectedActive *uuid.UUID) (types.Workspace, bool, error)
	// MergeWorkspaceRequirements ADDS overlay rows atomically (jsonb ||), safe against concurrent
	// edits the full-replace SetWorkspaceRequirements would race. ErrConflict at the key cap.
	MergeWorkspaceRequirements(ctx context.Context, id uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, error)
	// DeleteWorkspace deletes the workspace if check accepts the row as read FOR UPDATE inside the delete's own
	// transaction, so a change that commits after the caller's read is judged, never missed. check's error comes
	// back with the row it judged, and nothing is deleted. check must not use the store. A nil check refuses
	// (ErrWorkspaceDeleteUnchecked). Returns the deleted row (unhydrated); ErrNotFound for an unknown id.
	DeleteWorkspace(ctx context.Context, id uuid.UUID, check func(cur types.Workspace) error) (types.Workspace, error)

	// Source library (tier 1) — a repo/dir configured once, attached to many workspaces. Upsert
	// dedupes on (kind, locator, ref).
	UpsertSource(ctx context.Context, src types.Source) (types.Source, error)
	GetSource(ctx context.Context, id uuid.UUID) (types.Source, error)
	GetSourcesByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.Source, error)
	ListSources(ctx context.Context) ([]types.Source, error)
	UpdateSourceConfig(ctx context.Context, id uuid.UUID, name string, reqs map[string]types.WorkspaceRequirement) (types.Source, error)
	WorkspacesAttaching(ctx context.Context, id uuid.UUID) ([]string, error)
	DeleteSource(ctx context.Context, id uuid.UUID, detach bool) ([]string, error)
	ClaimSourceActiveRun(ctx context.Context, id, runID uuid.UUID) error
	ClearSourceActiveRun(ctx context.Context, id, runID uuid.UUID) error
	SetSourceScanResult(ctx context.Context, id uuid.UUID, profile []byte, status types.WorkspaceStatus, runID uuid.UUID, seed map[string]types.WorkspaceRequirement) (types.Source, error)
	SetSourceScanResultUnfenced(ctx context.Context, id uuid.UUID, profile []byte, status types.WorkspaceStatus, seed map[string]types.WorkspaceRequirement) (types.Source, error)

	// Base-image catalog (tier 2). Upsert dedupes on (kind, image, steps); "recommended" is
	// structurally excluded (CHECK) — it is a per-workspace derived build, never a catalog row.
	UpsertBaseImage(ctx context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error)
	// UpdateBaseImageName renames a catalog row — the operator-editable counterpart to
	// UpdateSourceConfig above, deliberately NOT folded into UpsertBaseImage's identity-hit dedupe.
	UpdateBaseImageName(ctx context.Context, id uuid.UUID, name string) (types.BaseImageEntry, error)
	ListBaseImages(ctx context.Context) ([]types.BaseImageEntry, error)
	GetBaseImage(ctx context.Context, id uuid.UUID) (types.BaseImageEntry, error)
	GetBaseImageByRef(ctx context.Context, kind, image string) (types.BaseImageEntry, error)
	// ClaimImageCheck and FinishImageCheck are a prewrapped row's fenced check writes (store_sources.go).
	ClaimImageCheck(ctx context.Context, id, attempt uuid.UUID) (types.BaseImageEntry, error)
	FinishImageCheck(ctx context.Context, id uuid.UUID, image string, attempt uuid.UUID, status, reason string, arches []string) (types.BaseImageEntry, error)
	LiveImageCheckAttempts(ctx context.Context) (map[uuid.UUID]bool, error)
	WorkspacesUsingBaseImage(ctx context.Context, id uuid.UUID) ([]string, error)
	DeleteBaseImage(ctx context.Context, id uuid.UUID, detach bool) ([]string, error)

	// CredentialGrant.
	CreateGrant(ctx context.Context, g types.CredentialGrant) (types.CredentialGrant, error)
	ListGrantsByRun(ctx context.Context, runID uuid.UUID) ([]types.CredentialGrant, error)

	// ApprovalRequest.
	CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error)
	GetApproval(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error)
	ListApprovals(ctx context.Context, stateFilter types.ApprovalState) ([]types.ApprovalRequest, error)
	// DecideApproval transitions state from PENDING to decision.State; returns
	// ErrAlreadyDecided if the approval is not PENDING. See types.ApprovalDecision.
	DecideApproval(ctx context.Context, id uuid.UUID, decision types.ApprovalDecision) (types.ApprovalRequest, error)

	// AuditEvent.
	QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error)
	QueryRecentAuditEvents(ctx context.Context, limit int) ([]types.AuditEvent, error)
	// LatestOrganisationAuditEvent is the newest row of action written by this organisation itself as
	// actorType/actor, never a row a device forwarded (audit_latest_organisation.go).
	LatestOrganisationAuditEvent(ctx context.Context, action string, actorType types.ActorType, actor string) (types.AuditEvent, error)

	// SiteConfig.
	GetSiteConfig(ctx context.Context) (types.SiteConfig, error)
	PutSiteConfig(ctx context.Context, cfg types.SiteConfig) (types.SiteConfig, error)

	// Sandbox ref -> substrate routing (the orchestrator's RefStore seam; see
	// store_sandbox_ref.go). GetRef reports a missing row as found=false, nil.
	PutRef(ctx context.Context, ref, substrateName string) error
	GetRef(ctx context.Context, ref string) (substrateName string, found bool, err error)
	DeleteRef(ctx context.Context, ref string) error

	// Short-lived cross-process handoff row (see store_ephemeral.go): single-use WS attach tickets.
	// Consume-once, and the consumer is a single DELETE ... RETURNING, so two racing redemptions —
	// on one control plane or two — can only have one win.
	MintAttachTicket(ctx context.Context, token string, t AttachTicket, now, expiresAt time.Time) error
	ConsumeAttachTicket(ctx context.Context, token string, now time.Time) (AttachTicket, bool, error)

	// SSH gateway key registry (migration 0033, self-service via /api/v1/me/ssh-keys). AddSSHKey
	// returns ErrConflict on a taken fingerprint (the PK; one key maps to one owner). DeleteSSHKey is
	// scoped to principal (someone else's key is ErrNotFound, no existence leak). GetSSHKeyByFingerprint
	// is the gateway's unscoped auth-time lookup. RefreshSSHKeyRoles re-stamps role+role_checked_at
	// (migration 0046) from the OIDC OnLogin hook, bounding the admin-override stamp's staleness.
	AddSSHKey(ctx context.Context, k types.SSHPublicKey) (types.SSHPublicKey, error)
	ListSSHKeysByPrincipal(ctx context.Context, principal string) ([]types.SSHPublicKey, error)
	GetSSHKeyByFingerprint(ctx context.Context, fingerprint string) (types.SSHPublicKey, error)
	DeleteSSHKey(ctx context.Context, fingerprint, principal string) error
	// DeleteSSHKeys removes one principal's keys, or all keys when principal is empty.
	DeleteSSHKeys(ctx context.Context, principal string) (int, error)
	RefreshSSHKeyRoles(ctx context.Context, principal, role string, checkedAt time.Time) error
	// RefreshAPITokenIdentity re-stamps role, user type and the group snapshot (plus its completeness
	// bit) on every unrevoked api_tokens row a principal holds, from the same OnLogin hook as
	// RefreshSSHKeyRoles — neither credential had a way to learn about a demotion or group change.
	RefreshAPITokenIdentity(ctx context.Context, principal, role, userType string, groups []string, truncated bool) error

	// Per-user API tokens (migration 0045). SECURITY: GetAPITokenByRaw is the
	// third auth branch on every authenticated route.
	//
	// CreateAPIToken/GetAPITokenByRaw hash the plaintext token internally — the raw value never
	// reaches SQL. GetAPITokenByRaw returns ErrNotFound for unknown, mismatched, revoked AND expired
	// tokens alike, so it's not an existence oracle. RevokeAPIToken is principal-scoped when non-empty
	// (self-service; someone else's id is ErrNotFound) and revokes ANY token when empty (admin).
	// TouchAPIToken is best effort — its error must never fail a request.
	CreateAPIToken(ctx context.Context, t types.APIToken, raw string) (types.APIToken, error)
	GetAPITokenByRaw(ctx context.Context, raw string) (types.APIToken, error)
	TouchAPIToken(ctx context.Context, id uuid.UUID, now time.Time) error
	ListAPITokensByPrincipal(ctx context.Context, principal string) ([]types.APIToken, error)
	ListAPITokens(ctx context.Context) ([]types.APIToken, error)
	RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error)

	// Capability grants and the per-kind enforcement switch (migration 0042).
	// SECURITY: the resolver runs on the request path; the fail mode is a
	// fail-open authz gate hiding in an untyped test double.
	UpsertCapabilityGrant(ctx context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error)
	DeleteCapabilityGrant(ctx context.Context, id uuid.UUID) (types.CapabilityGrant, error)
	ListCapabilityGrants(ctx context.Context) ([]types.CapabilityGrant, error)
	// ListGroupDenyGrants returns the group-subject DENY rows of one kind, the only rows the
	// unresolvable-group-deny refusal can match — separate from ListCapabilityGrants so that
	// request-path check doesn't cost scale with table size.
	ListGroupDenyGrants(ctx context.Context, capability string) ([]types.CapabilityGrant, error)
	// ListCapabilityGrantsFor returns the grants that could apply to one caller: `all` rows plus
	// `user` rows naming any of users (sub AND email) plus `group` rows naming any of groups plus
	// `user_type` rows naming userType. Not filtered by capability — see the implementation.
	ListCapabilityGrantsFor(ctx context.Context, users, groups []string, userType string) ([]types.CapabilityGrant, error)
	// GetCapabilityEnforcement returns the sparse per-kind switch map; an absent key means NOT
	// enforced, the zero-config back-compat default.
	GetCapabilityEnforcement(ctx context.Context) (map[string]bool, error)
	// PutCapabilityEnforcement replaces the WHOLE map (a capability the caller omits loses its row)
	// and returns the stored result.
	PutCapabilityEnforcement(ctx context.Context, enabled map[string]bool) (map[string]bool, error)
	// ListCapabilityRestrictions returns the restricted values ("Available to: Only...", migration
	// 0081) as kind -> set of values; an absent value is not restricted. Never nil.
	ListCapabilityRestrictions(ctx context.Context) (map[string]map[string]bool, error)
	// SetCapabilityRestriction turns one value's restriction on or off (idempotent either way).
	SetCapabilityRestriction(ctx context.Context, capability, value string, restricted bool, by string) error

	// Console-managed role mappings (migration 0051): the store half of internal/auth/oidc's
	// RoleMappingSource, read once per login and merged with the chart's WARDYN_OIDC_ROLE_MAP.
	// SECURITY: on the OIDC login path; the fail mode is silently falling back
	// to env-only, WIDENING who derives admin under WARDYN_OIDC_DEFAULT_ROLE=admin.
	//
	// UpsertRoleMapping keys on the natural UNIQUE (value): re-adding an already-mapped value flips
	// its role in place, returning the EXISTING row's id on a conflict (never the candidate's).
	UpsertRoleMapping(ctx context.Context, m types.RoleMapping) (types.RoleMapping, error)
	DeleteRoleMapping(ctx context.Context, id uuid.UUID) error
	// ListRoleMappings returns every row, oldest first — the console's People
	// screen and the OIDC login-time merge's whole data need.
	ListRoleMappings(ctx context.Context) ([]types.RoleMapping, error)

	// User types (migration 0071_user_types). CreateUserType and
	// UpdateUserType return ErrConflict on a taken id or name; DeleteUserType
	// returns ErrConflict while the type is built in or still named by a
	// subject row (UserTypeReferences counts those).
	ListUserTypes(ctx context.Context) ([]types.UserType, error)
	GetUserType(ctx context.Context, id string) (types.UserType, error)
	CreateUserType(ctx context.Context, t types.UserType) (types.UserType, error)
	UpdateUserType(ctx context.Context, t types.UserType) (types.UserType, error)
	// UpdateUserTypeMetadata is UpdateUserType without the priority column.
	UpdateUserTypeMetadata(ctx context.Context, t types.UserType) (types.UserType, error)
	UserTypeReferences(ctx context.Context, id string) (int, error)
	// UserTypeTokenStamps counts the live API and delegated tokens stamped with the type.
	UserTypeTokenStamps(ctx context.Context, id string) (int, error)
	DeleteUserType(ctx context.Context, id string) error

	// Launch presets (migration 0087, store_launch_presets.go). PutLaunchPreset
	// is an upsert by name that moves the version only when the row changes.
	ListLaunchPresets(ctx context.Context) ([]types.LaunchPreset, error)
	GetLaunchPreset(ctx context.Context, name string) (types.LaunchPreset, error)
	PutLaunchPreset(ctx context.Context, p types.LaunchPreset) (types.LaunchPreset, PresetWrite, error)
	DeleteLaunchPreset(ctx context.Context, name string) (types.LaunchPreset, error)

	// Governance profiles and their subject assignments (migration 0052): the assignable ceiling
	// that replaces Config.DefaultPolicy for a principal an admin has named.
	// SECURITY: on the run-creation request path; the fail mode is falling
	// back to the deployment-wide ceiling, past the floor an admin set.
	//
	// UpsertGovernanceUnit keys on the PRIMARY KEY (a fresh id inserts, an existing one updates
	// in place, rename included) and returns ErrConflict when UNIQUE(name) rejects the write.
	// DeleteGovernanceUnit returns ErrConflict when the profile is still ASSIGNED — the ON DELETE
	// RESTRICT, so deleting a profile can never silently widen its members.
	UpsertGovernanceUnit(ctx context.Context, p types.GovernanceUnit) (types.GovernanceUnit, error)
	// WriteGovernanceUnit is the graph-aware write: one transaction under the profile-graph
	// lock, where build decides the stored row from every profile as that transaction reads them
	// (migration 0125: a profile may be composed on another). DeleteGovernanceUnit also
	// returns *ErrProfileHasChildren when another profile composes on the row.
	WriteGovernanceUnit(ctx context.Context, id uuid.UUID, build GovernanceUnitBuild) (types.GovernanceUnit, error)
	DeleteGovernanceUnit(ctx context.Context, id uuid.UUID) error
	// ListGovernanceUnits and GetGovernanceUnitChain return RAW rows: a composed row
	// carries no authority of its own. Only internal/api/governance_compose.go calls them for
	// authority (a source guard fails any other caller); GetGovernanceUnitChain is one
	// statement, leaf first, bounded at MaxUnitDepthCap rows, and ErrNotFound when the leaf is gone.
	ListGovernanceUnits(ctx context.Context) ([]types.GovernanceUnit, error)
	GetGovernanceUnitChain(ctx context.Context, id uuid.UUID) ([]types.GovernanceUnit, error)
	// UpsertGovernanceMembership keys on the natural UNIQUE (unit_id, subject_type,
	// subject): a subject holds one row per unit, and re-posting one updates it,
	// returning the EXISTING row's id on a conflict. ErrNotFound when unit_id names no
	// unit (the FK rejects it).
	UpsertGovernanceMembership(ctx context.Context, a types.GovernanceMembership) (types.GovernanceMembership, error)
	DeleteGovernanceMembership(ctx context.Context, id uuid.UUID) (types.GovernanceMembership, error)
	ListGovernanceMemberships(ctx context.Context) ([]types.GovernanceMembership, error)
	// Governance changes (migration 0126): a governance write held for a second human. Part of
	// this interface, not an optional seam, because a store without them would let a covered write
	// through unreviewed. See governance_changes.go for each one's contract.
	ProposeGovernanceChange(ctx context.Context, ch types.GovernanceChange, ttl time.Duration) (types.GovernanceChange, []ExpiredGovernanceChange, error)
	ListGovernanceChanges(ctx context.Context, state string) ([]types.GovernanceChange, error)
	GetGovernanceChange(ctx context.Context, id uuid.UUID) (types.GovernanceChange, error)
	DecideGovernanceChange(ctx context.Context, id uuid.UUID, d GovernanceDecision, fn GovernanceDecideFunc) (types.GovernanceChange, error)
	SetGovernanceChangeNote(ctx context.Context, id uuid.UUID, note types.ChangeNote) (types.GovernanceChange, error)
	// DryRunGovernance runs fn on a transaction that is always rolled back.
	DryRunGovernance(ctx context.Context, fn func(q Querier) error) error
	// ListMembershipsFor returns EVERY membership matching a caller, each joined to its unit, in
	// precedence order — user > group > user_type > all, sub over email within the user tier, then
	// priority DESC, unit name ASC, subject ASC — one read whose ORDER BY is the whole precedence
	// rule. Empty means no membership matched (the Default unit). userSubjects must arrive in the
	// caller's own precedence order since the query matches by POSITION.
	//
	// Each row carries its subject type, load-bearing not informational: on a
	// stale/truncated group snapshot the caller must tell a user-tier row
	// (sound) from an all-tier one (not), indistinguishable from the
	// unit alone. HasGroupTierMemberships below is that separate read.
	ListMembershipsFor(ctx context.Context, userSubjects, groups []string, userType string) ([]MembershipMatch, error)
	// CountOwnWallsUnits counts the units with walls of their own (kind unit, mode own_walls);
	// MaxUnitDepth is the deepest unit path's depth and names, top first (see MaxUnitDepthQ).
	CountOwnWallsUnits(ctx context.Context) (int, error)
	MaxUnitDepth(ctx context.Context) (int, []string, error)
	// HasGroupTierMemberships gates the stale/truncated group-snapshot refusal:
	// with no group-tier row there is nothing an unknown group could have
	// matched, so a nil or truncated snapshot must fall through rather than
	// refuse (see the implementation).
	HasGroupTierMemberships(ctx context.Context) (bool, error)

	// User drives and their subject grants (migration 0054): admin-registered per-user storage a
	// member may mount into a run, and the rows allocating one to a user, group, or everyone.
	// SECURITY: same reason as the governance resolver above.
	//
	// UpsertUserDrive keys on the PRIMARY KEY (fresh id inserts, existing updates in place, rename
	// included) and returns ErrConflict when UNIQUE(name) rejects the write. DeleteUserDrive returns
	// ErrConflict while the drive is still ALLOCATED (ON DELETE RESTRICT).
	//
	// refuseIfAllocated is a PRECONDITION: the write applies only while no
	// allocation's storage object would move (ErrDriveAllocated otherwise) —
	// the API's re-home guard re-asserts, inside the writing statement, the
	// read decision that permitted the write. Under WithUserDriveSeenAt the
	// write also needs the row to be the one the caller read (ErrDriveStale),
	// and under WithUserDriveSeenGrants the allocations to be as many as the
	// caller counted (ErrDriveAllocated).
	UpsertUserDrive(ctx context.Context, d types.UserDrive, refuseIfAllocated bool) (types.UserDrive, error)
	GetUserDrive(ctx context.Context, id uuid.UUID) (types.UserDrive, error)
	DeleteUserDrive(ctx context.Context, id uuid.UUID) error
	// ListUserDrives returns every drive by name WITH its grant count — what makes the console's
	// delete affordance honest, since a drive with grants answers 409.
	ListUserDrives(ctx context.Context) ([]types.UserDriveListItem, error)
	// UpsertUserDriveGrant keys on the natural UNIQUE (subject_type, subject, drive_id): writing a
	// subject's grant on a drive again updates that row, returning the EXISTING row's id on a
	// conflict; another drive is another row. ErrNotFound when
	// drive_id names no drive (FK). ErrConflict when ANOTHER subject already holds this drive with
	// the same home_override — a directory name is one person's, and on a managed drive an override
	// is the last way left to point two people at one object Wardyn creates.
	//
	// homeOverrideStated is the REQUEST's tri-state, not the row's: false means the caller never
	// mentioned home_override, and an update that never mentioned it must not CLEAR one (see the
	// guard in PG's statement) — that same ErrConflict, distinguished from the uniqueness one purely
	// by this argument (a stated override disables the re-home guard; an unstated one is empty).
	UpsertUserDriveGrant(ctx context.Context, g types.UserDriveGrant, homeOverrideStated bool) (types.UserDriveGrant, error)
	// DeleteUserDriveGrant RETURNS the row it removed (ErrNotFound when none
	// matched): the delete's own audit row has to name the subject that was
	// de-allocated, and by then it is gone.
	DeleteUserDriveGrant(ctx context.Context, id uuid.UUID) (types.UserDriveGrant, error)
	ListUserDriveGrants(ctx context.Context) ([]types.UserDriveGrant, error)
	// ResolveUserDrive mirrors ListMembershipsFor's precedence and
	// stale-snapshot reasoning. DISABLED grants stay IN the query: one that
	// wins its tier comes back Enabled false, rendered PAUSED rather than
	// falling through (a pause must never widen a member onto an unchosen
	// drive). Returns the winning GRANT beside the drive since every override
	// lives on the binding row. ErrNotFound means "no drive".
	ResolveUserDrive(ctx context.Context, userSubjects, groups []string, userType string) (
		*types.UserDrive, *types.UserDriveGrant, types.CapabilitySubjectType, error)
	// HasGroupTierDriveGrants gates the stale/truncated group-snapshot refusal:
	// with no group-tier row there is nothing an unknown group could have
	// matched, so a nil or truncated snapshot must fall through rather than
	// refuse (see the implementation).
	HasGroupTierDriveGrants(ctx context.Context) (bool, error)

	// Ping proves the store is actually reachable, not just constructed — the
	// /readyz readiness probe's one call. A live TCP connect with no working
	// query would otherwise read as healthy forever.
	Ping(ctx context.Context) error
}

// PG is the Postgres-backed Store: its methods (defined in store.go) hold the
// query bodies directly, so there is exactly one implementation of each query.
type PG struct {
	Pool *pgxpool.Pool

	// Now is THE APP CLOCK, letting a test run one that disagrees with the
	// database's. Nil means time.Now. Every stamp this store writes belongs on
	// the DATABASE's clock; the app clock only measures an ELAPSED TIME (a
	// difference of two readings, carrying no skew) measured after a successful DB-clock read. See db.CaptureAppClock.
	Now func() time.Time

	// DBNow, when set (tests only), is what DatabaseNow answers in place of the database's clock: an api
	// test that moves its own clock to reach a run's end moves the decisions with it, and one that returns an
	// error stands for a read that failed. Nil reads Postgres.
	DBNow func() (time.Time, error)

	// SIEM, when set, receives the audit rows this store writes in its own transaction (the retention
	// policy change, the partition drop, the reauth resolve), which no recorder chain sees. Nil sends them
	// nowhere.
	SIEM audit.Sink

	// ModelUsageOff (WARDYN_MODEL_USAGE=off) makes a runner's replay acknowledge a model usage row and
	// store nothing. Counting is on by default.
	ModelUsageOff bool
}

// now reads the app clock. BOTH readings that make an age must come from here.
func (s PG) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// NewPG returns a PG Store over pool.
func NewPG(pool *pgxpool.Pool) PG { return PG{Pool: pool} }

// Compile-time assertion: PG satisfies Store.
var _ Store = PG{}

// ComponentStore persists custom components (migration 0136_components) and the snapshot of the
// ones a run launched with (migration 0137_run_components); bodies in store_components.go.
// Optional like RunLayoutStore, so the doubles that implement Store need not grow: callers
// type-assert. A caller that finds it absent must REFUSE a request that names a component,
// never drop the component and carry on.
//
// Owner "" is the organisation's rows; any other owner is one person's principal. Every read and
// write of a component is scoped to an owner, so another person's row answers exactly as an absent one.
type ComponentStore interface {
	// CreateComponent inserts c at version 1 under the id the CALLER chose, and never replaces a
	// row: ErrConflict when the id exists or the owner already has a component of that name. The
	// caller choosing the id is what lets it record who may use an org component before the row
	// exists, so no reader can find the row first. Timestamps are the database's.
	CreateComponent(ctx context.Context, c types.Component) (types.Component, error)
	// UpdateComponent replaces the name and definition of the row with c's id AND owner and moves
	// its version by one. ErrNotFound when that owner has no such row; ErrConflict on a name the
	// owner already uses. With expected not 0 it writes only while the row is at that version, the
	// one the caller read: ErrComponentStale otherwise, a row gone since included.
	UpdateComponent(ctx context.Context, c types.Component, expected int) (types.Component, error)
	// DeleteComponent removes owner's row and returns it, or ErrNotFound. Snapshots of it on
	// runs already launched are kept.
	DeleteComponent(ctx context.Context, id uuid.UUID, owner string) (types.Component, error)
	GetComponent(ctx context.Context, id uuid.UUID, owner string) (types.Component, error)
	// ListComponents returns owner's rows by name.
	ListComponents(ctx context.Context, owner string) ([]types.Component, error)
	// ListComponentsByIDs returns the rows among ids that are the organisation's or owner's own.
	// An id it does not return is absent or another person's; the two are not told apart.
	ListComponentsByIDs(ctx context.Context, owner string, ids []uuid.UUID) ([]types.Component, error)
	CountComponents(ctx context.Context, owner string) (int, error)
	// PutRunComponents writes run runID's snapshot, once, in one transaction; each row's position
	// in comps is its ordinal, and its RunID, Ordinal and Erased fields are not read. ErrNotFound
	// when the run does not exist; ErrConflict when it already has a snapshot, which is never
	// replaced — its rows are the run's authorization record. An empty comps is refused: a run
	// launched without components writes no snapshot, so the caller does not call this.
	PutRunComponents(ctx context.Context, runID uuid.UUID, comps []types.RunComponent) error
	// ListRunComponents returns a run's snapshot in request order, erased rows included (Erased,
	// with only SelfDefined left beside the key); empty for a run launched without components.
	// It is what revive re-checks: an org row (SelfDefined false) needs its ComponentID's grant,
	// any SelfDefined row the custom-component feature.
	ListRunComponents(ctx context.Context, runID uuid.UUID) ([]types.RunComponent, error)
	// DeleteComponentsByOwner and EraseRunComponentsByOwner are a person's erasure. The first
	// deletes the components they saved. The second clears the descriptive content of the
	// snapshot rows of what they defined, across every run, and KEEPS each row as that run's
	// authorization tombstone. Each returns how many rows it changed and refuses owner "" — the
	// organisation's rows are no person's.
	DeleteComponentsByOwner(ctx context.Context, owner string) (int, error)
	EraseRunComponentsByOwner(ctx context.Context, owner string) (int, error)
	// EraseRunComponentsOfRun clears, on run runID only, what EraseRunComponentsByOwner clears:
	// a create that finds a saved component gone after its snapshot write leaves no content
	// behind. It returns how many rows it changed and refuses owner "".
	EraseRunComponentsOfRun(ctx context.Context, runID uuid.UUID, owner string) (int, error)
}

// Compile-time assertion: PG satisfies ComponentStore.
var _ ComponentStore = PG{}

// RunHarnessStore persists the harnesses a run was launched with and the model
// provider each was granted (migration run_harnesses). The rows are the run's
// authorisation tombstone; they hold configuration ids only, so erasure never
// clears them.
type RunHarnessStore interface {
	// PutRunHarnesses writes run runID's rows, once, in one transaction; each row's position in
	// hs is its ordinal. ErrNotFound when the run does not exist; ErrConflict when the run
	// already has rows, a harness repeats, or more than one row starts. An empty hs is refused: a
	// run launched without harnesses writes nothing, so the caller does not call this.
	PutRunHarnesses(ctx context.Context, runID uuid.UUID, hs []types.RunHarness) error
	// ListRunHarnesses returns a run's rows in request order; empty for a run launched without
	// any.
	ListRunHarnesses(ctx context.Context, runID uuid.UUID) ([]types.RunHarness, error)
}

// Compile-time assertion: PG satisfies RunHarnessStore.
var _ RunHarnessStore = PG{}

// MemberDriveStore persists member drives: a person's own user_drives row,
// owned by its owner_subject, with no grant rows. Bodies in member_drives.go.
// Optional like RunnerStore: callers type-assert.
type MemberDriveStore interface {
	// CreateMemberDrive inserts d for d.OwnerSubject (non-empty) unless the owner
	// already holds limit rows: ErrMemberDriveLimit, or ErrMemberDriveNameTaken
	// when the owner has a drive whose name folds to the same slug.
	CreateMemberDrive(ctx context.Context, d types.UserDrive, limit int) (types.UserDrive, error)
	// ListMemberDrivesOf returns owner's drives, tombstoned ones included.
	ListMemberDrivesOf(ctx context.Context, owner string) ([]types.UserDrive, error)
	// GetMemberDriveOf returns drive id only if owner owns it, else ErrNotFound.
	GetMemberDriveOf(ctx context.Context, owner string, id uuid.UUID) (types.UserDrive, error)
	// GetMemberDrive returns member drive id whoever owns it (the admin route), or ErrNotFound.
	GetMemberDrive(ctx context.Context, id uuid.UUID) (types.UserDrive, error)
	// BeginMemberDriveDelete tombstones owner's drive and returns the tombstone:
	// ErrNotFound when not owned, ErrMemberDriveBusy while another delete holds it.
	BeginMemberDriveDelete(ctx context.Context, owner string, id uuid.UUID) (types.UserDrive, time.Time, error)
	// BeginMemberDriveDeleteAdmin is BeginMemberDriveDelete for any owner's drive.
	BeginMemberDriveDeleteAdmin(ctx context.Context, id uuid.UUID) (types.UserDrive, time.Time, error)
	// MemberDriveOwnerStarting reports whether owner has a run in STARTING, or one with no sandbox
	// recorded whose dispatcher's watcher lease is younger than leaseFresh.
	MemberDriveOwnerStarting(ctx context.Context, owner string, leaseFresh time.Duration) (bool, error)
	// BeginMemberDriveTakeover is the Mac sweep's own claim: only a mark older than a minute, never an unmarked row.
	BeginMemberDriveTakeover(ctx context.Context, id uuid.UUID) (types.UserDrive, time.Time, error)
	// IssueMemberDriveDelete makes the claim (started, n) outstanding before the physical call and returns the
	// count it is now under; ErrNotFound when the pair no longer matches, and then no call is made.
	IssueMemberDriveDelete(ctx context.Context, id uuid.UUID, started time.Time, n int) (int, error)
	// ClearMemberDriveClaim gives up a claim nothing was issued under.
	ClearMemberDriveClaim(ctx context.Context, id uuid.UUID, started time.Time, n int) error
	// ClearMemberDriveIssued gives up a claim after a refusal that touched nothing, only when the claim was over
	// an even count and issued is its own issue.
	ClearMemberDriveIssued(ctx context.Context, id uuid.UUID, started time.Time, claimN, issued int) error
	// FinishMemberDriveDelete removes the row only while it carries the claim (started, n).
	FinishMemberDriveDelete(ctx context.Context, id uuid.UUID, started time.Time, n int) error
	// ListMemberDrives returns one page of every person's drives and the total.
	ListMemberDrives(ctx context.Context, p Page) ([]types.UserDrive, int, error)
}

// Compile-time assertion: PG satisfies MemberDriveStore.
var _ MemberDriveStore = PG{}

// KeptMachineStore persists kept machines (kept_machines.go) and lists the pools that hold a runner,
// the read a kept machine's own-Mac check uses. Optional: callers type-assert it and refuse a kept
// machine when it is absent.
type KeptMachineStore interface {
	// ListRunnerPoolsWithMember returns every pool, of any scope and state, that holds runnerID.
	ListRunnerPoolsWithMember(ctx context.Context, runnerID uuid.UUID) ([]types.RunnerPool, error)
	// CreateKeptMachine inserts m (creating, for run m.RunID) unless its owner keeps limit rows:
	// ErrKeptMachineLimit, or ErrKeptMachineNameTaken.
	CreateKeptMachine(ctx context.Context, m types.KeptMachine, limit int) (types.KeptMachine, error)
	// GetKeptMachine returns machine id whoever owns it (the admin routes), or ErrNotFound.
	GetKeptMachine(ctx context.Context, id uuid.UUID) (types.KeptMachine, error)
	// FindKeptMachineOf returns owner's machine whose id or name is ref, else ErrNotFound.
	FindKeptMachineOf(ctx context.Context, owner, ref string) (types.KeptMachine, error)
	// GetKeptMachineByRun returns the machine run runID has or last had, or ErrNotFound.
	GetKeptMachineByRun(ctx context.Context, runID uuid.UUID) (types.KeptMachine, error)
	// ListKeptMachinesOf returns owner's machines, tombstoned ones included.
	ListKeptMachinesOf(ctx context.Context, owner string) ([]types.KeptMachine, error)
	// ListKeptMachines returns one page of every person's machines that f matches, and the total.
	ListKeptMachines(ctx context.Context, f KeptMachineFilter, p Page) ([]types.KeptMachine, int, error)
	// BeginKeptMachineUse gives owner's machine to runID in one owner-bound compare-and-swap.
	BeginKeptMachineUse(ctx context.Context, id uuid.UUID, owner string, runID uuid.UUID) (types.KeptMachine, error)
	// RecordKeptMachineStop keeps the machine the reporting run holds; ErrNotFound when it does not.
	RecordKeptMachineStop(ctx context.Context, st KeptMachineStop) (types.KeptMachine, error)
	// DropUnstartedKeptMachine removes a creating machine of a run that never started.
	DropUnstartedKeptMachine(ctx context.Context, id, runID uuid.UUID) error
	// BeginKeptMachineDelete tombstones owner's kept machine (an empty owner means any owner).
	BeginKeptMachineDelete(ctx context.Context, owner string, id uuid.UUID, by string) (KeptMachineDeletion, error)
	// RepairKeptMachineExpiry sets a kept machine's deadline to the Mac's own for the stop of run runID, only
	// while the machine is kept with no delete started or intended and that run is the one that last held it.
	// ErrNotFound when it is not, or the deadline already is the Mac's.
	RepairKeptMachineExpiry(ctx context.Context, id, runID uuid.UUID, expiresAt time.Time) error
	// DeferKeptMachineExpiry moves a kept machine's deadline forward to expiresAt, only while no delete is
	// started or intended and the deadline is earlier. ErrNotFound otherwise.
	DeferKeptMachineExpiry(ctx context.Context, id uuid.UUID, expiresAt time.Time) error
	// AbortKeptMachineDelete puts a machine back to kept while it carries started (never a kill's).
	AbortKeptMachineDelete(ctx context.Context, id uuid.UUID, started time.Time) error
	// FinishKeptMachineDelete removes the row only while it carries started.
	FinishKeptMachineDelete(ctx context.Context, id uuid.UUID, started time.Time) error
	// ListKeptMachineDeletes returns every tombstoned machine, for the reconnect and the sweep.
	ListKeptMachineDeletes(ctx context.Context) ([]KeptMachineDeletion, error)
	// ListExpiredKeptMachines returns the kept machines past expiry with no delete started or intended.
	ListExpiredKeptMachines(ctx context.Context) ([]types.KeptMachine, error)
	// KillRunMarkingKeptMachine claims a kill and, in the same transaction, writes its delete intent.
	KillRunMarkingKeptMachine(ctx context.Context, runID uuid.UUID, fromState types.RunState, by, killer, exempt string) (bool, KeptMachineDeletion, error)
	// SetKeptMachineDeleteIntent records, before a kill's claim, that the kill deletes runID's machine.
	SetKeptMachineDeleteIntent(ctx context.Context, runID uuid.UUID, by, killer string) (KeptMachineDeletion, error)
	// ClearKeptMachineDeleteIntent drops the intent set at at when its kill did not happen.
	ClearKeptMachineDeleteIntent(ctx context.Context, id uuid.UUID, at time.Time) error
	// ListKeptMachineDeleteIntents returns the intents no delete has started from, for reconcile.
	ListKeptMachineDeleteIntents(ctx context.Context) ([]KeptMachineDeletion, error)
	// BeginKeptMachineDeleteForKill tombstones the machine from its intent set at at.
	BeginKeptMachineDeleteForKill(ctx context.Context, id uuid.UUID, at time.Time) (KeptMachineDeletion, error)
	// CloseKeptMachinesOfRunner removes a revoked runner's machine rows and returns them.
	CloseKeptMachinesOfRunner(ctx context.Context, runnerID uuid.UUID) ([]types.KeptMachine, error)
}

// Compile-time assertion: PG satisfies KeptMachineStore.
var _ KeptMachineStore = PG{}

// TemplateStore persists run templates (migration 0165_run_templates); bodies in
// store_run_templates.go. Optional like ComponentStore: callers type-assert, and a
// caller that finds it absent answers 501 templates_unavailable rather than
// pretending to store anything.
//
// The store does not authorise: the API checks types.TemplateAuthorize first. What
// the store holds for it is what must sit in the write's own transaction: a group
// write's grant re-read (TemplateGrantCheck, FOR SHARE), the audience limit counted
// under a named lock, and the revision compare-and-set.
type TemplateStore interface {
	// ListTemplatesVisible returns the current revision of every organisation
	// template, of person's own, and of the groups' templates, by name then id.
	// page cuts the result in the store after that visibility test; the zero
	// Page reads every row (internal callers only).
	ListTemplatesVisible(ctx context.Context, person string, groups []string, page Page) ([]types.RunTemplate, error)
	// GetTemplate returns the current revision; ErrNotFound when absent.
	GetTemplate(ctx context.Context, id uuid.UUID) (types.RunTemplate, error)
	// GetTemplateRevision returns one saved revision, with that revision's own
	// saver and time as UpdatedBy and UpdatedAt; ErrNotFound when the template or
	// that revision is absent.
	GetTemplateRevision(ctx context.Context, id uuid.UUID, revision int) (types.RunTemplate, error)
	// CreateTemplate inserts t at revision 1 under the id the caller chose.
	// *TemplateLimitError when the audience is full, ErrTemplateNameTaken on a
	// name the audience already uses, ErrTemplateGrantGone when grant finds no row.
	CreateTemplate(ctx context.Context, t types.RunTemplate, grant *TemplateGrantCheck) (types.RunTemplate, error)
	// UpdateTemplate saves t's name, description and document as the next
	// revision when the row is at expected; *TemplateRevisionConflictError (and
	// nothing written) otherwise. ErrNotFound, ErrTemplateNameTaken and
	// ErrTemplateGrantGone as for create.
	UpdateTemplate(ctx context.Context, t types.RunTemplate, expected int, grant *TemplateGrantCheck) (types.RunTemplate, error)
	// DeleteTemplate removes the template and every revision, and returns the
	// row it removed (without a document).
	DeleteTemplate(ctx context.Context, id uuid.UUID, grant *TemplateGrantCheck) (types.RunTemplate, error)
	// The group-management grants. Put stores the grant as given, which the
	// caller has made canonical, and a non-empty Label as the group's label.
	ListTemplateGroupAdmins(ctx context.Context) ([]types.TemplateGroupAdmin, error)
	PutTemplateGroupAdmin(ctx context.Context, g types.TemplateGroupAdmin) (types.TemplateGroupAdmin, error)
	DeleteTemplateGroupAdmin(ctx context.Context, group, person string) (bool, error)
	// TemplateGroupAdminGroups lists the groups any of persons holds a grant on.
	TemplateGroupAdminGroups(ctx context.Context, persons []string) ([]string, error)
	// TemplateGroupLabels returns the labels of those of groups that have one.
	TemplateGroupLabels(ctx context.Context, groups []string) (map[string]string, error)
	// EraseRunSetupsOf is the run_setups erasure scope: person's own templates
	// (with their revisions), wall presets and grants go, and their name is
	// blanked wherever it is the author of a shared template, a revision, a
	// shared wall preset or a grant.
	EraseRunSetupsOf(ctx context.Context, person string) (RunSetupsErased, error)
}

// Compile-time assertion: PG satisfies TemplateStore.
var _ TemplateStore = PG{}

// WallPresetStore persists wall presets (migration 0248_wall_presets); bodies in
// store_wall_presets.go. Optional: a caller that finds it absent answers 501
// wall_presets_unavailable. A preset borrows the run templates' authority, so a
// store that keeps presets keeps templates too.
//
// The store does not authorise: the API checks types.TemplateAuthorize on the
// preset's Owner() first. What the store holds is what must sit in the write's
// own transaction, as for templates: a group write's template group-admin grant
// re-read (TemplateGrantCheck), the audience limit (TemplateLimit, counted under
// a named lock), the case-insensitive name per audience (ErrTemplateNameTaken),
// and the version compare-and-set (*TemplateRevisionConflictError, whose
// Current is the version).
type WallPresetStore interface {
	TemplateStore
	// ListWallPresetsVisible returns every organisation preset, person's own,
	// and the groups' presets, by name.
	ListWallPresetsVisible(ctx context.Context, person string, groups []string) ([]types.WallPreset, error)
	// GetWallPreset returns one preset; ErrNotFound when absent.
	GetWallPreset(ctx context.Context, id uuid.UUID) (types.WallPreset, error)
	// CreateWallPreset inserts p at version 1 under the uuid the caller chose,
	// with p.UpdatedBy as its writer.
	CreateWallPreset(ctx context.Context, p types.WallPreset, grant *TemplateGrantCheck) (types.WallPreset, error)
	// UpdateWallPreset saves p's name, description and spec as the next version
	// when the row is at expected; the scope and owner never change.
	UpdateWallPreset(ctx context.Context, p types.WallPreset, expected int, grant *TemplateGrantCheck) (types.WallPreset, error)
	// DeleteWallPreset removes the preset and returns the row it removed.
	DeleteWallPreset(ctx context.Context, id uuid.UUID, grant *TemplateGrantCheck) (types.WallPreset, error)
}

// Compile-time assertion: PG satisfies WallPresetStore.
var _ WallPresetStore = PG{}
