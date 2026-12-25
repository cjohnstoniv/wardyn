// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// ungovernedCallerCensus is every production function in internal/api that asks runUngoverned,
// isOperator or isSecurityOperator, the predicates that let a caller skip governance, with how many
// times it asks and where the Wardyn boundary binds what it admits:
//   - R: the last step of resolveRunPolicyFacts (boundaryRunStep), over the ceiling boundaryCeiling met;
//   - S: a step run's policy (Record Mode's boundaryRecordPolicy);
//   - D: dispatch (dispatchAdmitted's floor check);
//   - V: revive (reviveBelowBoundaryFloor);
//   - A: approvals (boundaryAdmitApproval, after the member gate);
//   - E: end changes (boundaryEndPlan, the create end cap and the run-limit sweep);
//   - authz-only: a route tier, reach, list scope or display that admits no run policy.
//
// Keyed by (file, enclosing function), never by line. A new call fails until it is classified here.
var ungovernedCallerCensus = map[string]struct {
	calls int
	via   string
}{
	"apitokens.go:roleSnapshotDrops":                           {4, "authz-only: a token's stamped tier, not a run"},
	"approvals_decision_scope.go:authorizeUserDecision":        {1, "A: the member decision gate; the boundary hook runs after it for every decider"},
	"approvals_decision_scope.go:resolveAlwaysTarget":          {1, "A: an always-scope approval's target; the boundary hook bounds the host"},
	"approvals_decidable_by.go:decidableCandidates":            {1, "authz-only: which pending approvals a security admin lists; mayDecide narrows every row"},
	"approvals_decidable_by.go:decidablePages":                 {1, "authz-only: the paged list's scope; a security admin's query is unscoped, mayDecide narrows every row"},
	"approvals_decidable_by.go:listDecidableByMe":              {1, "authz-only: an unreadable run fails the list only for a row the caller may see"},
	"approvals_decidable.go:decidableKindAndOwner":             {1, "A: who may decide; the boundary hook bounds what is admitted"},
	"approvals_decidable.go:projectDecidable":                  {1, "authz-only: a list display; an operator's rows skip the run read, and decide() re-checks on the click"},
	"approvals_list_view.go:approvalsViewScope":                {1, "authz-only: which approvals a reader lists"},
	"approvals_reauth.go:canSeeApproval":                       {1, "authz-only: approval read reach"},
	"approvals_writeback.go:learnVerifyEgress":                 {1, "authz-only: whether the decider may write the workspace's requirement; it admits no run policy, and a run that reads the row meets the boundary at resolve"},
	"approvals_takeover.go:loadTakeover":                       {1, "authz-only: a takeover's reach and the deny_interactive door, as refuseAttachEntry's ticket lane"},
	"assistant_actor.go:assistantEffectiveRole":                {2, "authz-only: the tier an assistant tool call acts at, the security tier only when the snapshot and the fresh role both hold it; the tool context is the person's, never the operator"},
	"assistant_tools_checks.go:assistantReviewCaller":          {1, "authz-only: whether reviewFor's caller may set a mount's host path, asked on the capped person context, so false under the security-tier cap; it admits no run policy"},
	"assistant_tools.go:assistantUnitTier":                     {1, "authz-only: the unit tier a session on a new unit is held to, as requireUnitScope holds POST /governance/units; it admits no run policy"},
	"assistant_context.go:assistantResolveTarget":              {1, "authz-only: whether the person may read a run they did not start as the assistant's target, as the run read door does; it admits no run policy"},
	"attach.go:refuseAttachEntry":                              {1, "authz-only: a session door; traffic in the session is the dispatched proxy config"},
	"attach_authority.go:attachAuthority":                      {1, "authz-only: an open terminal's deny_interactive re-check, with refuseNoTicketAttach's exemption; it admits no run policy"},
	"attach_ticket.go:handleAttachTicket":                      {1, "authz-only: the ticket's reach stamp; its reach is admitRunEntry's"},
	"base_images.go:handleDeleteBaseImage":                     {1, "authz-only: which kinds a delete reaches, and the admin-only force detach"},
	"base_images.go:mayWriteBaseImageKind":                     {1, "authz-only: which catalog kinds a tier writes and lists"},
	"audit.go:auditRowsFor":                                    {2, "authz-only: audit read scope, and host detail below a super admin"},
	"audit.go:auditScope":                                      {1, "authz-only: audit read scope"},
	"audit_partition_export.go:exportAuditPartition":           {2, "authz-only: audit export tier, and host detail below a super admin"},
	"audit_receipt.go:handleAuditReceipt":                      {1, "authz-only: host detail below a super admin"},
	"boundary_meet.go:boundaryEndPlan":                         {1, "E: an ungoverned caller's end change is held to the boundary's maximum"},
	"capabilities.go:capAllowed":                               {1, "R: capability admission; the spec it admits meets the boundary at resolve"},
	"capabilities.go:newCapBatch":                              {1, "R: capability admission; the spec it admits meets the boundary at resolve"},
	"components_builtin.go:builtinGitHubGrant":                 {1, "D: the built-in GitHub grant clamp; grants meet the boundary at resolve and dispatch"},
	"component_grant_withdrawn.go:ownerExemptAsAdmin":          {1, "D: a live door's component re-check spares an ungoverned admin owner, admitted at resolve and dispatch; a credential mint still withholds by the seal's layers, the boundary's first (liveWithholding)"},
	"compose_setup.go:setupBackendItem":                        {1, "authz-only: a setup row's detail"},
	"compose_setup.go:setupMemberView":                         {1, "authz-only: the workspace read tier a setup checklist shows"},
	"deciders_resolve.go:deciderForDecide":                     {1, "A: a security caller still decides when the deciders cannot be read; the boundary hook bounds what is admitted"},
	"deciders_resolve.go:resolveDecider":                       {1, "A: who decides under a unit's deciders; the boundary hook runs after it for every decider"},
	"desktop_files.go:desktopRun":                              {1, "authz-only: desktop transfer reach (mayEnterRun) and the skip of deny_ui_apps and deny_interactive, as the ticket's"},
	"govern_admin.go:handleRecordGoverned":                     {1, "S: a Record Mode session; its policy is met with the boundary (boundaryRecordPolicy)"},
	"govern_admin.go:markGovernanceExempt":                     {1, "authz-only: the governance_exempt audit marker"},
	"govern_admin.go:presetLaunchOpenTo":                       {1, "R: preset visibility at launch; the preset's policy resolves through the boundary"},
	"govern_admin.go:refuseNoTicketAttach":                     {1, "authz-only: a session door"},
	"govern_admin.go:runUngoverned":                            {1, "authz-only: the predicate itself"},
	"gh_own_pat_run.go:gitHubOwnTokenDecider":                  {1, "authz-only: a refusal's wording; the row ids go to an operator only"},
	"governance.go:handleGetGovernance":                        {1, "authz-only: governance read scope; a caller below the security tier reads their subtrees (scopeGovernanceRead)"},
	"governance.go:resolveChainCeiling":                        {1, "R: the operator arm; boundaryCeiling meets whatever it returns"},
	"governance_dry_run.go:applyUnitWriteQ":                    {1, "authz-only: the writer's mount-source tier; the profile meets the boundary at resolve"},
	"governance_change_kinds.go:applyUnitChange":               {1, "authz-only: the approver's mount-source tier; the profile meets the boundary at resolve"},
	"governance_change_pool.go:tierOf":                         {2, "authz-only: the tier an approval of a held change is given at; it admits no run policy"},
	"governance_change_pool.go:judgeRecord":                    {1, "authz-only: whether a candidate approver is security-tier, so a scoped predicate is asked only of grant holders"},
	"governance_envelope_gates.go:envelopeRootApprover":        {1, "authz-only: who decides a held change of an envelope's unit"},
	"governance_requests.go:requestApprover":                   {1, "authz-only: who decides a held request; the security tier decides it as it decides every held change (securityApprover), the rule's deciders are the other arm"},
	"governance_unit_write.go:writeGovernanceUnit":             {1, "authz-only: the writer's mount-source tier; the profile meets the boundary at resolve"},
	"governance_scope.go:isUnitAdminCaller":                    {1, "authz-only: whether a governance route scopes its caller to their units"},
	"governance_scope.go:requireUnitScope":                     {1, "authz-only: the unit-admin route tier"},
	"governance_scope.go:unitScope":                            {1, "authz-only: unit-admin reach over a unit"},
	"governance_scope.go:unitScopeQ":                           {1, "authz-only: unit-admin reach over a unit, on a write's transaction"},
	"governance_scope.go:unitScopeMemoQ":                       {1, "authz-only: unit-admin reach over a unit, memoized on a pool's read transaction"},
	"governance_unit_admin.go:auditUnitScope":                  {1, "authz-only: the scope an audit row names"},
	"governance_egress_candidate.go:egressCandidateScope":      {1, "authz-only: the scope a candidate allowlist's audit row names, as auditUnitScope; requireUnitsInScope is the route's reach and the candidate is never enforced"},
	"governance_policy_ref.go:meGovernanceContact":             {1, "authz-only: a display contact"},
	"governance_run_doors.go:inboundAppsDenied":                {1, "authz-only: a door the boundary holds no knob for (boundInboundApps and the application refusal read it)"},
	"governance_run_doors.go:desktopAppsDeniedWarnings":        {1, "authz-only: a warning that drops nothing, so the boundary holds no knob for it (boundUIApps adds it for whoever the ceiling binds)"},
	"governance_run_doors.go:uiAppsDenied":                     {1, "authz-only: a door the boundary holds no knob for (boundUIApps and the application refusal read it)"},
	"grants.go:handleListGrants":                               {1, "authz-only: grant read reach"},
	"helpers.go:ownsRunOrAdmin":                                {1, "authz-only: run reach"},
	"helpers.go:ownsRunOrSuperAdmin":                           {1, "authz-only: run reach"},
	"helpers.go:ownsWorkspaceOrAdmin":                          {1, "authz-only: workspace reach"},
	"helpers.go:ownsWorkspaceOrSecurityAdmin":                  {1, "authz-only: workspace reach"},
	"helpers.go:workspaceReadTierFor":                          {2, "authz-only: workspace read tier"},
	"workspace_inherited_rows.go:withholdInheritedRows":        {1, "authz-only: which inherited requirement rows a workspace owner reads"},
	"http.go:requireOperator":                                  {1, "authz-only: the route tier"},
	"http.go:requireSecurityOperator":                          {1, "authz-only: the route tier"},
	"inline_policy_bounds.go:boundEnvSecretPosture":            {1, "R: the admin-only env-secret drop; the grants left meet the boundary's eligible_grants at resolve"},
	"me.go:handleMe":                                           {5, "authz-only: what GET /me shows"},
	"member_drive_fill.go:driveFillKeeps":                      {1, "R: the drive fill skips the secret and egress capability pre-checks as the create does; the create it passes through resolves the run against the boundary"},
	"member_drives.go:memberDriveDoorRefusal":                  {1, "authz-only: a drive door the boundary holds no knob for"},
	"membermode.go:refuseAdminViewLaunch":                      {1, "authz-only: the User view launch door"},
	"run_schedule_repeat_list.go:handleListRunSchedules":       {1, "authz-only: a list scope"},
	"run_schedule_repeat.go:handlePauseRunSchedule":            {1, "authz-only: who may pause a schedule; a pause admits no run"},
	"run_schedule_repeat.go:handleDeleteRunSchedule":           {1, "authz-only: who may delete a schedule; a delete admits no run"},
	"run_schedule_repeat.go:scheduleResumeDoorRefusal":         {1, "R: the scheduled-runs decision at resume; every booking meets the door again at create"},
	"org_sites.go:visibleOrgSites":                             {1, "authz-only: a site read's pool ids on a store with no pool storage; a security admin or an admin keeps the stored ids, every pool their catalogue shows anyway (permittedPools' oversight), and anyone else gets none. Every reader gets the same sites, and it admits no run policy"},
	"person_suspend.go:handleSuspendPortalPerson":              {1, "authz-only: a suspend that sets a purge deadline is the super admin's, as the purge route is; a security admin is refused before anything is written, and it admits no run policy"},
	"policies.go:handleGetDefaultPolicy":                       {1, "authz-only: the unit_path of the default policy is a security admin's; a member reads the leaf's name alone"},
	"policies.go:handleGetPolicy":                              {1, "authz-only: a policy read"},
	"policies.go:specReadTierFor":                              {2, "authz-only: the spec read tier, what a reader is shown of a policy"},
	"policies.go:handleListPolicies":                           {1, "authz-only: a policy read"},
	"presets.go:presetOpenTo":                                  {1, "authz-only: preset visibility; a preset launch resolves through the boundary"},
	"recording.go:recordingAuthorizer":                         {1, "authz-only: recording read reach"},
	"recording.go:recordingReader":                             {1, "authz-only: recording read reach"},
	"run_attention.go:handleMeAttention":                       {1, "authz-only: a list scope"},
	"run_containment.go:handleGetRunContainment":               {2, "authz-only: a read"},
	"run_desktop_signin.go:handleBeginDesktopSignin":           {1, "authz-only: a session door's skip of deny_ui_apps and deny_interactive, as the ticket's"},
	"run_desktop_signin.go:handleShareDesktopSignin":           {1, "authz-only: a session door's skip of deny_ui_apps and deny_interactive, as the ticket's"},
	"run_desktop_vm_signin.go:mayPauseDesktopAgent":            {1, "authz-only: a VM desktop's agent pause and resume reach (mayEnterRun); the pause holds deny_ui_apps and deny_interactive for every caller"},
	"run_end_create.go:resolveCreateEnd":                       {1, "E: an ungoverned run's end is capped by the boundary when it names a maximum"},
	"run_entry.go:admitRunEntry":                               {2, "authz-only: the interactive entry rule an attach ticket and a takeover share"},
	"run_entry.go:getRunForEntry":                              {1, "authz-only: run reach"},
	"run_exec.go:handleRunExec":                                {1, "authz-only: the deny_interactive door's exemption, as SSH authentication's; it admits no run policy"},
	"run_kept_machine.go:keptMachineGovernanceRefusal":         {1, "R: the kept-machine decision at create and Review; the run it admits meets the boundary at resolve and dispatch"},
	"run_schedule_door.go:scheduleDoorRefusal":                 {1, "R: the scheduled-runs decision at create and Review; the run it admits meets the boundary at resolve and dispatch"},
	"run_limit_sources.go:limitSources":                        {1, "authz-only: a display of where limits came from"},
	"run_macos_base.go:macOSBaseAllowedFor":                    {1, "D: placement and the pool list; the run it admits meets the boundary at resolve and dispatch"},
	"run_mcp_policy.go:mcpHoldsRewritten":                      {1, "authz-only: Review's holds_refused display; dispatch derives the sandbox's policy again and seals it against the outer layers"},
	"run_mcp_sandbox.go:mcpPolicyBaseAt":                       {1, "D: an ungoverned creator's own-mode MCP policy is not clamped to a ceiling at dispatch; mcpPolicyFinish meets it with the seal's layers, the boundary's first"},
	"run_overrides_apply.go:applySecretOverrides":              {2, "R: a removal only narrows; the spec meets the boundary at resolve"},
	"run_output.go:auditRunOutputRead":                         {1, "authz-only: an operator reading another person's terminal text is audited, as a replay is"},
	"run_output_stream.go:runOutputReadable":                   {1, "authz-only: data_out keeps a run's output from its owner and leaves it to a security admin; /output and its stream share it"},
	"run_output_stream.go:handleRunOutputStream":               {1, "authz-only: the stream's fence applies the same data_out rule to this reader at every release"},
	"run_owner_authority.go:ownerCapabilityRefusal":            {1, "V: the owner re-check at revive, beside the boundary floor check"},
	"run_placement_capabilities.go:macOSVMRefusal":             {1, "authz-only: a refusal's wording; the runner id and trust command go to a security operator only, and every caller is refused alike"},
	"run_placement_eligibility.go:deniedPlacements":            {1, "D: placement; the run it admits meets the boundary at resolve and dispatch"},
	"run_policy_overlay.go:applyPolicyOverlay":                 {1, "R: the member overlay clamp; the boundary is the last step after it"},
	"run_policy_resolution.go:resolveRunPolicyFacts":           {2, "R: the member clamp gates; boundaryRunStep is the last step on both arms"},
	"run_request_governance.go:runRequestGovernance":           {1, "E: the operator create ceiling carries the boundary's end cap"},
	"run_revive.go:revivePATNarrowing":                         {1, "V: the revive narrowing; the boundary floor check runs at revive"},
	"run_workspace_authorization.go:repoAdmissionRefusal":      {1, "R: repository admission; the spec it yields meets the boundary at resolve"},
	"run_workspace_authorization.go:workspaceProvidersRefusal": {1, "R: provider admission; the spec it yields meets the boundary at resolve"},
	"runner_pools.go:permittedPoolsAfter":                      {1, "authz-only: the catalogue's oversight reach, asked only when forUse is false (lists and pool management); every placement passes forUse true, gets the narrowed catalogue, and the run meets the boundary at resolve and dispatch"},
	"runner_pools.go:permittedPool":                            {1, "authz-only: one pool by id under the same oversight reach, asked only when forUse is false (pool management); a member's pool read passes forUse true"},
	"runner_pools_catalogue.go:personAllowance":                {1, "D: a pool allowance; the run meets the boundary at resolve and dispatch"},
	"runner_pools_macos.go:poolMacOSVMOf":                      {1, "authz-only: a refusal's detail; the runner id goes to a security operator only"},
	"runner_pools_runners.go:appendRunnerMembers":              {1, "authz-only: a list"},
	"runner_registration.go:handleRunnerTokenSelf":             {1, "authz-only: runner registration reach"},
	"runner_usage.go:remoteUsage":                              {1, "authz-only: a measured reason's detail"},
	"runs_dispatch_ceiling.go:memberResources":                 {1, "D: the size cap; the boundary holds no size knob"},
	"runs_list_filter.go:parseRunsListParams":                  {1, "authz-only: a list scope"},
	"runs_policy.go:handleListRuns":                            {1, "authz-only: a list scope"},
	"runs_policy.go:resolvePolicy":                             {1, "R: the ADO and GitHub caps strip; boundary knobs meet at resolve and dispatch"},
	"runs_policy.go:secretOwnerFromRequest":                    {1, "R: the credential namespace; the grants meet the boundary at resolve"},
	"secrets.go:handleListSecrets":                             {1, "authz-only: the credential namespace"},
	"secrets.go:handlePutSecret":                               {1, "authz-only: the credential namespace"},
	"secrets.go:secretOwnerParam":                              {1, "authz-only: the credential namespace"},
	"run_image_admission.go:imageAdmissionOf":                  {1, "authz-only: image admission of the member's image and each extra container's skips an operator, as the digest rule does, and admits no run policy"},
	"run_image_admission.go:imageAdmissionPreview":             {1, "authz-only: the preview's image_admission display skips an operator, as imageAdmission does"},
	"run_image_admission.go:markImageAdmissionExempt":          {1, "authz-only: the image_admission_exempt audit marker"},
	"site_config_images.go:imageDigestVerdict":                 {1, "authz-only: the image digest rule skips an operator, and admits no run policy"},
	"site_config_images.go:reviveImageDigestRefusal":           {1, "V: the digest rule re-asked at revive by the owner's authority; the boundary floor check runs at revive"},
	"run_image_pin.go:conventionImageAdmission":                {1, "authz-only: the convention image check under scope all skips an operator, as create does, and admits no run policy"},
	"run_revive_image.go:reviveImageAdmission":                 {1, "V: image admission re-asked at revive by the owner's authority; the boundary floor check runs at revive"},
	"run_revive_image.go:reviveContainersAdmission":            {1, "V: each extra container's image admission re-asked at revive by the owner's authority, as reviveImageAdmission; the boundary floor check runs at revive"},
	"service_identities.go:handleMintServiceToken":             {1, "authz-only: whether the sponsor may mint an identity controller's token"},
	"setup.go:handleSetupStatus":                               {3, "authz-only: setup rows"},
	"setup_checks_kek.go:kekLocalRows":                         {1, "authz-only: setup rows"},
	"setup_checks_kek.go:kekWrapQuantum":                       {1, "authz-only: setup rows"},
	"setup_checks_keys.go:keyCustodyRows":                      {1, "authz-only: setup rows"},
	"setup_claude_signin_image.go:claudeSignInImageRows":       {1, "authz-only: setup rows"},
	"setup_integrations.go:handleListIntegrations":             {1, "authz-only: a list"},
	"sshkeys.go:handleAddSSHKey":                               {1, "authz-only: key reach"},
	"support_entry.go:supportCaller":                           {1, "authz-only: who may ask to help in a run, a super admin signed in as a person; every door re-checks the grant and its doors (supportMayEnter), and traffic in the session is the dispatched proxy config"},
	"support_grant.go:handleSupportEnd":                        {1, "authz-only: a security admin may end any help session; an end only closes doors and admits no run policy"},
	"support_grant.go:handleSupportStatus":                     {1, "authz-only: a security admin reads any run's help status"},
	"support_grant.go:refuseNotSupportParty":                   {1, "authz-only: which refusal a super admin gets (support_not_allowed rather than the run_not_found shape); it admits nothing"},
	"template_list.go:templateCallerOf":                        {1, "authz-only: template reach"},
	"user_drives.go:handleGetUserDrives":                       {1, "authz-only: drive storage layout; a security admin reads the allow-listed projection"},
	"user_drives_me.go:userDriveDeniedByUnit":                  {1, "authz-only: a display flag"},
	"user_drives_portal.go:upsertPortalDriveGrant":             {1, "authz-only: a portal allocation is a super admin's write; a run reaches the drive only through that portal's own launch (portalDriveDenied refuses every other drive) and meets the boundary at resolve"},
	"user_drives_preview.go:handlePreviewUserDrive":            {1, "authz-only: drive storage layout"},
	"user_drives_run.go:driveDoorProfile":                      {1, "R: a drive door the boundary holds no knob for; the run it admits meets the boundary at resolve"},
	"user_drives_second_place.go:boundRunnerName":              {1, "authz-only: a display (the bound runner's name)"},
	"user_drives_tier.go:upsertUserDriveGrantAs":               {1, "authz-only: drive storage layout"},
	"user_view.go:meUserViewTypes":                             {1, "authz-only: the User view types"},
	"workspace_admission.go:admitLauncherRepo":                 {1, "R: launcher repository admission; the spec meets the boundary at resolve"},
	"workspace_admission.go:recordLaneVeto":                    {1, "authz-only: an audit row"},
	"workspace_admission.go:writeAdmissionLaunchRefusal":       {1, "authz-only: a refusal message"},
	"workspace_egress_github.go:unionDirectGitHubEgress":       {1, "D: the GitHub host clamp; hosts meet the boundary at dispatch"},
	"workspace_refs.go:launchCarrierRule":                      {1, "R: the launch carrier; the run meets the boundary at resolve"},
	"workspace_refs.go:scanRefusalFor":                         {1, "authz-only: whether a scan refusal names the stale workspace; nothing it admits"},
	"workspaces.go:handleListWorkspaces":                       {1, "authz-only: a list scope"},
	"workloads.go:handleDeleteWorkload":                        {1, "authz-only: who may delete a custom resource's workload through the API; a delete ends a run and admits none"},
	"workloads.go:mayReachWorkloadsOf":                         {2, "authz-only: workload reach, for workloadOwnerOf and for canRestartWorkload's display flag on every read; the flag grants nothing, as the restart route checks workloadOwnerOf itself, and a restart's launch is a run create, which meets the boundary at resolve"},
	"workloads.go:restartRequester":                            {1, "authz-only: an operator's restart carries no sponsorship condition, as its reach is its own; it admits nothing, and the launch is a run create, which meets the boundary at resolve"},
	"workloads.go:workloadListOwners":                          {1, "authz-only: a list scope"},
	"workloads.go:workloadReadTier":                            {2, "authz-only: the workload read tier, what a reader is shown of another owner's workload"},
	// The Walls view's projection, scope and detail checks.
	"walls_run.go:handleRunWalls":          {2, "authz-only: the owner or operator projection, and exit detail for a super admin; admits no run policy"},
	"walls_topology.go:wallsTopoScopeFor":  {1, "authz-only: the organisation or unit-subtree scope; admits no run policy"},
	"walls_topology_org.go:wallsTopoGates": {1, "authz-only: gate address detail for a super admin; admits no run policy"},
}

// ungovernedCensusTags are the classifications a census entry may name.
var ungovernedCensusTags = []string{"R", "S", "D", "V", "A", "E", "authz-only"}

// ungovernedCalls adds, per "file:function", f's calls of the predicates that let a caller skip
// governance.
func ungovernedCalls(name string, f *ast.File, into map[string]int) {
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		// Scope: calls of the three predicates by callee name; a method value and isAdminTokenCaller are outside it.
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var callee string
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				callee = fun.Sel.Name
			case *ast.Ident:
				callee = fun.Name
			}
			if callee == "runUngoverned" || callee == "isOperator" || callee == "isSecurityOperator" {
				into[name+":"+fn.Name.Name]++
			}
			return true
		})
	}
}

// scanUngovernedCalls is ungovernedCalls over every production file in this package.
func scanUngovernedCalls(t *testing.T) map[string]int {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ungovernedCalls(name, f, found)
	}
	return found
}

// ungovernedCensusProblems compares the calls found with the census.
func ungovernedCensusProblems(found map[string]int) []string {
	var problems []string
	for key, n := range found {
		entry, listed := ungovernedCallerCensus[key]
		switch {
		case !listed:
			problems = append(problems, fmt.Sprintf("%s asks a governance-skipping predicate %d time(s) and is not in ungovernedCallerCensus: tag where the boundary binds what it admits (R/S/D/V/A/E) or authz-only", key, n))
		case entry.calls != n:
			problems = append(problems, fmt.Sprintf("%s asks %d time(s), the census says %d: classify the new call", key, n, entry.calls))
		}
	}
	for key, entry := range ungovernedCallerCensus {
		if _, ok := found[key]; !ok {
			problems = append(problems, key+" is in ungovernedCallerCensus but asks nowhere: remove the entry")
		}
		if tag, _, _ := strings.Cut(entry.via, ":"); !slices.Contains(ungovernedCensusTags, tag) {
			problems = append(problems, fmt.Sprintf("%s is tagged %q, not one of %v", key, tag, ungovernedCensusTags))
		}
	}
	slices.Sort(problems)
	return problems
}

// TestUngovernedCallerCensus: every call of runUngoverned, isOperator and isSecurityOperator in
// internal/api's production files is classified by where the Wardyn boundary binds it.
func TestUngovernedCallerCensus(t *testing.T) {
	for _, p := range ungovernedCensusProblems(scanUngovernedCalls(t)) {
		t.Error(p)
	}
}

// TestUngovernedCallerCensusFlagsAPlantedTwin: a planted door that asks runUngoverned, and a twin
// call planted in a listed function, are each reported, and nothing else is.
func TestUngovernedCallerCensusFlagsAPlantedTwin(t *testing.T) {
	const planted = `package api
func (s *Server) plantedDoor(ctx context.Context) bool { return s.runUngoverned(ctx) }
func (s *Server) resolveChainCeiling(ctx context.Context) { _ = s.isOperator(ctx) }
`
	f, err := parser.ParseFile(token.NewFileSet(), "governance.go", planted, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := scanUngovernedCalls(t)
	ungovernedCalls("governance.go", f, found)
	got := ungovernedCensusProblems(found)
	want := []string{
		"governance.go:plantedDoor asks a governance-skipping predicate 1 time(s) and is not in ungovernedCallerCensus: tag where the boundary binds what it admits (R/S/D/V/A/E) or authz-only",
		"governance.go:resolveChainCeiling asks 2 time(s), the census says 1: classify the new call",
	}
	if !slices.Equal(got, want) {
		t.Errorf("planted twins reported as %q, want %q", got, want)
	}
}
