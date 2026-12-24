// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

// coverage_test.go pins the SDK's DOCUMENTED route-family coverage (the package
// doc's "# Coverage" list) to real methods, so the doc can never again overclaim
// what the SDK exposes (the old doc said it "mirrors the REST API surface
// exactly" while covering ~5 of ~15 families). Each family below lists every
// method the package doc claims for it; removing, renaming, or adding one
// fails this test, forcing the doc and the method set to stay in lockstep in
// BOTH directions — doc->method (every listed method must exist) and
// method->doc (every exported method must be listed by exactly one family),
// the second of which is what would have caught the sources family (five
// shipped methods) shipping with no Coverage entry at all.

import (
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// Compile-time surface guard: every type an exported method returns or accepts
// must be nameable through client.*, or the SDK is documented-but-unusable from
// outside the module (Go forbids importing internal/types). This file is
// package client_test, so each name below must resolve from OUTSIDE — dropping
// an alias in types.go fails the BUILD here. Reflect cannot replace this: `=`
// aliases are type-identical, so PkgPath reports internal/types either way.
var (
	_ []client.Workspace
	_ client.WorkspaceKind
	_ client.WorkspaceStatus
	_ client.WorkspaceAttachment
	_ client.WorkspaceLLMCred
	_ client.BaseImageEntry
	_ client.SiteConfig
	_ []client.EgressRedirect
	_ client.ModelProviders
	_ client.ModelProvidersRead
	_ client.ModelProvider
	_ client.ModelProviderKind
	_ client.ProviderAuth
	_ client.BedrockSettings
	_ client.ProviderHarness
	_ client.ApprovalScope
	_ client.DecisionOpts
	_ client.TakeoverResult
	_ []client.SSHPublicKey
	_ client.PersonList
	_ client.PersonSummary
	_ client.RunFiles
	_ client.RunOutput
	_ client.RunSignIn
	_ client.ProviderSignIn
	_ client.ProviderSignInAccount
	_ client.RunPolicyView
	_ []client.Device
	_ []client.RunnerView
	_ client.RunnerDrain
	_ client.RunnerDrainRequest
	_ client.RunnerSettings
	_ []client.RunnerRegistrationToken
	_ client.DeviceEnrolmentToken
	_ client.DrivesDocument
	_ client.UserDrive
	_ []client.UserDriveListItem
	_ []client.UserDriveGrant
	_ client.DriveBackend
	_ client.HomeTemplate
	_ client.DriveReclaim
	_ client.CapabilitySubjectType
	_ client.Restriction
	_ client.PersonalWalls
	_ client.PersonalWallsSpec
	_ client.PresetsDocument
	_ client.Preset
	_ client.PresetRequest
	_ client.TemplateList
	_ client.TemplateSummary
	_ client.Template
	_ client.TemplateSaveRequest
	_ client.TemplateImportRequest
	_ client.TemplateImportResult
	_ client.TemplateDiagnostic
	_ client.TemplateDocument
	_ client.TemplateIntent
	_ client.TemplateCopyRequest
	_ client.TemplateGroupAdmins
	_ client.TemplateScope
	_ client.TemplateGroupAdmin
	_ client.ComponentConfigSchema
	_ client.ComponentConfigValues
	_ client.GovernanceDocument
	_ client.GovernanceUnit
	_ client.GovernanceMembership
	_ client.GovernanceLimits
	_ client.AutonomyRubric
	_ client.AutonomyLevel
	_ []client.Invitation
	_ client.InvitationState
	_ []client.ServiceIdentity
	_ client.ServiceIdentityState
	_ []client.APIToken
	_ client.TokenDisposition
	_ client.TokenMoved
	_ client.TokenMove
	_ client.CreateInvitationRequest
	_ client.ClaimInvitationRequest
	_ client.CreateServiceIdentityRequest
	_ client.UpdateServiceIdentityRequest
	_ client.AddServiceIdentitySponsorRequest
	_ client.MintServiceTokenRequest
	_ client.CreateAPITokenRequest
	_ client.MoveTokenRequest
)

// routeFamilies lists EVERY exported *client.Client method under the family
// the package doc's "# Coverage" block claims it under — the full partition,
// not one representative each, so the two checks below can assert real
// parity in both directions.
func routeFamilies() map[string][]string {
	return map[string][]string{
		"runs":        {"CreateRun", "CreateRunWith", "Preflight", "GetRun", "ListGrants", "ListGrantsPage", "KillRun", "PauseRun", "ResumeRun", "ResumeRunResult", "EditRunEgress", "ExecRun", "SynthesizeProfile", "GetRecording", "RunFiles", "RunEvents", "RunOutput", "RunOutputStream", "RunSignIn", "GetRunPolicy", "GetRunSyncRules", "GetRunDetail", "GetRunAllowedModels", "GetRunWallPreset", "GetRunAgentConfigLoad", "RunContainment", "RecordRunNode", "OpenMacWindow", "GetMacWindow", "OpenLocalWindow", "GetRunMachine", "RequestSupport", "SupportStatus", "AcceptSupport", "DeclineSupport", "EndSupport"},
		"runs.list":   {"ListRuns", "ListRunsPage"},
		"run-inputs":  {"UploadRunInput", "DeleteRunInput"},
		"approvals":   {"ListApprovals", "ListApprovalsPage", "ListApprovalsDecidable", "Approve", "Deny", "TakeOverApproval", "HandBackApproval", "DeclineTakeover", "CloseStaleApproval"},
		"policies":    {"CreatePolicy", "GetPolicy", "GetPolicyDocument", "GetDefaultPolicy", "ListPolicies", "ListPoliciesPage", "UpdatePolicy", "DeletePolicy"},
		"workspaces":  {"CreateWorkspace", "GetWorkspace", "ListWorkspaces", "ListWorkspacesPage", "UpdateWorkspace", "DeleteWorkspace", "ScanWorkspace", "RecordWorkspaceTask", "GetWorkspaceBuild", "BuildWorkspace", "SetWorkspaceOwningUnit", "SetWorkspaceOwningUnitStrict"},
		"sources":     {"ListSources", "CreateSource", "GetSource", "ScanSource", "DeleteSource"},
		"audit":       {"AuditEvents", "AuditEventsPage", "RecentAuditEvents", "ExportAuditPartition", "AuditRetention", "DropAuditPartition", "AuditReceipt", "AuditCheckpoints", "AuditReceiptKeys"},
		"secrets":     {"ListSecrets", "ListSecretsPage", "ListSecretsScoped", "ListSecretsScopedPage", "SetSecret", "DeleteSecret", "ListMySecrets", "ListMySecretsPage", "SetMySecret", "DeleteMySecret", "ListSharedSecrets", "ListSharedSecretsPage", "ListSharedSecretItems", "SetSharedSecret", "SetSharedSecretUntil", "DeleteSharedSecret"},
		"site-config": {"GetSiteConfig", "PutSiteConfig", "PutSiteConfigResult", "PutSiteConfigClearing"},
		"drives":      {"GetDrives", "ApplyDrives", "ApplyDrivesResult", "ListMemberDrives", "DeleteMemberDrive", "CreateMyDrive", "DeleteMyDrive", "DeleteMyDriveResult"},
		"templates":   {"ListTemplates", "GetTemplate", "SaveTemplate", "DeleteTemplate", "CopyTemplate", "ImportTemplate", "CheckTemplatePolicy", "ListTemplateGroupAdmins", "GrantTemplateGroupAdmin", "RevokeTemplateGroupAdmin"},
		"machines":    {"ListMyMachines", "DeleteMyMachine", "ListKeptMachines", "DeleteKeptMachine"},
		"walls":       {"GetMyWalls", "PutMyWalls", "ClearMyWalls"},
		"wall-preset": {"ListWallPresets", "GetWallPreset", "SaveWallPreset", "DeleteWallPreset"},
		"presets":     {"ListPresets", "GetPreset", "PutPreset", "DeletePreset", "ApplyPresets"},
		"governance": {"GetGovernance", "ApplyGovernance", "ApplyGovernanceResult", "PlanGovernance",
			"MoveGovernanceMembership", "PromoteGovernanceMembership", "GrantUnitAdmin", "RevokeUnitAdmin", "PutUnitDeciders", "CheckGovernance", "GovernanceDryRun", "SetEnvelope", "ClearEnvelope",
			"GetGovernanceUnder", "PlanGovernanceUnder", "ApplyGovernanceResultUnder", "UnitModelUsage"},
		"gov.changes":     {"ListGovernanceChanges", "ListGovernanceChangesPage", "GetGovernanceChange", "ApproveGovernanceChange", "RejectGovernanceChange", "NoteGovernanceChange", "GetGovernanceChangeImpact", "ApproveGovernanceChangeWithReason", "TakeBackGovernanceApproval"},
		"approval-counts": {"GetApprovalCounts", "PutApprovalCounts"},
		"gov.requests":    {"ListGovernanceRequests", "RequestElevation", "RequestImage", "ApproveGovernanceRequest", "RejectGovernanceRequest"},
		"setup":           {"SetupStatus"},
		"post-quantum":    {"PostQuantumPosture"},
		"identity":        {"Me"},
		"health":          {"Healthz"},
		"sessions":        {"RevokeSessions", "RevokeSessionsOnly"},
		"ssh-keys":        {"ListSSHKeys", "ListSSHKeysPage", "AddSSHKey", "DeleteSSHKey"},
		"people":          {"ListPeople", "ErasePerson", "RevokePersonAPITokens"},
		"invitations":     {"CreateInvitation", "ListInvitations", "ListPersonInvitations", "ListPersonInvitationsPage", "ListMyInvitations", "RevokeInvitation", "ClaimInvitation"},
		"service-ids":     {"CreateServiceIdentity", "ListServiceIdentities", "ListServiceIdentitiesPage", "ListServiceIdentitiesSponsoredBy", "GetServiceIdentity", "UpdateServiceIdentity", "RetireServiceIdentity", "AddServiceIdentitySponsor", "RemoveServiceIdentitySponsor", "ListMyServiceIdentities", "MintServiceToken", "ListServiceTokens", "ListServiceTokensPage", "RevokeServiceToken", "MoveToken", "CreateAPIToken", "RevokeAPIToken"},
		"workloads":       {"ApplyWorkload", "PreviewWorkload", "ListWorkloads", "ListWorkloadsPage", "GetWorkload", "WorkloadHistory", "WorkloadHistoryPage", "DeleteWorkload", "RestartWorkload", "PinWorkloadPolicy", "UnpinWorkloadPolicy", "CreateWorkloadBinding", "ListWorkloadBindings", "ListWorkloadBindingsPage", "DeleteWorkloadBinding"},
		"components":      {"MyComponents", "SaveMyComponent", "UpdateMyComponent", "DeleteMyComponent", "ListComponents", "PutComponent", "DeleteComponent", "SetComponentOwningUnit", "StartComponentSignIn", "ComponentSignIn", "ChooseComponentSignIn"},
		"runners":         {"MintRunnerToken", "RegisterRunner", "ClaimRunner", "ListRunners", "ListRunnersPage", "GetRunner", "ListMyRunners", "ListMyRunnersPage", "GetMyRunner", "SetMyRunnerLimits", "ListRunnerTokens", "ListRunnerTokensPage", "RevokeMyRunner", "RevokeRunnerToken", "GetRunnerSettings", "SetRunnersEnabled", "MintOrgRunnerToken", "ClaimOrgRunner", "SetRunnerTrust", "SetRunnerLabels", "DrainRunner", "UndrainRunner"},
		"runner-pools":    {"ListRunnerPools", "ListRunnerPoolsPage", "ListRunnerPoolsAfter", "ListRunnerPoolsFor", "ListMyRunnerPools", "GetRunnerPool", "CreateRunnerPool", "UpdateRunnerPool", "DeleteRunnerPool", "CreateMyRunnerPool", "UpdateMyRunnerPool", "DeleteMyRunnerPool", "OwnRunnerPool", "AddMyRunnerToPool", "RemoveMyRunnerFromPool", "AddRunnerPoolRunner", "RemoveRunnerPoolRunner", "GetOrgRunnerPoolDefaults", "SetOrgRunnerPoolDefaults", "GetMyRunnerPoolDefaults", "SetMyRunnerPoolDefaults", "ClearMyRunnerPoolDefaults", "AddRunnerPoolRemoteRunner", "RemoveRunnerPoolRemoteRunner", "AddMyPoolRemoteRunner", "RemoveMyPoolRemoteRunner", "ListRunnerPoolMembers", "GetRunnerPoolUsePolicy", "SetRunnerPoolUsePolicy", "ClearRunnerPoolUsePolicy"},
		"remote-runners":  {"ListRemoteRunners", "GetRemoteRunner", "UpdateRemoteRunner", "SetRemoteRunnerPeoplePolicy", "ClearRemoteRunnerPeoplePolicy", "ListMyRemoteRunners"},
		"devices":         {"MintDeviceEnrolmentToken", "ListDeviceEnrolmentTokens", "RevokeDeviceEnrolmentToken", "ListDevices", "RevokeDevice"},
		"model-providers": {"GetModelProviders", "StartProviderSignIn", "ProviderSignIn", "ChooseProviderSignIn"},
		"assistant":       {"AssistantTools", "AssistantCall"},
	}
}

// TestClientCoversRouteFamilies is the doc->method direction: every method the
// package doc claims for a family must actually exist on *client.Client.
func TestClientCoversRouteFamilies(t *testing.T) {
	ct := reflect.TypeOf(&client.Client{})
	for family, methods := range routeFamilies() {
		for _, method := range methods {
			if _, ok := ct.MethodByName(method); !ok {
				t.Errorf("route family %q: *client.Client has no method %s — the package "+
					"doc claims this family is covered; add the method or drop the claim so "+
					"the doc stays honest", family, method)
			}
		}
	}
}

// TestRouteFamiliesCoverEveryMethod is the reverse, method->doc direction:
// every EXPORTED *client.Client method must be claimed by exactly one family
// above — an addition (like the sources family) that lands with no Coverage
// entry fails here instead of silently underclaiming the doc.
func TestRouteFamiliesCoverEveryMethod(t *testing.T) {
	ct := reflect.TypeOf(&client.Client{})
	seenIn := map[string]string{} // method -> the family that already claimed it
	for family, methods := range routeFamilies() {
		for _, method := range methods {
			if other, dup := seenIn[method]; dup {
				t.Errorf("method %s is listed under both %q and %q — a family list must partition the methods, not overlap", method, other, family)
				continue
			}
			seenIn[method] = family
		}
	}
	for i := 0; i < ct.NumMethod(); i++ {
		name := ct.Method(i).Name
		if _, ok := seenIn[name]; !ok {
			t.Errorf("*client.Client.%s is exported but claimed by no route family — add it to the "+
				"appropriate family in routeFamilies() and to the package doc's \"# Coverage\" block", name)
		}
	}
}
