// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gooidctest "github.com/coreos/go-oidc/v3/oidc/oidctest"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// item 9: the chi.Walk-enumerated authorization matrix
//
// The router's ACTUAL routes are discovered at runtime via chi.Walk — never
// hand-listed. routeMatrix below classifies each one; TestAuthzMatrix fails
// on any discovered route missing a classification (and on any classified
// route the router no longer registers, so the table cannot go stale either).
// Per the brief: "six routes were missed by hand-listing across two drafts —
// the walk-enumeration is the point; hand-list nothing."
//
// Coverage boundary ONE: the SSH gateway (docs/SSH.md, internal/api/sshgateway.go)
// runs its OWN separate listener with its own authorization (sshAuth) —
// chi.Walk only ever sees wardynd's HTTP router, so it CANNOT discover or
// exercise SSH connections at all. A green TestAuthzMatrix says nothing
// about SSH authorization; sshgateway_test.go is that surface's own pin.
//
// Coverage boundary TWO: the UI-sandbox gateway (docs/UI-SANDBOXES.md,
// internal/api/uigateway.go). UIGatewayHandler is deliberately NOT mounted on
// this router — its routes must exist only on the second origin, and
// Server.Handler() 404s them (pinned by TestUIGateway_ConsoleOriginHasNoRelayRoutes).
// The consequence is the same as SSH's: chi.Walk cannot see it, so a green
// TestAuthzMatrix says NOTHING about relay authorization. That surface's own
// pins are the ticket/session tests in uigateway_test.go —
// EnterRejectsBadTickets, EnterRejectsNonOwnerTicket, EnterRequiresDeclaredApp,
// EnterRequiresRunningRun, RelayRequiresAValidSessionForThisRun.
//
// Both boundaries are named here because the failure mode is a READER's: a
// green matrix reads as "every route is classified", and without this it would
// be read that way for two surfaces it never touches.

// routeClass is the authorization tier a route sits behind.
type routeClass string

const (
	// classAdmin: only the SUPER admin role (or the admin token / local mode
	// ceiling) reaches the handler; a member AND a security_admin are both
	// refused with 403. Since 0.7 that second refusal is half the class's
	// meaning — see classSecurity.
	classAdmin routeClass = "admin"
	// classSecurity: the 0.7 SECOND admin tier (§B) — admin OR security_admin
	// reaches the handler (routes.go's securityOps group,
	// requireSecurityOperator), a member is refused with the BYTE-IDENTICAL
	// 403 classAdmin writes. The two admin classes are NOT a ladder: every
	// classAdmin route refuses a security_admin, so the split is only real if
	// BOTH directions are probed, which TestSecurityAdminRouteTier does over
	// this same table.
	//
	// 22 routes carry it: §B's 14 SEC of the 40 gated routes (sessions revoke ·
	// workspace approved-/denied-egress + record + promote-egress ·
	// site-config's two probes · permissions x4 · the two admin token twins ·
	// audit chain verify) plus /governance's 7 and §I's directory search, all
	// new in 0.7 and outside that count. Everything else gated stays classAdmin
	// — /policies writes and /access included, deliberately.
	classSecurity routeClass = "security"
	// classMember: any authenticated caller (admin or member) reaches the
	// handler; unauthenticated is refused with 401. Some member-class routes
	// SCOPE their response to the caller's own data internally (GET /runs,
	// GET /approvals, GET /audit, GET /setup/status) rather than refusing —
	// that scoping is exercised by each feature's own dedicated tests
	// (runs_policy_test.go-adjacent, approvals, audit, setup), not re-proven
	// here; this matrix's job is the coarse admit/refuse boundary.
	classMember routeClass = "member"
	// classUnit: the unit-admin tier (governance_scope.go). The member router behind requireUnitScope:
	// a security caller and a caller holding any unit-admin grant reach the handler, which then checks
	// its own target's scope; anyone else is refused with 403 unit_scope_denied, and unauthenticated
	// with 401. Per-route scope is pinned in TestUnitScopeMatrix.
	classUnit routeClass = "unit"
	// classOwner: owner-or-admin. The route names a specific run or approval
	// in its path; an admin (any entity) or the entity's own creator reaches
	// the handler, a foreign member is refused with the BYTE-IDENTICAL 404 a
	// missing entity gets (no existence oracle), and unauthenticated is
	// refused with 401.
	classOwner routeClass = "owner"
	// classAnonymous: no credential required at all (health/UI/OIDC bootstrap).
	classAnonymous routeClass = "anonymous"
	// Runner streams prove the registered Ed25519 key after WebSocket upgrade;
	// human/admin credentials do not authorize them. runner_stream_test.go
	// exercises the signature boundary over an actual connection.
	classRunnerStream routeClass = "runner_stream"
	// classInternal: gated by a run-scoped or ground-truth-scoped bearer
	// token (internalAuth / internalAuthGroundtruth) — NEITHER the admin
	// token NOR an SSO session satisfies it.
	classInternal routeClass = "internal"
	// classDevice: gated by deviceAuth alone — a `wdd_` device bearer whose
	// device IS the path's {id}. It authenticates a daemon, never a person, so
	// every human credential — the admin's included — is refused with 401, and
	// a live device token on another device's id gets 404, never 403.
	classDevice routeClass = "device"
	// classPortal: the token exchange (#1142), authenticated by a registered
	// portal's own credential alone. Every human credential — an admin's
	// session and the admin token included — is refused with 401.
	classPortal routeClass = "portal"
	// classSCIM: the identity provider's SCIM connector (scim_users.go), authenticated by its own
	// bearer alone. Every human credential, the admin token's included, is refused with 401, and a
	// SCIM-authenticated request is never an operator (neverOperator).
	classSCIM routeClass = "scim"
)

// routeEntity names which seeded fixture a classOwner route's path id(s) are
// substituted with. Irrelevant for every other class.
type routeEntity string

const (
	entityRun      routeEntity = "run"
	entityApproval routeEntity = "approval"
	// entityWorkspace is the 0048 ownership noun: a MEMBER-OWNED workspace
	// (owned_by = the member's principal). An operator-owned workspace is a
	// different case entirely — still admin-only to mutate — and is pinned by
	// workspace_owner_test.go rather than by this matrix.
	entityWorkspace routeEntity = "workspace"
	// entityComponent is a PERSON'S saved component (components.owner = the
	// caller's subject). There is no admin bypass on these (tierOwnerOnly): an
	// admin's own saved components are theirs like anyone's, and another
	// person's are nobody's to read or write through /me/components.
	entityComponent routeEntity = "component"
)

// ownerTier names WHICH ADMIN TIER an owner-scoped route's admin bypass belongs
// to. Required whenever class == classOwner, the same way entity already is.
//
// Why the table needed a third dimension. routeMatrix is what routes.go
// calls authoritative, and classAdmin/classSecurity carry the tier so that a
// route wired to the wrong predicate reddens TestSecurityAdminRouteTier.
// classOwner carried none, so all 16 owner-scoped routes were SKIPPED by that
// test — and the 0.7 invariant they most need is exactly the one it enforces:
// the tiers DO NOT NEST, so "may an admin bypass ownership here" has two
// different answers depending on whether the bypass is inspect-or-stop
// (ownsRunOrAdmin, isSecurityOperator) or something the super admin reserves (a
// live PTY, a recording replay, a workspace write). Executed on the unfixed
// tree: a NEW owner-scoped route wired to the WIDE predicate and classified
// {classOwner, entityRun} passed both matrix tests while answering 200 to a
// security_admin on a foreign run.
type ownerTier string

const (
	// tierSuper: the admin bypass on this route is the SUPER admin's alone. A
	// security_admin reading a FOREIGN entity gets the byte-identical 404 a
	// non-owner gets — no existence oracle, and no ladder.
	tierSuper ownerTier = "super"
	// tierSecurity: the bypass extends to the security tier, deliberately —
	// inspect-or-stop is that tier's warrant (helpers.go's ownsRunOrAdmin).
	tierSecurity ownerTier = "security"
	// tierOwnerOnly: NO admin bypass at all, not even the super admin —
	// stricter than tierSuper. A SUPER admin AND a security_admin both get
	// the byte-identical 404 a non-owner gets on a FOREIGN entity (helpers.go's
	// ownsRun). Exists for a route with no security or incident-response
	// warrant behind it at all (PATCH /runs/{id}/title, #1197 L2 — a display
	// field, not a lease, a live PTY or a workspace write).
	tierOwnerOnly ownerTier = "owner-only"
	// tierEntry: interactive entry to a run (#1476). A SUPER admin on a FOREIGN
	// run gets a 403 run_owner_only (they can already see the run, so there is
	// no existence to hide); a security_admin and a non-owning member get the
	// byte-identical 404, as on tierSuper.
	tierEntry ownerTier = "entry"
)

type classifiedRoute struct {
	class  routeClass
	entity routeEntity
	// ownerTier is required for classOwner and meaningless elsewhere; the
	// classOwner arm of TestAuthzMatrix fatals on a route that omits it, the
	// same way it already does for a missing entity.
	ownerTier ownerTier
	// body overrides bodyFor's generic "{}" for routes whose AUTHORIZATION —
	// not merely their shape validation — depends on what is in the request.
	// The generic body is normally the right probe precisely because a handler
	// is expected to fail on shape AFTER authorization ran; a route whose
	// predicate reads a request field is the exception, and probing it with
	// "{}" asserts nothing about the tier it is classified as.
	body string
}

// composedProfileProbeBody is a composed profile on the deployment default: no base, an empty overlay.
const composedProfileProbeBody = `{"name":"composed-probe","overlay":{}}`

// routeMatrix is keyed exactly as chi.Walk reports a route: "METHOD /pattern".
// Built from the ground-truth dump of a maximally-configured server (every
// conditional route mounted: OIDC, Secrets, RecordingStore all wired) — see
// the method comment on TestAuthzMatrix for how to regenerate it if this ever
// needs re-verifying against the live router.
var routeMatrix = map[string]classifiedRoute{
	// anonymous
	"GET /": {class: classAnonymous},
	// The console SPA, registered INSTEAD of "GET /" when a UIDir is set —
	// which the shipped image does (ENV WARDYN_UI_DIR=/srv/ui). Anonymous by
	// necessity: the console shell has to load before anyone can sign in. It is
	// mounted on the TOP-LEVEL router, outside every auth group and after the
	// whole /api/v1 tree, so it can shadow nothing; mountUI's rooted clean of
	// the path is what keeps it from serving outside the directory.
	"GET /*":       {class: classAnonymous},
	"GET /healthz": {class: classAnonymous},
	"GET /readyz":  {class: classAnonymous},
	// Public keys only, fetched by an AI gateway that holds no Wardyn credential;
	// with no key it answers as a path no route holds (handleGatewayJWKS). Walked on
	// the console's router; a headless one serves it from mountUI's NotFound.
	"GET /.well-known/wardyn-experimental/gateway-jwks.json":     {class: classAnonymous},
	"GET /.well-known/wardyn-experimental/gateway-client-ca.pem": {class: classAnonymous},
	"GET /auth/login":    {class: classAnonymous},
	"GET /auth/callback": {class: classAnonymous},
	// Hybrid enrolment: a laptop's first boot holds no credential yet, only the
	// single-use enrolment token in its BODY, so the route is anonymous by
	// necessity and rate-limited per TCP peer instead (handleDeviceEnrol).
	"POST /api/v1/devices/enrol":         {class: classAnonymous},
	"POST /api/v1/runners/register":      {class: classAnonymous},
	"POST /api/v1/inbound/exchange":      {class: classAnonymous}, // a provider token is the credential, read from the body; rate-limited per address
	"POST /api/v1/runners/tokens":        {class: classAdmin},
	"POST /api/v1/me/runners/tokens":     {class: classMember},
	"POST /api/v1/me/runners/{id}/claim": {class: classMember},
	"DELETE /api/v1/runners/{id}":        {class: classSecurity},
	// 0.9.3 organization runners: the org mint, the org claim and the trust class write (runner_registration.go).
	"POST /api/v1/runners/org-tokens":     {class: classSecurity},
	"POST /api/v1/runners/{id}/claim-org": {class: classSecurity},
	"PUT /api/v1/runners/{id}/trust":      {class: classSecurity},
	// Walls for a runner (runner_walls.go): a person's runner's on the /me routes, its owner's alone inside
	// the handler; an organisation's runner's on the security tier.
	"GET /api/v1/me/runners/{id}/walls":    {class: classMember},
	"PUT /api/v1/me/runners/{id}/walls":    {class: classMember},
	"DELETE /api/v1/me/runners/{id}/walls": {class: classMember},
	"GET /api/v1/runners/{id}/walls":       {class: classSecurity},
	"PUT /api/v1/runners/{id}/walls":       {class: classSecurity},
	"DELETE /api/v1/runners/{id}/walls":    {class: classSecurity},
	"PUT /api/v1/runners/{id}/labels":      {class: classSecurity},
	"POST /api/v1/runs/{id}/node-record":   {class: classSecurity},
	"PUT /api/v1/runners/{id}":             {class: classSecurity},
	"DELETE /api/v1/me/runners/{id}":       {class: classMember},
	"GET /api/v1/runners/{id}/stream":      {class: classRunnerStream},
	// The runners management routes (runner_inventory.go): the inventory, the unused registration
	// tokens and the runners switch are the security tier's to read; the switch is written by SUPER.
	// The /me reads scope to the caller's own runners inside the handler.
	"GET /api/v1/runners":                {class: classSecurity},
	"GET /api/v1/runners/{id}":           {class: classSecurity},
	"GET /api/v1/runners/tokens":         {class: classSecurity},
	"DELETE /api/v1/runners/tokens/{id}": {class: classSecurity},
	"GET /api/v1/runners/settings":       {class: classSecurity},
	"PUT /api/v1/runners/settings":       {class: classAdmin},
	"PUT /api/v1/runners/{id}/drain":     {class: classAdmin},
	"DELETE /api/v1/runners/{id}/drain":  {class: classAdmin},
	"GET /api/v1/me/runners":             {class: classMember},
	"GET /api/v1/me/runners/{id}":        {class: classMember},
	// A folder-only runner's folders (run_computer_folder.go), the caller's own runner only.
	"GET /api/v1/me/runners/{id}/folders": {class: classMember},
	// The owner's change of their own runner's runs at once (runner_limits.go), scoped to the caller's
	// own runners inside the handler.
	"PUT /api/v1/me/runners/{id}": {class: classMember},
	// Runner pools (runner_pools.go): 501 until the pool storage lands. The
	// catalogue reads and the person's own runner membership and defaults are
	// member routes scoped to the caller's own data; organization pool writes,
	// their remote-hosted runner membership and the organisation default are
	// SUPER; the pool-use policy is the security tier.
	"GET /api/v1/runner-pools":                                 {class: classMember},
	"GET /api/v1/me/runner-pools":                              {class: classMember},
	"GET /api/v1/runner-pools/{id}":                            {class: classMember},
	"POST /api/v1/runner-pools":                                {class: classAdmin},
	"PUT /api/v1/runner-pools/{id}":                            {class: classAdmin},
	"DELETE /api/v1/runner-pools/{id}":                         {class: classAdmin},
	"GET /api/v1/runner-pools/{id}/members":                    {class: classMember},
	"PUT /api/v1/runner-pools/{id}/remote-runners/{rid}":       {class: classAdmin},
	"DELETE /api/v1/runner-pools/{id}/remote-runners/{rid}":    {class: classAdmin},
	"PUT /api/v1/runner-pools/{id}/runners/{runner}":           {class: classAdmin},
	"DELETE /api/v1/runner-pools/{id}/runners/{runner}":        {class: classAdmin},
	"PUT /api/v1/me/runner-pools/{id}/remote-runners/{rid}":    {class: classMember},
	"DELETE /api/v1/me/runner-pools/{id}/remote-runners/{rid}": {class: classMember},
	// Windows licence pools (windows_licences.go): SUPER, beside the runner-pool writes, reads with their writes;
	// a member reads only the images in pools they hold, on a path of their own.
	"GET /api/v1/windows-licence-pools":                           {class: classAdmin},
	"POST /api/v1/windows-licence-pools":                          {class: classAdmin},
	"GET /api/v1/windows-licence-pools/{id}":                      {class: classAdmin},
	"PUT /api/v1/windows-licence-pools/{id}":                      {class: classAdmin},
	"DELETE /api/v1/windows-licence-pools/{id}":                   {class: classAdmin},
	"GET /api/v1/windows-licence-pools/{id}/holders":              {class: classAdmin},
	"POST /api/v1/windows-licence-pools/{id}/holders":             {class: classAdmin},
	"DELETE /api/v1/windows-licence-pools/{id}/holders/{subject}": {class: classAdmin},
	"GET /api/v1/windows-licence-pools/{id}/seats":                {class: classAdmin},
	"GET /api/v1/me/windows-images":                               {class: classMember},
	// Remote-hosted runners (remote_runners.go): the operators read them and write the people policy
	// (held for a second human); only an admin renames one; a person lists the ones they may add.
	"GET /api/v1/remote-runners":                           {class: classSecurity},
	"GET /api/v1/remote-runners/{rid}":                     {class: classSecurity},
	"PUT /api/v1/remote-runners/{rid}":                     {class: classAdmin},
	"PUT /api/v1/remote-runners/{rid}/people-policy":       {class: classSecurity},
	"DELETE /api/v1/remote-runners/{rid}/people-policy":    {class: classSecurity},
	"GET /api/v1/me/remote-runners":                        {class: classMember},
	"POST /api/v1/me/runner-pools":                         {class: classMember},
	"PUT /api/v1/me/runner-pools/{id}":                     {class: classMember},
	"DELETE /api/v1/me/runner-pools/{id}":                  {class: classMember},
	"PUT /api/v1/me/runner-pools/{id}/runners/{runner}":    {class: classMember},
	"DELETE /api/v1/me/runner-pools/{id}/runners/{runner}": {class: classMember},
	"GET /api/v1/runner-pools/{id}/use-policy":             {class: classSecurity},
	"PUT /api/v1/runner-pools/{id}/use-policy":             {class: classSecurity},
	"DELETE /api/v1/runner-pools/{id}/use-policy":          {class: classSecurity},
	"GET /api/v1/runner-pool-defaults":                     {class: classMember},
	"PUT /api/v1/runner-pool-defaults":                     {class: classAdmin},
	"GET /api/v1/me/runner-pool-defaults":                  {class: classMember},
	"PUT /api/v1/me/runner-pool-defaults":                  {class: classMember},
	"DELETE /api/v1/me/runner-pool-defaults":               {class: classMember},
	// Organisation sites (0.11): members read them; the writes are SUPER, beside the runner-pool writes; the
	// drives-at-a-site list is the security tier, as GET /drives is.
	"GET /api/v1/org-sites":                 {class: classMember},
	"GET /api/v1/org-sites/{id}":            {class: classMember},
	"GET /api/v1/org-sites/drives":          {class: classSecurity},
	"POST /api/v1/org-sites":                {class: classAdmin},
	"PUT /api/v1/org-sites/{id}":            {class: classAdmin},
	"DELETE /api/v1/org-sites/{id}":         {class: classAdmin},
	"DELETE /api/v1/run-inputs/{id}":        {class: classMember},
	"POST /api/v1/run-inputs":               {class: classMember},
	"PUT /api/v1/runner-pools/{id}/site":    {class: classAdmin},
	"DELETE /api/v1/runner-pools/{id}/site": {class: classAdmin},
	"PUT /api/v1/drives/{id}/site":          {class: classAdmin},
	"DELETE /api/v1/drives/{id}/site":       {class: classAdmin},
	// Workloads (0.10): each route acts on the caller's own workloads (?owner= for a sponsor or the
	// security tier); a binding is standing authority over a service identity, the security tier's.
	"PUT /api/v1/workloads/{name}":          {class: classMember},
	"GET /api/v1/workloads":                 {class: classMember},
	"GET /api/v1/workloads/{name}":          {class: classMember},
	"GET /api/v1/workloads/{name}/history":  {class: classMember},
	"DELETE /api/v1/workloads/{name}":       {class: classMember},
	"POST /api/v1/workloads/{name}/restart": {class: classMember},
	"POST /api/v1/workloads/{name}/preview": {class: classMember},
	"POST /api/v1/workload-bindings":        {class: classSecurity},
	"GET /api/v1/workload-bindings":         {class: classSecurity},
	"DELETE /api/v1/workload-bindings/{id}": {class: classSecurity},
	// A workload's policy pin: the caller's own workload only, as the apply.
	"PUT /api/v1/workloads/{name}/policy-pin":    {class: classMember},
	"DELETE /api/v1/workloads/{name}/policy-pin": {class: classMember},
	// Console branding (#1125): the sign-in page draws the brand before anyone
	// has signed in, so its read and the logo it names are anonymous. The
	// read is the public subset only (TestBrandingAnonymousReadIsThePublicSubset).
	"GET /api/v1/branding":      {class: classAnonymous},
	"GET /api/v1/branding/logo": {class: classAnonymous},

	// admin (SUPER only: a security_admin is refused here too)
	"GET /metrics":                           {class: classAdmin},
	"POST /api/v1/setup/onboarding-complete": {class: classAdmin},
	// The organisation's components: admin-authored content that reaches hosts and
	// carries the operator's credential. Who may ATTACH one is the permission kind
	// `component`, per row, not this tier.
	"GET /api/v1/components":         {class: classAdmin},
	"PUT /api/v1/components/{id}":    {class: classAdmin},
	"DELETE /api/v1/components/{id}": {class: classAdmin},
	// The kubectl row's service-account token, written into the operator namespace.
	"PUT /api/v1/components/{id}/kubectl-token": {class: classAdmin},

	// The stored-policy WRITES stay SUPER even though /governance's profile
	// authoring is classSecurity (§B, decided): a stored run_policy is
	// selectable CONTENT, so a SEC write path here would re-open the credential
	// mint through a side door — author a policy pairing an operator secret
	// with attacker egress, then simply select it. The policy READS are
	// classMember below (redacted for anyone outside the security tier).
	"POST /api/v1/policies":        {class: classAdmin},
	"PUT /api/v1/policies/{id}":    {class: classAdmin},
	"DELETE /api/v1/policies/{id}": {class: classAdmin},
	// Launch presets bundle selectable content the same way, so their writes
	// are SUPER too; the reads are classMember, narrowed by user type.
	"PUT /api/v1/presets/{name}":    {class: classAdmin},
	"DELETE /api/v1/presets/{name}": {class: classAdmin},
	// Library sources + base images: supply-chain admission, SUPER.
	"POST /api/v1/sources":           {class: classAdmin},
	"POST /api/v1/sources/{id}/scan": {class: classAdmin},
	"DELETE /api/v1/sources/{id}":    {class: classAdmin},
	// Base images: the security tier registers, checks again and deletes PREWRAPPED images only
	// (design final §3); each handler refuses it every other kind (TestPrewrappedSecurityAdminKindOnly).
	"POST /api/v1/base-images":            {class: classSecurity, body: `{"kind":"prewrapped","image":"ghcr.io/acme/x@sha256:` + strings.Repeat("0", 64) + `"}`},
	"POST /api/v1/base-images/{id}/check": {class: classSecurity},
	"DELETE /api/v1/base-images/{id}":     {class: classSecurity},
	// Windows images (windows_licences.go): the security tier registers, renames, moves and retires them, beside
	// the base images.
	"GET /api/v1/windows-images":         {class: classSecurity},
	"POST /api/v1/windows-images":        {class: classSecurity},
	"GET /api/v1/windows-images/{id}":    {class: classSecurity},
	"PUT /api/v1/windows-images/{id}":    {class: classSecurity},
	"DELETE /api/v1/windows-images/{id}": {class: classSecurity},
	// The workspace routes that BIND CREDENTIAL MATERIAL or WRITE THE HOST.
	// Their egress-decision siblings (approved-/denied-egress, promote-egress)
	// are classSecurity below — same handler file, same scopedWorkspaceWrite
	// helper, different tier, decided at the router.
	"PUT /api/v1/workspaces/{id}/llm-cred":     {class: classAdmin},
	"PUT /api/v1/workspaces/{id}/requirements": {class: classAdmin},
	// THE OPERATOR-TOPOLOGY READS. Their WRITES were already classAdmin and the
	// reads were classMember — a split made by VERB rather than by what the
	// document carries. GET /site-config returns the same whole document the
	// PUT above is classAdmin for "integration credential refs included": the
	// upstream-proxy secret ref, every integrations[].secrets[].secret_name,
	// and the internal proxy / SCM / artifact hostnames. A Source row carries
	// Locator (the host filesystem path of a local_dir source) and requirement
	// keys spelled `secret:<name>` / `egress:<host>`; a BaseImageEntry carries
	// the internal registry ref and the bootstrap URLs in Steps. No secret
	// VALUES — those are write-only — so this is a target list rather than a
	// key, handed to the whole member tier by routes the console called on page
	// load. Nothing member-facing consumes them (the console has no client
	// method for /sources or /base-images at all, and both /site-config callers
	// already tolerate a null), which is why the fix is one router line each
	// rather than three response projections.
	"GET /api/v1/site-config":  {class: classAdmin},
	"GET /api/v1/sources":      {class: classAdmin},
	"GET /api/v1/sources/{id}": {class: classAdmin},
	"GET /api/v1/base-images":  {class: classSecurity}, // prewrapped rows only for the security tier (final §3)
	// The count the console shows before Local MCP servers is saved as Off. It names organisation templates, so it
	// is GET /site-config's tier.
	"GET /api/v1/site-config/local-mcp-usage": {class: classAdmin},
	// RECORD, by that same criterion. It reads like an egress-decision sibling
	// (it is how the hosts promote-egress promotes get observed) and was
	// classified with them, but it LAUNCHES an interactive sandbox rather than
	// writing a list: open egress by default, the workspace's local_dir
	// bind-mounted read-write, the clone credential minted, the workspace's
	// required secrets folded into proxy injections, the operator's LLM
	// credential attached — and the run stamped CreatedBy = the caller, which
	// walked straight through handleAttachTicket's strict foreign-run guard and
	// yielded a PTY in a sandbox holding another member's files. Pinned by
	// TestRecordWorkspaceIsSuperAdminOnly (security_admin_test.go).
	"POST /api/v1/workspaces/{id}/record": {class: classAdmin},
	// Offboarding (O6): admin-only, and gated by requireOperator rather than in
	// the handler precisely so the member refusal is a CONSTANT 403 that never
	// varies with whether the named workspace exists.
	"POST /api/v1/workspaces/{id}/reassign":          {class: classAdmin},
	"POST /api/v1/workspaces/{id}/env-as-code/write": {class: classAdmin},
	// The PUT replaces the WHOLE site-config document, integration credential
	// refs included — so it stays SUPER while its two non-mutating probes go
	// classSecurity. A SEC-writable per-field subset needs per-field authz
	// (phase 2), not a second gate on the same full-document write.
	"PUT /api/v1/site-config": {class: classAdmin},
	// Workspace providers (0.7.2) — the git-provider policy and storage
	// ceilings, stored as a sub-object of the same site-config singleton. BOTH
	// verbs are SUPER for the sibling GET's reason: a provider's base URLs name
	// the org's forge hosts and org paths, which is corporate topology, and the
	// member tier is served the provider KIND in a refusal instead.
	"GET /api/v1/workspace-providers": {class: classAdmin},
	"PUT /api/v1/workspace-providers": {class: classAdmin},
	// #1428's organisation check on a minted_pat row: SUPER beside the rows it
	// checks, and it creates tokens in the caller's own name.
	"POST /api/v1/workspace-providers/git/{id}/org-check": {class: classAdmin},
	// #1449: the newest policy-blocked mint refusal on a row names a person other
	// than the caller, so it is SUPER beside the check that explains it.
	"GET /api/v1/workspace-providers/git/{id}/ado-pat-refusal": {class: classAdmin},
	// The agent roster (0.7.2) — which agents this deployment offers, the lane
	// each reaches its model on, and (under per_user) the org's AWS access portal
	// URL. SUPER for the sibling block's reason: it names the org's model-provider
	// choices and its IdP. The member tier is served a DIFFERENT, narrower
	// document — SetupStatus.harnesses' enabled/mechanism/credential_source —
	// which carries no start URL.
	"GET /api/v1/agent-providers": {class: classAdmin},
	"PUT /api/v1/agent-providers": {class: classAdmin},
	// The assistant's settings (0.11.0): which model providers may serve the Compose and Review purposes,
	// SUPER for the model providers' reason. The availability read is any signed-in person's.
	"GET /api/v1/assistant/settings": {class: classAdmin},
	"PUT /api/v1/assistant/settings": {class: classAdmin},
	"GET /api/v1/me/assistant":       {class: classMember},
	// The assistant's sessions: each is the signed-in person's own, and anyone else's {id} answers 404, as a
	// missing one does, so a member reaches only their own.
	"POST /api/v1/assistant/preview":                {class: classMember},
	"POST /api/v1/assistant/sessions":               {class: classMember},
	"POST /api/v1/assistant/sessions/{id}/messages": {class: classMember},
	"POST /api/v1/assistant/sessions/{id}/edits":    {class: classMember},
	// The person's last confirmation of a repository draft's files: the session's owner's own, another's {id} is 404.
	"POST /api/v1/assistant/sessions/{id}/build-files/confirm": {class: classMember},
	"GET /api/v1/assistant/sessions/{id}/events":               {class: classMember},
	"DELETE /api/v1/assistant/sessions/{id}":                   {class: classMember},
	// The checks strip and the replay: the signed-in person's own checks, with no session and no model.
	"POST /api/v1/assistant/checks": {class: classMember},
	"POST /api/v1/assistant/replay": {class: classMember},
	// The tools for a person's own agent, on a session or an assistant token: the signed-in person's own reads.
	"GET /api/v1/assistant/tools":         {class: classMember},
	"POST /api/v1/assistant/tools/{name}": {class: classMember},
	// Model providers (0.8): gateway addresses, the AWS access portal and
	// account pins. SUPER for the agent roster's reason; the member tier is
	// served SetupStatus.model_providers instead, which carries none of them.
	"GET /api/v1/model-providers":      {class: classAdmin},
	"PUT /api/v1/model-providers":      {class: classAdmin},
	"PUT /api/v1/integrations/{id}":    {class: classAdmin},
	"DELETE /api/v1/integrations/{id}": {class: classAdmin},

	// The service grant's secret and removal routes, and the clean-up retry: operatorOnly beside the provider
	// routes (provider_service_grant_routes.go).
	"PUT /api/v1/model-providers/{id}/service-grant/secret":           {class: classAdmin},
	"POST /api/v1/model-providers/{id}/service-grant/key":             {class: classAdmin},
	"DELETE /api/v1/model-providers/{id}/service-grant/secret":        {class: classAdmin},
	"POST /api/v1/model-providers/{id}/service-grant/secret/promote":  {class: classAdmin},
	"DELETE /api/v1/model-providers/{id}/service-grant/secret/staged": {class: classAdmin},
	"DELETE /api/v1/model-providers/{id}/service-grant":               {class: classAdmin},
	"POST /api/v1/service-grant-cleanups/{uid}/retry":                 {class: classAdmin},
	// A model provider's secret-backed header value: its write and delete, operatorOnly beside the service grant's.
	"PUT /api/v1/model-providers/{id}/headers/{name}/secret":    {class: classAdmin},
	"DELETE /api/v1/model-providers/{id}/headers/{name}/secret": {class: classAdmin},
	// Access / role mappings (migration 0051, Phase 2 lane A): the console's
	// Getting Started -> People editor over the store half of
	// internal/auth/oidc's RoleMappingSource. SUPER-only, including BOTH reads,
	// and the contrast with /permissions (classSecurity below) is the point: a
	// security admin who could write role mappings would map themselves to
	// admin, and the GET leaks the operator-email target list. This bounds who
	// derives admin AT ALL, a bigger blast radius than any capability.
	"GET /api/v1/access":                  {class: classAdmin},
	"POST /api/v1/access/mappings":        {class: classAdmin},
	"DELETE /api/v1/access/mappings/{id}": {class: classAdmin},
	"POST /api/v1/access/preview":         {class: classAdmin},
	// Operator-triggered sandbox sweep. SUPER for HOST reach and blast radius —
	// it drives the runner (Status + StopSandbox) plus the credential revoke
	// cascade across every run in the deployment from one call, and the host is
	// one of the three axes securityOps never gets.
	//
	// It is not justified by reach into runs: the sweep skips every non-terminal
	// run (it reaps the sandbox of runs that have already ended), and the
	// security tier can stop a foreign run, on purpose — ownsRunOrAdmin is
	// isSecurityOperator, so kill admits it on any run. See
	// TestSecurityAdminCanStopAForeignRun below and routes.go's own note.
	"POST /api/v1/admin/sandboxes/sweep": {class: classAdmin},
	// Releasing the person's Docker volumes held since the 0.10.2 upgrade: SUPER, it answers for every person's
	// drives and states that every older server is stopped.
	"POST /api/v1/admin/drives/legacy-docker/release": {class: classAdmin},
	"GET /api/v1/admin/runs/proxy-window":             {class: classAdmin},
	"POST /api/v1/admin/runs/restart":                 {class: classAdmin},
	// Re-opening a person's identity row to another sign-in principal (the Entra
	// app re-registration remedy): it decides who a sign-in becomes, the same
	// reach the role mappings above are SUPER for.
	"POST /api/v1/admin/identities/{id}/unbind": {class: classAdmin},
	// Minting a device enrolment token creates a credential, so it is SUPER;
	// the inventory and the revoke are the inventory-then-revoke pair /tokens
	// already puts on the security tier (classSecurity below).
	"POST /api/v1/admin/devices/enrolment-tokens": {class: classAdmin},
	// Branding is org-wide presentation config, the site-config PUT's tier.
	"PUT /api/v1/branding/settings":    {class: classAdmin},
	"DELETE /api/v1/branding/settings": {class: classAdmin},

	// security (0.7 §B: admin or security_admin; a member still 403s)
	// The admin twins of /me/tokens: the deployment-wide inventory names other
	// humans, and revoke-any is the remediation path for a token whose owner was
	// demoted or has left (migration 0045's stamp ceiling). Incident response,
	// and neither hands the caller reach — the inventory returns metadata, the
	// DELETE only subtracts.
	"GET /api/v1/tokens":         {class: classSecurity},
	"DELETE /api/v1/tokens/{id}": {class: classSecurity},
	// Links an admin-minted token to the service identity that replaces it (#1508). It writes one row and
	// revokes nothing, on the tier of the revoke it precedes.
	"POST /api/v1/tokens/{id}/move": {class: classSecurity},
	// The device twins of the two token routes above: see an enrolled laptop,
	// cut it off. Neither hands the caller reach — the inventory carries no
	// credential material and the revoke only subtracts.
	"GET /api/v1/admin/devices":         {class: classSecurity},
	"DELETE /api/v1/admin/devices/{id}": {class: classSecurity},
	// The same pair for enrolment tokens not yet redeemed: the list carries
	// neither the token nor its hash, and the revoke only subtracts.
	"GET /api/v1/admin/devices/enrolment-tokens":         {class: classSecurity},
	"DELETE /api/v1/admin/devices/enrolment-tokens/{id}": {class: classSecurity},
	// Offboarding (CS-5): erase every credential one person holds. It only
	// subtracts, and names no value back — the same shape as the revokes above.
	"DELETE /api/v1/people/{principal}/credentials": {class: classSecurity},
	"DELETE /api/v1/people/{principal}/ssh-keys":    {class: classSecurity},
	// #1157: a person set up before their first sign-in. The mint route stays on
	// the security tier so a non-admin is refused as ever; the handler refuses
	// every caller since #1477 (no role creates a token that acts as another
	// person), so this pin is about who reaches the refusal, not who may mint.
	"GET /api/v1/people":                     {class: classSecurity},
	"POST /api/v1/people":                    {class: classSecurity},
	"POST /api/v1/people/{principal}/tokens": {class: classSecurity},
	"GET /api/v1/people/{principal}/tokens":  {class: classSecurity},
	// 0.9 invitations (#1508): the admin half is the security tier, the claim the signed-in person's.
	"POST /api/v1/people/{principal}/invitations": {class: classSecurity},
	"GET /api/v1/people/{principal}/invitations":  {class: classSecurity},
	"GET /api/v1/invitations":                     {class: classSecurity},
	"DELETE /api/v1/invitations/{id}":             {class: classSecurity},
	// 0.8.6: the person erasure (ar-l1.4). Security tier, like the credential erase
	// it generalises: it removes reach and returns no record's content.
	"POST /api/v1/people/{principal}/erasure": {class: classSecurity},
	// 0.8.6: the SCIM card's read (scim-a7): who is deactivated, which leaver steps are stuck on what
	// error, and which purged people's drives are still to reclaim. Names, steps and errors, read-only.
	"GET /api/v1/scim/status": {class: classSecurity},
	// The portal's own lifecycle (person_suspend.go, person_purge.go, portal_lifecycle.go): suspending a person
	// issuer portals introduced, the reads that find one and the portal's status view are the security tier; the
	// undo of a cut and the permanent purge are the super admin's alone.
	"GET /api/v1/people/portal-person":           {class: classSecurity},
	"GET /api/v1/people/{principal}/portals":     {class: classSecurity},
	"POST /api/v1/people/{principal}/suspend":    {class: classSecurity},
	"POST /api/v1/people/{principal}/reactivate": {class: classAdmin},
	"POST /api/v1/people/{principal}/purge":      {class: classAdmin},
	"GET /api/v1/admin/portal-lifecycle/status":  {class: classSecurity},
	// Its companion (CS-6, design K5-A): who holds a credential for which model
	// provider, added and last used. Metadata only, never a value.
	"GET /api/v1/model-providers/credentials": {class: classSecurity},
	// The workspace EGRESS-DECISION lane. Deciding which hosts a workspace's
	// runs may reach is the same authority as deciding an egress approval, and
	// promote-egress is literally its bulk form.
	// record itself is classAdmin above: it LAUNCHES the sandbox whose
	// observations promote-egress promotes, and launching is not deciding.
	"PUT /api/v1/workspaces/{id}/approved-egress":               {class: classSecurity},
	"PUT /api/v1/workspaces/{id}/owning-unit":                   {class: classSecurity},
	"PUT /api/v1/components/{id}/owning-unit":                   {class: classSecurity},
	"PUT /api/v1/workspaces/{id}/denied-egress":                 {class: classSecurity},
	"POST /api/v1/workspaces/{id}/record/{task}/promote-egress": {class: classSecurity},
	// Non-mutating: they launch a throwaway probe sandbox and answer "does the
	// baseline this deployment already declares actually work" — evidence, not
	// configuration. The PUT they probe stays classAdmin above.
	"POST /api/v1/site-config/test-proxy":    {class: classSecurity},
	"POST /api/v1/site-config/test-redirect": {class: classSecurity},
	// The org allow/denylist primitive. Delegable ONLY because of the
	// no-capability-reaches-admin invariant (capAllowed/capGranted
	// short-circuit on isOperator alone) — pinned by
	// TestCapabilityGrantsNeverReachTheAdminTier, without which handing this
	// tier the grant table would be a self-promotion primitive.
	"GET /api/v1/permissions":                {class: classSecurity},
	"POST /api/v1/permissions/grants":        {class: classSecurity},
	"DELETE /api/v1/permissions/grants/{id}": {class: classSecurity},
	"PUT /api/v1/permissions/enforcement":    {class: classSecurity},
	// The egress baseline lowers grades, so it is a governance write: security tier, four-eyes covered.
	"GET /api/v1/governance/egress-baseline":                         {class: classSecurity},
	"PUT /api/v1/governance/egress-baseline":                         {class: classSecurity},
	"GET /api/v1/governance/list-sources":                            {class: classSecurity},
	"PUT /api/v1/governance/list-sources/{name}":                     {class: classSecurity},
	"DELETE /api/v1/governance/list-sources/{name}":                  {class: classSecurity},
	"POST /api/v1/governance/list-sources/{name}/credentials":        {class: classSecurity},
	"PUT /api/v1/governance/list-sources/{name}/credential":          {class: classSecurity},
	"DELETE /api/v1/governance/list-sources/{name}/credentials/{id}": {class: classSecurity},
	"GET /api/v1/governance/boundary":                                {class: classSecurity},
	"PUT /api/v1/governance/boundary":                                {class: classSecurity},
	"GET /api/v1/governance/approval-counts":                         {class: classSecurity},
	"PUT /api/v1/governance/approval-counts":                         {class: classSecurity},
	"GET /api/v1/governance/recording":                               {class: classSecurity},
	"PUT /api/v1/governance/recording":                               {class: classSecurity},
	// A platform envelope names the groups a unit admin's group adds may apply for without a second
	// person, so it is security's to set; a unit admin gets security_admin_surface.
	"PUT /api/v1/governance/units/{id}/envelope":    {class: classSecurity},
	"DELETE /api/v1/governance/units/{id}/envelope": {class: classSecurity},
	// The dry run answers a unit admin for a unit or membership target in their units; the boundary
	// target stays the security tier's, inside the handler.
	"POST /api/v1/governance/dry-run": {class: classUnit},
	// Approval rules: the tier that decides tool calls writes them; four-eyes covers every write but a delete.
	"GET /api/v1/governance/approval-rules":           {class: classSecurity},
	"POST /api/v1/governance/approval-rules/dry-run":  {class: classSecurity},
	"PUT /api/v1/governance/approval-rules/{name}":    {class: classSecurity},
	"DELETE /api/v1/governance/approval-rules/{name}": {class: classSecurity},
	"POST /api/v1/governance/restrictions":            {class: classSecurity},
	"PUT /api/v1/governance/restrictions/{id}":        {class: classSecurity},
	"DELETE /api/v1/governance/restrictions/{id}":     {class: classSecurity},
	"GET /api/v1/agent-rules":                         {class: classSecurity},
	"PUT /api/v1/agent-rules/{harness}":               {class: classSecurity},
	"DELETE /api/v1/agent-rules/{harness}":            {class: classSecurity},

	"GET /api/v1/governance/credential-delivery": {class: classSecurity},
	"PUT /api/v1/governance/credential-delivery": {class: classSecurity},
	// "Available to" (#612): the restricted bit is a grant fact, on the same
	// tier as the grant rows that list who gets the value.
	"GET /api/v1/permissions/availability/{kind}/*": {class: classSecurity},
	"PUT /api/v1/permissions/availability/{kind}/*": {class: classSecurity},
	// Explain (#739): the same table read at a named subject, on the same tier.
	"GET /api/v1/permissions/explain": {class: classSecurity},
	// Cutting a compromised human's live sessions: the time-critical half of
	// incident response, and a revocation only ever SUBTRACTS reach.
	"POST /api/v1/sessions/revoke": {class: classSecurity},
	// The tamper-evidence verdict over the audit hash chain — the evidence this
	// tier's whole job rests on (§F promises them "verify the audit chain" in
	// words). Gated at all, unlike the two paginated /audit reads below, because
	// the verdict counts every row in the deployment: whole-fleet audit VOLUME
	// is the same disclosure that keeps /metrics admin-gated.
	"GET /api/v1/audit/chain/verify": {class: classSecurity},
	// The signed half of the same evidence: checkpoints, receipts and the keys that sign them. A receipt shows
	// other rows' hashes, so it is the security tier's like the sweep and the partition export it is projected as.
	"GET /api/v1/audit/receipt":         {class: classSecurity},
	"GET /api/v1/audit/checkpoints":     {class: classSecurity},
	"GET /api/v1/audit/receipt-keys":    {class: classSecurity},
	"GET /api/v1/audit/retention":       {class: classSecurity},
	"POST /api/v1/audit/retention/drop": {class: classSecurity},
	// Fleet capacity: configured reservations across every owner's runs. The security tier
	// can already list those runs (GET /runs?view=admin); members cannot.
	"GET /api/v1/admin/runs/capacity": {class: classSecurity},
	// Per-channel delivery health of the approval notifications: the tier that decides approvals reads it.
	"GET /api/v1/approval-notify/status":              {class: classSecurity},
	"POST /api/v1/approval-notify/channels/{id}/test": {class: classSecurity},
	// Where each link's post-quantum key exchange stands: the tier accountable for egress.tls.post_quantum and the SSH mode reads it.
	"GET /api/v1/post-quantum/posture": {class: classSecurity},

	// Governance profiles (migration 0052) — classSecurity: profile authoring
	// IS the security-admin duty (§A/§B reconciliation). Six of these registered
	// on operatorOnly when they shipped, before the tier existed, and this is
	// the widening they were waiting for. There is deliberately no member-safe
	// read: a member learns their OWN effective ceiling from GET
	// /policies/default, not from the whole assignment table. Authoring is not
	// self-exemption — effectiveCeiling short-circuits on isOperator, so a
	// security admin's own runs stay bound by whichever profile applies to them.
	//
	// The seventh, POST /governance/check, was BORN on this tier. It is a
	// READ that answers "which profile would bind these claims" by running
	// Store.ResolveGovernanceUnit — the enforcement path's own call — and it
	// is classSecurity for the reason the whole family is: the answer discloses
	// how the org's ceilings are assigned. A member is refused here and reads
	// their own ceiling from /policies/default instead, exactly as above.
	//
	// 0.10 moves all of them but the promotion to the unit-admin tier (classUnit): a unit admin
	// governs their units and nothing else, which each handler checks (TestUnitScopeMatrix). A plain
	// member is still refused at the door.
	"GET /api/v1/governance": {class: classUnit},
	// The two profile writes probe with a COMPOSED body (an overlay on the deployment default): what
	// the security tier admits is the composition members too, and a member is refused it by the
	// tier before the body is read.
	"POST /api/v1/governance/units":                       {class: classUnit, body: composedProfileProbeBody},
	"PUT /api/v1/governance/units/{id}":                   {class: classUnit, body: composedProfileProbeBody},
	"DELETE /api/v1/governance/units/{id}":                {class: classUnit},
	"POST /api/v1/governance/units/{id}/admins":           {class: classUnit},
	"DELETE /api/v1/governance/units/{id}/admins/{admin}": {class: classUnit},
	"PUT /api/v1/governance/units/{id}/deciders":          {class: classUnit},
	"GET /api/v1/governance/units/{id}/model-usage":       {class: classUnit},
	"POST /api/v1/governance/memberships":                 {class: classUnit},
	"DELETE /api/v1/governance/memberships/{id}":          {class: classUnit},
	"PUT /api/v1/governance/memberships/{id}":             {class: classUnit},
	"POST /api/v1/governance/memberships/{id}/promote":    {class: classSecurity},
	"POST /api/v1/governance/check":                       {class: classUnit},
	// The four-eyes routes (gov4-b1): the queue, one change, and the two decisions. On the unit-admin
	// tier at the door; which changes a caller may see or decide is the approver table's, inside
	// the handler (governance_changes_pg_test.go).
	"GET /api/v1/governance/changes":                  {class: classUnit},
	"GET /api/v1/governance/changes/{id}":             {class: classUnit},
	"GET /api/v1/governance/changes/{id}/impact":      {class: classUnit},
	"POST /api/v1/governance/changes/{id}/approve":    {class: classUnit},
	"POST /api/v1/governance/changes/{id}/reject":     {class: classUnit},
	"PUT /api/v1/governance/changes/{id}/note":        {class: classUnit},
	"DELETE /api/v1/governance/changes/{id}/approval": {class: classUnit},
	// The Walls view's routes.
	"GET /api/v1/walls/topology": {class: classUnit},
	"GET /api/v1/walls/stream":   {class: classUnit},
	// Requests (elevation, image): the member router, so a group decider reaches them; who may see or decide a request is the approver table's, inside the handler.
	"GET /api/v1/governance/requests":               {class: classMember},
	"POST /api/v1/governance/requests":              {class: classMember},
	"POST /api/v1/governance/requests/{id}/approve": {class: classMember},
	"POST /api/v1/governance/requests/{id}/reject":  {class: classMember},
	// User types (migration 0071_user_types): defining a type is the security
	// tier's duty, like a profile. Who IS a type is the /access routes'
	// (classAdmin). A member reads their own type from /me, never this list.
	"GET /api/v1/user-types":         {class: classSecurity},
	"POST /api/v1/user-types":        {class: classSecurity},
	"PUT /api/v1/user-types/{id}":    {class: classSecurity},
	"DELETE /api/v1/user-types/{id}": {class: classSecurity},
	// Key domains (migration 0121): the security tier, beside the credential erase.
	"GET /api/v1/key-domains":                                         {class: classSecurity},
	"PUT /api/v1/key-domains/assignments/{subject_type}/{subject}":    {class: classSecurity},
	"DELETE /api/v1/key-domains/assignments/{subject_type}/{subject}": {class: classSecurity},
	// User drives (migration 0054) — SPLIT (issue #168, 0.8). The three routes
	// that WRITE A HOST PATH (host_root) or a cluster storage class — creating,
	// updating, and removing the drive itself — stay classAdmin, and
	// the contrast with the seven /governance rows directly above is the tier
	// line in one pair: "never the host" is precisely what separates SUPER
	// from securityOps. The other three — granting an allocation, revoking
	// one, and previewing whose drive resolves — are classSecurity: none of
	// the three names a host path, and a security admin's authority over
	// drives was already the DenyUserDrive door in the profile editor, which
	// they reach through /governance. A member is refused on all seven and
	// learns about their OWN drive from /me.user_drive instead — the same
	// "your own answer, never the whole table" split the governance rows draw
	// against /policies/default. The list is classSecurity too (0.10, #2827):
	// read-only, host_root and storage_class withheld from a security admin.
	"GET /api/v1/drives":                {class: classSecurity},
	"POST /api/v1/drives":               {class: classAdmin},
	"PUT /api/v1/drives/{id}":           {class: classAdmin},
	"DELETE /api/v1/drives/{id}":        {class: classAdmin},
	"POST /api/v1/drives/grants":        {class: classSecurity},
	"DELETE /api/v1/drives/grants/{id}": {class: classSecurity},
	"POST /api/v1/drives/preview":       {class: classSecurity},
	// The DESTROY verb (#166), classAdmin like the four host-naming /drives
	// routes above, and for a sharper reason than any of them: it deletes a named person's stored
	// bytes and nothing undoes it. Deliberately NOT securityOps — the tier
	// line is "never the host", and this reaches the host's volumes and the
	// cluster's claims — and deliberately not member-reachable at any
	// distance: a member's own drive is theirs to fill, never theirs to drop.
	"POST /api/v1/drives/{id}/reclaim": {class: classAdmin},
	// People's own drives (member_drives_admin.go): the super admin's list and
	// delete, SUPER like reclaim because the delete destroys a person's bytes.
	"GET /api/v1/drives/member":           {class: classAdmin},
	"DELETE /api/v1/drives/member/{id}":   {class: classAdmin},
	"PUT /api/v1/drives/member/{id}/team": {class: classAdmin},
	// A drive kept on an organisation runner (drive_runner_places.go): SUPER, like the drive writes it sits beside.
	"GET /api/v1/drives/places":        {class: classAdmin},
	"PUT /api/v1/drives/{id}/place":    {class: classAdmin},
	"DELETE /api/v1/drives/{id}/place": {class: classAdmin},
	// People's kept machines (kept_machines.go): the super admin's list and delete, SUPER like the
	// member drives' because the delete destroys a person's files on their Mac.
	"GET /api/v1/machines/kept":         {class: classAdmin},
	"DELETE /api/v1/machines/kept/{id}": {class: classAdmin},
	// Directory autocomplete (§I) — classSecurity, and the contrast with the
	// four classAdmin /access routes above is the whole tier argument in one
	// pair: those decide who DERIVES admin, this one only READS the directory
	// so the security admin authoring an assignment can pick the group instead
	// of hand-typing its object GUID. Gated at all (not on r) because it
	// discloses org structure — names, emails, group membership — to whoever
	// can call it. Registered unconditionally, so an unwired connector answers
	// 503 here rather than disappearing from this walk.
	"GET /api/v1/access/directory/search": {class: classSecurity},

	// member (any authenticated human/token; internally scoped where the
	// handler itself narrows the response — see the classMember doc)
	"GET /api/v1/approvals":    {class: classMember},
	"GET /api/v1/audit":        {class: classMember},
	"GET /api/v1/audit/export": {class: classMember},
	"GET /api/v1/integrations": {class: classMember},
	"GET /api/v1/me":           {class: classMember},
	// #1197: the shell's nav-badge counts, scoped to the caller's own
	// view exactly as GET /runs?view=/GET /approvals are (handleMeAttention's
	// own doc) — classMember, not classOwner: there is no foreign-id path to
	// distinguish.
	"GET /api/v1/me/attention": {class: classMember},
	// The caller's own drive catalogue: only drives their own grants reach.
	"GET /api/v1/me/drives": {class: classMember},
	// A person creates and deletes their own drive (member_drives.go). The
	// handler refuses every caller that is not a person, and the delete's
	// owner predicate answers another person's id with the uniform 404.
	"POST /api/v1/me/drives":           {class: classMember},
	"DELETE /api/v1/me/drives/{id}":    {class: classMember},
	"POST /api/v1/me/drives/{id}/seed": {class: classMember},
	// A person lists and deletes their own kept machines (kept_machines.go). The handler refuses every
	// caller that is not a person, and the owner predicate answers another person's id with the uniform 404.
	"GET /api/v1/me/machines":         {class: classMember},
	"DELETE /api/v1/me/machines/{id}": {class: classMember},
	// The Support link the header shows every signed-in person (#1125).
	"GET /api/v1/branding/settings": {class: classMember},
	// /me/ssh-keys (SSH lane, C2): classMember, NOT classOwner — this is a
	// self-service registry scoped to the caller's OWN principal AT THE
	// STORE (sshkeys.go's package doc), same shape as GET/POST /secrets
	// above; a foreign fingerprint on the DELETE path is store-level
	// principal-scoped so it already answers store.ErrNotFound (404)
	// without needing an owner/foreign id pair here.
	"GET /api/v1/me/ssh-keys": {class: classMember},
	// This caller's own Azure DevOps access state (scmaccess.go, #386): the
	// same self-service shape as /me/ssh-keys above — scoped entirely to the
	// caller's own OIDC subject (computeSCMAccessRows), so a member reading only
	// their own answer discloses nothing about anyone else.
	"GET /api/v1/me/scm-access": {class: classMember},
	// The caller's own Azure DevOps token (ado_own_pat.go): own namespace only.
	"PUT /api/v1/me/scm/azure-devops/token":    {class: classMember},
	"DELETE /api/v1/me/scm/azure-devops/token": {class: classMember},
	// The caller's own GitHub token (gh_own_pat.go): own namespace only.
	"GET /api/v1/me/scm/github/tokens":   {class: classMember},
	"PUT /api/v1/me/scm/github/token":    {class: classMember},
	"DELETE /api/v1/me/scm/github/token": {class: classMember},
	// The per-user Azure DevOps sign-in (ado_entra.go): classMember, and for
	// the same reason as /me/ssh-keys above — a member signs in FOR
	// THEMSELVES. Both doors refuse a caller with no identity provider
	// subject, the capture is bound to that subject fail-closed, and the
	// credential is written under that principal's own namespace, so neither
	// route can reach anyone else's credential whatever tier the caller holds.
	"GET /api/v1/scm/azure-devops/signin":   {class: classMember},
	"GET /api/v1/scm/azure-devops/callback": {class: classMember},
	// The Azure Foundry capture's start door (azure_foundry_entra.go): the same
	// self-service shape. Its callback is the Azure DevOps callback above.
	"GET /api/v1/model-providers-entra/signin": {class: classMember},
	// A custom endpoint's own sign-in (endpoint_oidc.go): the same self-service shape. The door names a deployment
	// row, the callback is bound to the caller's session subject, and the capture lands in their own namespace only.
	"GET /api/v1/model-providers/{id}/oidc/sign-in": {class: classMember},
	"GET /api/v1/auth/provider-oidc/callback":       {class: classMember},
	// The Azure CLI component's capture (cli_azure_signin.go): the same
	// self-service shape and the same shared callback. A component the caller
	// may not attach answers as the run doors answer it.
	"GET /api/v1/components-entra/signin": {class: classMember},
	// The member's disconnect (ado_pat_console.go): the same self-service
	// shape. It revokes and forgets the CALLER's own tokens and sign-in only,
	// and a row the caller may not use answers as no row (D-6).
	"DELETE /api/v1/scm/azure-devops/connection": {class: classMember},
	// /me/tokens is the same self-service shape as /me/ssh-keys above:
	// classMember, principal-scoped AT THE STORE, so DELETE /me/tokens/{id}
	// answers a foreign id with store.ErrNotFound (404) without needing an
	// owner/foreign pair here. The token a member mints carries their own
	// stamped role, so minting one crosses no tier — see apiTokenAuth.
	"GET /api/v1/me/tokens":         {class: classMember},
	"POST /api/v1/me/tokens":        {class: classMember},
	"DELETE /api/v1/me/tokens/{id}": {class: classMember},
	// The claim answers 404 to anyone but its target, so the matrix's member probe sees a non-block.
	"GET /api/v1/me/invitations":             {class: classMember},
	"POST /api/v1/me/invitations/{id}/claim": {class: classMember},
	// 0.9 service identities (#1508): create, read, suspend and retire are the security tier (D17); the
	// sponsor's half is the signed-in person's, and answers 404 to anyone who is not the sponsor.
	"POST /api/v1/service-identities":                         {class: classSecurity},
	"GET /api/v1/service-identities":                          {class: classSecurity},
	"GET /api/v1/service-identities/{name}":                   {class: classSecurity},
	"PATCH /api/v1/service-identities/{name}":                 {class: classSecurity},
	"DELETE /api/v1/service-identities/{name}":                {class: classSecurity},
	"GET /api/v1/inbound-federation":                          {class: classSecurity},
	"PUT /api/v1/inbound-federation":                          {class: classSecurity},
	"POST /api/v1/inbound-trusts":                             {class: classSecurity},
	"GET /api/v1/inbound-trusts":                              {class: classSecurity},
	"GET /api/v1/inbound-trusts/{id}":                         {class: classSecurity},
	"DELETE /api/v1/inbound-trusts/{id}":                      {class: classSecurity},
	"GET /api/v1/me/service-identities":                       {class: classMember},
	"POST /api/v1/me/service-identities/{name}/tokens":        {class: classMember},
	"GET /api/v1/me/service-identities/{name}/tokens":         {class: classMember},
	"DELETE /api/v1/me/service-identities/{name}/tokens/{id}": {class: classMember},
	// A service identity's co-sponsors: the security tier adds and removes them.
	"POST /api/v1/service-identities/{name}/sponsors":               {class: classSecurity},
	"DELETE /api/v1/service-identities/{name}/sponsors/{principal}": {class: classSecurity},
	// Inbound federation: the sponsor's view, veto and confirm of an identity's trusts (#3787).
	"GET /api/v1/me/service-identities/{name}/inbound-trusts":               {class: classMember},
	"DELETE /api/v1/me/service-identities/{name}/inbound-trusts/{id}":       {class: classMember},
	"POST /api/v1/me/service-identities/{name}/inbound-trusts/{id}/confirm": {class: classMember},
	// /me/capabilities is the member-safe twin of GET /permissions above: it
	// answers only for the caller's OWN subjects (ListCapabilityGrantsFor), so
	// it sits on r like every other /me/* read, not operatorOnly.
	"GET /api/v1/me/capabilities": {class: classMember},
	// /me/run-layout is the same shape as /me/ssh-keys above: classMember, not
	// classOwner. It names no entity in its path — the STORE scopes it to the
	// caller's own principal, so there is no foreign row to 404 on.
	"GET /api/v1/me/run-layout": {class: classMember},
	"PUT /api/v1/me/run-layout": {class: classMember},
	// The same shape: the caller's own walls (personal_walls.go), keyed by their session.
	"GET /api/v1/me/walls":    {class: classMember},
	"PUT /api/v1/me/walls":    {class: classMember},
	"DELETE /api/v1/me/walls": {class: classMember},
	// The same shape again: the store scopes the list to the caller's own runs.
	"GET /api/v1/me/launch-intents": {class: classMember},
	"GET /api/v1/policies":          {class: classMember},
	"GET /api/v1/policies/default":  {class: classMember},
	"GET /api/v1/policies/{id}":     {class: classMember},
	// Run templates (template_routes.go). Every /templates route is a member route
	// whose handler scopes by the template's own scope (types.TemplateRoutes); a
	// template the caller cannot read is the missing-id 404, probed per route, scope
	// and caller by TestTemplateForeignIDIsTheMissingID404. POST /templates/import
	// validates a document and stores nothing. The grant that lets one person
	// publish to one group is SUPER.
	"GET /api/v1/templates":                           {class: classMember},
	"POST /api/v1/templates":                          {class: classMember},
	"POST /api/v1/templates/import":                   {class: classMember},
	"GET /api/v1/templates/{id}":                      {class: classMember},
	"GET /api/v1/templates/{id}/revisions/{revision}": {class: classMember},
	"PUT /api/v1/templates/{id}":                      {class: classMember},
	"DELETE /api/v1/templates/{id}":                   {class: classMember},
	"POST /api/v1/templates/{id}/copy":                {class: classMember},
	"POST /api/v1/templates/{id}/policy-check":        {class: classMember},
	"GET /api/v1/admin/template-group-admins":         {class: classAdmin},
	"PUT /api/v1/admin/template-group-admins":         {class: classAdmin},
	"DELETE /api/v1/admin/template-group-admins":      {class: classAdmin},
	"GET /api/v1/presets":                             {class: classMember},
	"GET /api/v1/presets/{name}":                      {class: classMember},
	"GET /api/v1/runs":                                {class: classMember},
	// Wall presets (wall_presets.go): member at the router, like /templates; the handler checks the
	// preset's scope with types.TemplateAuthorize, and one the caller cannot read is the missing 404.
	"GET /api/v1/wall-presets":         {class: classMember},
	"POST /api/v1/wall-presets":        {class: classMember},
	"GET /api/v1/wall-presets/{id}":    {class: classMember},
	"PUT /api/v1/wall-presets/{id}":    {class: classMember},
	"DELETE /api/v1/wall-presets/{id}": {class: classMember},
	// Repeating schedules (run_schedule_repeat.go): member at the router; the handler scopes to the owner, an
	// operator may list, pause and delete, and one the caller may not see is the missing 404.
	"GET /api/v1/run-schedules":              {class: classMember},
	"POST /api/v1/run-schedules":             {class: classMember},
	"POST /api/v1/run-schedules/{id}/pause":  {class: classMember},
	"POST /api/v1/run-schedules/{id}/resume": {class: classMember},
	"DELETE /api/v1/run-schedules/{id}":      {class: classMember},
	// PUT/DELETE moved here from classAdmin in 0.7 (migration `0050`,
	// per-principal secrets): self-service, scoped to the caller's OWN row at
	// the STORE (secretOwnerFromRequest) — same shape as /me/ssh-keys and
	// /me/tokens above. The own-row/other-owner/admin-?owner= scoping this
	// coarse matrix does not probe is secrets_test.go's job.
	"PUT /api/v1/secrets/{name}":    {class: classMember},
	"DELETE /api/v1/secrets/{name}": {class: classMember},
	"GET /api/v1/secrets":           {class: classMember},
	// #1510: the explicit routes. /me/secrets is the caller's own namespace for any role (a caller
	// with no verified person is refused inside the handler, TestExplicitSecrets_PersonalNeedsAPerson);
	// /shared-secrets is the operator namespace, operator tier.
	"GET /api/v1/me/secrets":               {class: classMember},
	"PUT /api/v1/me/secrets/{name}":        {class: classMember},
	"DELETE /api/v1/me/secrets/{name}":     {class: classMember},
	"GET /api/v1/shared-secrets":           {class: classAdmin},
	"PUT /api/v1/shared-secrets/{name}":    {class: classAdmin},
	"DELETE /api/v1/shared-secrets/{name}": {class: classAdmin},
	"GET /api/v1/setup/status":             {class: classMember},

	// Each person's own model-provider credential (0.8): the same self-service
	// shape, written into the caller's own namespace only. Who may reach a
	// given provider is model_provider_credentials_test.go's job.
	"PUT /api/v1/model-providers/{id}/credential":    {class: classMember},
	"DELETE /api/v1/model-providers/{id}/credential": {class: classMember},
	// Each person's own sign-in for a provider (MP-13): who may sign in to a
	// given provider is provider_signin_test.go's job.
	"POST /api/v1/model-providers/{id}/sign-in":        {class: classMember},
	"GET /api/v1/model-providers/{id}/sign-in":         {class: classMember},
	"POST /api/v1/model-providers/{id}/sign-in/choice": {class: classMember},
	"PUT /api/v1/model-providers/{id}/sign-in":         {class: classMember},
	"POST /api/v1/components/{id}/sign-in":             {class: classMember},
	"GET /api/v1/components/{id}/sign-in":              {class: classMember},
	"POST /api/v1/components/{id}/sign-in/choice":      {class: classMember},

	// The workspace READS stay member-class: an operator-owned workspace — every
	// pre-0048 row — is readable by any authenticated caller exactly as before.
	// What 0048 adds is that another MEMBER's owned row 404s, which is the same
	// "scoped internally, proven by the feature's own tests" arrangement GET
	// /runs and GET /approvals already have here (workspace_owner_test.go).
	"GET /api/v1/workspaces":                      {class: classMember},
	"GET /api/v1/workspaces/{id}":                 {class: classMember},
	"GET /api/v1/workspaces/{id}/build":           {class: classMember},
	"GET /api/v1/workspaces/{id}/observed-egress": {class: classMember},
	// Creating a workspace is the member ON-RAMP (the created row is
	// owner-stamped from the session) — there is no {id} to own yet.
	"POST /api/v1/workspaces":  {class: classMember},
	"POST /api/v1/auth/logout": {class: classMember},
	"POST /api/v1/me/ssh-keys": {class: classMember},
	// "View as member" (0.7.4, P2). classMember and NOT operatorOnly, on
	// purpose: toggling OFF has to be reachable from inside the mode, where the
	// caller's effective role IS member. Toggling ON from a real member session
	// is a no-op 200, so the member class costs nothing; the no-human lane
	// (admin token / local mode / no IdP) is refused inside the handler, which
	// is a 400 rather than a tier.
	//
	// No `body` override: the generic "{}" bodyFor sends decodes to an empty
	// View (off) and the handler answers 200, which is what classMember's
	// assertNotBlocked probe needs.
	"POST /api/v1/me/view":                     {class: classMember},
	"POST /api/v1/policies/grade":              {class: classMember},
	"POST /api/v1/runs":                        {class: classMember},
	"POST /api/v1/runs/policy-preview":         {class: classMember},
	"POST /api/v1/runs/preflight":              {class: classMember},
	"DELETE /api/v1/me/ssh-keys/{fingerprint}": {class: classMember},
	// Saved components (components_routes.go). The list and the create are
	// member routes scoped to the caller's own subject at the store; the two
	// by-id routes are owner-only, and below.
	"GET /api/v1/me/components":  {class: classMember},
	"POST /api/v1/me/components": {class: classMember},

	// owner-or-admin
	// A person's saved component: the byte-identical 404 for every other caller,
	// the super admin included — a component is that person's own content.
	"PUT /api/v1/me/components/{id}":    {class: classOwner, entity: entityComponent, ownerTier: tierOwnerOnly},
	"DELETE /api/v1/me/components/{id}": {class: classOwner, entity: entityComponent, ownerTier: tierOwnerOnly},

	// The workspace CRUD/scan/build tier (0048): a member acts on the workspaces
	// THEY own, a foreign owned one is the byte-identical 404, and an admin
	// reaches every one. The 403 an operator-owned row still returns to a member
	// is NOT exercised here (this probe only ever seeds member-owned fixtures) —
	// TestWorkspaceOwnership_OperatorOwnedStaysAdminOnly pins it.
	// GET env-as-code is owner-or-super, NOT a member read, and it is the
	// emitted CONTENT that decides it: the files carry the internal registry
	// coordinate the workspace reads blank, the site-config artifact redirects
	// /site-config is admin-only for, and the operator's setup commands. Its
	// write twin below has always been operatorOnly.
	"GET /api/v1/workspaces/{id}/env-as-code": {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"PUT /api/v1/workspaces/{id}":             {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"DELETE /api/v1/workspaces/{id}":          {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"POST /api/v1/workspaces/{id}/scan":       {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"POST /api/v1/workspaces/{id}/build":      {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"GET /api/v1/workspaces/{id}/branches":    {class: classOwner, entity: entityWorkspace, ownerTier: tierSuper},
	"GET /api/v1/runs/{id}":                   {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/events":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/output":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/output/stream":     {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/grants":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/clones":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/policy":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/ado-tokens":        {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// The Walls view's routes.
	"GET /api/v1/runs/{id}/walls":        {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/walls/stream": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// A waiting sign-in's device code: approving it binds the approver's
	// cloud identity to the owner's stored session, so the owner only.
	"GET /api/v1/runs/{id}/sign-in": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// The run's Files panel moves files into and out of the owner's sandbox: entry, like a ticket.
	"GET /api/v1/runs/{id}/desktop/files":        {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"PUT /api/v1/runs/{id}/desktop/files/{name}": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"GET /api/v1/runs/{id}/desktop/files/{name}": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// A reviewed download's ask: entry, like the download it asks for.
	"POST /api/v1/runs/{id}/desktop/files/{name}/review": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// Sign-ins in a VM's desktop (#2972): reading the store is owner or security admin; pausing and
	// resuming the agent is entry, like the desktop itself.
	"GET /api/v1/runs/{id}/desktop/sign-ins":         {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"POST /api/v1/runs/{id}/desktop/sign-ins/pause":  {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/desktop/sign-ins/resume": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// The ticket to watch a background macOS run's desktop, view only (run_background_watch.go).
	"POST /api/v1/runs/{id}/desktop/watch-ticket": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/desktop/window":       {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/desktop/local-window": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// Moving a run's end keeps a sandbox and its credentials alive: a write,
	// so not the security tier's inspect-or-stop.
	"PATCH /api/v1/runs/{id}": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	// The title (#1197 L2): OWNER ONLY, no admin bypass at all (packet H-5 =
	// A) — a rename is a display-field write with no security or
	// incident-response warrant behind it. See run_title.go's doc comment.
	"PATCH /api/v1/runs/{id}/title": {class: classOwner, entity: entityRun, ownerTier: tierOwnerOnly},
	// Bringing a computer folder back writes onto the run's person's computer: no admin bypass.
	"POST /api/v1/runs/{id}/computer-folder/bring-back": {class: classOwner, entity: entityRun, ownerTier: tierOwnerOnly},
	// A run's launch intent holds its task text: its creator only, no admin bypass
	// (launch_intent.go). seedRun gives every fixture run one, so the owner arm reads 200.
	"GET /api/v1/runs/{id}/launch-intent":     {class: classOwner, entity: entityRun, ownerTier: tierOwnerOnly},
	"GET /api/v1/runs/{id}/recording/{runID}": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	"GET /api/v1/runs/{id}/recording-chain":   {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	"POST /api/v1/runs/{id}/attach-ticket":    {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// /attach/ticket, /attach/holder and /profile/synthesize (below) are the
	// 0.8 route names (#658); the dash/bare forms above and below are the chi
	// aliases kept for one minor — same handler, same classification, both
	// rows required so chi.Walk's discovery of BOTH registrations stays pinned.
	"POST /api/v1/runs/{id}/attach/ticket": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/kill":          {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"POST /api/v1/runs/{id}/children":      {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// A run's MCP servers that start from a command (run_mcp_sandbox_routes.go): the list and the Stop as the
	// kill (a security admin too), the Restart as revive (the owner or a super admin).
	"GET /api/v1/runs/{id}/mcp-servers":                {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"POST /api/v1/runs/{id}/mcp-servers/{key}/restart": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	"POST /api/v1/runs/{id}/mcp-servers/{key}/stop":    {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// One command in a running run (run_exec.go): the entry rule, as SSH exec has it.
	"POST /api/v1/runs/{id}/exec": {class: classOwner, entity: entityRun, ownerTier: tierEntry},

	// An inbound app's ticket (inbound_ticket.go): classMember, NOT classOwner — a person the app's callers
	// list names reaches it without owning the run, and no role does. The handler is the gate: anyone it
	// does not admit gets the foreign-run 404, which the member probe's random id meets too.
	"POST /api/v1/runs/{id}/apps/{app}/ticket": {class: classMember},

	// A run's preview URLs (run_previews.go). Listing and revoking are inspect-or-stop, as kill is; creating one is
	// entry, as the attach ticket is. A preview's ticket is classMember, as an app's ticket is: a console person
	// opens an org preview without owning the run, and the handler answers anyone it does not admit with the
	// foreign-run 404.
	"GET /api/v1/runs/{id}/previews":                {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"PUT /api/v1/runs/{id}/previews/{port}":         {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"DELETE /api/v1/runs/{id}/previews/{port}":      {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"POST /api/v1/runs/{id}/previews/{port}/ticket": {class: classMember},

	// Support sessions (support_grant.go): classMember, NOT classOwner — the helper is a super admin the owner
	// rule would refuse, and each handler is its own gate (supportCaller, the run's owner, the grant's helper
	// or a security operator); a caller who is none of them gets support_not_allowed or the foreign-run 404.
	"POST /api/v1/runs/{id}/support":                 {class: classMember},
	"GET /api/v1/runs/{id}/support":                  {class: classMember},
	"POST /api/v1/runs/{id}/support/{grant}/accept":  {class: classMember},
	"POST /api/v1/runs/{id}/support/{grant}/decline": {class: classMember},
	"POST /api/v1/runs/{id}/support/{grant}/end":     {class: classMember},

	// Thawing a paused run keeps its sandbox busy: a write, so not the
	// security tier's inspect-or-stop.
	"POST /api/v1/runs/{id}/resume": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	// Pausing a run, as resuming it: owner or super admin.
	"POST /api/v1/runs/{id}/pause": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	// Moving a paused run, and reading its placements: owner or super admin, as resume.
	"POST /api/v1/runs/{id}/move":      {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	"GET /api/v1/runs/{id}/placements": {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	// Revive gives a run egress again: a write, like PATCH above.
	"POST /api/v1/runs/{id}/revive":             {class: classOwner, entity: entityRun, ownerTier: tierSuper},
	"POST /api/v1/runs/{id}/profile":            {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"POST /api/v1/runs/{id}/profile/synthesize": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},

	// The live egress edit replaces the run's proxy as revive does: the same authority.
	"PATCH /api/v1/runs/{id}/egress": {class: classOwner, entity: entityRun, ownerTier: tierSuper},

	// Desktop sign-ins (#2972): the run's creator only (run_desktop_signin.go).
	"POST /api/v1/runs/{id}/desktop-signin":        {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/desktop-signin/shares": {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/runs/{id}/desktop-signin/end":    {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	// The run cockpit's live evidence reads. classOwner, same gate as GET
	// /runs/{id} above: each names a run in its path and each exposes something
	// about a LIVE sandbox — the workspace's diff, its resource usage, and who
	// is holding its PTY. A foreign member gets the byte-identical 404.
	"GET /api/v1/runs/{id}/files":     {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/resources": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// A run's token usage: read as the run is read (run_model_usage.go).
	"GET /api/v1/runs/{id}/model-usage": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// A Kubernetes runner's node-loss containment (run_containment.go): read as the run is read; the node
	// record is the security tier's, mounted with the runner routes.
	"GET /api/v1/runs/{id}/containment":   {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/attach-holder": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	"GET /api/v1/runs/{id}/attach/holder": {class: classOwner, entity: entityRun, ownerTier: tierSecurity},
	// Take-over ends another human's live terminal session. Still classOwner
	// (an owner may reclaim their own run's PTY, and the act is audited as
	// session.takeover) — NOT classMember, which would let anyone displace
	// anyone.
	"POST /api/v1/runs/{id}/attach/takeover":  {class: classOwner, entity: entityRun, ownerTier: tierEntry},
	"POST /api/v1/approvals/{id}/approve":     {class: classOwner, entity: entityApproval, ownerTier: tierSecurity},
	"POST /api/v1/approvals/{id}/deny":        {class: classOwner, entity: entityApproval, ownerTier: tierSecurity},
	"POST /api/v1/approvals/{id}/close-stale": {class: classOwner, entity: entityApproval, ownerTier: tierSecurity},
	"GET /api/v1/approvals/{id}/paths":        {class: classOwner, entity: entityApproval, ownerTier: tierSecurity},
	// #2963: answering a "Needs you" request is interactive entry to its run (admitRunEntry).
	"POST /api/v1/approvals/{id}/take-over": {class: classOwner, entity: entityApproval, ownerTier: tierEntry},
	"POST /api/v1/approvals/{id}/hand-back": {class: classOwner, entity: entityApproval, ownerTier: tierEntry},
	"POST /api/v1/approvals/{id}/decline":   {class: classOwner, entity: entityApproval, ownerTier: tierEntry},

	// GET /runs/{id}/attach (the interactive PTY WebSocket) is a SPECIAL case:
	// its ticket-LESS fallback lane (ticketOrHumanAuth) is plain admin-only
	// (requireOperator) — a member without a minted ticket cannot attach at
	// all, own run or not — so THIS matrix (which never presents a
	// ?ticket=) correctly classifies it admin. The ticket-BEARING lane's
	// owner-or-admin behavior (a member may attach their OWN run via a
	// ticket they minted) is a property of handleAttachWS's ticket-role
	// re-check, covered by TestAttachWS_TicketRoleAuthorization instead —
	// chi.Walk reports only ONE route here regardless, so both properties
	// need pinning, just not both from this table.
	//
	// classAdmin and explicitly NOT classSecurity (§B): an interactive shell in
	// a sandbox its holder does not own is the exact reach the security tier is
	// defined not to have — the case that killed the tier-ladder design. The
	// SUPER classification is load-bearing here, not incidental, which is why
	// TestSecurityAdminRouteTier 403s a security_admin on this route.
	"GET /api/v1/runs/{id}/attach": {class: classAdmin},
	// The ticket-less lane is admin only (requireOperator) and is then refused 400 run_forward_ticket_required in the
	// handler; the ticket lane's owner rule is pinned by TestAttachForward_TicketLaneOwnerRule.
	"GET /api/v1/runs/{id}/attach/forward": {class: classAdmin},
	// GET /runs/{id}/ssh (sshgateway_ticket.go) is ticket-only: no session, bearer or key is consulted, the
	// single-use SSH ticket in the Wardyn-Ticket header is the credential, and a missing header answers the bad-ticket
	// 403 (a path id that does not parse, as this matrix sends, the 400). Its owner rule and run checks are pinned by
	// the TestSSHTicketDoor tests.
	"GET /api/v1/runs/{id}/ssh": {class: classAnonymous},

	// internal (run-token / ground-truth-token bearer only)
	"GET /api/v1/internal/approvals/{id}":                  {class: classInternal},
	"GET /api/v1/internal/assistant/turns":                 {class: classInternal},
	"POST /api/v1/internal/assistant/events":               {class: classInternal},
	"GET /api/v1/internal/assistant/tools":                 {class: classInternal},
	"POST /api/v1/internal/assistant/tools/{name}":         {class: classInternal},
	"GET /api/v1/internal/injection/{grantID}":             {class: classInternal},
	"GET /api/v1/internal/via-org/{grantID}/*":             {class: classInternal},
	"HEAD /api/v1/internal/via-org/{grantID}/*":            {class: classInternal},
	"POST /api/v1/internal/via-org/{grantID}/*":            {class: classInternal},
	"PUT /api/v1/internal/via-org/{grantID}/*":             {class: classInternal},
	"PATCH /api/v1/internal/via-org/{grantID}/*":           {class: classInternal},
	"DELETE /api/v1/internal/via-org/{grantID}/*":          {class: classInternal},
	"OPTIONS /api/v1/internal/via-org/{grantID}/*":         {class: classInternal},
	"POST /api/v1/internal/approvals":                      {class: classInternal},
	"POST /api/v1/internal/approvals/{id}/expire":          {class: classInternal},
	"POST /api/v1/internal/approvals/{id}/sent":            {class: classInternal},
	"POST /api/v1/internal/credentials/mint":               {class: classInternal},
	"GET /api/v1/internal/run-inputs/{runID}":              {class: classInternal},
	"GET /api/v1/internal/run-inputs/{runID}/{inputID}":    {class: classInternal},
	"POST /api/v1/internal/desktop-signin/check":           {class: classInternal},
	"POST /api/v1/internal/gateway-identity":               {class: classInternal},
	"POST /api/v1/internal/decisions":                      {class: classInternal},
	"POST /api/v1/internal/egress/reserve":                 {class: classInternal},
	"POST /api/v1/internal/otlp/v1/traces":                 {class: classInternal},
	"POST /api/v1/internal/activity":                       {class: classInternal},
	"POST /api/v1/internal/proxy/loaded":                   {class: classInternal},
	"POST /api/v1/internal/mcp/tool-digests":               {class: classInternal}, // a run proxy's first-seen MCP tool digests, on its run token
	"POST /api/v1/internal/runs/children":                  {class: classInternal},
	"GET /api/v1/internal/runs/children/{id}":              {class: classInternal},
	"POST /api/v1/internal/runs/children/{id}/kill":        {class: classInternal},
	"POST /api/v1/internal/groundtruth":                    {class: classInternal},
	"POST /api/v1/internal/guest-sensor":                   {class: classInternal},
	"POST /api/v1/internal/guest-sensor/silence":           {class: classInternal},
	"POST /api/v1/internal/token/renew":                    {class: classInternal},
	"POST /api/v1/internal/token/recover":                  {class: classInternal},
	"GET /api/v1/internal/runner-peer":                     {class: classRunnerStream},
	"PUT /api/v1/internal/recordings/{runID}":              {class: classInternal},
	"PUT /api/v1/internal/recordings/{runID}/parts/{part}": {class: classInternal},
	"PUT /api/v1/internal/scan-results/{runID}":            {class: classInternal},
	"PUT /api/v1/internal/sso-token/{runID}":               {class: classInternal},

	// portal (a registered portal's own credential, HTTP Basic)
	"POST /api/v1/token": {class: classPortal},
	// scim (the identity provider's connector, its own bearer)
	"GET /scim/v2/Users":          {class: classSCIM},
	"GET /scim/v2/Users/{id}":     {class: classSCIM},
	"POST /scim/v2/Users":         {class: classSCIM},
	"PATCH /scim/v2/Users/{id}":   {class: classSCIM},
	"PUT /scim/v2/Users/{id}":     {class: classSCIM},
	"DELETE /scim/v2/Users/{id}":  {class: classSCIM},
	"GET /scim/v2/Groups":         {class: classSCIM},
	"GET /scim/v2/Groups/{id}":    {class: classSCIM},
	"POST /scim/v2/Groups":        {class: classSCIM},
	"PATCH /scim/v2/Groups/{id}":  {class: classSCIM},
	"DELETE /scim/v2/Groups/{id}": {class: classSCIM},
	// The portal registry (#1142): registering is the super admin's alone;
	// listing and revoking only ever subtract reach, like the device inventory.
	"POST /api/v1/admin/delegates":        {class: classAdmin},
	"GET /api/v1/admin/delegates":         {class: classSecurity},
	"DELETE /api/v1/admin/delegates/{id}": {class: classSecurity},
	// The issuer-portal registry: the switch-on, a binding's retirement and a portal's admission rule are
	// the super admin's alone (portal_issuer_activate.go, portal_issuer_governance.go).
	"POST /api/v1/admin/portal-issuers/activate": {class: classAdmin},
	"DELETE /api/v1/admin/portal-issuers/{k}":    {class: classAdmin},
	"PUT /api/v1/admin/delegates/{id}/admission": {class: classAdmin},

	// device (a `wdd_` device bearer on its own {id} only)
	"POST /api/v1/devices/{id}/audit":     {class: classDevice},
	"POST /api/v1/devices/{id}/heartbeat": {class: classDevice},

	// a unit's candidate egress allowlist (governance_egress_candidate.go): the unit-admin tier, applied at once
	"PUT /api/v1/governance/units/{id}/egress-candidate":    {class: classUnit},
	"DELETE /api/v1/governance/units/{id}/egress-candidate": {class: classUnit},
}

// routeParamRe matches a chi path parameter segment like "{id}" or "{runID}".
var routeParamRe = regexp.MustCompile(`\{[a-zA-Z0-9]+\}`)

// buildPath substitutes EVERY path parameter in pattern with id. Every route
// in routeMatrix needs at most one MEANINGFUL entity id (routes with two
// differently-named params, e.g. .../runs/{id}/recording/{runID}, need the
// SAME value in both — Handler's own outer/inner equality check depends on
// it), so a single blanket replace covers every case.
func buildPath(pattern, id string) string {
	return routeParamRe.ReplaceAllString(pattern, id)
}

// bodyFor returns the request body a generic (non-owner) matrix probe sends:
// none for a body-less method, an empty JSON object otherwise. The handler
// underneath is expected to fail on SHAPE (missing required fields) for a
// generic body — that failure is a 4xx/5xx the matrix tolerates (see
// assertNotBlocked); only the AUTHORIZATION status classes are pinned here.
// A route may override it (classifiedRoute.body) when its AUTHORIZATION reads a
// request field — the generic body then probes the wrong decision entirely.
func bodyFor(method string, rc classifiedRoute) string {
	if method == http.MethodGet || method == http.MethodDelete {
		return ""
	}
	if rc.body != "" {
		return rc.body
	}
	return "{}"
}

// assertNotBlocked fails t if code is 401 or 403 — the two statuses that mean
// "authorization refused this caller", as opposed to any 2xx/4xx/5xx a
// handler's own downstream logic might reach once authorization let it
// through (which this matrix deliberately does not attempt to fully
// simulate — that is each feature's own test file's job).
func assertNotBlocked(t *testing.T, who string, w *httptest.ResponseRecorder) {
	t.Helper()
	// POST /people/{principal}/tokens refuses every caller that reaches its
	// handler (#1477): that 403 is the handler's own answer, past the tier.
	if w.Code == http.StatusForbidden && errorReason(w) == reasonPersonTokenMintRemoved {
		return
	}
	if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Errorf("%s: status = %d, want NOT 401/403; body=%s", who, w.Code, w.Body.String())
	}
}

// componentSignInRoute is the one route whose handlers (the sign-in's start, its poll and its account
// choice) answer an id that names no row exactly as a row the caller may not attach (#2419): so whether the
// row exists is not observable.
const componentSignInRoute = "/api/v1/components/{id}/sign-in"

// absentRowSignInAnswer reports whether w is that handler's own 403 on that route. The exemption is the
// route's alone: componentAttachRefusal also guards POST and PUT /components, the run component refs and
// the Azure sign-in, and a member denial there must still fail the matrix.
func absentRowSignInAnswer(method, pattern string, w *httptest.ResponseRecorder) bool {
	onRoute := (method == http.MethodPost || method == http.MethodGet) && pattern == componentSignInRoute ||
		method == http.MethodPost && pattern == componentSignInRoute+"/choice"
	return onRoute && w.Code == http.StatusForbidden && errorReason(w) == "capability_component"
}

// unknownMCPServerAnswer reports whether w is an MCP server Restart's or Stop's own answer for a key the run
// has no server for: the probe fills {key} with an id no server holds, so the handler, reached past its
// authorization, answers its own 404, whose reason the not-owner 404 never carries. The exemption is those two
// routes' alone.
func unknownMCPServerAnswer(method, pattern string, w *httptest.ResponseRecorder) bool {
	return method == http.MethodPost && (pattern == mcpServerStopRoute || pattern == mcpServerRestartRoute) &&
		w.Code == http.StatusNotFound && errorReason(w) == reasonMCPSandboxUnknown
}

// mcpServerStopRoute and mcpServerRestartRoute are the MCP server Stop's and Restart's route patterns.
const (
	mcpServerStopRoute    = "/api/v1/runs/{id}/mcp-servers/{key}/stop"
	mcpServerRestartRoute = "/api/v1/runs/{id}/mcp-servers/{key}/restart"
)

// assertNotBlockedOn is assertNotBlocked for a probed route, passing the sign-in route's own 403.
func assertNotBlockedOn(t *testing.T, method, pattern, who string, w *httptest.ResponseRecorder) {
	t.Helper()
	if absentRowSignInAnswer(method, pattern, w) {
		return
	}
	assertNotBlocked(t, who, w)
}

func TestAbsentRowSignInAnswer_IsScopedToTheSignInRoute(t *testing.T) {
	w := httptest.NewRecorder()
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.WriteString(`{"error":"x","reason":"capability_component"}`)
	for _, tc := range []struct {
		method, pattern string
		want            bool
	}{
		{http.MethodPost, componentSignInRoute, true},
		{http.MethodPost, "/api/v1/components", false},
		{http.MethodPut, "/api/v1/components/{id}", false},
		{http.MethodPost, "/api/v1/runs", false},
		{http.MethodGet, componentSignInRoute, true},
		{http.MethodPost, componentSignInRoute + "/choice", true},
		{http.MethodPut, componentSignInRoute, false},
		{http.MethodGet, componentSignInRoute + "/choice", false},
	} {
		if got := absentRowSignInAnswer(tc.method, tc.pattern, w); got != tc.want {
			t.Errorf("%s %s: exempt = %v, want %v", tc.method, tc.pattern, got, tc.want)
		}
	}
}

func TestUnknownMCPServerAnswer_IsScopedToTheServerRoutes(t *testing.T) {
	w := httptest.NewRecorder()
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.WriteString(`{"error":"x","reason":"` + reasonMCPSandboxUnknown + `"}`)
	other := httptest.NewRecorder()
	other.WriteHeader(http.StatusNotFound)
	_, _ = other.WriteString(`{"error":"x","reason":"run_not_found"}`)
	for _, tc := range []struct {
		method, pattern string
		w               *httptest.ResponseRecorder
		want            bool
	}{
		{http.MethodPost, mcpServerStopRoute, w, true},
		{http.MethodPost, mcpServerStopRoute, other, false},
		{http.MethodPost, mcpServerRestartRoute, w, true},
		{http.MethodPost, mcpServerRestartRoute, other, false},
		{http.MethodGet, "/api/v1/runs/{id}/mcp-servers", w, false},
		{http.MethodPost, "/api/v1/runs/{id}/kill", w, false},
		{http.MethodGet, mcpServerStopRoute, w, false},
		{http.MethodGet, mcpServerRestartRoute, w, false},
	} {
		if got := unknownMCPServerAnswer(tc.method, tc.pattern, tc.w); got != tc.want {
			t.Errorf("%s %s (%s): exempt = %v, want %v", tc.method, tc.pattern, errorReason(tc.w), got, tc.want)
		}
	}
}

// fakeAuthzSessionRevocations is a no-op oidc.SessionRevocations double that
// exists only to make POST /api/v1/sessions/revoke visible to chi.Walk: the
// route is mounted conditionally (see routes.go) on cfg.SessionRevocations
// != nil, same as Secrets/RecordingStore above — the matrix's "every
// conditional route mounted" doctrine requires it wired here too.
type fakeAuthzSessionRevocations struct{}

func (fakeAuthzSessionRevocations) IsSessionRevoked(context.Context, string, string, time.Time) (bool, error) {
	return false, nil
}
func (fakeAuthzSessionRevocations) RevokeSub(context.Context, string) error { return nil }
func (fakeAuthzSessionRevocations) RevokeAll(context.Context) error         { return nil }

// newAuthzMatrixServer builds the MAXIMALLY-CONFIGURED server both matrix
// tests walk — and, since 0.7.2, the ROSTER-ENFORCED one: it seeds an agent
// roster (authzMatrixSiteConfig), so every consumer of this fixture runs with
// agent-provider enforcement on rather than in open mode, and it is why the
// store's PutSiteConfig must not persist — every conditional route mounted (OIDC, Secrets, RecordingStore,
// SessionRevocations) — so chi.Walk sees the whole table and the "every
// conditional route mounted" doctrine holds for TestSecurityAdminRouteTier
// too. Shared rather than duplicated: a second copy of this config is exactly
// where a conditional route silently goes unmounted and therefore unprobed.
// authzMatrixSiteConfig is the roster the matrix walks under: ONE enabled
// row for claude-code. The attended macOS window's site switch is on, so the
// owner of a run reaches POST /runs/{id}/desktop/window's handler; the switch
// is off by default, and TestAuthzMatrixMacWindowSiteSwitch pins that answer. Preview URLs are on, up to org, so
// the owner of a run reaches the preview routes' own rows (the key is available in this release). Run inputs are on, so POST /run-inputs reaches its own answer for every role (off, it is 403 run_inputs_off).
func authzMatrixSiteConfig() types.SiteConfig {
	on := true
	return types.SiteConfig{
		Runners: &types.RunnerSettings{Enabled: true}, AgentProviders: &types.AgentProviders{Agents: []types.AgentProvider{{
			ID: "claude-code",
		}}},
		MacOSVM: &types.SiteMacOSVM{AllowAttendedWindow: &on},
		FeatureSwitches: &types.SiteFeatureSwitches{
			PreviewURLs: &types.PreviewURLsFeature{Enabled: &on, MaxVisibility: "org"},
			LocalWindow: &types.LocalWindowFeature{Enabled: &on},
			RunInputs:   &types.RunInputsFeature{Enabled: &on},
		},
	}
}

// authzMatrixFeatureHooks installs the registered site feature hooks with the keys below available, so the
// matrix's owner probe reaches a route's own answer while its key is still unavailable to the release. Each
// feature's last commit, which makes its key available, deletes its line. Callers never run in parallel
// (withSiteFeatureHooks).
func authzMatrixFeatureHooks(t *testing.T) {
	t.Helper()
	hooks := map[siteFeatureKey]siteFeatureHook{}
	for k, h := range siteFeatureHooks.Load().hooks {
		hooks[k] = h
	}
	for _, k := range []siteFeatureKey{} {
		h := hooks[k]
		h.available = func() bool { return true }
		hooks[k] = h
	}
	withSiteFeatureHooks(t, hooks)
}

// TestAuthzMatrixMacWindowSiteSwitch pins both answers the run's owner gets from POST
// /runs/{id}/desktop/window on the matrix server: with the site switch at its default (off) a 403
// mac_window_site_off, and with it on, the handler's own answer (the matrix's switch-on rows). Entry
// authorization answers before the switch, so with it off a super admin still gets run_owner_only and a
// non-owning member the run-not-found 404: the switch never tells a non-owner whether the run exists.
func TestAuthzMatrixMacWindowSiteSwitch(t *testing.T) {
	srv, ast, _, _ := newAuthzMatrixServer(t)
	const owner = "sub-member"
	memberSess := ssoSession(t, owner, "member@corp.example", oidc.RoleUser)
	adminSess := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	otherSess := ssoSession(t, "sub-other-member", "other@corp.example", oidc.RoleUser)
	id := uuid.New()
	on := true
	ast.mu.Lock()
	ast.runs[id] = types.AgentRun{ID: id, CreatedBy: owner, State: types.RunRunning, Agent: "claude-code"}
	ast.siteCfg.MacOSVM = nil
	ast.mu.Unlock()
	const route = "POST /api/v1/runs/{id}/desktop/window"
	path, body := buildPath("/api/v1/runs/{id}/desktop/window", id.String()), bodyFor(http.MethodPost, routeMatrix[route])
	if w := doSSO(t, srv, http.MethodPost, path, memberSess, body); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), `"reason":"`+reasonMacWindowSiteOff+`"`) {
		t.Errorf("switch off: owning member: status = %d, want 403 %s; body=%s", w.Code, reasonMacWindowSiteOff, w.Body.String())
	}
	if w := doSSO(t, srv, http.MethodPost, path, adminSess, body); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), `"reason":"run_owner_only"`) {
		t.Errorf("switch off: super admin: status = %d, want 403 run_owner_only; body=%s", w.Code, w.Body.String())
	}
	if w := doSSO(t, srv, http.MethodPost, path, otherSess, body); w.Code != http.StatusNotFound ||
		strings.Contains(w.Body.String(), reasonMacWindowSiteOff) {
		t.Errorf("switch off: non-owning member: status = %d, want the run-not-found 404; body=%s", w.Code, w.Body.String())
	}
	ast.mu.Lock()
	ast.siteCfg.MacOSVM = &types.SiteMacOSVM{AllowAttendedWindow: &on}
	ast.mu.Unlock()
	if w := doSSO(t, srv, http.MethodPost, path, memberSess, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
		t.Errorf("switch on: owning member: status = %d, want none of 401/403/404; body=%s", w.Code, w.Body.String())
	}
}

// shape, when given, adjusts the config before New — the deployment-shape knobs
// (AdminToken, SSOOnly, MemberMode) TestSSOShapeRoleMatrix walks this same
// router under.
// matrixSCIMToken is the SCIM bearer the matrix servers accept; classSCIM's positive control.
const matrixSCIMToken = "matrix-scim-token-0123456789abcdef0123456789"

func matrixSCIMConfig() *SCIMConfig {
	return &SCIMConfig{Token: matrixSCIMToken, Issuer: "https://login.microsoftonline.com/11111111-2222-3333-4444-555555555555/v2.0", Tenant: "11111111-2222-3333-4444-555555555555"}
}

func newAuthzMatrixServer(t *testing.T, shape ...func(*Config)) (*Server, *authzStore, *authzApprovals, *recording.FSStore) {
	t.Helper()
	ast := newAuthzStore()
	aap := newAuthzApprovals(ast)
	cfg := baseTestConfig(newHarness(t), ast)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Secrets = getErrStore{getErr: secretstore.ErrNotFound}
	cfg.Approvals = aap
	rs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.RecordingStore = rs
	cfg.SessionRevocations = fakeAuthzSessionRevocations{}
	cfg.SCIM = matrixSCIMConfig()
	// On, so a folder-only runner's folders answer on ownership rather than on the deployment's gate.
	cfg.ComputerFolders = true
	ast.siteCfg = authzMatrixSiteConfig()
	authzMatrixFeatureHooks(t)
	for _, f := range shape {
		f(&cfg)
	}
	return matrixServer(cfg), ast, aap, rs
}

// matrixServer is New with the run event stream's hold cut to nothing: that
// route holds its connection open, and a matrix probe needs the answer, not
// the stream.
func matrixServer(cfg Config) *Server {
	srv := New(cfg)
	srv.runEvents.hold = time.Nanosecond
	// The matrix refuses far more bearers per run than a real caller would send; the limiter's own
	// bound is pinned in scim_auth_test.go.
	srv.scimState.refused = principalLimiter{rate: 1e6, burst: 1e6, max: 1}
	return srv
}

// newAuthzMatrixServerWithUI is newAuthzMatrixServer built THE WAY THE SHIPPED
// IMAGE IS: deploy/compose/Dockerfile.wardynd sets ENV WARDYN_UI_DIR=/srv/ui and
// ships the console there, so a UIDir is the default in production and the Helm
// chart inherits it from the image. mountUI (ui.go) registers the SPA catch-all
// `GET /*` in that configuration and the bare `GET /` only WITHOUT one — so the
// two configurations register DIFFERENT root routes, and a matrix built from
// only one of them proves route-completeness for a router the product does not
// ship.
func newAuthzMatrixServerWithUI(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<!doctype html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	ast := newAuthzStore()
	cfg := baseTestConfig(newHarness(t), ast)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Secrets = getErrStore{getErr: secretstore.ErrNotFound}
	cfg.Approvals = newAuthzApprovals(ast)
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.RecordingStore = fs
	cfg.SessionRevocations = fakeAuthzSessionRevocations{}
	cfg.SCIM = matrixSCIMConfig()
	ast.siteCfg = authzMatrixSiteConfig()
	authzMatrixFeatureHooks(t)
	cfg.UIDir = dir
	return matrixServer(cfg)
}

// assertSameAsMissing404 holds a foreign-entity 404 to the claim the comments make: the body is
// byte-identical to the 404 the same caller gets for an id that does not exist, so the answer is
// no existence oracle. The status alone would let a distinguishing message through.
func assertSameAsMissing404(t *testing.T, srv *Server, method, pattern string, sess *http.Cookie, body string, got *httptest.ResponseRecorder, who string) {
	t.Helper()
	missing := doSSO(t, srv, method, buildPath(pattern, uuid.New().String()), sess, body)
	if missing.Code != got.Code || missing.Body.String() != got.Body.String() {
		t.Errorf("%s: a FOREIGN entity answers %d %q but a missing id answers %d %q — the two must be byte-identical",
			who, got.Code, got.Body.String(), missing.Code, missing.Body.String())
	}
}

func TestAuthzMatrix(t *testing.T) {
	srv, ast, aap, rs := newAuthzMatrixServer(t)
	uiSrv := newAuthzMatrixServerWithUI(t)
	// HA with the internal listener: the only shape that mounts the runner peer door.
	haSrv, _, _, _ := newAuthzMatrixServer(t, peerDoorMount)

	const memberSub = "sub-member"
	const otherSub = "sub-other-member"
	adminSess := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	memberSess := ssoSession(t, memberSub, "member@corp.example", oidc.RoleUser)
	unitAdminSess := ssoSession(t, matrixUnitAdminSub, "unit-admin@corp.example", oidc.RoleUser)

	// seedRun creates a RUNNING run owned by createdBy, with a matching cast
	// pre-saved in the recording store (so GET .../recording/{runID} can
	// distinguish "denied" from "no cast exists yet" for whichever id a
	// given sub-case uses).
	seedRun := func(createdBy string) uuid.UUID {
		id := uuid.New()
		ast.mu.Lock()
		ast.runs[id] = types.AgentRun{ID: id, CreatedBy: createdBy, State: types.RunRunning, Agent: "claude-code",
			LaunchIntent: json.RawMessage(`{"api_version":"wardyn/v1","kind":"Run","intent":{"agent":"claude-code","task":"t"}}`)}
		ast.mu.Unlock()
		_ = rs.SaveCast(context.Background(), id.String(), strings.NewReader(`{"version":2}`+"\n"))
		return id
	}
	// seedApproval creates a PENDING approval on a fresh run owned by createdBy.
	seedApproval := func(createdBy string) uuid.UUID {
		runID := seedRun(createdBy)
		return aap.seed(runID)
	}
	// seedWorkspace creates a MEMBER-OWNED workspace (0048). ownedBy is the
	// member principal; the composition floor (one ephemeral source) keeps the
	// fixture free of any host path, so these probes exercise ownership alone.
	seedWorkspace := func(ownedBy string) uuid.UUID {
		id := uuid.New()
		ast.mu.Lock()
		ast.workspaces[id] = types.Workspace{
			ID: id, Name: "ws-" + ownedBy, OwnedBy: ownedBy, Status: types.WorkspaceScanned,
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
		}
		ast.mu.Unlock()
		return id
	}

	// A live enrolled device: classDevice's positive control, and the {id}
	// every human credential is refused on, so a refusal there can never be
	// read as "no such device".
	matrixDeviceID := uuid.New()
	const matrixDeviceToken = deviceTokenPrefix + "matrix-device"
	if _, err := ast.CreateDevice(context.Background(), types.Device{ID: matrixDeviceID, Name: "matrix-laptop"}, matrixDeviceToken); err != nil {
		t.Fatalf("seed device: %v", err)
	}
	// A registered portal: classPortal's positive control.
	matrixPortalID := uuid.New()
	const matrixPortalCred = delegateCredentialPrefix + "matrix-portal"
	if _, err := ast.CreateDelegate(context.Background(), types.Delegate{ID: matrixPortalID, Name: "matrix-portal", Group: "g"}, matrixPortalCred); err != nil {
		t.Fatalf("seed portal: %v", err)
	}

	// discover every actual route via chi.Walk; classify or fail
	//
	// Both shipped configurations are walked, and the union is what must be
	// classified. UIDir decides the root route — `GET /*` with a console,
	// `GET /` without — so walking one server alone asserts completeness for a
	// router half the deployments do not run. The shipped image sets
	// WARDYN_UI_DIR, so the UI-less walk on its own is the configuration NOBODY
	// ships; the union covers the headless API-only install too.
	discovered := map[string]bool{}
	onlyWithoutUI := map[string]bool{}
	walk := func(name string, router chi.Router, into map[string]bool) {
		if err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			discovered[method+" "+route] = true
			if into != nil {
				into[method+" "+route] = true
			}
			return nil
		}); err != nil {
			t.Fatalf("chi.Walk(%s): %v", name, err)
		}
	}
	walk("no UIDir", srv.router, onlyWithoutUI)
	walk("UIDir set (the shipped image)", uiSrv.router, nil)
	walk("HA with the internal listener", haSrv.router, nil)
	// The two configurations must genuinely differ, or this walked the same
	// router twice and the union proves nothing more than one walk did.
	if !discovered["GET /*"] || !discovered["GET /"] {
		t.Errorf("the two walks produced no UI-conditional split (GET /* present=%v, GET / present=%v) — "+
			"mountUI's two arms are the reason this test walks twice",
			discovered["GET /*"], discovered["GET /"])
	}
	for key := range discovered {
		if _, ok := routeMatrix[key]; !ok {
			t.Errorf("UNCLASSIFIED route %q — add it to routeMatrix (admin/member/owner/anonymous/internal)", key)
		}
	}
	for key := range routeMatrix {
		if !discovered[key] {
			t.Errorf("STALE routeMatrix entry %q — the router no longer registers this route; remove it", key)
		}
	}

	// execute the table
	for key, rc := range routeMatrix {
		key, rc := key, rc
		method, pattern, ok := strings.Cut(key, " ")
		if !ok {
			t.Fatalf("malformed routeMatrix key %q", key)
		}
		t.Run(key, func(t *testing.T) {
			body := bodyFor(method, rc)
			// A route the UI-less server does not register (today: the SPA
			// catch-all) is probed against the server that DOES register it.
			srv := srv
			if !onlyWithoutUI[key] {
				srv = uiSrv
			}
			switch rc.class {
			case classRunnerStream:
				if key == "GET /api/v1/internal/runner-peer" {
					// The door's credential is its Wardyn-Peer-* headers, read before the upgrade: every human credential is a
					// missing field, 403 with no refusal class. Only the internal listener serves the path.
					for name, set := range map[string]func(*http.Request){
						"no credential": func(*http.Request) {},
						"admin token":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+adminToken) },
						"admin session": func(r *http.Request) { r.AddCookie(adminSess) },
					} {
						r := httptest.NewRequest(method, pattern, nil)
						set(r)
						w := httptest.NewRecorder()
						haSrv.InternalHandler().ServeHTTP(w, r)
						if w.Code != http.StatusForbidden || w.Header().Get("Wardyn-Peer-Refused") != "" {
							t.Errorf("runner peer door, %s: status = %d, class %q; want 403 and no class", name, w.Code, w.Header().Get("Wardyn-Peer-Refused"))
						}
					}
					break
				}
				// Runners are enabled here, but public org URL is absent.
				// The route refuses before handshake, regardless of bearer.
				for _, token := range []string{"", adminToken} {
					w := do(t, srv, method, buildPath(pattern, "x1"), token, body)
					if w.Code != http.StatusServiceUnavailable {
						t.Errorf("runner stream without org URL: %d", w.Code)
					}
				}
			case classAnonymous:
				// Auth-independent by definition: the only meaningful signal is
				// that NO credential still works. (An authed caller getting the
				// same non-401 treatment follows trivially — these routes never
				// consult identity at all — so re-asserting it per credential
				// would be redundant, not additional signal.)
				p := buildPath(pattern, "x1")
				w := doSSO(t, srv, method, p, nil, body)
				if w.Code == http.StatusUnauthorized {
					t.Errorf("anonymous route 401'd with no credential: %d body=%s", w.Code, w.Body.String())
				}

			case classInternal:
				if pattern == gatewayMintPath {
					// Off, this door answers as a path no route holds, before any credential is read.
					testGatewayIdentityOn(srv)
				}
				p := buildPath(pattern, "x1") // CF: OLD probe
				if w := do(t, srv, method, p, "", body); w.Code != http.StatusUnauthorized {
					t.Errorf("no token: status = %d, want 401; body=%s", w.Code, w.Body.String())
				}
				if w := do(t, srv, method, p, adminToken, body); w.Code != http.StatusUnauthorized {
					t.Errorf("admin token (wrong audience): status = %d, want 401; body=%s", w.Code, w.Body.String())
				}
				// L2: an SSO session — even an admin's — is a different auth mode
				// entirely (internalAuth/internalAuthGroundtruth accept ONLY a
				// run-scoped or ground-truth-scoped bearer token), not merely "the
				// wrong audience" the admin-bearer case above already covers.
				if w := doSSO(t, srv, method, p, adminSess, body); w.Code != http.StatusUnauthorized {
					t.Errorf("admin SSO session (wrong auth mode entirely): status = %d, want 401; body=%s", w.Code, w.Body.String())
				}

			case classDevice:
				own := buildPath(pattern, matrixDeviceID.String())
				// The control first: the device's own token on its own id is
				// admitted. Without it, every 401 below could be the routes being
				// broken rather than the credential being refused.
				if w := do(t, srv, method, own, matrixDeviceToken, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
					t.Errorf("device token on its own id: status = %d, want admitted; body=%s", w.Code, w.Body.String())
				}
				// Every HUMAN credential is refused — the admin's included: a
				// device is not a tier above or below the human ones, it is a
				// different kind of caller.
				for who, w := range map[string]*httptest.ResponseRecorder{
					"admin session":  doSSO(t, srv, method, own, adminSess, body),
					"member session": doSSO(t, srv, method, own, memberSess, body),
					"admin token":    do(t, srv, method, own, adminToken, body),
					"no credential":  doSSO(t, srv, method, own, nil, body),
				} {
					if w.Code != http.StatusUnauthorized {
						t.Errorf("%s: status = %d, want 401; body=%s", who, w.Code, w.Body.String())
					}
				}
				// A live device token on ANOTHER device's id: 404, never 403.
				if w := do(t, srv, method, buildPath(pattern, uuid.NewString()), matrixDeviceToken, body); w.Code != http.StatusNotFound {
					t.Errorf("device token on a foreign id: status = %d, want 404 (no existence oracle); body=%s", w.Code, w.Body.String())
				}

			case classPortal:
				// The control first: the portal's own credential is admitted
				// past client authentication (the empty form is then a 400).
				r := httptest.NewRequest(method, pattern, strings.NewReader(""))
				r.SetBasicAuth(matrixPortalID.String(), matrixPortalCred)
				w := httptest.NewRecorder()
				panicFails(t, srv.Handler()).ServeHTTP(w, r)
				if w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
					t.Errorf("portal credential: status = %d, want admitted; body=%s", w.Code, w.Body.String())
				}
				for who, w := range map[string]*httptest.ResponseRecorder{
					"admin session":  doSSO(t, srv, method, pattern, adminSess, body),
					"member session": doSSO(t, srv, method, pattern, memberSess, body),
					"admin token":    do(t, srv, method, pattern, adminToken, body),
					"no credential":  doSSO(t, srv, method, pattern, nil, body),
				} {
					if w.Code != http.StatusUnauthorized {
						t.Errorf("%s: status = %d, want 401; body=%s", who, w.Code, w.Body.String())
					}
				}

			case classSCIM:
				// The control first: the SCIM bearer is admitted past authentication (the matrix store
				// holds no identity rows, so the handler answers 501, never 401 or 403).
				p := buildPath(pattern, "x1")
				if w := do(t, srv, method, p, matrixSCIMToken, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
					t.Errorf("the SCIM bearer: status = %d, want admitted; body=%s", w.Code, w.Body.String())
				}
				for who, w := range map[string]*httptest.ResponseRecorder{
					"admin session":  doSSO(t, srv, method, p, adminSess, body),
					"member session": doSSO(t, srv, method, p, memberSess, body),
					"admin token":    do(t, srv, method, p, adminToken, body),
					"no credential":  doSSO(t, srv, method, p, nil, body),
				} {
					if w.Code != http.StatusUnauthorized {
						t.Errorf("%s: status = %d, want 401; body=%s", who, w.Code, w.Body.String())
					}
				}

			// classAdmin and classSecurity are the SAME probe here — admin
			// passes, a member 403s, anonymous 401s. What separates them is the
			// security_admin axis, which this table cannot express in one
			// credential per class; TestSecurityAdminRouteTier walks this same
			// map and probes exactly that axis in BOTH directions.
			case classAdmin, classSecurity:
				p := buildPath(pattern, "x1")
				assertNotBlocked(t, "admin", doSSO(t, srv, method, p, adminSess, body))
				if w := doSSO(t, srv, method, p, memberSess, body); w.Code != http.StatusForbidden {
					t.Errorf("member: status = %d, want 403; body=%s", w.Code, w.Body.String())
				}
				// A unit-admin grant reaches no admin or security route: the promotion, the boundary,
				// site config, people, role maps, grants and every other surface stay refused.
				if w := doSSO(t, srv, method, p, unitAdminSess, body); w.Code != http.StatusForbidden {
					t.Errorf("unit admin: status = %d, want 403; body=%s", w.Code, w.Body.String())
				}
				if w := doSSO(t, srv, method, p, nil, body); w.Code != http.StatusUnauthorized {
					t.Errorf("unauthenticated: status = %d, want 401; body=%s", w.Code, w.Body.String())
				}

			case classUnit:
				p := buildPath(pattern, uuid.New().String())
				assertNotBlockedOn(t, method, pattern, "admin", doSSO(t, srv, method, p, adminSess, body))
				if w := doSSO(t, srv, method, p, memberSess, body); w.Code != http.StatusForbidden ||
					!strings.Contains(w.Body.String(), `"reason":"unit_scope_denied"`) {
					t.Errorf("member: status = %d, want 403 unit_scope_denied; body=%s", w.Code, w.Body.String())
				}
				if w := doSSO(t, srv, method, p, unitAdminSess, body); w.Code == http.StatusUnauthorized ||
					strings.Contains(w.Body.String(), unitScopeDoorSentence) {
					t.Errorf("unit admin: status = %d, want past requireUnitScope; body=%s", w.Code, w.Body.String())
				}
				if w := doSSO(t, srv, method, p, nil, body); w.Code != http.StatusUnauthorized {
					t.Errorf("unauthenticated: status = %d, want 401; body=%s", w.Code, w.Body.String())
				}

			case classMember:
				// A REAL uuid, not "x1". parseIDParam rejects a non-uuid with a
				// 400 BEFORE the handler's authorization runs, and
				// assertNotBlocked passes on any non-401/403 — so on every
				// {id}-bearing member route the old probe asserted nothing at
				// all about admitting members. Executed: three of them could
				// answer 403 "requires admin role" to every non-operator with
				// this whole package green. A syntactically valid id reaches
				// authorization; the 404 that usually follows is the handler
				// answering on its own merits, which is what this matrix
				// tolerates by design.
				p := buildPath(pattern, uuid.New().String())
				assertNotBlockedOn(t, method, pattern, "admin", doSSO(t, srv, method, p, adminSess, body))
				assertNotBlockedOn(t, method, pattern, "member", doSSO(t, srv, method, p, memberSess, body))
				if w := doSSO(t, srv, method, p, nil, body); w.Code != http.StatusUnauthorized {
					t.Errorf("unauthenticated: status = %d, want 401; body=%s", w.Code, w.Body.String())
				}

			case classOwner:
				var ownedID, foreignID uuid.UUID
				switch rc.entity {
				case entityRun:
					ownedID, foreignID = seedRun(memberSub), seedRun(otherSub)
				case entityApproval:
					ownedID, foreignID = seedApproval(memberSub), seedApproval(otherSub)
				case entityWorkspace:
					ownedID, foreignID = seedWorkspace(memberSub), seedWorkspace(otherSub)
				case entityComponent:
					ownedID, foreignID = ast.seedComponent(memberSub), ast.seedComponent(otherSub)
				default:
					t.Fatalf("classOwner route %q has no entity set", key)
				}
				// REQUIRED, the same way entity is: a new owner-scoped route
				// that does not state which admin tier may bypass ownership on
				// it cannot be classified, because the answer is not derivable
				// from the class. Fatal here rather than defaulted, so
				// the omission is a failure and not a silent tierSuper.
				if rc.ownerTier != tierSuper && rc.ownerTier != tierSecurity && rc.ownerTier != tierOwnerOnly && rc.ownerTier != tierEntry {
					t.Fatalf("classOwner route %q has no ownerTier set (want tierSuper, tierSecurity or "+
						"tierOwnerOnly) — the tiers do not nest, so 'may an admin bypass ownership here' has more "+
						"than one answer", key)
				}
				// L3: the non-owner probe below gets its OWN untouched foreign
				// approval — foreignID itself is DECIDED by the admin-bypass probe
				// right below (a state-mutating call against an approval's FSM),
				// and re-probing an already-decided approval risks a 409
				// (approval.ErrAlreadyDecided) coincidentally shadowing the 404
				// this assertion exists to pin, rather than that 404 being pinned
				// by test design. A run has no such decide-FSM (kill doesn't touch
				// CreatedBy), so it reuses foreignID directly.
				nonOwnerForeignID := foreignID
				if rc.entity == entityApproval {
					nonOwnerForeignID = seedApproval(otherSub)
				}
				pOwned := buildPath(pattern, ownedID.String())
				pForeign := buildPath(pattern, foreignID.String())
				pNonOwnerForeign := buildPath(pattern, nonOwnerForeignID.String())

				// Admin reaches even a FOREIGN entity — proves the bypass, not
				// merely "admin can read its own". tierOwnerOnly is the ONE
				// exception: there IS no admin bypass, so admin gets the SAME
				// 404 a non-owner gets, same as a non-owning member below.
				if rc.ownerTier == tierOwnerOnly {
					if w := doSSO(t, srv, method, pForeign, adminSess, body); w.Code != http.StatusNotFound {
						t.Errorf("admin on a FOREIGN entity, tierOwnerOnly route: status = %d, want 404 "+
							"(no admin bypass at all); body=%s", w.Code, w.Body.String())
					}
				} else if rc.ownerTier == tierEntry {
					if w := doSSO(t, srv, method, pForeign, adminSess, body); w.Code != http.StatusForbidden ||
						!strings.Contains(w.Body.String(), `"reason":"run_owner_only"`) {
						t.Errorf("admin on a FOREIGN entity, tierEntry route: status = %d, want 403 run_owner_only; body=%s",
							w.Code, w.Body.String())
					}
				} else if w := doSSO(t, srv, method, pForeign, adminSess, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden ||
					w.Code == http.StatusNotFound && !unknownMCPServerAnswer(method, pattern, w) {
					t.Errorf("admin on a FOREIGN entity: status = %d, want none of 401/403/404; body=%s", w.Code, w.Body.String())
				}
				// The owner reaches their own.
				if w := doSSO(t, srv, method, pOwned, memberSess, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden ||
					w.Code == http.StatusNotFound && !unknownMCPServerAnswer(method, pattern, w) {
					t.Errorf("owning member: status = %d, want none of 401/403/404; body=%s", w.Code, w.Body.String())
				}
				// A non-owner gets the byte-identical 404 a missing entity would
				// (no existence oracle) — never 403.
				if w := doSSO(t, srv, method, pNonOwnerForeign, memberSess, body); w.Code != http.StatusNotFound {
					t.Errorf("non-owning member: status = %d, want 404 (no existence oracle); body=%s", w.Code, w.Body.String())
				} else {
					assertSameAsMissing404(t, srv, method, pattern, memberSess, body, w, "non-owning member")
				}
				if w := doSSO(t, srv, method, pOwned, nil, body); w.Code != http.StatusUnauthorized {
					t.Errorf("unauthenticated: status = %d, want 401; body=%s", w.Code, w.Body.String())
				}

			default:
				t.Fatalf("route %q has no recognized class %q", key, rc.class)
			}
		})
	}

	// ── the query-param id row class (authz_query_id_test.go) ──
	//
	// The path probes above never put an id in the QUERY string, so a member
	// naming someone else's run in `?run_id=` on a classMember route was never
	// asked. Each row seeds an owned and a foreign entity and probes both.
	for key, row := range queryIDMatrix {
		if row.foreign == 0 {
			continue // pinnedBy carries it; TestQueryParamIDsAreClassified holds it to that
		}
		route, param, _ := strings.Cut(key, "?")
		method, pattern, _ := strings.Cut(route, " ")
		t.Run(key, func(t *testing.T) {
			var own, foreign string
			var leaks []string
			switch row.entity {
			case entityRun:
				ownRun, foreignRun := seedRun(memberSub), seedRun(otherSub)
				aap.seed(ownRun)
				leaks = []string{foreignRun.String(), aap.seed(foreignRun).String()}
				own, foreign = ownRun.String(), foreignRun.String()
			case entityPrincipal:
				own, foreign = memberSub, otherSub
				leaks = []string{otherSub}
			default:
				t.Fatalf("query-param row %q has no seedable entity %q", key, row.entity)
			}
			at := func(id string) string { return buildPath(pattern, "x1") + "?" + param + "=" + id }
			body := bodyFor(method, routeMatrix[route])

			w := doSSO(t, srv, method, at(foreign), memberSess, body)
			if w.Code != row.foreign {
				t.Errorf("member naming a FOREIGN %s: status = %d, want %d; body=%s", param, w.Code, row.foreign, w.Body.String())
			}
			for _, leak := range leaks {
				if strings.Contains(w.Body.String(), leak) {
					t.Errorf("member naming a FOREIGN %s got a body carrying %s: %s", param, leak, w.Body.String())
				}
			}
			if row.ownAdmitted {
				if w := doSSO(t, srv, method, at(own), memberSess, body); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden || w.Code == http.StatusNotFound {
					t.Errorf("member naming their OWN %s: status = %d, want admitted; body=%s", param, w.Code, w.Body.String())
				}
			}
			assertNotBlocked(t, "admin naming a FOREIGN "+param, doSSO(t, srv, method, at(foreign), adminSess, body))
			if w := doSSO(t, srv, method, at(own), nil, body); w.Code != http.StatusUnauthorized {
				t.Errorf("unauthenticated: status = %d, want 401; body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestSecurityAdminRouteTier is the security-admin twin of
// TestRequireOperator_OperatorPassesEveryGatedRoute (rbac_test.go), and the
// ONE test that makes §B's 26 SUPER / 14 SEC split enforceable rather than
// merely written down. It walks routeMatrix — the SAME table TestAuthzMatrix
// proves exhaustive against chi.Walk, so a new gated route cannot join the
// router without landing in one of these two arms — and probes the axis
// TestAuthzMatrix structurally cannot: what a SECURITY_ADMIN session gets.
//
// Both directions are asserted, and both matter:
//
//   - classSecurity: a security_admin must NOT be blocked. Dropping one SEC
//     re-registration in routes.go (registering it on operatorOnly again)
//     turns that route's probe into a 403 and reddens this test — the
//     counterfactual the split is worth having.
//   - classAdmin: a security_admin MUST get 403. Without this half the tier
//     could silently be widened into a ladder (security_admin ⊆ admin), which
//     is precisely the shape §B refuses — a ladder stamps `admin` on their SSH
//     key and hands them a shell in every developer's sandbox.
//
// A MEMBER is refused by both classes, asserted here too so the file reads as
// one statement about the tier rather than two half-statements: the security
// tier is a THIRD value, not "member with extras".
//
// Same probe doctrine as TestAuthzMatrix: a non-401/403 status is a pass (the
// handler ran and answered on its own merits — a 4xx for the deliberately
// bogus "x1" path id or the empty body is expected and irrelevant here).
//
// And that doctrine is where this test stops. "x1" is not a UUID, so on every
// {id}-bearing route parseIDParam 400s before the handler's own authorization
// runs: what is pinned here is the ROUTER GATE, never what the tier can then
// reach. A route sitting on the right tier is not evidence that the handler
// behind it respects ownership — which is exactly how a route can be gated
// perfectly consistently onto the wrong tier with nothing to notice.
// TestSecurityAdminOnForeignWorkspace (security_admin_workspace_test.go) is the
// compensating arm for the workspace-scoped members of this set: it seeds a
// real, foreign, member-owned workspace and asserts what each handler does with
// it, deriving the route set from this same table so a re-tiering changes its
// coverage without an edit.
func TestSecurityAdminRouteTier(t *testing.T) {
	srv, _, _, _ := newAuthzMatrixServer(t)
	secSess := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
	memberSess := ssoSession(t, "sub-member-tier", "member-tier@corp.example", oidc.RoleUser)

	// the owner-scoped half, probed against a REAL, SEEDED, FOREIGN
	// entity rather than the "x1" placeholder the gated-route loop uses.
	//
	// The placeholder is why this could not simply be folded into the loop
	// below: on an {id}-bearing route parseIDParam 400s before the handler's
	// own authorization runs, so a bogus id proves nothing about ownership —
	// and ownership is the WHOLE question for classOwner. These routes have no
	// router-level tier gate at all; the tier lives in the handler's predicate
	// (helpers.go's ownsRunOrAdmin vs ownsRunOrSuperAdmin vs
	// ownsWorkspaceOrAdmin), which is exactly why nothing was checking it.
	t.Run("owner-scoped routes", func(t *testing.T) {
		srv, ast, aap, rs := newAuthzMatrixServer(t)
		const foreignSub = "sub-foreign-owner"
		seedRun := func() uuid.UUID {
			id := uuid.New()
			ast.mu.Lock()
			ast.runs[id] = types.AgentRun{ID: id, CreatedBy: foreignSub, State: types.RunRunning, Agent: "claude-code"}
			ast.mu.Unlock()
			// A real cast, so GET .../recording/{runID} answers about ACCESS
			// rather than about a missing file.
			_ = rs.SaveCast(context.Background(), id.String(), strings.NewReader(`{"version":2}`+"\n"))
			return id
		}
		seedWorkspace := func() uuid.UUID {
			id := uuid.New()
			ast.mu.Lock()
			ast.workspaces[id] = types.Workspace{
				ID: id, Name: "ws-foreign", OwnedBy: foreignSub, Status: types.WorkspaceScanned,
				Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
			}
			ast.mu.Unlock()
			return id
		}
		sec := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
		var probed int
		for key, rc := range routeMatrix {
			if rc.class != classOwner {
				continue
			}
			method, pattern, ok := strings.Cut(key, " ")
			if !ok {
				t.Fatalf("malformed routeMatrix key %q", key)
			}
			t.Run(key, func(t *testing.T) {
				var foreignID uuid.UUID
				switch rc.entity {
				case entityRun:
					foreignID = seedRun()
				case entityApproval:
					foreignID = aap.seed(seedRun())
				case entityWorkspace:
					foreignID = seedWorkspace()
				case entityComponent:
					foreignID = ast.seedComponent(foreignSub)
				default:
					t.Fatalf("classOwner route %q has no entity set", key)
				}
				w := doSSO(t, srv, method, buildPath(pattern, foreignID.String()), sec, bodyFor(method, rc))
				switch rc.ownerTier {
				case tierSuper, tierEntry:
					// The byte-identical 404 a non-owner gets: no existence
					// oracle, and no ladder — a security admin does not reach a
					// live PTY, a recording replay or a workspace write on
					// someone else's entity.
					if w.Code != http.StatusNotFound {
						t.Errorf("security_admin on a FOREIGN entity, tierSuper route: status = %d, want 404 "+
							"(the tiers do not nest); body=%s", w.Code, w.Body.String())
					} else {
						assertSameAsMissing404(t, srv, method, pattern, sec, bodyFor(method, rc), w, "security_admin, tierSuper route")
					}
				case tierSecurity:
					// Inspect-or-stop IS this tier's warrant, so the bypass must
					// work — a route silently narrowed to super would strand
					// incident response, which is the other direction of the
					// same drift.
					if (w.Code == http.StatusNotFound && !unknownMCPServerAnswer(method, pattern, w)) || w.Code == http.StatusForbidden || w.Code == http.StatusUnauthorized {
						t.Errorf("security_admin on a FOREIGN entity, tierSecurity route: status = %d, want the "+
							"handler's own answer — inspect-or-stop is this tier's warrant; body=%s", w.Code, w.Body.String())
					}
				case tierOwnerOnly:
					// No admin bypass at all — not even the super admin
					// (TestAuthzMatrix's classOwner arm proves that half); a
					// security_admin gets the same byte-identical 404 a
					// non-owner gets.
					if w.Code != http.StatusNotFound {
						t.Errorf("security_admin on a FOREIGN entity, tierOwnerOnly route: status = %d, want 404 "+
							"(no admin bypass at all); body=%s", w.Code, w.Body.String())
					} else {
						assertSameAsMissing404(t, srv, method, pattern, sec, bodyFor(method, rc), w, "security_admin, tierOwnerOnly route")
					}
				default:
					t.Fatalf("classOwner route %q has no ownerTier set", key)
				}
			})
			probed++
		}
		// Every owner-scoped route is probed, not a subset: the count is what
		// catches a route that silently leaves classOwner.
		// 17 since GET /workspaces/{id}/env-as-code moved here from
		// classMember (its emitted files are the operator's authored
		// environment, and its write twin was already operatorOnly); 18 since
		// #569 added PATCH /runs/{id}; 19 since #575 added POST
		// /runs/{id}/revive; 20 since #1066 added GET /approvals/{id}/paths.
		// 23 since #658 added the three 0.8 route names (attach/ticket,
		// attach/holder, profile/synthesize) ALONGSIDE the dash/bare aliases
		// they replace — both registrations are still classOwner, so the probe
		// count grows by exactly the three new patterns (20 -> 23); 24 since
		// #1197 L2 added PATCH /runs/{id}/title; 25 since #572 added POST
		// /runs/{id}/resume; 26 since #1144 added GET /runs/{id}/events; 27
		// since #1232 added GET /runs/{id}/output; 28 since #1425 added GET
		// /runs/{id}/policy; 29 since #1428 added GET /runs/{id}/ado-tokens; 30
		// since #1891 added GET /runs/{id}/sign-in; 32 since 0.8.9 added PUT and
		// DELETE /me/components/{id}; 33 since 0.9 added GET
		// /workspaces/{id}/branches; 34 since 0.9 added GET
		// /runs/{id}/launch-intent; 35 since 0.9.3 added GET
		// /runs/{id}/containment; 38 since #2963 added POST
		// /approvals/{id}/take-over, hand-back and decline; 41 since 0.10
		// added the three /runs/{id}/desktop/files routes; 44 since 0.10
		// (#2972) added POST /runs/{id}/desktop-signin, .../shares and .../end
		// (tierEntry); 45 since 0.10 added POST
		// /runs/{id}/computer-folder/bring-back; 46 since 0.10 (#2968) added GET
		// /runs/{id}/recording-chain; 49 since 0.10 (#2972) added GET
		// /runs/{id}/desktop/sign-ins and POST .../pause and .../resume; 50 since
		// 0.10 added POST /runs/{id}/desktop/watch-ticket (tierEntry); 51 since
		// 0.10 added POST /runs/{id}/desktop/window (tierEntry); 52 since 0.10
		// added GET /runs/{id}/model-usage; 53 since 0.10 added POST
		// /runs/{id}/desktop/files/{name}/review (tierEntry); 54 since 0.10 added
		// POST /runs/{id}/exec (tierEntry); 55 since 0.10 added PATCH
		// /runs/{id}/egress (tierSuper, as revive); 57 since the Walls view added
		// GET /runs/{id}/walls and its stream; 60 since 0.11 added GET
		// /runs/{id}/previews and DELETE .../previews/{port} (tierSecurity) and
		// PUT .../previews/{port} (tierEntry); 61 since 0.11 added POST
		// /runs/{id}/desktop/local-window (tierEntry); 63 since 0.11 added POST
		// /runs/{id}/move and GET /runs/{id}/placements (tierSuper, as resume); 64
		// since rc.5 added GET /runs/{id}/clones (tierSecurity); 67 since 0.11 added GET
		// /runs/{id}/mcp-servers and POST .../{key}/restart (tierSuper) and .../{key}/stop; 68 since 0.11 added POST
		// /runs/{id}/pause (tierSuper, as resume); 69 since rc.10 added POST
		// /approvals/{id}/close-stale (tierSecurity, as deny); 70 since rc.11 added
		// GET /runs/{id}/output/stream (tierSecurity, as output); 71 since 0.12 added
		// POST /runs/{id}/children (tierEntry: the owner only, a super admin gets the 403).
		if probed != 71 {
			t.Errorf("probed %d classOwner routes, want 71 — a route that left classOwner takes its tier "+
				"assertion with it", probed)
		}
	})

	// The unit-admin tier admits a security admin on every route (unitScope passes a security caller)
	// and refuses a member at the door. 24 routes: GET /governance, the three unit writes, the two
	// grant routes, the deciders write, the candidate allowlist's set and clear, the model-usage read, the three membership writes, check, the dry run, the seven change routes,
	// and the Walls topology and stream.
	var unit int
	for key, rc := range routeMatrix {
		if rc.class != classUnit {
			continue
		}
		method, pattern, ok := strings.Cut(key, " ")
		if !ok {
			t.Fatalf("malformed routeMatrix key %q", key)
		}
		t.Run(key, func(t *testing.T) {
			p := buildPath(pattern, uuid.New().String())
			assertNotBlockedOn(t, method, pattern, "security_admin", doSSO(t, srv, method, p, secSess, bodyFor(method, rc)))
			if w := doSSO(t, srv, method, p, memberSess, bodyFor(method, rc)); w.Code != http.StatusForbidden {
				t.Errorf("member on a unit route: status = %d, want 403; body=%s", w.Code, w.Body.String())
			}
		})
		unit++
	}
	if unit != 24 {
		t.Errorf("probed %d classUnit routes, want 24", unit)
	}

	var sec, super int
	for key, rc := range routeMatrix {
		key, rc := key, rc
		if rc.class != classAdmin && rc.class != classSecurity {
			continue
		}
		method, pattern, ok := strings.Cut(key, " ")
		if !ok {
			t.Fatalf("malformed routeMatrix key %q", key)
		}
		t.Run(key, func(t *testing.T) {
			body := bodyFor(method, rc)
			p := buildPath(pattern, "x1")
			if rc.class == classSecurity {
				assertNotBlocked(t, "security_admin", doSSO(t, srv, method, p, secSess, body))
			} else if w := doSSO(t, srv, method, p, secSess, body); w.Code != http.StatusForbidden {
				t.Errorf("security_admin on a SUPER route: status = %d, want 403 (the tiers do not nest); body=%s",
					w.Code, w.Body.String())
			}
			// Both classes refuse a member, with the byte-identical body — a
			// member must never learn WHICH admin tier a route sits on.
			w := doSSO(t, srv, method, p, memberSess, body)
			if w.Code != http.StatusForbidden {
				t.Errorf("member on a %s route: status = %d, want 403; body=%s", rc.class, w.Code, w.Body.String())
			} else if !strings.Contains(w.Body.String(), "requires admin role") {
				t.Errorf("member 403 body = %q, want the tier-agnostic wording", w.Body.String())
			}
		})
		if rc.class == classSecurity {
			sec++
		} else {
			super++
		}
	}

	// The split itself, pinned as a number: §B decided 14 SEC of the 40 gated
	// routes, plus /governance's 7 and §I's directory search (all new in 0.7,
	// outside that count) = 22, and 26 SUPER — plus /drives' 7, also new in 0.7
	// and born SUPER, = 33. R1 then moved ONE route across:
	// POST /workspaces/{id}/record, which §B put in the workspace
	// egress-decision lane but which LAUNCHES a credentialed, host-mounting,
	// open-egress sandbox and stamps the caller as its owner rather than
	// deciding anything. R1 also moved FOUR reads OUT of classMember and into
	// SUPER — GET /site-config, /sources, /sources/{id} and /base-images, which
	// returned operator topology and credential refs to the whole member tier —
	// so 21 SEC / 38 SUPER. 0.7.2 then added the two /workspace-providers verbs,
	// born SUPER for the same topology reason as those four reads, = 40 SUPER,
	// and the two /agent-providers verbs beside them for the same reason again,
	// = 42 SUPER. 0.7.2 then moved ONE route OUT: POST /setup/harness-login, the
	// container LOGIN launch, which captured the CALLER'S OWN model credential
	// (= 41 SUPER); #548 retired it with the roster lane it served. Its two
	// sibling credential verbs (the token paste and the disconnect) did NOT
	// move, and #548 removed them too, see the end of this list. Issue #168 (0.8) then moved THREE /drives routes
	// OUT of SUPER and into SEC — POST /drives/grants, DELETE
	// /drives/grants/{id}, POST /drives/preview — because none of the three
	// names a host path, unlike the four /drives routes that stayed = 24 SEC /
	// 38 SUPER. 0.8's hybrid enrolment then added three: minting a device
	// enrolment token creates a credential, so it is born SUPER (= 39), while
	// the device inventory and revoke are the /tokens pair's twins and land on
	// the security tier (= 26 SEC). 0.8's user types then added four /user-types
	// routes on the security tier, a profile's peers (= 30 SEC), #506 added
	// the device pair's twins for enrolment tokens not yet redeemed, list and
	// revoke (= 32 SEC), CS-5 added the credential erase, which only
	// subtracts (= 33 SEC), and #612 the GET/PUT /permissions/availability pair
	// beside the grant rows (= 35 SEC), and #739 GET /permissions/explain, the
	// same table read at a named subject (= 37 SEC with #154's DELETE
	// /people/{principal}/ssh-keys). CS-6 added the credential inventory beside
	// the erase, metadata only (= 38 SEC). 0.8's model providers add GET/PUT
	// /model-providers, SUPER for the agent roster's reason (= 41). #575 then
	// added the standing-runs pair (GET /admin/runs/proxy-window, POST
	// /admin/runs/restart), born SUPER because a restart replaces proxies on runs
	// the caller does not own (= 43 SUPER). #166 then added POST
	// /drives/{id}/reclaim, the drive DESTROY verb, born SUPER beside the
	// family it belongs to (= 44 SUPER). #1143's launch preset writes (PUT/DELETE
	// /presets/{name}) are SUPER for the stored-policy reason (= 46 SUPER). #1157 added
	// POST /people and the per-person token mint and list on the security tier
	// (= 41 SEC). #1125's branding writes (PUT/DELETE /branding/settings) are
	// SUPER, the site-config PUT's tier (= 48 SUPER). #1142's portal registry:
	// registering is SUPER (= 49 SUPER), listing and revoking are security
	// (= 43 SEC). #548 removed the token paste and the disconnect (PUT/DELETE
	// /setup/harness-credential/{provider}) with the deployment's shared model
	// credential they wrote (= 47 SUPER). A route silently reclassified in the
	// table above would still pass every probe — it would just be enforcing the
	// WRONG tier, exactly the drift the per-route loop cannot see. #1428 added
	// the Azure DevOps organisation check beside the provider rows (= 48 SUPER).
	// #1449 added the refusal read beside it (= 49 SUPER).
	// 0.8.6 fleet-fl2 added GET /admin/runs/capacity on the security tier (= 44 SEC).
	// 0.8.6's key domains add GET /key-domains and the assignment PUT and DELETE
	// on the security tier (= 47 SEC). 0.8.6 ppl-p1 added GET /people on the
	// security tier (= 48 SEC). 0.8.6 ar-l1.3's audit retention status read and
	// attested partition drop sit beside the chain verdict on the security tier (= 50 SEC).
	// 0.8.6 ar-l1.4's person erasure joined the security tier beside the credential erase (= 51 SEC).
	// 0.8.6 gov4-b1's four /governance/changes routes joined it beside the profile and assignment
	// writes they decide (= 55 SEC).
	// 0.8.6 notify-e4's GET /approval-notify/status is the security tier's own read (= 56 SEC).
	// 0.11.1's POST /approval-notify/channels/{id}/test, a marked test message to one configured channel, sits beside it (= 138 SEC overall).
	// 0.8.6 scim-a7's read-only SCIM status sits beside the person erasure (= 57 SEC).
	// 0.8.9's organisation components add GET /components and PUT and DELETE
	// /components/{id} on the SUPER tier (= 52 SUPER).
	// 0.9 B-P1's GET and PUT /governance/egress-baseline sit with the other governance writes
	// (= 59 SEC).
	// 0.9 adds the SUPER identity-unbind route (= 53 SUPER).
	// Runner registration token mint adds one more admin route (= 54 SUPER).
	// 0.9 runner pools add six SUPER routes (pool create, update and delete, the executor
	// membership pair, the organisation default: = 60) and the 3 use-policy routes (= 62 SEC).
	// 0.9 run templates add the 3 /admin/template-group-admins routes (= 63 SUPER).
	// 0.9 runners management adds the security tier's five reads and the token revoke (the runner list
	// and detail, the unused-token list and revoke, the runners switch read: = 67 SEC) and the switch
	// write on the SUPER tier (= 64 SUPER).
	// 0.9 runner revoke, DELETE /runners/{id}, is the security tier's (= 68 SEC).
	// #1510's 3 /shared-secrets routes are SUPER (= 67 SUPER).
	// 0.9 invitations add the security tier's create, two lists and revoke, and service identities its five
	// routes (= 77 SEC). POST /tokens/{id}/move adds one more (= 78 SEC).
	// 0.9 H12's GET and PUT /governance/credential-delivery are the security tier's (= 80 SEC).
	// 0.9 RP-1's remote-hosted runners: the two reads and the people-policy pair are the security tier's
	// (= 84 SEC), the rename is SUPER (= 68 SUPER).
	// 0.9 member drives add the SUPER list and delete of people's drives (= 70 SUPER).
	// 0.9.3 organization runners add the org mint, the org claim, the trust write and the org runner's
	// limits write on the security tier (= 88 SEC).
	// 0.9.3 K4 adds an organization runner to an organization pool and takes it out, on the SUPER tier (= 72 SUPER).
	// 0.9.3 adds a held Kubernetes run's node record, POST /runs/{id}/node-record, on the security tier (= 89 SEC).
	// 0.10 adds the Wardyn boundary read, write and dry run on the security tier (= 92 SEC).
	// 0.10 TREE-API adds PUT /governance/memberships/{id} (move) and its promote route on the security tier (= 94 SEC).
	// 0.10 RESTRICT-PIN adds the 3 /governance/restrictions routes and PUT /workspaces/{id}/owning-unit on the security tier (= 98 SEC).
	// 0.10 FEAT-1KUBE adds PUT /components/{id}/kubectl-token beside the component writes (= 73 SUPER).
	// 0.10 approval rules add their list, write, delete and dry run on the security tier (= 96 SEC).
	// 0.10 moves GET /drives to the security tier for a read-only Drives page (= 97 SEC, 72 SUPER).
	// 0.10 RESTRICT-PIN is merged over those (= 103 SEC).
	// 0.10 unit admins move GET /governance, the unit and membership writes, check, the dry run and the
	// four change routes to the unit-admin tier (= 90 SEC; the promotion stays).
	// 0.10 DESK-LOCKS adds GET and PUT /governance/recording, the boundary's recording minimum, on the security tier (= 92 SEC).
	// 0.10 final §3 moves GET, POST and DELETE /base-images to the security tier, which sees and writes
	// prewrapped rows only, and adds POST /base-images/{id}/check beside them (= 96 SEC, 69 SUPER).
	// 0.10 workloads add the 3 /workload-bindings routes (create, list, delete) on the security tier: a binding is
	// standing authority over a service identity, made by a signed-in person with the security role (= 99 SEC).
	// 0.10 kept machines add the admin list and delete of the machines people keep, GET /machines/kept and
	// DELETE /machines/kept/{id}, on the SUPER tier, as member drives' list and delete are (= 71 SUPER).
	// 0.10 audit receipts add GET /audit/receipt, GET /audit/checkpoints and GET /audit/receipt-keys beside
	// GET /audit/chain/verify on the security tier: a receipt shows other rows' hashes, and the evidence half
	// of the security admin's job is theirs (= 102 SEC).
	// 0.10 platform envelopes add PUT and DELETE /governance/units/{id}/envelope on the security tier: an
	// envelope names the groups a unit admin's group adds may apply for without a second person (= 104 SEC).
	// An organisation component's unit pin joins the workspace's on the security tier (= 105 SEC).
	// 0.10.2 adds seven SUPER routes: the issuer-portal switch-on (POST /admin/portal-issuers/activate), a binding's
	// retirement (DELETE /admin/portal-issuers/{k}) and a portal's admission rule (PUT /admin/delegates/{id}/admission),
	// and the service grant's secret write and delete (PUT and DELETE /model-providers/{id}/service-grant/secret), its
	// removal (DELETE /model-providers/{id}/service-grant) and the clean-up retry (POST
	// /service-grant-cleanups/{uid}/retry) (= 78 SUPER).
	// 0.10.2 adds the release of the Docker volume drives held since the upgrade, POST
	// /admin/drives/legacy-docker/release, on the SUPER tier beside POST /admin/sandboxes/sweep: it answers for every
	// person's drives (= 79 SUPER).
	// 0.10.2 portal people add the portal-person lookup, a person's portal list, the suspension and the portal
	// lifecycle status on the security tier: a suspension is the fast cut the security admin owns (= 109 SEC). The
	// reactivation and the purge, which undo or end a person for good, are SUPER (= 81 SUPER).
	// 0.11 adds port forwarding over the organisation, GET /runs/{id}/attach/forward, on the SUPER tier beside the terminal's ticket-less lane (= 82 SUPER).
	// The assistant's settings add their read and write on the SUPER tier (= 84 SUPER, with the attach forward route above).
	// The approval counts add their read and write on the security tier (= 111 SEC).
	// Agent rules add GET /agent-rules and PUT and DELETE /agent-rules/{harness} on the security tier (= 114 SEC).
	// Inbound federation (#3787) adds its switch read and write and the four trust routes on the security tier (= 120 SEC, with the approval counts and agent rules above).
	// The org sites add GET /org-sites/drives on the security tier and 8 admin-tier writes (= 121 SEC / 92 SUPER).
	// Windows VM licences add the five /windows-images routes on the security tier, beside /base-images, and the nine
	// /windows-licence-pools routes, its holders and seats, on the SUPER tier, beside the runner-pool writes (= 126 SEC / 101 SUPER).
	// An organisation runner's walls add GET, PUT and DELETE /runners/{id}/walls on the security tier, beside the org
	// runner's limits and trust writes (= 129 SEC).
	// List sources add GET /governance/list-sources, PUT and DELETE /governance/list-sources/{name} and the three
	// credential version routes on the security tier, beside the egress baseline (= 135 SEC).
	// Runner labels add PUT /runners/{id}/labels on the security tier: operator labels reach audit rows and the
	// export, so a security operator writes them (= 136 SEC).
	// The post-quantum posture read joins the security tier beside the egress baseline it reports on (= 137 SEC).
	// The runner drain and undrain routes narrow where runs start and are SUPER (= 103 SUPER).
	// Drives kept on an organisation runner add GET /drives/places and PUT and DELETE /drives/{id}/place on the SUPER tier, beside the drive writes (= 106 SUPER).
	// A service grant's staged secret adds its promotion (POST /model-providers/{id}/service-grant/secret/promote) and
	// its discard (DELETE /model-providers/{id}/service-grant/secret/staged) beside the secret's write (= 108 SUPER).
	// The local MCP usage read (GET /site-config/local-mcp-usage) sits beside GET /site-config (= 109 SUPER).
	// A service grant's key generation (POST /model-providers/{id}/service-grant/key) sits beside the secret's write (= 110 SUPER).
	// A service identity's co-sponsors add POST /service-identities/{name}/sponsors and DELETE
	// /service-identities/{name}/sponsors/{principal} on the security tier, beside its create and retire (= 140 SEC).
	// A model provider's secret-backed header value adds its write and delete (PUT and DELETE
	// /model-providers/{id}/headers/{name}/secret) beside the service grant's secret (= 112 SUPER).
	if sec != 140 || super != 112 {
		t.Errorf("tier split = %d security / %d admin, want 140 / 112 (PLUS the 2 header value routes, PLUS the 2 service identity co-sponsor routes, PLUS the service grant key generation, PLUS the local MCP usage read, PLUS the service grant secret's promote and discard, PLUS the approval notification test send, PLUS the 3 SUPER drive place routes, PLUS the 2 /runners/{id}/drain routes, PLUS GET /post-quantum/posture, PLUS the runner labels write, PLUS the 6 /governance/list-sources security routes, PLUS the 3 org runner /walls security routes, PLUS the 5 /windows-images security routes and the 9 /windows-licence-pools SUPER routes, PLUS inbound federation's 6 switch and trust routes, PLUS GET /org-sites/drives, PLUS the 3 /agent-rules routes, PLUS the 2 /governance/approval-counts routes, PLUS the 2 /assistant/settings routes, PLUS the attach forward route, PLUS the 4 portal-person security routes and the portal reactivate and purge, PLUS the legacy Docker drive release, PLUS the 7 SUPER issuer-portal and service-grant routes, PLUS the 2 /governance/units/{id}/envelope writes, PLUS the 3 audit receipt, checkpoint and key reads, PLUS the 2 /machines/kept routes, PLUS the 3 /workload-bindings routes, PLUS final section 3's 4 /base-images routes, MINUS the 13 routes the unit-admin tier took, PLUS the 2 /governance/recording routes + the 3 /governance/restrictions routes and the workspace owning-unit pin + the component owning-unit pin + the membership move and promote + the 4 approval-rule routes + the 3 Wardyn boundary routes + the node record + the 2 organization pool runner routes + the 4 organization runner routes + the SUPER list and delete of people's drives + the 2 /remote-runners reads and the people-policy pair + the 2 /governance/credential-delivery routes + the token move + the 5 service-identity routes + the 4 invitation routes + the runner revoke + the runners list, detail, token list and revoke and switch read + the 2 /governance/egress-baseline routes + the 3 /key-domains routes + section B's 14 SEC + governance's 7 + section I's directory search + the device inventory and revoke + the enrolment-token list and revoke + the 4 /user-types routes + the credential erase + the SSH key removal + the 2 /permissions/availability routes + GET /permissions/explain + the credential inventory + #1157's 3 /people routes + #1142's portal list and revoke + the fleet capacity read + GET /people + the audit retention read and drop + the person erasure + the 4 /governance/changes routes + GET /approval-notify/status + the SCIM status read, MINUS record, PLUS #168's 3 moved /drives routes and the moved GET /drives; and 26 SUPER + /drives' 7 + record + the four operator-topology reads + 0.7.2's GET/PUT /workspace-providers and GET/PUT /agent-providers + the device enrolment-token mint + 0.8's GET/PUT /model-providers + #575's standing-runs pair + #166's POST /drives/{id}/reclaim + #1143's preset writes + #1125's branding writes + #1142's portal registration + #1428's org check + #1449's refusal read, MINUS the reclassified POST /setup/harness-login, MINUS #168's 3 moved /drives routes and the moved GET /drives, MINUS #548's retired paste and disconnect, PLUS the identity unbind, runner registration token mint, the runners switch write, 0.9's 6 runner-pool writes and the 3 template-group-admins routes and the 3 /shared-secrets routes and the remote-hosted runner rename, PLUS the member team drive write bit, PLUS the 7 site writes)", sec, super)
	}
}

// TestDecide_MemberKindRestriction is the HIGH-1 review fix's dedicated
// coverage: TestAuthzMatrix's classOwner case only ever seeds an
// egress_domain approval (aap.seed), so it proves ownership scoping but never
// exercises decide()'s per-Kind restriction. A member who owns the run may
// decide an egress_domain approval on it (unchanged from item 3) but NOT a
// credential or tool_call approval on that SAME owned run — those stay
// admin-only regardless of ownership (self-approving either would self-mint a
// real credential / reopen the clamped ceiling under the member's own
// authority). Both get the byte-identical "approval not found" 404 a foreign
// approval would (no existence/kind oracle), never 403.
func TestDecide_MemberKindRestriction(t *testing.T) {
	ast := newAuthzStore()
	aap := newAuthzApprovals(ast)
	h := newHarness(t)
	cfg := baseTestConfig(h, ast)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Approvals = aap
	srv := New(cfg)

	const memberSub = "sub-member-kind"
	member := ssoSession(t, memberSub, "member-kind@corp.example", oidc.RoleUser)

	runID := uuid.New()
	ast.mu.Lock()
	ast.runs[runID] = types.AgentRun{ID: runID, CreatedBy: memberSub, State: types.RunRunning}
	ast.mu.Unlock()

	seed := func(kind types.ApprovalKind) uuid.UUID {
		id := uuid.New()
		aap.mu.Lock()
		aap.byID[id] = types.ApprovalRequest{ID: id, RunID: runID, Kind: kind, State: types.ApprovalPending, RequestedAt: time.Now().UTC()}
		aap.mu.Unlock()
		return id
	}

	for _, kind := range []types.ApprovalKind{types.ApprovalCredential, types.ApprovalToolCall} {
		for _, path := range []string{"/approve", "/deny"} {
			id := seed(kind)
			w := doSSO(t, srv, http.MethodPost, "/api/v1/approvals/"+id.String()+path, member, "")
			if w.Code != http.StatusNotFound {
				t.Errorf("owning member deciding a %s approval via %s: status = %d, want 404 (admin-only regardless of ownership); body=%s",
					kind, path, w.Code, w.Body.String())
			}
		}
	}

	// Contrast case: the SAME owning member CAN decide an egress_domain
	// approval on the SAME run — the restriction is kind-specific, not a
	// blanket "members can never decide their own approvals".
	egressID := seed(types.ApprovalEgressDomain)
	if w := doSSO(t, srv, http.MethodPost, "/api/v1/approvals/"+egressID.String()+"/approve", member, ""); w.Code != http.StatusOK {
		t.Errorf("owning member deciding their own egress_domain approval: status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// in-memory store.Store fake
//
// Full coverage (compile-time asserted against store.Store) rather than an
// embedded-nil partial fake: this matrix issues real requests against
// admin/member-open routes too, and a nil-embedded Store would panic
// (Recoverer-caught 500) on the first untouched method — masking exactly the
// kind of "did auth even run" signal this test exists to catch. Every method
// beyond CreateRun/GetRun/ListRuns*/UpdateRunStateIf* is a minimal, honest
// stub (empty list / ErrNotFound / no-op) — the matrix's job is the
// authorization boundary, not full functional fidelity per route.
type authzStore struct {
	unsupportedRunMethods
	mu   sync.Mutex
	runs map[uuid.UUID]types.AgentRun
	// sponsoredAsked is the WithSponsored the last ListRunsFiltered carried (fakeRunsFilteredStore).
	sponsoredAsked bool
	// workspaces is real rather than a hard-wired ErrNotFound because `always`
	// — the one decision scope that writes durable config — is otherwise
	// unreachable: decide()'s rule 7 loads the workspace and the write-back
	// updates it, so a stub can only ever exercise always's REJECT paths and a
	// green build would never notice the durable half regressing. Seeded ids
	// only; an unseeded id still answers ErrNotFound, so every route the matrix
	// above walks reads exactly as it did before.
	workspaces map[uuid.UUID]types.Workspace
	tickets    map[string]store.AttachTicket
	// siteCfg is real rather than a hard-wired zero so the matrix walks with the
	// agent roster enforced. Seeded by newAuthzMatrixServer; every other
	// consumer reads the same empty document it read before.
	siteCfg types.SiteConfig
	// The hybrid device capability (store.DeviceStore), so the matrix walks
	// the device routes with it PRESENT — a device-route 401 is then deviceAuth
	// refusing the credential, not the capability being absent
	// (devices_test.go).
	*fakeDeviceStore
	// The portal capability (store.DelegateStore), for the same reason
	// (delegation_test.go).
	*fakeDelegateStore
	// The component capability (store.ComponentStore), so the by-id component
	// routes have rows to own (components_fake_store_test.go).
	fakeComponentStore
	// The unit-admin grants (store.UnitAdminStore), holding the matrix's unit admin
	// (governance_scope_fakes_test.go).
	*fakeUnitAdminStore
}

func newAuthzStore() *authzStore {
	return &authzStore{
		runs:               map[uuid.UUID]types.AgentRun{},
		workspaces:         map[uuid.UUID]types.Workspace{},
		tickets:            map[string]store.AttachTicket{},
		fakeDeviceStore:    newFakeDeviceStore(),
		fakeDelegateStore:  newFakeDelegateStore(),
		fakeUnitAdminStore: newMatrixUnitAdmins(),
	}
}

var _ store.Store = (*authzStore)(nil)
var _ store.RunsByCreatorPager = (*authzStore)(nil)

func (s *authzStore) Ping(_ context.Context) error { return nil }

// RunCapacity answers the fleet capacity read so the matrix's admin probes reach the handler's 200.
func (s *authzStore) RunCapacity(context.Context, store.RunCapacityOpts) (store.RunCapacity, error) {
	return store.RunCapacity{}, nil
}

func (s *authzStore) CreateRun(_ context.Context, r types.AgentRun) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	s.runs[r.ID] = r
	return r, nil
}

func (s *authzStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return types.AgentRun{}, store.ErrNotFound
	}
	return r, nil
}

// The launch-intent capability (store.LaunchIntentStore), read off the runs a
// fixture seeded or created with one.
var _ store.LaunchIntentStore = (*authzStore)(nil)

func (s *authzStore) ListLaunchIntents(_ context.Context, createdBy string, limit int) ([]store.LaunchIntentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.LaunchIntentRecord
	for _, r := range s.runs {
		if r.CreatedBy == createdBy && r.LaunchIntent != nil && len(out) < limit {
			out = append(out, store.LaunchIntentRecord{RunID: r.ID, Title: r.Title, CreatedAt: r.CreatedAt})
		}
	}
	return out, nil
}

func (s *authzStore) GetLaunchIntent(_ context.Context, id uuid.UUID, createdBy string) (store.LaunchIntentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok || r.CreatedBy != createdBy || r.LaunchIntent == nil {
		return store.LaunchIntentRecord{}, store.ErrNotFound
	}
	return store.LaunchIntentRecord{RunID: r.ID, Title: r.Title, CreatedAt: r.CreatedAt, Document: r.LaunchIntent}, nil
}

func (s *authzStore) DeleteLaunchIntentsCreatedBy(_ context.Context, createdBy string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for id, r := range s.runs {
		if r.CreatedBy == createdBy && r.LaunchIntent != nil {
			r.LaunchIntent = nil
			s.runs[id] = r
			n++
		}
	}
	return n, nil
}

func (s *authzStore) ListRuns(context.Context) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]types.AgentRun, 0, len(s.runs))
	for _, r := range s.runs {
		out = append(out, r)
	}
	return out, nil
}

// CountActiveRunsBy is real rather than a 0 stub so the governance quota reads
// the same rows every other creator-scoped answer here does.
func (s *authzStore) CountActiveRunsBy(_ context.Context, createdBy string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.runs {
		if r.CreatedBy == createdBy && !r.State.IsTerminal() {
			n++
		}
	}
	return n, nil
}

func (s *authzStore) ListRunsPageByCreator(_ context.Context, createdBy string, _ store.Page, _ *store.RunUnitScope) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []types.AgentRun{}
	for _, r := range s.runs {
		if r.CreatedBy == createdBy {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *authzStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok || r.State != from {
		return false, nil
	}
	r.State = to
	s.runs[id] = r
	return true, nil
}

func (s *authzStore) UpdateRunStateIfIdle(ctx context.Context, id uuid.UUID, from, to types.RunState, _ time.Time) (bool, error) {
	return s.UpdateRunStateIf(ctx, id, from, to)
}

func (s *authzStore) mutateRun(id uuid.UUID, fn func(*types.AgentRun)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return store.ErrNotFound
	}
	fn(&r)
	s.runs[id] = r
	return nil
}

func (s *authzStore) SetSandboxRef(_ context.Context, id uuid.UUID, ref string) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.SandboxRef = ref })
}
func (s *authzStore) SetRunImage(_ context.Context, id uuid.UUID, image string) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.Image = image })
}
func (s *authzStore) SetRunImageArches(_ context.Context, id uuid.UUID, arches []string) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.ImageArches = arches })
}
func (s *authzStore) SetRunImageAdmission(_ context.Context, id uuid.UUID, v *types.ImageAdmissionVerdict) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.ImageAdmission = v })
}
func (s *authzStore) SetRunDiskMiB(_ context.Context, id uuid.UUID, mib int) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.DiskMiB = mib })
}
func (s *authzStore) SetRunAgentExecID(_ context.Context, id uuid.UUID, execID string) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.AgentExecID = execID })
}
func (s *authzStore) SetRunFailureHint(_ context.Context, id uuid.UUID, hint string) error {
	return s.mutateRun(id, func(r *types.AgentRun) { r.FailureHint = hint })
}
func (s *authzStore) TouchRun(context.Context, uuid.UUID) error { return nil }

func (s *authzStore) CreatePolicy(_ context.Context, p types.RunPolicy) (types.RunPolicy, error) {
	if p.ID == uuid.Nil {
		p.ID = uuid.New()
	}
	return p, nil
}
func (s *authzStore) GetPolicy(context.Context, uuid.UUID) (types.RunPolicy, error) {
	return types.RunPolicy{}, store.ErrNotFound
}
func (s *authzStore) ListPolicies(context.Context) ([]types.RunPolicy, error) { return nil, nil }
func (s *authzStore) UpdatePolicy(context.Context, uuid.UUID, time.Time, string, types.RunPolicySpec) (types.RunPolicy, error) {
	return types.RunPolicy{}, store.ErrNotFound
}
func (s *authzStore) DeletePolicy(context.Context, uuid.UUID) error { return nil }

func (s *authzStore) CreateWorkspace(_ context.Context, ws types.Workspace) (types.Workspace, error) {
	if ws.ID == uuid.Nil {
		ws.ID = uuid.New()
	}
	return ws, nil
}
func (s *authzStore) GetWorkspace(_ context.Context, id uuid.UUID) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return types.Workspace{}, store.ErrNotFound
	}
	return ws, nil
}
func (s *authzStore) ListWorkspaces(context.Context) ([]types.Workspace, error) { return nil, nil }
func (s *authzStore) UpdateWorkspace(context.Context, uuid.UUID, types.Workspace, bool) (types.Workspace, error) {
	return types.Workspace{}, store.ErrNotFound
}

// SetWorkspaceApprovedEgress / SetWorkspaceDeniedEgress mirror the PG
// statements' SEMANTICS, EgressEditedAt included. That stamp is not bookkeeping:
// it is the whole reason the documented undo (this PUT) survives a restart, so a
// fake that replaced the list without it would keep every test green while
// ReconcileWorkspaceEgressDecisions quietly resurrected removed hosts — the
// exact defect the reconcile probes pin.
func (s *authzStore) SetWorkspaceApprovedEgress(_ context.Context, id uuid.UUID, domains []string) (types.Workspace, error) {
	return s.setWorkspaceEgressList(id, domains, true)
}

func (s *authzStore) SetWorkspaceDeniedEgress(_ context.Context, id uuid.UUID, domains []string) (types.Workspace, error) {
	return s.setWorkspaceEgressList(id, domains, false)
}

func (s *authzStore) setWorkspaceEgressList(id uuid.UUID, domains []string, approved bool) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return types.Workspace{}, store.ErrNotFound
	}
	if approved {
		ws.ApprovedEgress = domains
	} else {
		ws.DeniedEgress = domains
	}
	at := time.Now().UTC()
	ws.EgressEditedAt = &at
	s.workspaces[id] = ws
	return ws, nil
}

// AddWorkspaceEgressDecision mirrors the SEMANTICS of the PG statement backing
// it, not merely its signature. The cross-list removal is the half worth
// mirroring: deny beats allow everywhere the proxy evaluates policy, so a host
// left on both lists makes one direction a silent no-op — a fake that only
// appended would let exactly that fault through green. Dedupe and the
// "an already-listed host always passes the cap" rule are here for the same
// reason: an idempotent re-decide must not be reported as "cap reached".
func (s *authzStore) AddWorkspaceEgressDecision(_ context.Context, id uuid.UUID, host string, allow bool, maxApproved int) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return types.Workspace{}, store.ErrNotFound
	}
	add, remove := &ws.ApprovedEgress, &ws.DeniedEgress
	if !allow {
		add, remove = remove, add
	}
	if !slices.Contains(*add, host) {
		if len(*add) >= maxApproved {
			return types.Workspace{}, store.ErrConflict
		}
		*add = append(*add, host)
	}
	*remove = slices.DeleteFunc(*remove, func(h string) bool { return h == host })
	s.workspaces[id] = ws
	return ws, nil
}
func (s *authzStore) SetWorkspaceLLMCred(context.Context, uuid.UUID, *types.WorkspaceLLMCred) (types.Workspace, error) {
	return types.Workspace{}, store.ErrNotFound
}

// SetWorkspaceOwner is REAL (not a stub) so the reassign tests can assert the
// column actually moved and that a re-read shows the row operator-owned.
func (s *authzStore) SetWorkspaceOwner(_ context.Context, id uuid.UUID, owner string) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return types.Workspace{}, store.ErrNotFound
	}
	ws.OwnedBy = owner
	s.workspaces[id] = ws
	return ws, nil
}
func (s *authzStore) SetWorkspaceOwningUnit(_ context.Context, id uuid.UUID, unit *uuid.UUID) (types.Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ws, ok := s.workspaces[id]
	if !ok {
		return types.Workspace{}, store.ErrNotFound
	}
	ws.OwningUnitID = unit
	s.workspaces[id] = ws
	return ws, nil
}
func (s *authzStore) SetWorkspaceRequirements(context.Context, uuid.UUID, map[string]types.WorkspaceRequirement) (types.Workspace, error) {
	return types.Workspace{}, store.ErrNotFound
}
func (s *authzStore) SetWorkspaceRecordResult(context.Context, uuid.UUID, string, json.RawMessage, string, uuid.UUID) (types.Workspace, bool, error) {
	return types.Workspace{}, false, store.ErrNotFound
}
func (s *authzStore) ClaimWorkspaceActiveRun(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID) (types.Workspace, bool, error) {
	return types.Workspace{}, false, store.ErrNotFound
}
func (s *authzStore) ClearWorkspaceActiveRun(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}
func (s *authzStore) SetWorkspaceBuiltImage(context.Context, uuid.UUID, string, string, string, *types.ImageBuild) (bool, error) {
	return false, store.ErrNotFound
}
func (s *authzStore) SetWorkspaceImportState(context.Context, uuid.UUID, types.WorkspaceStatus, *uuid.UUID, *uuid.UUID) (types.Workspace, bool, error) {
	return types.Workspace{}, false, store.ErrNotFound
}
func (s *authzStore) SetWorkspaceScanResult(context.Context, uuid.UUID, json.RawMessage, uuid.UUID) (types.Workspace, bool, error) {
	return types.Workspace{}, false, store.ErrNotFound
}
func (s *authzStore) MergeWorkspaceRequirements(context.Context, uuid.UUID, map[string]types.WorkspaceRequirement) (types.Workspace, error) {
	return types.Workspace{}, store.ErrNotFound
}
func (s *authzStore) DeleteWorkspace(ctx context.Context, id uuid.UUID, check func(types.Workspace) error) (types.Workspace, error) {
	if check == nil {
		return types.Workspace{}, store.ErrWorkspaceDeleteUnchecked
	}
	ws, err := s.GetWorkspace(ctx, id)
	if err != nil {
		return types.Workspace{}, err
	}
	if err := check(ws); err != nil {
		return ws, err
	}
	return ws, nil
}

func (s *authzStore) UpsertSource(_ context.Context, src types.Source) (types.Source, error) {
	if src.ID == uuid.Nil {
		src.ID = uuid.New()
	}
	return src, nil
}
func (s *authzStore) GetSource(context.Context, uuid.UUID) (types.Source, error) {
	return types.Source{}, store.ErrNotFound
}
func (s *authzStore) GetSourcesByIDs(context.Context, []uuid.UUID) (map[uuid.UUID]types.Source, error) {
	return nil, nil
}
func (s *authzStore) ListSources(context.Context) ([]types.Source, error) { return nil, nil }
func (s *authzStore) UpdateSourceConfig(context.Context, uuid.UUID, string, map[string]types.WorkspaceRequirement) (types.Source, error) {
	return types.Source{}, store.ErrNotFound
}
func (s *authzStore) WorkspacesAttaching(context.Context, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (s *authzStore) DeleteSource(context.Context, uuid.UUID, bool) ([]string, error) {
	return []string{}, nil
}
func (s *authzStore) ClaimSourceActiveRun(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (s *authzStore) ClearSourceActiveRun(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (s *authzStore) SetSourceScanResult(context.Context, uuid.UUID, []byte, types.WorkspaceStatus, uuid.UUID, map[string]types.WorkspaceRequirement) (types.Source, error) {
	return types.Source{}, store.ErrNotFound
}
func (s *authzStore) SetSourceScanResultUnfenced(context.Context, uuid.UUID, []byte, types.WorkspaceStatus, map[string]types.WorkspaceRequirement) (types.Source, error) {
	return types.Source{}, store.ErrNotFound
}

func (s *authzStore) UpsertBaseImage(_ context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error) {
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}
	return b, nil
}
func (s *authzStore) UpdateBaseImageName(_ context.Context, id uuid.UUID, name string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{ID: id, Name: name}, nil
}
func (s *authzStore) ListBaseImages(context.Context) ([]types.BaseImageEntry, error) { return nil, nil }
func (s *authzStore) WorkspacesUsingBaseImage(context.Context, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (s *authzStore) DeleteBaseImage(context.Context, uuid.UUID, bool) ([]string, error) {
	return []string{}, nil
}
func (s *authzStore) GetBaseImage(context.Context, uuid.UUID) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, store.ErrNotFound
}
func (s *authzStore) GetBaseImageByRef(context.Context, string, string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, store.ErrNotFound
}
func (s *authzStore) ClaimImageCheck(context.Context, uuid.UUID, uuid.UUID) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, store.ErrNotFound
}
func (s *authzStore) FinishImageCheck(context.Context, uuid.UUID, string, uuid.UUID, string, string, []string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, store.ErrNotFound
}
func (s *authzStore) LiveImageCheckAttempts(context.Context) (map[uuid.UUID]bool, error) {
	return nil, nil
}

func (s *authzStore) CreateGrant(_ context.Context, g types.CredentialGrant) (types.CredentialGrant, error) {
	if g.ID == uuid.Nil {
		g.ID = uuid.New()
	}
	return g, nil
}
func (s *authzStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return nil, nil
}

// Approval CRUD on Store itself is never exercised by the API layer directly
// (it always goes through Config.Approvals — authzApprovals below); these
// exist only to satisfy store.Store.
func (s *authzStore) CreateApproval(_ context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	return a, nil
}
func (s *authzStore) GetApproval(context.Context, uuid.UUID) (types.ApprovalRequest, error) {
	return types.ApprovalRequest{}, store.ErrNotFound
}
func (s *authzStore) ListApprovals(context.Context, types.ApprovalState) ([]types.ApprovalRequest, error) {
	return nil, nil
}
func (s *authzStore) DecideApproval(context.Context, uuid.UUID, types.ApprovalDecision) (types.ApprovalRequest, error) {
	return types.ApprovalRequest{}, store.ErrNotFound
}

func (s *authzStore) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return nil, nil
}
func (s *authzStore) QueryRecentAuditEvents(context.Context, int) ([]types.AuditEvent, error) {
	return nil, nil
}
func (s *authzStore) LatestOrganisationAuditEvent(context.Context, string, types.ActorType, string) (types.AuditEvent, error) {
	return types.AuditEvent{}, store.ErrNotFound
}

func (s *authzStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.siteCfg, nil
}

// PutSiteConfig ECHOES without persisting, and that is deliberate: the matrix
// probes every write route with a generic body, so a persisting double would
// let `PUT /site-config` (or `PUT /agent-providers`) blank the seeded roster
// mid-walk and make a LATER route's classification depend on map iteration
// order. Nothing in the matrix reads back what a probe wrote.
func (s *authzStore) PutSiteConfig(_ context.Context, cfg types.SiteConfig) (types.SiteConfig, error) {
	return cfg, nil
}

func (s *authzStore) PutRef(context.Context, string, string) error { return nil }
func (s *authzStore) GetRef(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *authzStore) DeleteRef(context.Context, string) error { return nil }

func (s *authzStore) MintAttachTicket(_ context.Context, token string, t store.AttachTicket, _, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tickets[token] = t
	return nil
}
func (s *authzStore) ConsumeAttachTicket(_ context.Context, token string, _ time.Time) (store.AttachTicket, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tickets[token]
	if ok {
		delete(s.tickets, token)
	}
	return t, ok, nil
}

// SSH gateway key registry (rebase compile trap, per the reviewer's own
// note): store.Store gained these four methods on the SSH lane
// (0033_ssh_public_keys.sql). The matrix's GET/POST /me/ssh-keys and DELETE
// /me/ssh-keys/{fingerprint} routes are classMember — item 2's coarse
// admit/refuse boundary, not full functional fidelity (see routeClass's own
// doc comment) — so honest stubs are enough; never exercised beyond "does the
// handler reach the store at all".
func (s *authzStore) AddSSHKey(_ context.Context, k types.SSHPublicKey) (types.SSHPublicKey, error) {
	return k, nil
}
func (s *authzStore) ListSSHKeysByPrincipal(context.Context, string) ([]types.SSHPublicKey, error) {
	return nil, nil
}
func (s *authzStore) GetSSHKeyByFingerprint(context.Context, string) (types.SSHPublicKey, error) {
	return types.SSHPublicKey{}, store.ErrNotFound
}
func (s *authzStore) DeleteSSHKey(context.Context, string, string) error { return nil }
func (s *authzStore) DeleteSSHKeys(context.Context, string) (int, error) { return 0, nil }
func (s *authzStore) RefreshSSHKeyRoles(context.Context, string, string, time.Time) error {
	return nil
}
func (s *authzStore) RefreshAPITokenIdentity(context.Context, string, string, string, []string, bool) error {
	return nil
}

// per-user api tokens (migration 0045)
//
// Honest empty state, same rationale as the SSH stubs above: this matrix pins
// the coarse admit/refuse boundary of the five token routes, not the feature.
// GetAPITokenByRaw returning ErrNotFound is what makes every bearer in this file
// take the pre-existing admin path — the matrix presents session cookies and the
// admin token, never a `wdn_` bearer, so the token auth branch must be inert
// here. apitokens_test.go is that branch's own pin.
func (s *authzStore) CreateAPIToken(_ context.Context, t types.APIToken, _ string) (types.APIToken, error) {
	return t, nil
}
func (s *authzStore) GetAPITokenByRaw(context.Context, string) (types.APIToken, error) {
	return types.APIToken{}, store.ErrNotFound
}
func (s *authzStore) TouchAPIToken(context.Context, uuid.UUID, time.Time) error { return nil }
func (s *authzStore) ListAPITokensByPrincipal(context.Context, string) ([]types.APIToken, error) {
	return nil, nil
}
func (s *authzStore) ListAPITokens(context.Context) ([]types.APIToken, error) { return nil, nil }
func (s *authzStore) RevokeAPIToken(context.Context, uuid.UUID, string, time.Time) (types.APIToken, error) {
	return types.APIToken{}, store.ErrNotFound
}

// capability grants (migration 0042)
//
// authzStore is the one NON-embedding store.Store double in the tree (see this
// type's doc comment on why it implements every method rather than embedding),
// so widening Store lands here as six compile errors until they are stubbed.
//
// The stubs are honest EMPTY state, not permissive shortcuts: no grants and no
// enforcement rows is exactly a freshly-upgraded 0.5 deployment, so every route
// this matrix walks resolves precisely as it did before 0042 existed. That is
// the state the back-compat proof wants under the authorization matrix; the
// resolver's own allow/deny/precedence matrix lives in capabilities_test.go
// with a store double that can actually hold rows.
func (s *authzStore) UpsertCapabilityGrant(_ context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error) {
	return g, nil
}
func (s *authzStore) DeleteCapabilityGrant(context.Context, uuid.UUID) (types.CapabilityGrant, error) {
	return types.CapabilityGrant{}, store.ErrNotFound
}
func (s *authzStore) ListCapabilityGrants(context.Context) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (s *authzStore) ListGroupDenyGrants(context.Context, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (s *authzStore) ListCapabilityGrantsFor(context.Context, []string, []string, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (s *authzStore) GetCapabilityEnforcement(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}
func (s *authzStore) PutCapabilityEnforcement(_ context.Context, enabled map[string]bool) (map[string]bool, error) {
	return enabled, nil
}

func (s *authzStore) ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error) {
	return map[string]map[string]bool{}, nil
}

func (s *authzStore) SetCapabilityRestriction(context.Context, string, string, bool, string) error {
	return nil
}

// role mappings (migration 0051, Phase 2 lane A)
//
// Same honest-empty-state posture as the capability grant stubs above: no
// rows is exactly a freshly-upgraded deployment with nothing configured on
// the People step, so /access's routes resolve without panicking and the
// matrix's admin/member/unauthenticated boundary is what gets exercised, not
// a hand-rolled fixture.
func (s *authzStore) UpsertRoleMapping(_ context.Context, m types.RoleMapping) (types.RoleMapping, error) {
	return m, nil
}
func (s *authzStore) DeleteRoleMapping(context.Context, uuid.UUID) error {
	return store.ErrNotFound
}
func (s *authzStore) ListRoleMappings(context.Context) ([]types.RoleMapping, error) {
	return nil, nil
}

// user types (migration 0071_user_types)
//
// The same honest empty state: the matrix exercises the tier on /user-types,
// not the rows behind it.
func (s *authzStore) ListUserTypes(context.Context) ([]types.UserType, error) { return nil, nil }
func (s *authzStore) GetUserType(context.Context, string) (types.UserType, error) {
	return types.UserType{}, store.ErrNotFound
}
func (s *authzStore) CreateUserType(_ context.Context, t types.UserType) (types.UserType, error) {
	return t, nil
}
func (s *authzStore) UpdateUserType(context.Context, types.UserType) (types.UserType, error) {
	return types.UserType{}, store.ErrNotFound
}
func (s *authzStore) UpdateUserTypeMetadata(context.Context, types.UserType) (types.UserType, error) {
	return types.UserType{}, store.ErrNotFound
}
func (s *authzStore) UserTypeReferences(context.Context, string) (int, error)  { return 0, nil }
func (s *authzStore) UserTypeTokenStamps(context.Context, string) (int, error) { return 0, nil }
func (s *authzStore) DeleteUserType(context.Context, string) error             { return store.ErrNotFound }

// launch presets (migration 0087): the same honest empty state.
func (s *authzStore) ListLaunchPresets(context.Context) ([]types.LaunchPreset, error) {
	return nil, nil
}
func (s *authzStore) GetLaunchPreset(context.Context, string) (types.LaunchPreset, error) {
	return types.LaunchPreset{}, store.ErrNotFound
}
func (s *authzStore) PutLaunchPreset(_ context.Context, p types.LaunchPreset) (types.LaunchPreset, store.PresetWrite, error) {
	return p, store.PresetCreated, nil
}
func (s *authzStore) DeleteLaunchPreset(context.Context, string) (types.LaunchPreset, error) {
	return types.LaunchPreset{}, store.ErrNotFound
}

// governance profiles (migration 0052)
//
// Same honest-empty-state posture as the two stub blocks above, and here it is
// also the exact state the matrix wants: NO profile and NO assignment is the
// deployment that has not adopted governance profiles, which by the
// absent-row doctrine behaves byte-for-byte as it did before this feature
// existed. So every route this matrix walks resolves as it always has, and the
// only thing under test on the /governance rows is the authorization boundary.
// ResolveGovernanceUnit returns ErrNotFound for the same reason — "no
// assignment matched", which the resolver reads as the deployment ceiling.
// The precedence matrix itself is a store-level test against a real Postgres
// (internal/store/governance_pg_test.go), where rows can actually exist.
func (s *authzStore) UpsertGovernanceUnit(_ context.Context, p types.GovernanceUnit) (types.GovernanceUnit, error) {
	return p, nil
}
func (s *authzStore) DeleteGovernanceUnit(context.Context, uuid.UUID) error {
	return store.ErrNotFound
}
func (s *authzStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return nil, nil
}
func (s *authzStore) UpsertGovernanceMembership(_ context.Context, a types.GovernanceMembership) (types.GovernanceMembership, error) {
	return a, nil
}
func (s *authzStore) DeleteGovernanceMembership(context.Context, uuid.UUID) (types.GovernanceMembership, error) {
	return types.GovernanceMembership{}, store.ErrNotFound
}
func (s *authzStore) ListGovernanceMemberships(context.Context) ([]types.GovernanceMembership, error) {
	return nil, nil
}
func (s *authzStore) ResolveGovernanceUnit(context.Context, []string, []string, string) (*types.GovernanceUnit, types.CapabilitySubjectType, error) {
	return nil, "", store.ErrNotFound
}
func (s *authzStore) HasGroupTierMemberships(context.Context) (bool, error) {
	return false, nil
}
func (s *authzStore) CountOwnWallsUnits(context.Context) (int, error)     { return 0, nil }
func (s *authzStore) MaxUnitDepth(context.Context) (int, []string, error) { return 0, nil, nil }

// user drives (migration 0054)
//
// Same honest-empty-state posture as the governance block above, and here it is
// also the exact state the matrix wants: NO drive and NO grant is the
// deployment that has not adopted user drives, which by the absent-row doctrine
// mounts nothing — byte for byte the behaviour before the feature existed. So
// every route this matrix walks resolves as it always has, and the only thing
// under test on a /drives row is the authorization boundary. The precedence
// table itself is a store-level test against a real Postgres
// (internal/store/user_drives_test.go), where rows can actually exist.
func (s *authzStore) UpsertUserDrive(_ context.Context, d types.UserDrive, _ bool) (types.UserDrive, error) {
	return d, nil
}
func (s *authzStore) GetUserDrive(context.Context, uuid.UUID) (types.UserDrive, error) {
	return types.UserDrive{}, store.ErrNotFound
}
func (s *authzStore) DeleteUserDrive(context.Context, uuid.UUID) error {
	return store.ErrNotFound
}
func (s *authzStore) ListUserDrives(context.Context) ([]types.UserDriveListItem, error) {
	return nil, nil
}
func (s *authzStore) UpsertUserDriveGrant(_ context.Context, g types.UserDriveGrant, _ bool) (types.UserDriveGrant, error) {
	return g, nil
}
func (s *authzStore) DeleteUserDriveGrant(context.Context, uuid.UUID) (types.UserDriveGrant, error) {
	return types.UserDriveGrant{}, store.ErrNotFound
}
func (s *authzStore) ListUserDriveGrants(context.Context) ([]types.UserDriveGrant, error) {
	return nil, nil
}
func (s *authzStore) ResolveUserDrive(context.Context, []string, []string, string) (
	*types.UserDrive, *types.UserDriveGrant, types.CapabilitySubjectType, error) {
	return nil, nil, "", store.ErrNotFound
}
func (s *authzStore) HasGroupTierDriveGrants(context.Context) (bool, error) {
	return false, nil
}

// in-memory ApprovalService fake, ownership-aware

// authzApprovals is a minimal approval FSM backed by an in-memory map, PLUS
// store.ApprovalsByRunCreatorPager (item 2) — it consults ast (the SAME
// authzStore backing the server's Config.Store) to resolve an approval's
// run's owner, exactly as wardynd's production approvalService would need to
// once wired with a matching delegation method (see pagination.go's
// production-wiring note).
type authzApprovals struct {
	mu    sync.Mutex
	store *authzStore
	byID  map[uuid.UUID]types.ApprovalRequest
}

func newAuthzApprovals(st *authzStore) *authzApprovals {
	return &authzApprovals{store: st, byID: map[uuid.UUID]types.ApprovalRequest{}}
}

var _ ApprovalService = (*authzApprovals)(nil)
var _ store.ApprovalsByRunCreatorPager = (*authzApprovals)(nil)

func (a *authzApprovals) seed(runID uuid.UUID) uuid.UUID {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := uuid.New()
	a.byID[id] = types.ApprovalRequest{
		ID: id, RunID: runID, Kind: types.ApprovalEgressDomain,
		RequestedScope: json.RawMessage(`{"host":"example.com"}`),
		State:          types.ApprovalPending, RequestedAt: time.Now().UTC(),
	}
	return id
}

func (a *authzApprovals) Request(_ context.Context, req types.ApprovalRequest) (types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if req.ID == uuid.Nil {
		req.ID = uuid.New()
	}
	req.State = types.ApprovalPending
	a.byID[req.ID] = req
	return req, nil
}

func (a *authzApprovals) Decide(_ context.Context, id uuid.UUID, _ types.ActorType, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.byID[id]
	if !ok {
		return types.ApprovalRequest{}, store.ErrNotFound
	}
	if ap.State != types.ApprovalPending {
		return types.ApprovalRequest{}, store.ErrAlreadyDecided
	}
	ap.State = decision.State
	ap.DecidedBy, ap.Reason = decision.DecidedBy, decision.Reason
	ap.DecisionScope, ap.DecisionExpiresAt = decision.Scope, decision.ExpiresAt
	a.byID[id] = ap
	return ap, nil
}

func (a *authzApprovals) Get(_ context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.byID[id]
	if !ok {
		return types.ApprovalRequest{}, store.ErrNotFound
	}
	return ap, nil
}

func (a *authzApprovals) List(_ context.Context, state types.ApprovalState) ([]types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []types.ApprovalRequest{}
	for _, ap := range a.byID {
		if state == "" || ap.State == state {
			out = append(out, ap)
		}
	}
	return out, nil
}

func (a *authzApprovals) CancelForRun(_ context.Context, runID uuid.UUID, reason string) (map[string]int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	byKind := map[string]int{}
	for id, ap := range a.byID {
		if ap.RunID != runID || ap.State != types.ApprovalPending {
			continue
		}
		ap.State = types.ApprovalCancelled
		ap.DecidedBy, ap.Reason = "system", reason
		a.byID[id] = ap
		byKind[approval.TallyKey(ap)]++
	}
	return byKind, nil
}

func (a *authzApprovals) ExpireOne(_ context.Context, id uuid.UUID, _, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.byID[id]
	if !ok || ap.State != types.ApprovalPending {
		return nil
	}
	ap.State = types.ApprovalExpired
	ap.DecidedBy = "system"
	a.byID[id] = ap
	return nil
}

func (a *authzApprovals) CountForMCPSandbox(context.Context, uuid.UUID, string) (int, error) {
	return 0, nil // this fixture raises no MCP server's hold
}

func (a *authzApprovals) CountForRun(_ context.Context, runID uuid.UUID) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, ap := range a.byID {
		if ap.RunID == runID {
			n++
		}
	}
	return n, nil
}

// ListPendingApprovalsForRuns is #1197's attention-projection read
// (store.ApprovalsForRunsPager) — every PENDING row whose run_id is in
// runIDs, the same in-memory shape ListApprovalsPageByRunCreator already
// uses for its own optional-capability twin.
func (a *authzApprovals) ListPendingApprovalsForRuns(_ context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	want := map[uuid.UUID]bool{}
	for _, id := range runIDs {
		want[id] = true
	}
	out := []types.ApprovalRequest{}
	for _, ap := range a.byID {
		if ap.State == types.ApprovalPending && want[ap.RunID] {
			out = append(out, ap)
		}
	}
	return out, nil
}

// CountPendingApprovals / CountPendingApprovalsByRunCreator back GET
// /me/attention's pending_approvals count in each view — counted here rather
// than listed, the same in-memory shape as the pagers above.
func (a *authzApprovals) CountPendingApprovals(_ context.Context) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, ap := range a.byID {
		if ap.State == types.ApprovalPending {
			n++
		}
	}
	return n, nil
}

func (a *authzApprovals) CountPendingApprovalsByRunCreator(ctx context.Context, createdBy string) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, ap := range a.byID {
		if ap.State != types.ApprovalPending {
			continue
		}
		run, err := a.store.GetRun(ctx, ap.RunID)
		if err == nil && run.CreatedBy == createdBy {
			n++
		}
	}
	return n, nil
}

var _ store.ApprovalsForRunsPager = (*authzApprovals)(nil)

// ListApprovalsPageByRunCreator: item 2's optional scoped-list interface.
func (a *authzApprovals) ListApprovalsPageByRunCreator(ctx context.Context, createdBy string, stateFilter types.ApprovalState, _ store.Page) ([]types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []types.ApprovalRequest{}
	for _, ap := range a.byID {
		if stateFilter != "" && ap.State != stateFilter {
			continue
		}
		run, err := a.store.GetRun(ctx, ap.RunID)
		if err != nil || run.CreatedBy != createdBy {
			continue
		}
		out = append(out, ap)
	}
	return out, nil
}

// A pane snapshot is a person's last terminal screen, read on the recording's
// rule: the owner and a super admin get it, and a security_admin, who passes
// getRunForInspectOrStop through the incident-response widening, gets the answer an
// interactive run with no snapshot gets, with a not_owner refusal audited, so
// the row's existence is not revealed.
func TestRunOutput_PaneSnapshotIsReadOnTheRecordingsRule(t *testing.T) {
	const ownerSub = "sub-snapshot-owner"
	var mem *memRunOutputs
	srv, ast, _, _ := newAuthzMatrixServer(t, func(c *Config) { mem = newMemRunOutputs(c.Store); c.Store = mem })
	runID := uuid.New()
	ast.mu.Lock()
	ast.runs[runID] = types.AgentRun{ID: runID, CreatedBy: ownerSub, State: types.RunStopped, Agent: "claude-code", Interactive: true}
	ast.mu.Unlock()
	now := time.Now()
	mem.rows[runID] = store.RunOutput{RunID: runID, Output: []byte("the last screen\n"), Source: "pane_snapshot", CapturedAt: &now}
	path := "/api/v1/runs/" + runID.String() + "/output"

	for name, sess := range map[string]*http.Cookie{
		"the owner":     ssoSession(t, ownerSub, "owner@corp.example", oidc.RoleUser),
		"a super admin": ssoSession(t, "sub-snapshot-admin", "admin@corp.example", oidc.RoleAdmin),
	} {
		w := doSSO(t, srv, http.MethodGet, path, sess, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"pane_snapshot"`) || !strings.Contains(w.Body.String(), "the last screen") {
			t.Errorf("%s: %d %s, want 200 with the snapshot", name, w.Code, w.Body)
		}
	}

	if reasons := auditReasons(t, srv, "authz.denied"); len(reasons) != 0 {
		t.Fatalf("refusal rows before the security_admin read: %v", reasons)
	}
	secSess := ssoSession(t, secAdminSub, secAdminMail, oidc.RoleSecurityAdmin)
	w := doSSO(t, srv, http.MethodGet, path, secSess, "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"reason":"run_output_interactive"`) || strings.Contains(w.Body.String(), "the last screen") {
		t.Fatalf("security_admin: %d %s, want 409 run_output_interactive and no snapshot", w.Code, w.Body)
	}
	if reasons := auditReasons(t, srv, "authz.denied"); len(reasons) != 1 || reasons[0] != "not_owner" {
		t.Errorf("authz.denied reasons = %v, want exactly [not_owner]", reasons)
	}

	// The same answer a run with no snapshot gives, byte for byte.
	delete(mem.rows, runID)
	none := doSSO(t, srv, http.MethodGet, path, secSess, "")
	if none.Code != w.Code || none.Body.String() != w.Body.String() {
		t.Errorf("no snapshot: %d %s\nwith one:    %d %s", none.Code, none.Body, w.Code, w.Body)
	}
}

func (s *authzStore) ListMembershipsFor(ctx context.Context, users, groups []string, userType string) ([]store.MembershipMatch, error) {
	return membershipsFromResolve(s.ResolveGovernanceUnit(ctx, users, groups, userType))
}

// TestPathProvenanceIsSecurityTierOnly: path_provenance names the units above a person's leaf, so it
// is a security-tier read. It rides two reads alone, GET /governance (each unit) and POST
// /governance/check (effective); no other response type in this package declares it: a member's
// surfaces and the run views (GET /runs/{id}/policy, the run.policy.resolve row) carry the leaf-only
// provenance. A route that carries it is security class, or omits it for every caller below the
// security tier: both routes are unit class (a unit admin reads them), and both answer it through
// contextWalls, which sets it at the security tiers alone. TestUnitAdminReadsNoPathProvenance pins
// the omission on the wire.
func TestPathProvenanceIsSecurityTierOnly(t *testing.T) {
	wantOmitted := map[specReadTier]bool{specReadFull: false, specReadSecurity: false, specReadMember: true}
	for tier, omits := range wantOmitted {
		walls, err := contextWalls(governanceCeiling{}, governanceCeiling{}, governanceCeiling{}, types.Boundary{}, tier)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(walls.PathProvenance) == 0; got != omits {
			t.Errorf("contextWalls at tier %d: path_provenance omitted = %v, want %v", tier, got, omits)
		}
	}
	for _, route := range []string{"GET /api/v1/governance", "POST /api/v1/governance/check"} {
		if got := routeMatrix[route].class; got != classSecurity && got != classUnit {
			t.Errorf("%s is %q, want %q, or %q with path_provenance omitted below the security tier", route, got, classSecurity, classUnit)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var carriers []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), `json:"path_provenance`) {
			carriers = append(carriers, f)
		}
	}
	if want := []string{"governance_check.go", "governance_unit_write.go"}; !slices.Equal(carriers, want) {
		t.Errorf("path_provenance is declared in %v, want only %v (checkEffective, governanceUnitView)", carriers, want)
	}
}

// ── CLI sign-in and identity-provider logout routes ──
//
// routeMatrix is walked from a server with no CLI sign-in and no logout flags, so chi.Walk never
// sees these ten routes: the CLI sign-in set needs a store that can hold it (mountCLISignInRoutes,
// cli_sign_in.go) and the logout pair needs WARDYN_OIDC_BACKCHANNEL_LOGOUT / _FRONTCHANNEL_LOGOUT
// (routes.go, signin_denied.go). They are classified here instead, in a table of their own, and
// TestAuthzCLIRoutes walks a server that mounts them and fails on any route that is in neither
// table, so a new CLI or logout route cannot join the router unlisted.

// authzCLIHuman is the class of the /me CLI routes: humanOrAdminAuth admits the caller, and the
// handler then refuses anything that is not a signed-in person (oidcHumanFromContext is empty for
// the admin bearer), so the admin token gets 403 api_token_no_human where classMember admits it.
const authzCLIHuman routeClass = "signed_in_human"

// authzCLIRoute is one row: the class, the body to send, and the handler's own answer to a caller the
// gate admits (status, and the reason or error code in the body; empty when the answer carries none).
type authzCLIRoute struct {
	class  routeClass
	body   string
	status int
	answer string
}

// authzCLIRoutes is keyed as routeMatrix is. Every expected answer is the handler's, read with the
// store shim below answering "not found" to every read:
//
//   - POST /cli/sign-ins: an empty request is refused by cliSignInRequestRefusal,
//     400 cli_sign_in_invalid_request (handleCreateCLISignIn).
//   - POST /cli/sign-ins/{id}/token: an id the store does not know is cliSignInInvalid, 401
//     cli_sign_in_invalid. That 401 is the handler's, not a gate.
//   - POST /cli/sessions/{id}/refresh: an unknown session is cliSessionInvalid, 401
//     cli_session_invalid. Also the handler's.
//   - /me/cli-sign-ins/{id} (get, approve, deny): pendingCLISignIn answers 404 cli_sign_in_not_found
//     (pendingCLISignIn). Approve first runs mintGuards, which admits a
//     member the way POST /me/tokens does (routeMatrix: classMember).
//   - GET /me/cli-sessions: 200 with the caller's (here no) sessions (handleListCLISessions).
//   - DELETE /me/cli-sessions/{id}: EndCLISession's not-found is 404 cli_session_not_found
//     (handleEndCLISession).
//   - The two logout routes carry no credential of the caller's: the back-channel one reads a signed
//     logout token (a missing one is 400 invalid_request, auth/oidc/backchannel.go) and
//     the front-channel one an iss and sid query (400 invalid_request without them,
//     auth/oidc/frontchannel.go).
var authzCLIRoutes = map[string]authzCLIRoute{
	"POST /api/v1/cli/sign-ins":                 {classAnonymous, "{}", http.StatusBadRequest, reasonCLISignInInvalidRequest},
	"POST /api/v1/cli/sign-ins/{id}/token":      {classAnonymous, "{}", http.StatusUnauthorized, reasonCLISignInInvalid},
	"POST /api/v1/cli/sessions/{id}/refresh":    {classAnonymous, "{}", http.StatusUnauthorized, reasonCLISessionInvalid},
	"POST /auth/backchannel-logout":             {classAnonymous, "", http.StatusBadRequest, "invalid_request"},
	"GET /auth/frontchannel-logout":             {classAnonymous, "", http.StatusBadRequest, "invalid_request"},
	"GET /api/v1/me/cli-sign-ins/{id}":          {authzCLIHuman, "", http.StatusNotFound, reasonCLISignInNotFound},
	"POST /api/v1/me/cli-sign-ins/{id}/approve": {authzCLIHuman, "{}", http.StatusNotFound, reasonCLISignInNotFound},
	"POST /api/v1/me/cli-sign-ins/{id}/deny":    {authzCLIHuman, "{}", http.StatusNotFound, reasonCLISignInNotFound},
	"GET /api/v1/me/cli-sessions":               {authzCLIHuman, "", http.StatusOK, ""},
	"DELETE /api/v1/me/cli-sessions/{id}":       {authzCLIHuman, "", http.StatusNotFound, reasonCLISessionNotFound},
}

// authzCLIStore is the matrix store with the CLI sign-in half added: every read finds nothing and no
// write is kept, which is all the gate probes need. The other store methods are authzStore's.
type authzCLIStore struct{ *authzStore }

var _ store.CLISignInStore = authzCLIStore{}

func (authzCLIStore) CreateCLISignIn(context.Context, store.CLISignIn, int, time.Time) (bool, error) {
	return true, nil
}
func (authzCLIStore) GetCLISignIn(context.Context, uuid.UUID) (store.CLISignIn, error) {
	return store.CLISignIn{}, store.ErrNotFound
}
func (authzCLIStore) DecideCLISignIn(context.Context, uuid.UUID, store.CLISignInDecision) (store.CLISignIn, error) {
	return store.CLISignIn{}, store.ErrNotFound
}
func (authzCLIStore) RedeemCLISignIn(context.Context, uuid.UUID, string, time.Time) (store.CLISignIn, error) {
	return store.CLISignIn{}, store.ErrNotFound
}
func (authzCLIStore) CreateCLISession(context.Context, store.CLISessionRow, string, types.APIToken, string) (types.APIToken, error) {
	return types.APIToken{}, store.ErrNotFound
}
func (authzCLIStore) GetCLISession(context.Context, uuid.UUID) (store.CLISessionRow, error) {
	return store.CLISessionRow{}, store.ErrNotFound
}
func (authzCLIStore) RotateCLISession(context.Context, uuid.UUID, int64, string, time.Time, types.APIToken, string) (types.APIToken, error) {
	return types.APIToken{}, store.ErrNotFound
}
func (authzCLIStore) CreateCLIAdminToken(context.Context, uuid.UUID, types.APIToken, string) (types.APIToken, error) {
	return types.APIToken{}, store.ErrNotFound
}
func (authzCLIStore) EndCLISession(context.Context, uuid.UUID, string, string, time.Time) (store.CLISessionRow, error) {
	return store.CLISessionRow{}, store.ErrNotFound
}
func (authzCLIStore) ListCLISessions(context.Context, string, time.Time) ([]store.CLISessionRow, error) {
	return nil, nil
}

// authzCLIAuthenticator is a real authenticator with both logout routes on, over a throwaway
// discovery server. Its sessions are signed with accessTestHMACKey (accessSession), not the empty key
// ssoSession uses for the zero-value authenticator the matrix server carries.
func authzCLIAuthenticator(t *testing.T) *oidc.Authenticator {
	t.Helper()
	idp := &gooidctest.Server{}
	httpSrv := httptest.NewServer(idp)
	idp.SetIssuer(httpSrv.URL)
	t.Cleanup(httpSrv.Close)
	auth, err := oidc.New(context.Background(), oidc.Config{
		IssuerURL: httpSrv.URL, ClientID: "wardyn-client", ClientSecret: "secret", RedirectURL: "http://localhost/auth/callback",
		Revocations: fakeAuthzSessionRevocations{}, BackchannelLogout: true, FrontchannelLogout: true,
		SessionSIDs: &memSessionSIDs{rows: map[string]string{}},
	}, accessTestHMACKey)
	if err != nil {
		t.Fatalf("oidc.New: %v", err)
	}
	return auth
}

// authzCLIAnswer is the reason in a response body, or its error code when it has no reason (the
// logout routes answer in the OAuth shape).
func authzCLIAnswer(w *httptest.ResponseRecorder) string {
	var b errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if b.Reason != "" {
		return b.Reason
	}
	return b.Error
}

// TestAuthzCLIRoutes holds the CLI sign-in and identity-provider logout routes to the gates the
// handlers' code states: anonymous routes answer the same to every caller, the /me routes admit a
// signed-in person only. Per-person scoping of the session list and of ending a session is the store's
// (principal is passed down) and is pinned against Postgres in cli_sign_in_pg_test.go.
func TestAuthzCLIRoutes(t *testing.T) {
	srv, _, _, _ := newAuthzMatrixServer(t, func(c *Config) {
		c.OIDC = authzCLIAuthenticator(t)
		c.Store = authzCLIStore{c.Store.(*authzStore)}
		c.CLISignIn = CLISignInConfig{Enabled: true}
	})
	// The probes send far more requests from one address than the limiters allow a real caller.
	srv.cliPeerLimiter = principalLimiter{rate: 1e6, burst: 1e6, max: 1}
	srv.cliRefreshPeerLimiter = principalLimiter{rate: 1e6, burst: 1e6, max: 1}
	srv.cliRefreshSessionLimiter = principalLimiter{rate: 1e6, burst: 1e6, max: 1}
	srv.backchannelLimiter = principalLimiter{rate: 1e6, burst: 1e6, max: 1}
	srv.frontchannelLimiter = principalLimiter{rate: 1e6, burst: 1e6, max: 1}

	walked := map[string]bool{}
	if err := chi.Walk(srv.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		walked[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	for key := range walked {
		_, inMatrix := routeMatrix[key]
		_, inCLI := authzCLIRoutes[key]
		if !inMatrix && !inCLI {
			t.Errorf("UNCLASSIFIED route %q — add it to authzCLIRoutes (or routeMatrix, if the matrix server now mounts it)", key)
		}
	}
	for key := range authzCLIRoutes {
		if !walked[key] {
			t.Errorf("STALE authzCLIRoutes entry %q — the router no longer registers this route; remove it", key)
		}
		if _, ok := routeMatrix[key]; ok {
			t.Errorf("authzCLIRoutes entry %q is also in routeMatrix — keep it in one table", key)
		}
	}

	adminSess := accessSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin, nil)
	memberSess := accessSession(t, "sub-member", "member@corp.example", oidc.RoleUser, nil)
	for key, rc := range authzCLIRoutes {
		method, pattern, _ := strings.Cut(key, " ")
		t.Run(key, func(t *testing.T) {
			p := buildPath(pattern, uuid.NewString())
			// want is the handler's own answer: status and reason both, so a 401 that is the
			// handler's (cli_sign_in_invalid) cannot be mistaken for the gate's.
			want := func(who string, w *httptest.ResponseRecorder, status int, answer string) {
				t.Helper()
				if w.Code != status || authzCLIAnswer(w) != answer {
					t.Errorf("%s: %d %q, want %d %q; body=%s", who, w.Code, authzCLIAnswer(w), status, answer, w.Body.String())
				}
			}
			switch rc.class {
			case classAnonymous:
				// No credential is read, so none changes the answer.
				want("no credential", doSSO(t, srv, method, p, nil, rc.body), rc.status, rc.answer)
				want("admin token", do(t, srv, method, p, adminToken, rc.body), rc.status, rc.answer)
				want("admin session", doSSO(t, srv, method, p, adminSess, rc.body), rc.status, rc.answer)
				want("member session", doSSO(t, srv, method, p, memberSess, rc.body), rc.status, rc.answer)
			case authzCLIHuman:
				if w := doSSO(t, srv, method, p, nil, rc.body); w.Code != http.StatusUnauthorized {
					t.Errorf("no credential: %d, want 401; body=%s", w.Code, w.Body.String())
				}
				want("admin token", do(t, srv, method, p, adminToken, rc.body), http.StatusForbidden, reasonAPITokenNoHuman)
				want("admin session", doSSO(t, srv, method, p, adminSess, rc.body), rc.status, rc.answer)
				want("member session", doSSO(t, srv, method, p, memberSess, rc.body), rc.status, rc.answer)
			default:
				t.Fatalf("route %q has no recognized class %q", key, rc.class)
			}
		})
	}
}
