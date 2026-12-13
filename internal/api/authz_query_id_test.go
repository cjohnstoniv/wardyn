// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The QUERY-PARAMETER id row class of TestAuthzMatrix.
//
// routeMatrix classifies a route by its PATH, and classOwner seeds an owned and
// a foreign id into the path's {id}. An id that arrives in the QUERY string
// never reaches that probe: `GET /approvals` is classMember, so the matrix
// admitted a member and stopped — and `?run_id=<someone else's run>` (the
// member IDOR the approvals handler closes with getRunForInspectOrStop) ran under no
// test at all. queryIDMatrix is that missing row class, and
// TestQueryParamIDsAreClassified is what makes it exhaustive: every query
// parameter any handler in this package reads is either a named id row here or
// a named non-id in queryParamNotAnID, so the next `?run_id=`/`?owner=` reader
// fails the build until someone states what a member naming a FOREIGN id gets.

// Entities a query-param id can name beyond classOwner's run/approval/workspace.
const entityPrincipal routeEntity = "principal"

// entityAWSSignIn is a server AWS sign-in, named by the id its start answered.
const entityAWSSignIn routeEntity = "aws_sign_in"

type queryIDRoute struct {
	// entity is what the parameter names: entityRun (seeded owned + foreign
	// runs, each carrying a PENDING approval) or entityPrincipal (the member's
	// own subject vs another member's).
	entity routeEntity
	// readers is every function in this package that reads the parameter on
	// this route's path — the (function, parameter) pairs
	// TestQueryParamIDsAreClassified finds in source.
	readers []string
	// foreign is the status a MEMBER naming a FOREIGN id must get. The body
	// must also carry none of the foreign entity's ids. 0 means the probe
	// cannot run against the matrix's doubles; pinnedBy then carries it.
	foreign int
	// ownAdmitted: a member naming their OWN id reaches the handler (neither
	// 401, 403 nor 404). False where naming the parameter at all is the
	// refusal (?owner= is admin-only, whatever it names).
	ownAdmitted bool
	// pinnedBy names the dedicated test that proves the scoping in depth. It
	// must exist; it is required when foreign is 0.
	pinnedBy string
}

// queryIDMatrix is keyed "METHOD /pattern?param"; METHOD /pattern must be a
// routeMatrix key unless the row is pinnedBy-only (the UI gateway enter lane is
// served beside the chi router, not on it).
var queryIDMatrix = map[string]queryIDRoute{
	// A server AWS sign-in's poll matches the id only against the pending sign-in stored under the caller's
	// own name (findAWSSignIn), so another person's id answers the same none an unknown one does. The matrix's
	// doubles cannot start a sign-in, so the dedicated tests carry it, one per route.
	"GET /api/v1/model-providers/{id}/sign-in?sign_in": {
		entity: entityAWSSignIn, readers: []string{"serveAWSSignInPoll"},
		pinnedBy: "TestAWSServerSignIn_OwnAndLatestOnly",
	},
	"GET /api/v1/components/{id}/sign-in?sign_in": {
		entity: entityAWSSignIn, readers: []string{"serveAWSSignInPoll"},
		pinnedBy: "TestAWSServerSignIn_CLIComponent",
	},
	// The F4 row: never run for a member before this class existed. With ?decidable_by=me the run is only a
	// filter on what the caller decides (listDecidableByMe), so a foreign run is the same empty 200 an
	// unknown one gets (TestDecidersNonDecider404Identical).
	"GET /api/v1/approvals?run_id": {
		entity: entityRun, readers: []string{"handleListApprovals", "decidableByRunFilter"},
		foreign: 404, ownAdmitted: true, pinnedBy: "TestMemberApprovalListByRun",
	},
	// A collection endpoint: a foreign run collapses to the same empty 200 an
	// unknown one gets (auditScope's no-existence-oracle rule).
	"GET /api/v1/audit?run_id": {
		entity: entityRun, readers: []string{"auditScope"},
		foreign: 200, ownAdmitted: true, pinnedBy: "TestAuditMemberScope_QueryAndExportAgree",
	},
	// The export needs a paging store; the matrix double is not one (501 to
	// every caller before the scope runs), so the dedicated test carries it.
	"GET /api/v1/audit/export?run_id": {
		entity: entityRun, readers: []string{"auditScope"},
		pinnedBy: "TestAuditMemberScope_QueryAndExportAgree",
	},
	// The signed receipt of a run is the security tier's: a member naming any run, theirs included, gets the
	// router's constant 403 before the handler reads the id.
	"GET /api/v1/audit/receipt?run_id": {
		entity: entityRun, readers: []string{"parseReceiptRequest"},
		foreign: 403, pinnedBy: "TestAuditReceipt_MemberRefused",
	},
	// The portal-person lookup is the security tier's, which reads the people table whole: a member naming any
	// person, themselves included, gets the router's constant 403 before the handler reads the id.
	"GET /api/v1/people/portal-person?person_id": {
		entity: entityPrincipal, readers: []string{"handlePortalPersonLookup"},
		foreign: 403, pinnedBy: "TestPortalPersonLookup_ByIssuerAndUid_PG",
	},
	// ?owner= is admin-only: a member naming it at all gets a constant 403.
	"GET /api/v1/secrets?owner": {
		entity: entityPrincipal, readers: []string{"secretOwnerParam", "handleListSecrets"},
		foreign: 403, pinnedBy: "TestListSecrets_AdminOwnerParam_Member403",
	},
	// A PUT refuses ?owner= for an admin too (K7-A), so the probe's "an admin
	// is admitted" arm cannot hold; the dedicated test carries both refusals.
	"PUT /api/v1/secrets/{name}?owner": {
		entity: entityPrincipal, readers: []string{"handlePutSecret"},
		pinnedBy: "TestPutSecret_OwnerParamIsRefused",
	},
	// The explicit routes (#1510) name their namespace themselves and refuse ?owner= outright.
	"PUT /api/v1/me/secrets/{name}?owner": {
		entity: entityPrincipal, readers: []string{"refuseExplicitOwnerParam"},
		pinnedBy: "TestExplicitSecrets_NobodyWritesAnotherPersonsNamespace",
	},
	"GET /api/v1/me/secrets?owner": {
		entity: entityPrincipal, readers: []string{"refuseListOwnerParam"},
		pinnedBy: "TestExplicitSecrets_ListRoutesRefuseTheOwnerParam",
	},
	"GET /api/v1/shared-secrets?owner": {
		entity: entityPrincipal, readers: []string{"refuseListOwnerParam"},
		pinnedBy: "TestExplicitSecrets_ListRoutesRefuseTheOwnerParam",
	},
	"DELETE /api/v1/secrets/{name}?owner": {
		entity: entityPrincipal, readers: []string{"secretOwnerParam", "deleteSecretFrom"},
		foreign: 403, pinnedBy: "TestListSecrets_AdminOwnerParam_Member403",
	},
	// The unused registration-token list is the security tier's: a member naming ?owner= (or
	// anything) on it gets a constant 403 before the filter is read.
	"GET /api/v1/runners/tokens?owner": {
		entity: entityPrincipal, readers: []string{"handleListRunnerTokens"},
		foreign: 403, pinnedBy: "TestRunnerTokensSecurityAdminRevokesButCannotMint",
	},
	// The kept-machine list across people is super-admin only (operatorOnly): a member naming any
	// person's subject in ?owner= gets the router's 403 before the handler reads it.
	"GET /api/v1/machines/kept?owner": {
		entity: entityPrincipal, readers: []string{"handleListKeptMachines"},
		foreign: 403,
	},
	// Internal (run token): the named approval is looked up among the CALLING
	// run's approvals only, so another run's id is a mismatch, never a spend.
	"GET /api/v1/internal/injection/{grantID}?approval": {
		entity: entityApproval, readers: []string{"answerADOCapability"},
		pinnedBy: "TestADOCapability_AnotherRunsApprovalIsRefused",
	},
	// A reviewed download releases only an approval of the run in the path: another run's approval, or one for
	// another file or kind, is refused with nothing sent and nothing spent.
	"GET /api/v1/runs/{id}/desktop/files/{name}?approval": {
		entity: entityApproval, readers: []string{"serveReviewedDownload"},
		pinnedBy: "TestDesktopReviewReleaseBoundToFileAndKind",
	},
	"GET /__wardyn/enter?run": {
		entity: entityRun, readers: []string{"handleUIEnter"},
		pinnedBy: "TestUIGateway_EnterRejectsNonOwnerTicket",
	},
	// #1197: ?owner=me|all resolves WHICH principal's runs the filtered
	// listing is scoped to, but it is a closed enum (parseRunsListParams 400s
	// anything else) — there is no arbitrary foreign PRINCIPAL a caller can
	// name through it the way ?owner= on the secrets route can, so foreign is
	// 0 and the owner-forcing scoping (view=user forces "me" for every caller)
	// is proven in depth by the dedicated test instead of the matrix's probe.
	"GET /api/v1/runs?owner": {
		entity: entityPrincipal, readers: []string{"parseRunsListParams", "hasRunsListFilterParams"},
		ownAdmitted: true, pinnedBy: "TestHandleListRuns_H4_ViewUserForcesOwnerMe",
	},
	// Workloads: ?owner= names whose workloads a route acts on (workloadOwnerOf). A member reaches only
	// their own and a service identity's they sponsor; another owner's workload is the same 404 as a missing
	// one, and the list of another owner is the empty 200. The routes need the Postgres store (501 on the
	// matrix's double), so the PG tests carry the probe.
	"GET /api/v1/workloads?owner": {
		entity: entityPrincipal, readers: []string{"workloadListOwners", "workloadOwnerOf"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_SponsorReadsAndDeletes",
	},
	// A foreign run answers the same empty 200 as an unknown one, as ?owner= lists do.
	"GET /api/v1/workloads?run_id": {
		entity: entityRun, readers: []string{"handleListWorkloads"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_ListByRunFindsTheWorkloadOfThatRun",
	},
	"GET /api/v1/workloads/{name}?owner": {
		entity: entityPrincipal, readers: []string{"workloadOwnerOf"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_SponsorReadsAndDeletes",
	},
	"GET /api/v1/workloads/{name}/history?owner": {
		entity: entityPrincipal, readers: []string{"workloadOwnerOf"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_HistoryHasTheWorkloadReadGate",
	},
	"DELETE /api/v1/workloads/{name}?owner": {
		entity: entityPrincipal, readers: []string{"workloadOwnerOf"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_SponsorReadsAndDeletes",
	},
	// An apply is always the caller's own: a ?owner= naming anyone else is a 400 and nothing is written.
	"PUT /api/v1/workloads/{name}?owner": {
		entity: entityPrincipal, readers: []string{"refuseForeignApplyOwner"},
		ownAdmitted: true, pinnedBy: "TestPG_WorkloadApply_RefusesAnotherOwnersQuery",
	},
	// A preview is of the caller's own apply: a ?owner= naming anyone else is a 400, as the PUT's is.
	"POST /api/v1/workloads/{name}/preview?owner": {
		entity: entityPrincipal, readers: []string{"refuseForeignApplyOwner"},
		ownAdmitted: true, pinnedBy: "TestPG_WorkloadApply_RefusesAnotherOwnersQuery",
	},
	// A pin is set only on the caller's own workload: a ?owner= naming anyone else, a sponsor or an
	// operator included, is the same 404 as a missing workload, and nothing is written.
	"PUT /api/v1/workloads/{name}/policy-pin?owner": {
		entity: entityPrincipal, readers: []string{"setWorkloadPolicyPin"},
		ownAdmitted: true, pinnedBy: "TestPG_WorkloadPolicyPin_TheRouteIsTheOwnersAndRecordsEachChange",
	},
	"DELETE /api/v1/workloads/{name}/policy-pin?owner": {
		entity: entityPrincipal, readers: []string{"setWorkloadPolicyPin"},
		ownAdmitted: true, pinnedBy: "TestPG_WorkloadPolicyPin_TheRouteIsTheOwnersAndRecordsEachChange",
	},
	// A restart launches as the owner, so only the owner, the sponsor or an operator reaches it: even a
	// security_admin naming the service gets the 404, which a member gets a fortiori.
	"POST /api/v1/workloads/{name}/restart?owner": {
		entity: entityPrincipal, readers: []string{"workloadOwnerOf"},
		ownAdmitted: true, pinnedBy: "TestPG_Workload_AdminRestartChecksTheSponsorSinceTheSpec",
	},
}

// queryParamNotAnID names every query parameter this package reads that does
// NOT select another principal's entity, with why. Keyed by parameter name: a
// non-id stays a non-id wherever it is read. An id-shaped name read by a new
// function is NOT covered here — it needs its own queryIDMatrix row.
var queryParamNotAnID = map[string]string{
	"sponsor":                   "GET /service-identities: narrows the list to the identities one principal currently sponsors, as the sponsor or a co-sponsor; the route is security-operator tier, which already lists every identity unfiltered, and /me/service-identities ignores it, so it selects nothing the caller could not read already (TestPG_ListServiceIdentitiesNarrowsBySponsor)",
	"port":                      "GET /runs/{id}/attach/forward: a port number from 1 to 65535 on the path run's own sandbox loopback, already authorised by the ticket and the entry rule; it names no entity",
	"check":                     "GET /runs/{id}/attach/forward: 1 asks for every check and a 204 without opening anything; it names no entity",
	"limit":                     "page window (parseListPage)",
	"name":                      "POST /run-inputs: the label the uploaded bytes are stored under, for the caller's own new input (1 to 128 letters, digits, dots, dashes and underscores); the owner is the caller's principal and no id is read from it, so it selects no entity of another principal",
	"version":                   "DELETE /agent-rules/{harness}: the version of the rules the caller read, which the delete must still match; a number, no entity",
	"run_in":                    "GET /policies/default: one of the caller's own units to read their ceiling in, by id or exact name; a unit they are not in, another person's or none, is the same 403 unit_not_a_context (TestDefaultPolicyContexts), so it selects no other principal's entity and tells no one which units exist",
	"key":                       "GET /runs/{id}/recording-chain: a recording key of the path's run, already authorised by the recording read's rule; the range query matches it only on that run's own desktop.recording.write row (run_id = the path id), so another run's key is the same 404 as an unknown one (TestRecordingChain_ReadersOnly)",
	"from":                      "GET /runs/{id}/recording-chain: an RFC 3339 time where the recording started; it bounds the range to the path run's own rows and names no entity",
	"agent":                     "GET /runs/{id}/output: a harness id whose lines to keep from the run's own output; the run is the path's, already authorised, and the id names no entity",
	"purpose":                   "POST /runs/{id}/attach/ticket: ui marks a UI-app ticket, which skips the terminal session cap; the run is the path's, already authorised, and the word names no entity",
	"ports":                     "POST /runs/{id}/attach/ticket: the port numbers an ssh-forward or attach-forward ticket may reach, on the path run's own sandbox; it names no entity",
	"runner_pool_id":            "GET /me/drives: an organisation runner pool the caller's own drive catalogue is checked against; a pool the caller may not use answers exactly as one that does not exist (pool_checked false), and no principal's entity is selected",
	"run_type":                  "GET /runner-pools: background or interactive, the kind of run the caller's own pool list is judged for; it names no entity",
	"filter":                    "GET /scim/v2/Users and GET /scim/v2/Groups (SCIM bearer only, never a member): the identity provider's own userName, externalId or emails.value eq filter (displayName or externalId for Groups); the routes admit no human credential at all (classSCIM)",
	"org":                       "DELETE /me/scm/azure-devops/token: the address of Azure DevOps rows on which the caller's own token is removed (adoOwnPATRowFor, and every row on that address for DELETE); it removes the caller's own token only",
	"organisation":              "the Azure DevOps organisation an admin-only org check runs against; it must be one the row itself serves (rowServesOrganisation)",
	"offset":                    "page window (parseListPage)",
	"sponsored":                 "GET /runs: a run-list switch (\"\" or exclude) that only turns off the addition of the runs of the service identities the caller currently sponsors, as the sponsor or a co-sponsor, to their own list; it never widens a scoped listing and names no entity",
	"survey":                    "GET /me/runners/{id}/folders: 1 asks the caller's own runner to count what a run would get from the folder; it names no entity",
	"issuer":                    "GET /people/portal-person (security tier): the exact issuer of a bound issuer portal, a deployment record and not a principal's entity; a session below the security tier is refused before it is read, and the person it narrows to is the ?person_id row's",
	"cursor":                    "GET /people (security tier): the opaque last-principal marker of the previous page of a listing that tier already reads whole; it picks where the page starts and widens nothing. GET /run-schedules?order=id: the id of the last schedule of the previous page, of the caller's own list or the operator's admin view; it picks where the page starts and widens nothing (a schedule not the caller's own is never in the list)",
	"uid":                       "GET /model-providers-entra/signin: the azure_foundry provider row the sign-in is for, a deployment record and not a principal's entity; the capture is bound to the caller's own session subject and stored in their own namespace whatever the row, and a uid that is not an azure_foundry row is refused",
	"component":                 "GET /components-entra/signin: the organisation's Azure CLI component the sign-in is for, a deployment record and not a principal's entity; a row the caller may not attach answers as the run doors answer it, and the capture is bound to the caller's own session subject and stored in their own namespace",
	"minted_for_others":         "GET /tokens (security tier): a boolean filter over the deployment-wide token list, which that tier already reads, a page at a time",
	"not_started":               "POST /runs/{id}/kill: true makes the kill end the path's already-authorised run only while it is QUEUED and refuse one that has started (run_kill_started); a flag, it names no entity",
	"cut_in_flight":             "DELETE /admin/delegates/{id} (security tier): true or false, whether the revoke also cuts the gateway access of the runs the portal launched; names no row",
	"approver":                  "GET /governance/changes: the word security narrows the list the caller may already read to the changes only a security admin may decide; it names no entity",
	"under":                     "the four governance prune writes (a unit or membership delete, a deciders write, a grant revoke): a unit the write's own target must still be at or below, else 409; it only refuses, a unit admin's must be one they govern or it is the same 409, and it selects no entity",
	"include_revoked":           "GET /tokens?minted_for_others=true (security tier): adds the revoked rows of the deployment-wide token list, which that tier already reads, a page at a time",
	"state":                     "approval state filter on an already-scoped listing; the ADO callback's signed OAuth state",
	"event":                     "GET /audit/receipt (security tier): an audit event id to receipt; a session below the security tier is refused before it is read, and an audit row is not one principal's entity",
	"after":                     "the assistant's event reads (GET /assistant/sessions/{id}/events and the run's GET /internal/assistant/turns): the seq of the session's transcript a read continues after; the session is the path's own, or the run token's, already authorized, and a seq names no entity",
	"after_seq":                 "GET /audit/receipt and GET /audit/checkpoints (security tier): the seq a page of the signed chain continues after; a position in the deployment-wide log, not an entity",
	"since":                     "audit time filter; narrows an already-scoped feed",
	"order":                     "GET /audit: oldest-first or newest-first (order=desc) over a trail the caller's scope already bounds; it picks which end of that scoped trail is read and names no entity. GET /run-schedules: id reads the caller's own list, or the operator's admin view, in id order for a stable page walk; it names no entity",
	"until":                     "audit time filter; narrows an already-scoped feed",
	"action":                    "audit action filter; narrows an already-scoped feed",
	"reason":                    "DELETE /me/runners/{id}: the label of the caller's revoke of their own runner (only not_mine is accepted); it names no entity",
	"action_prefix":             "audit action filter; narrows an already-scoped feed",
	"actor":                     "audit principal filter; ANDed inside auditScope, so a member's own-run feed only narrows",
	"target":                    "audit principal filter on the target column; ANDed inside auditScope, so a member's own-run feed only narrows",
	"actor_type":                "audit filter; narrows an already-scoped feed",
	"outcome":                   "audit filter; narrows an already-scoped feed",
	"origin":                    "audit filter, enum device|organisation (parseAuditFilter 400s anything else); narrows an already-scoped feed",
	"exclude_dest_category":     "audit filter, enum apple_system_service (parseAuditFilter 400s anything else); leaves rows out of an already-scoped feed",
	"cp_contact":                "audit filter, enum lost (parseAuditFilter 400s anything else); keeps only the outage-time decision rows of an already-scoped feed",
	"partition":                 "GET /audit/export (security tier): the name of one audit partition. Not a principal's entity: a session below the security tier gets the empty export before the value is read, so it names nothing a member can reach",
	"form":                      "GET /audit/export?partition=: readable|raw projection of that partition (the same security-tier gate)",
	"force":                     "operator confirmation flag",
	"restricted":                "POST /policies and PUT /model-providers (operator routes, createRestricted): only \"true\" is accepted, which restricts the policy or each provider the write adds before it is stored; a flag that only closes what the write creates, it names no entity",
	"confirm":                   "operator confirmation flag",
	"acknowledge_access_change": "operator confirmation flag",
	"include":                   "response projection switch",
	"preset":                    "response projection switch",
	"rows":                      "terminal geometry",
	"tail":                      "byte count of a run's output tail, read after the path's run is authorized",
	"cols":                      "terminal geometry",
	"transport":                 "GET /runs/{id}/attach: relay or local, where the terminal of the path's already-authorized run is served; it names no entity",
	"local_nonce":               "GET /runs/{id}/attach: a bearer-like single-use secret, the nonce the run's own runner issued on its local socket, passed back to that runner only after admission; it names no entity and is never logged or audited (TestAttachLocalNonceNeverLoggedOrAudited)",
	"type":                      "directory search kind (security tier route)",
	"q":                         "free-text search over an already-scoped listing: directory search (security tier route) and #1197's run list (every tier)",
	"ticket":                    "single-use attach ticket: the credential itself, redeemed against the run it was minted for",
	"app":                       "UI gateway app name, checked against the run's effective policy",
	"code":                      "OAuth authorization code, bound to the caller's signed state",
	"error":                     "OAuth error echo",
	"error_description":         "OAuth error echo",
	"phase":                     "ADO sign-in phase marker",
	"stale_jti":                 "internal injection resolve: an Azure DevOps token id the proxy saw refused, compared only against the calling run's own tokens",
	"prompt":                    "ADO sign-in: Microsoft's own prompt hint (adoRequestedPrompt), a closed set (\"\"/select_account) never forwarded on trust",
	"scopes":                    "ADO sign-in: requested scopes, clamped to the admin's ceiling",
	"capabilities":              "ADO sign-in: requested capabilities, clamped to the admin's ceiling",
	"recheck":                   "setup status re-probe switch, honoured for operators only",
	"capability":                "internal route: the run token is the scope; the value is a capability name",
	"first_use":                 "internal route: the run token is the scope; the value is a mode",
	"method":                    "internal route: the proxy describing the agent's own request, under the run token",
	"path":                      "internal route: the proxy describing the agent's own request, under the run token",
	"repo":                      "internal route: the proxy describing the agent's own request, under the run token",
	"ref_class":                 "internal route: the proxy describing the agent's own request, under the run token",
	// #1197 L1a: none of these five names another principal's run, approval,
	// workspace or namespace — each is a closed enum or a value filter that
	// only narrows what ?owner=/?view= (queryIDMatrix's own "GET
	// /api/v1/runs?owner" row) already scoped the listing to.
	"decidable_by":   "GET /approvals: only \"me\" is accepted, which lists the PENDING approvals the caller may decide now (mayDecide over the caller's own runs and the runs of units a deciders rule governs); a hold the caller may not decide is left out whether it exists or not, so it names no entity and tells no one of a request they cannot decide (TestDecidableByMeOnlyDecidable, TestDecidersNonDecider404Identical)",
	"view":           "run/approval list scope switch (user|admin); the owner it resolves to is scoped separately (queryIDMatrix's ?owner row)",
	"status":         "run list state filter (active|ended|failed|killed|needs), a closed enum; narrows an already-scoped listing",
	"ended_within":   "run list end-time window filter, a closed enum; narrows an already-scoped listing, never widens it",
	"include_killed": "run list visibility flag (killedVisibleFor's 24h default); narrows/widens within an already-scoped listing",
	"no_end":         "run list filter for live runs with no end; narrows an already-scoped listing, never widens it",
	"service":        "run list filter for service runs; narrows an already-scoped listing, never widens it",
	"counts":         "run list switch (skip) that leaves the two hidden-count headers out; names no entity and changes no row of an already-scoped listing",
	"ended_after":    "run list cut (RFC 3339): the ended arm keeps only the rows that ended after it; narrows an already-scoped listing, never widens it",
	"workspace":      "run list exact-match filter (COALESCE(NULLIF(repo,''), workspace_path)); narrows an already-scoped listing, never widens it",
	"client":         "run list exact-match filter on the client a run's launcher declared; narrows an already-scoped listing, never widens it",
	"environment":    "run list exact-match filter on the environment a run's launcher declared; narrows an already-scoped listing, never widens it",
	"subject_type":   "Explain grid (security tier route): the grant subject kind asked about",
	"subject":        "Explain grid (security tier route): the grant subject asked about, over the table that tier already reads whole",
	"kinds":          "Explain grid (security tier route): capability kind names, a closed set",
	"runner":         "GET /machines/kept (super admin only, operatorOnly): a runner id narrowing the deployment-wide kept-machine list that tier already reads whole; a runner is shared infrastructure, not a principal's entity, and a member gets the router's 403 before it is read",
	"v":              "GET /branding/logo (anonymous): the logo's content digest, which only decides whether the answer is cached for good; it names no entity",
	// The Walls view's routes.
	"window": "GET /walls/topology: how far back the topology reads, a duration from 1m to 15m; it names no entity",
	"edges":  "GET /walls/topology: summary or full, how much edge detail the topology serves; it names no entity",
}

// queryParamDynamicReads names the parameters a function reads through a
// non-constant expression (parseAuditFilter loops over {since, until}). The
// guard records these names for that function instead of failing on the read.
var queryParamDynamicReads = map[string][]string{
	"parseAuditFilter": {"since", "until"},
}

// queryParamReads returns every (function, parameter) pair in this package's
// non-test source where a handler reads a query parameter: X.Get/Has("p") or
// X["p"] where X is `<expr>.URL.Query()`, a local assigned from one, or a
// url.Values parameter. A parameter spelled by a constant resolves through the
// package's string constants; one that cannot be resolved is reported, so the
// guard fails closed rather than silently skipping a read.
func queryParamReads(t *testing.T) map[string]map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	consts := map[string]string{}
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", n, err)
		}
		files = append(files, f)
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[id.Name], _ = strconv.Unquote(lit.Value)
						}
					}
				}
			}
		}
	}
	isQueryCall := func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Query" {
			return false
		}
		inner, ok := sel.X.(*ast.SelectorExpr)
		return ok && inner.Sel.Name == "URL"
	}
	isParseQueryCall := func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ParseQuery" {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && pkg.Name == "url"
	}
	out := map[string]map[string]bool{}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			vals := map[string]bool{}
			for _, fl := range fd.Type.Params.List {
				if sel, ok := fl.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Values" {
					for _, n := range fl.Names {
						vals[n.Name] = true
					}
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
					for i, rhs := range as.Rhs {
						if id, ok := as.Lhs[i].(*ast.Ident); ok && isQueryCall(rhs) {
							vals[id.Name] = true
						}
					}
				}
				// q, err := url.ParseQuery(r.URL.RawQuery): a strict parse that refuses what URL.Query drops.
				if as, ok := n.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && len(as.Lhs) == 2 && isParseQueryCall(as.Rhs[0]) {
					if id, ok := as.Lhs[0].(*ast.Ident); ok {
						vals[id.Name] = true
					}
				}
				return true
			})
			isValues := func(e ast.Expr) bool {
				if id, ok := e.(*ast.Ident); ok {
					return vals[id.Name]
				}
				return isQueryCall(e)
			}
			record := func(arg ast.Expr, pos token.Pos) {
				var p string
				switch a := arg.(type) {
				case *ast.BasicLit:
					p, _ = strconv.Unquote(a.Value)
				case *ast.Ident:
					p = consts[a.Name]
				}
				if p == "" && queryParamDynamicReads[fd.Name.Name] != nil {
					for _, d := range queryParamDynamicReads[fd.Name.Name] {
						if out[d] == nil {
							out[d] = map[string]bool{}
						}
						out[d][fd.Name.Name] = true
					}
					return
				}
				if p == "" {
					t.Errorf("%s: %s reads a query parameter this guard cannot resolve to a name — "+
						"spell it as a literal or a package string constant", fset.Position(pos), fd.Name.Name)
					return
				}
				if out[p] == nil {
					out[p] = map[string]bool{}
				}
				out[p][fd.Name.Name] = true
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if ok && (sel.Sel.Name == "Get" || sel.Sel.Name == "Has") && len(x.Args) == 1 && isValues(sel.X) {
						record(x.Args[0], x.Pos())
					}
				case *ast.IndexExpr:
					if isValues(x.X) {
						record(x.Index, x.Pos())
					}
				}
				return true
			})
		}
	}
	return out
}

func TestQueryParamIDsAreClassified(t *testing.T) {
	reads := queryParamReads(t)
	if len(reads["run_id"]) == 0 || len(reads["owner"]) == 0 {
		t.Fatalf("the source walk found no run_id/owner reads (%v) — the guard is blind, not the package clean", reads)
	}

	idReaders := map[string]map[string]bool{} // param -> readers stated by queryIDMatrix
	for key, row := range queryIDMatrix {
		_, param, ok := strings.Cut(key, "?")
		if !ok || len(row.readers) == 0 {
			t.Errorf("queryIDMatrix %q: key must be \"METHOD /pattern?param\" and readers non-empty", key)
			continue
		}
		if queryParamNotAnID[param] != "" {
			t.Errorf("%q is both an id row and in queryParamNotAnID — pick one", param)
		}
		if idReaders[param] == nil {
			idReaders[param] = map[string]bool{}
		}
		for _, fn := range row.readers {
			idReaders[param][fn] = true
			if !reads[param][fn] {
				t.Errorf("STALE queryIDMatrix %q: %s no longer reads ?%s= — remove it from readers", key, fn, param)
			}
		}
	}

	for _, param := range slices.Sorted(maps.Keys(reads)) {
		if queryParamNotAnID[param] != "" {
			continue
		}
		for _, fn := range slices.Sorted(maps.Keys(reads[param])) {
			if !idReaders[param][fn] {
				t.Errorf("UNCLASSIFIED query parameter: %s reads ?%s=. If it names another principal's run, "+
					"approval, workspace or namespace, add a queryIDMatrix row stating what a member naming a "+
					"FOREIGN one gets; otherwise add it to queryParamNotAnID with the reason", fn, param)
			}
		}
	}
	for _, param := range slices.Sorted(maps.Keys(queryParamNotAnID)) {
		if len(reads[param]) == 0 {
			t.Errorf("STALE queryParamNotAnID %q: nothing in the package reads it any more — remove it", param)
		}
	}

	// Every pinnedBy names a real test, and a delegated row cannot be empty.
	testFuncs := map[string]bool{}
	fset := token.NewFileSet()
	tests, _ := filepath.Glob("*_test.go")
	for _, n := range tests {
		src, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, n, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", n, err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				testFuncs[fd.Name.Name] = true
			}
		}
	}
	for key, row := range queryIDMatrix {
		if row.pinnedBy != "" && !testFuncs[row.pinnedBy] {
			t.Errorf("queryIDMatrix %q: pinnedBy %s does not exist in this package", key, row.pinnedBy)
		}
		if row.foreign == 0 && row.pinnedBy == "" {
			t.Errorf("queryIDMatrix %q is probed nowhere: set foreign, or name the test in pinnedBy", key)
		}
		route, _, _ := strings.Cut(key, "?")
		if _, ok := routeMatrix[route]; row.foreign != 0 && !ok {
			t.Errorf("queryIDMatrix %q is probed but %s is not a routeMatrix route", key, route)
		}
	}
}
