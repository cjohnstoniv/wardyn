// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

// operationsDoc is the operator manual's admin-only tier table, normalized for
// prose assertions: markdown hard-wraps sentences, so a claim that reads as one
// line to a human is two or three lines to strings.Contains. Since #1519 that
// table lives on docs/operations/admin-only-writes.md.
func operationsDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/operations/admin-only-writes.md")
	if err != nil {
		t.Fatalf("read docs/operations/admin-only-writes.md: %v", err)
	}
	return string(b)
}

// roleDerivationDoc reads the page that carries how a session derives its role,
// which since the multi-user split is the access page rather than the tier table.
func roleDerivationDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/operations/who-gets-in.md")
	if err != nil {
		t.Fatalf("read docs/operations/who-gets-in.md: %v", err)
	}
	return string(b)
}

func unwrapped(s string) string { return strings.Join(strings.Fields(s), " ") }

// docTierGate is what the "What admin-only still means" table must say in the
// Gate column for a route of each router class.
var docTierGate = map[routeClass]string{
	classAdmin:    "⛔ admin only",
	classSecurity: "⛔ admin or `security_admin`",
	// The unit-admin tier (governance_scope.go): the security tier plus the unit admins, each scoped to
	// their units. Not a prefix of the security tier's gate, nor it of this.
	classUnit: "⛔ admin, `security_admin` or a unit admin (scoped)",
}

// docTierGated reports whether a route class is one the tier table documents.
func docTierGated(c routeClass) bool { _, ok := docTierGate[c]; return ok }

// docTierRow pairs a route the tier table names with the exact
// text it is named by. The route key is looked up in routeMatrix — the
// authoritative classification the chi.Walk test enforces against the live
// router — so a route that MOVES between operatorOnly and securityOps fails
// here until the table moves with it.
var docTierRows = []struct{ route, token string }{
	// operatorOnly (SUPER)
	{"POST /api/v1/runners/tokens", "`POST /runners/tokens`"},
	// Runners management (0.9): the switch write is SUPER, the reads and the token revoke the security tier's.
	{"PUT /api/v1/runners/settings", "`PUT /runners/settings`"},
	{"PUT /api/v1/runners/{id}/drain", "`PUT /runners/{id}/drain`"},
	{"DELETE /api/v1/runners/{id}/drain", "`DELETE /runners/{id}/drain`"},
	// Runner pools (0.9): the writes are SUPER, the use policy is the security tier's.
	{"POST /api/v1/runner-pools", "the `/runner-pools` writes"},
	{"PUT /api/v1/runner-pools/{id}", "the `/runner-pools` writes"},
	{"DELETE /api/v1/runner-pools/{id}", "the `/runner-pools` writes"},
	{"PUT /api/v1/runner-pools/{id}/remote-runners/{rid}", "the `/runner-pools` writes"},
	{"DELETE /api/v1/runner-pools/{id}/remote-runners/{rid}", "the `/runner-pools` writes"},
	{"PUT /api/v1/runner-pools/{id}/runners/{runner}", "the `/runner-pools` writes"},
	{"DELETE /api/v1/runner-pools/{id}/runners/{runner}", "the `/runner-pools` writes"},
	{"PUT /api/v1/remote-runners/{rid}", "the `/runner-pools` writes"},
	// Organisation sites (0.11): the writes are SUPER, beside the pool writes; the drives-at-a-site list is the
	// security tier's, as GET /drives is.
	{"POST /api/v1/org-sites", "the site writes"},
	{"PUT /api/v1/org-sites/{id}", "the site writes"},
	{"DELETE /api/v1/org-sites/{id}", "the site writes"},
	{"PUT /api/v1/runner-pools/{id}/site", "the site writes"},
	{"DELETE /api/v1/runner-pools/{id}/site", "the site writes"},
	{"PUT /api/v1/drives/{id}/site", "the site writes"},
	{"DELETE /api/v1/drives/{id}/site", "the site writes"},
	{"GET /api/v1/drives/places", "the drive place routes"},
	{"PUT /api/v1/drives/{id}/place", "the drive place routes"},
	{"DELETE /api/v1/drives/{id}/place", "the drive place routes"},
	{"GET /api/v1/org-sites/drives", "`GET /org-sites/drives`"},
	{"PUT /api/v1/runner-pool-defaults", "the `/runner-pools` writes"},
	{"GET /api/v1/windows-licence-pools", "the `/windows-licence-pools` routes"},
	{"POST /api/v1/windows-licence-pools", "the `/windows-licence-pools` routes"},
	{"GET /api/v1/windows-licence-pools/{id}", "the `/windows-licence-pools` routes"},
	{"PUT /api/v1/windows-licence-pools/{id}", "the `/windows-licence-pools` routes"},
	{"DELETE /api/v1/windows-licence-pools/{id}", "the `/windows-licence-pools` routes"},
	{"GET /api/v1/windows-licence-pools/{id}/holders", "the `/windows-licence-pools` routes"},
	{"POST /api/v1/windows-licence-pools/{id}/holders", "the `/windows-licence-pools` routes"},
	{"DELETE /api/v1/windows-licence-pools/{id}/holders/{subject}", "the `/windows-licence-pools` routes"},
	{"GET /api/v1/windows-licence-pools/{id}/seats", "the `/windows-licence-pools` routes"},
	{"GET /api/v1/runner-pools/{id}/use-policy", "the `/runner-pools/{id}/use-policy` routes"},
	{"PUT /api/v1/runner-pools/{id}/use-policy", "the `/runner-pools/{id}/use-policy` routes"},
	{"DELETE /api/v1/runner-pools/{id}/use-policy", "the `/runner-pools/{id}/use-policy` routes"},
	// Run templates (0.9): the group-admin grant is SUPER; the /templates routes are member routes.
	{"GET /api/v1/admin/template-group-admins", "the `/admin/template-group-admins` routes"},
	{"PUT /api/v1/admin/template-group-admins", "the `/admin/template-group-admins` routes"},
	{"DELETE /api/v1/admin/template-group-admins", "the `/admin/template-group-admins` routes"},
	{"GET /api/v1/shared-secrets", "the `/shared-secrets` routes"},
	{"PUT /api/v1/shared-secrets/{name}", "the `/shared-secrets` routes"},
	{"DELETE /api/v1/shared-secrets/{name}", "the `/shared-secrets` routes"},
	{"PUT /api/v1/site-config", "`PUT /site-config`"},
	// R1's four operator-topology reads: re-tiered to admin this wave and
	// filed as docTierUndocumented until the docs pass landed the row naming
	// them. Now that it has, they move here keyed on the row's own token.
	{"GET /api/v1/site-config", "the operator-topology READS"},
	{"GET /api/v1/sources", "the operator-topology READS"},
	{"GET /api/v1/site-config/local-mcp-usage", "`GET /site-config/local-mcp-usage`"},
	{"GET /api/v1/sources/{id}", "the operator-topology READS"},
	{"GET /metrics", "`GET /metrics`"},
	{"GET /api/v1/components", "the organisation's components"},
	{"PUT /api/v1/components/{id}", "the organisation's components"},
	{"DELETE /api/v1/components/{id}", "the organisation's components"},
	{"PUT /api/v1/components/{id}/kubectl-token", "the organisation's components"},
	{"POST /api/v1/access/mappings", "`/access` role-mapping routes"},
	{"PUT /api/v1/workspaces/{id}/llm-cred", "`llm-cred`"},
	{"PUT /api/v1/workspaces/{id}/requirements", "`requirements`"},
	{"POST /api/v1/workspaces/{id}/env-as-code/write", "`env-as-code/write`"},
	{"POST /api/v1/workspaces/{id}/reassign", "`reassign`"},
	// The /drives family arrived with the user-drives merge and its own table
	// rows; keyed on the mount function the row names, which is also what
	// decides the tier. Issue #168 (0.8) split the family across two doc rows
	// — the host-naming four stay on `mountUserDriveRoutes`'s token, and the
	// three that moved to securityOps get their own tokens below.
	{"POST /api/v1/drives", "`mountUserDriveRoutes`"},
	// The workspace-provider policy (0.7.2). Separate tokens per verb, the
	// record/promote-egress precedent: the two share a tier today, and a later
	// widening of the READ to a member-safe projection must red here rather than
	// pass on the write's row.
	{"GET /api/v1/workspace-providers", "`GET /workspace-providers`"},
	{"PUT /api/v1/workspace-providers", "`PUT /workspace-providers`"},
	{"POST /api/v1/workspace-providers/git/{id}/org-check", "`POST /workspace-providers/git/{id}/org-check`"},
	{"GET /api/v1/workspace-providers/git/{id}/ado-pat-refusal", "`GET /workspace-providers/git/{id}/ado-pat-refusal`"},
	// The agent roster (0.7.2), separate tokens per verb for the same reason as
	// the two rows above: the READ is the half a later member-safe projection
	// could widen, and that must red here rather than pass on the write's row.
	{"GET /api/v1/agent-providers", "`GET /agent-providers`"},
	{"PUT /api/v1/agent-providers", "`PUT /agent-providers`"},
	// Model providers (0.8), per verb for the same reason.
	{"GET /api/v1/model-providers", "`GET /model-providers`"},
	{"PUT /api/v1/model-providers", "`PUT /model-providers`"},
	// The assistant's settings (0.11.0), per verb for the same reason.
	{"GET /api/v1/assistant/settings", "`GET /assistant/settings`"},
	{"PUT /api/v1/assistant/settings", "`PUT /assistant/settings`"},
	// securityOps (SEC) — the eight the pre-0.7 table marked admin-only, plus
	// the rest of the tier the same table now names.
	{"PUT /api/v1/workspaces/{id}/approved-egress", "`approved-egress`"},
	{"PUT /api/v1/workspaces/{id}/owning-unit", "`PUT /workspaces/{id}/owning-unit`"},
	{"PUT /api/v1/components/{id}/owning-unit", "`PUT /components/{id}/owning-unit`"},
	{"PUT /api/v1/workspaces/{id}/denied-egress", "`denied-egress`"},
	// SEPARATE TOKENS, because 0.7 re-tiered one of these and not the other.
	// They shared the surface token "`record` + `promote-egress`" while they
	// shared a tier; once record moved to admin-only and promote-egress stayed
	// on the security tier, one token could not express two gates and this
	// guard could not pass whatever the doc said. Each names its own row now.
	{"POST /api/v1/workspaces/{id}/record", "`POST /workspaces/{id}/record`"},
	{"POST /api/v1/workspaces/{id}/record/{task}/promote-egress", "`promote-egress`"},
	{"POST /api/v1/site-config/test-proxy", "`POST /site-config/test-proxy`"},
	{"POST /api/v1/site-config/test-redirect", "`/test-redirect`"},
	{"GET /api/v1/permissions", "the `/permissions` routes below"},
	{"PUT /api/v1/permissions/enforcement", "the `/permissions` routes below"},
	{"GET /api/v1/permissions/availability/{kind}/*", "the `/permissions` routes below"},
	{"PUT /api/v1/permissions/availability/{kind}/*", "the `/permissions` routes below"},
	{"GET /api/v1/permissions/explain", "the `/permissions` routes below"},
	{"GET /api/v1/tokens", "`GET`/`DELETE /tokens`"},
	{"POST /api/v1/sessions/revoke", "`POST /sessions/revoke`"},
	{"DELETE /api/v1/people/{principal}/ssh-keys", "`DELETE /people/{principal}/ssh-keys`"},
	{"GET /api/v1/people", "`GET /people` — the people this deployment knows"},
	{"POST /api/v1/people", "`POST /people` and `GET /people/{principal}/tokens`"},
	{"POST /api/v1/people/{principal}/tokens", "`POST /people/{principal}/tokens`"},
	{"GET /api/v1/people/{principal}/tokens", "`GET /people/{principal}/tokens`"},
	{"GET /api/v1/audit/chain/verify", "`GET /audit/chain/verify`"},
	{"GET /api/v1/audit/receipt", "`GET /audit/receipt`"},
	{"GET /api/v1/audit/checkpoints", "`GET /audit/checkpoints`"},
	{"GET /api/v1/audit/receipt-keys", "`GET /audit/receipt-keys`"},
	{"GET /api/v1/admin/runs/capacity", "`GET /admin/runs/capacity`"},
	{"GET /api/v1/audit/retention", "`GET /audit/retention`"},
	{"POST /api/v1/audit/retention/drop", "`POST /audit/retention/drop`"},
	{"GET /api/v1/approval-notify/status", "`GET /approval-notify/status`"},
	{"POST /api/v1/approval-notify/channels/{id}/test", "`POST /approval-notify/channels/{id}/test`"},
	{"GET /api/v1/post-quantum/posture", "`GET /post-quantum/posture`"},
	{"POST /api/v1/governance/units", "the unit-admin `/governance` routes"},
	{"GET /api/v1/access/directory/search", "`GET /access/directory/search`"},
	// Issue #168 (0.8): the three /drives routes that DON'T name a host path
	// moved off classAdmin. Each gets its own token — the doc row lists all
	// three by name rather than through `mountUserDriveRoutes`, which stays
	// the host-naming four's token below.
	{"POST /api/v1/drives/grants", "`POST /drives/grants`"},
	{"DELETE /api/v1/drives/grants/{id}", "`DELETE /drives/grants/{id}`"},
	{"POST /api/v1/drives/preview", "`POST /drives/preview`"},

	// the rest of the gated surface (R1)
	//
	// Through 0.7 this list was 22 hand-picked representatives out of 59 gated
	// routes, and nothing bounded it: the guard checked that the rows we had
	// named were right, never that every gated route had a row. Four
	// operator-topology READS were re-tiered to admin in this wave and appear
	// nowhere in the table, and no test could see it.
	//
	// So every gated route now names the token that covers it, and a route with
	// NO covering token is listed in docTierUndocumented below with the reason.
	// Several rows deliberately cover a FAMILY — the doc names
	// `mountUserDriveRoutes` rather than four /drives lines — and that is the
	// document being readable rather than the guard being loose: the mapping is
	// per route either way, so a route that leaves the family still has to be
	// re-pointed here. (The other three /drives routes moved to their own
	// tokens above in #168.)
	{"GET /api/v1/drives", "`GET /drives`"},
	{"PUT /api/v1/drives/{id}", "`mountUserDriveRoutes`"},
	{"DELETE /api/v1/drives/{id}", "`mountUserDriveRoutes`"},
	// The destroy verb gets its OWN token rather than riding the family's:
	// it is not registered by mountUserDriveRoutes (its mount lives beside
	// it in user_drives_reclaim.go), and an operator reading the tier table
	// to find out who can delete a person's storage must find a row that
	// says so rather than a family name that happens to cover it.
	{"POST /api/v1/drives/{id}/reclaim", "`POST /drives/{id}/reclaim`"},
	{"DELETE /api/v1/access/mappings/{id}", "`/access` role-mapping routes"},
	{"GET /api/v1/access", "`/access` role-mapping routes"},
	{"POST /api/v1/access/preview", "`/access` role-mapping routes"},
	{"POST /api/v1/policies", "policy create/update/delete"},
	{"PUT /api/v1/policies/{id}", "policy create/update/delete"},
	{"DELETE /api/v1/policies/{id}", "policy create/update/delete"},
	{"PUT /api/v1/presets/{name}", "`PUT`/`DELETE /presets/{name}`"},
	{"DELETE /api/v1/presets/{name}", "`PUT`/`DELETE /presets/{name}`"},
	{"PUT /api/v1/branding/settings", "`PUT`/`DELETE /branding/settings`"},
	{"DELETE /api/v1/branding/settings", "`PUT`/`DELETE /branding/settings`"},
	{"DELETE /api/v1/tokens/{id}", "`GET`/`DELETE /tokens`"},
	{"GET /api/v1/governance/credential-delivery", "`GET /governance/credential-delivery`"},
	{"PUT /api/v1/governance/credential-delivery", "`PUT /governance/credential-delivery`"},
	// 0.10: the unit-admin tier's routes, one row; the promotion stays the security tier's.
	{"GET /api/v1/governance", "the unit-admin `/governance` routes"},
	{"PUT /api/v1/governance/units/{id}", "the unit-admin `/governance` routes"},
	{"DELETE /api/v1/governance/units/{id}", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/units/{id}/admins", "the unit-admin `/governance` routes"},
	{"DELETE /api/v1/governance/units/{id}/admins/{admin}", "the unit-admin `/governance` routes"},
	{"PUT /api/v1/governance/units/{id}/deciders", "the unit-admin `/governance` routes"},
	{"PUT /api/v1/governance/units/{id}/egress-candidate", "the unit-admin `/governance` routes"},
	{"DELETE /api/v1/governance/units/{id}/egress-candidate", "the unit-admin `/governance` routes"},
	{"GET /api/v1/governance/units/{id}/model-usage", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/memberships", "the unit-admin `/governance` routes"},
	{"DELETE /api/v1/governance/memberships/{id}", "the unit-admin `/governance` routes"},
	{"PUT /api/v1/governance/memberships/{id}", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/memberships/{id}/promote", "`POST /governance/memberships/{id}/promote`"},
	{"POST /api/v1/governance/check", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/dry-run", "the unit-admin `/governance` routes"},
	{"GET /api/v1/governance/changes", "the unit-admin `/governance` routes"},
	{"GET /api/v1/governance/changes/{id}", "the unit-admin `/governance` routes"},
	{"GET /api/v1/governance/changes/{id}/impact", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/changes/{id}/approve", "the unit-admin `/governance` routes"},
	{"POST /api/v1/governance/changes/{id}/reject", "the unit-admin `/governance` routes"},
	{"PUT /api/v1/governance/changes/{id}/note", "the unit-admin `/governance` routes"},
	{"DELETE /api/v1/governance/changes/{id}/approval", "the unit-admin `/governance` routes"},
	// The Walls view's two unit-tier routes.
	{"GET /api/v1/walls/topology", "the Walls view's unit-tier reads"},
	{"GET /api/v1/walls/stream", "the Walls view's unit-tier reads"},
	{"GET /api/v1/user-types", "the `/user-types` routes"},
	{"POST /api/v1/user-types", "the `/user-types` routes"},
	{"PUT /api/v1/user-types/{id}", "the `/user-types` routes"},
	{"DELETE /api/v1/user-types/{id}", "the `/user-types` routes"},
	{"GET /api/v1/governance/egress-baseline", "the `/governance/egress-baseline` routes"},
	{"PUT /api/v1/governance/egress-baseline", "the `/governance/egress-baseline` routes"},
	{"GET /api/v1/governance/list-sources", "the `/governance/list-sources` routes"},
	{"PUT /api/v1/governance/list-sources/{name}", "the `/governance/list-sources` routes"},
	{"DELETE /api/v1/governance/list-sources/{name}", "the `/governance/list-sources` routes"},
	{"POST /api/v1/governance/list-sources/{name}/credentials", "the `/governance/list-sources` routes"},
	{"PUT /api/v1/governance/list-sources/{name}/credential", "the `/governance/list-sources` routes"},
	{"DELETE /api/v1/governance/list-sources/{name}/credentials/{id}", "the `/governance/list-sources` routes"},
	{"GET /api/v1/governance/boundary", "the `/governance/boundary` routes"},
	{"PUT /api/v1/governance/boundary", "the `/governance/boundary` routes"},
	{"GET /api/v1/governance/approval-counts", "the `/governance/approval-counts` routes"},
	{"PUT /api/v1/governance/approval-counts", "the `/governance/approval-counts` routes"},
	{"GET /api/v1/governance/recording", "the `/governance/recording` routes"},
	{"PUT /api/v1/governance/recording", "the `/governance/recording` routes"},
	{"PUT /api/v1/governance/units/{id}/envelope", "the `/governance/units/{id}/envelope` routes"},
	{"DELETE /api/v1/governance/units/{id}/envelope", "the `/governance/units/{id}/envelope` routes"},
	{"POST /api/v1/governance/restrictions", "the `/governance/restrictions` routes"},
	{"PUT /api/v1/governance/restrictions/{id}", "the `/governance/restrictions` routes"},
	{"DELETE /api/v1/governance/restrictions/{id}", "the `/governance/restrictions` routes"},
	{"GET /api/v1/agent-rules", "the `/agent-rules` routes"},
	{"PUT /api/v1/agent-rules/{harness}", "the `/agent-rules` routes"},
	{"DELETE /api/v1/agent-rules/{harness}", "the `/agent-rules` routes"},
	{"GET /api/v1/governance/approval-rules", "the `/governance/approval-rules` routes"},
	{"POST /api/v1/governance/approval-rules/dry-run", "the `/governance/approval-rules` routes"},
	{"PUT /api/v1/governance/approval-rules/{name}", "the `/governance/approval-rules` routes"},
	{"DELETE /api/v1/governance/approval-rules/{name}", "the `/governance/approval-rules` routes"},
	{"GET /api/v1/key-domains", "the `/key-domains` routes"},
	{"PUT /api/v1/key-domains/assignments/{subject_type}/{subject}", "the `/key-domains` routes"},
	{"DELETE /api/v1/key-domains/assignments/{subject_type}/{subject}", "the `/key-domains` routes"},
	{"POST /api/v1/permissions/grants", "the `/permissions` routes below"},
	{"DELETE /api/v1/permissions/grants/{id}", "the `/permissions` routes below"},

	// The gated routes below are rowed in docs/OPERATIONS.md like the rest;
	// none remain in docTierUndocumented.
	{"POST /api/v1/sources", "the `/sources` writes"},
	{"POST /api/v1/sources/{id}/scan", "the `/sources` writes"},
	{"DELETE /api/v1/sources/{id}", "the `/sources` writes"},
	{"GET /api/v1/base-images", "the `/base-images` routes"},
	{"POST /api/v1/base-images", "the `/base-images` routes"},
	{"POST /api/v1/base-images/{id}/check", "the `/base-images` routes"},
	{"DELETE /api/v1/base-images/{id}", "the `/base-images` routes"},
	{"GET /api/v1/windows-images", "the `/windows-images` routes"},
	{"POST /api/v1/windows-images", "the `/windows-images` routes"},
	{"GET /api/v1/windows-images/{id}", "the `/windows-images` routes"},
	{"PUT /api/v1/windows-images/{id}", "the `/windows-images` routes"},
	{"DELETE /api/v1/windows-images/{id}", "the `/windows-images` routes"},
	{"PUT /api/v1/integrations/{id}", "`PUT`/`DELETE /integrations/{id}`"},
	{"DELETE /api/v1/integrations/{id}", "`PUT`/`DELETE /integrations/{id}`"},
	{"POST /api/v1/admin/sandboxes/sweep", "`POST /admin/sandboxes/sweep`"},
	{"POST /api/v1/admin/drives/legacy-docker/release", "`POST /admin/drives/legacy-docker/release`"},
	{"GET /api/v1/admin/runs/proxy-window", "`GET /admin/runs/proxy-window` and `POST /admin/runs/restart`"},
	{"POST /api/v1/admin/runs/restart", "`GET /admin/runs/proxy-window` and `POST /admin/runs/restart`"},
	{"POST /api/v1/admin/identities/{id}/unbind", "`POST /admin/identities/{id}/unbind`"},
	{"POST /api/v1/setup/onboarding-complete", "`POST /setup/onboarding-complete`"},
	{"GET /api/v1/runs/{id}/attach", "`GET /runs/{id}/attach`"},
	{"GET /api/v1/runs/{id}/attach/forward", "`GET /runs/{id}/attach/forward`"},
	// Hybrid enrolment (0.8): the mint is SUPER, the inventory and revoke are
	// the security tier's inventory-then-revoke pair.
	{"POST /api/v1/admin/devices/enrolment-tokens", "`POST /admin/devices/enrolment-tokens`"},
	{"GET /api/v1/admin/devices", "`GET /admin/devices` and `DELETE /admin/devices/{id}`"},
	{"DELETE /api/v1/admin/devices/{id}", "`GET /admin/devices` and `DELETE /admin/devices/{id}`"},
	{"GET /api/v1/admin/devices/enrolment-tokens", "`GET /admin/devices/enrolment-tokens` and `DELETE /admin/devices/enrolment-tokens/{id}`"},
	{"DELETE /api/v1/admin/devices/enrolment-tokens/{id}", "`GET /admin/devices/enrolment-tokens` and `DELETE /admin/devices/enrolment-tokens/{id}`"},
	{"DELETE /api/v1/runners/{id}", "`DELETE /runners/{id}`"},
	{"POST /api/v1/runners/org-tokens", "`POST /runners/org-tokens` and `POST /runners/{id}/claim-org`"},
	{"POST /api/v1/runners/{id}/claim-org", "`POST /runners/org-tokens` and `POST /runners/{id}/claim-org`"},
	{"PUT /api/v1/runners/{id}/trust", "`PUT /runners/{id}/trust`"},
	{"GET /api/v1/runners/{id}/walls", "`GET /runners/{id}/walls`"},
	{"PUT /api/v1/runners/{id}/walls", "`PUT /runners/{id}/walls`"},
	{"DELETE /api/v1/runners/{id}/walls", "`DELETE /runners/{id}/walls`"},
	{"PUT /api/v1/runners/{id}/labels", "`PUT /runners/{id}/labels`"},
	{"POST /api/v1/runs/{id}/node-record", "`POST /runs/{id}/node-record`"},
	{"PUT /api/v1/runners/{id}", "`PUT /runners/{id}`"},
	{"GET /api/v1/runners", "`GET /runners` and `GET /runners/{id}`"},
	{"GET /api/v1/runners/{id}", "`GET /runners` and `GET /runners/{id}`"},
	{"GET /api/v1/runners/tokens", "`GET /runners/tokens` and `DELETE /runners/tokens/{id}`"},
	{"DELETE /api/v1/runners/tokens/{id}", "`GET /runners/tokens` and `DELETE /runners/tokens/{id}`"},
	{"GET /api/v1/runners/settings", "`GET /runners/settings`"},
	{"GET /api/v1/remote-runners", "the `/remote-runners` reads and people policy"},
	{"GET /api/v1/remote-runners/{rid}", "the `/remote-runners` reads and people policy"},
	{"PUT /api/v1/remote-runners/{rid}/people-policy", "the `/remote-runners` reads and people policy"},
	{"DELETE /api/v1/remote-runners/{rid}/people-policy", "the `/remote-runners` reads and people policy"},
	// #1142's portal registry.
	{"POST /api/v1/admin/delegates", "`POST /admin/delegates`"},
	{"GET /api/v1/admin/delegates", "`GET /admin/delegates` and `DELETE /admin/delegates/{id}`"},
	{"DELETE /api/v1/admin/delegates/{id}", "`GET /admin/delegates` and `DELETE /admin/delegates/{id}`"},
	{"PUT /api/v1/admin/delegates/{id}/admission", "`PUT /admin/delegates/{id}/admission`"},
	{"POST /api/v1/admin/portal-issuers/activate", "`POST /admin/portal-issuers/activate`"},
	{"DELETE /api/v1/admin/portal-issuers/{k}", "`DELETE /admin/portal-issuers/{k}`"},
	// A model provider's service grant: the seven routes share one doc row, each named by its own token.
	{"PUT /api/v1/model-providers/{id}/service-grant/secret", "`PUT /model-providers/{id}/service-grant/secret`"},
	{"DELETE /api/v1/model-providers/{id}/service-grant/secret", "`DELETE /model-providers/{id}/service-grant/secret`"},
	{"POST /api/v1/model-providers/{id}/service-grant/key", "`POST /model-providers/{id}/service-grant/key`"},
	{"POST /api/v1/model-providers/{id}/service-grant/secret/promote", "`POST /model-providers/{id}/service-grant/secret/promote`"},
	{"DELETE /api/v1/model-providers/{id}/service-grant/secret/staged", "`DELETE /model-providers/{id}/service-grant/secret/staged`"},
	{"PUT /api/v1/model-providers/{id}/headers/{name}/secret", "`PUT /model-providers/{id}/headers/{name}/secret`"},
	{"DELETE /api/v1/model-providers/{id}/headers/{name}/secret", "`DELETE /model-providers/{id}/headers/{name}/secret`"},
	{"DELETE /api/v1/model-providers/{id}/service-grant", "`DELETE /model-providers/{id}/service-grant`"},
	{"POST /api/v1/service-grant-cleanups/{uid}/retry", "`POST /service-grant-cleanups/{uid}/retry`"},
	{"DELETE /api/v1/people/{principal}/credentials", "`DELETE /people/{principal}/credentials`"},
	{"POST /api/v1/people/{principal}/erasure", "`POST /people/{principal}/erasure`"},
	{"GET /api/v1/scim/status", "`GET /scim/status`"},
	{"GET /api/v1/people/portal-person", "`GET /people/portal-person`"},
	{"GET /api/v1/people/{principal}/portals", "`GET /people/{principal}/portals`"},
	{"POST /api/v1/people/{principal}/suspend", "`POST /people/{principal}/suspend`"},
	{"GET /api/v1/admin/portal-lifecycle/status", "`GET /admin/portal-lifecycle/status`"},
	{"POST /api/v1/people/{principal}/reactivate", "`POST /people/{principal}/reactivate`"},
	{"POST /api/v1/people/{principal}/purge", "`POST /people/{principal}/purge`"},
	{"GET /api/v1/model-providers/credentials", "`GET /model-providers/credentials`"},
	// 0.9 #1508: the invitation, service-identity and token-move routes, one row each.
	{"POST /api/v1/people/{principal}/invitations", "`POST /people/{principal}/invitations`"},
	{"GET /api/v1/people/{principal}/invitations", "`GET /people/{principal}/invitations`"},
	{"GET /api/v1/invitations", "`GET /invitations`"},
	{"DELETE /api/v1/invitations/{id}", "`DELETE /invitations/{id}`"},
	{"POST /api/v1/service-identities", "`POST /service-identities`"},
	{"GET /api/v1/service-identities", "`GET /service-identities`"},
	{"GET /api/v1/service-identities/{name}", "`DELETE /service-identities/{name}`"},
	{"PATCH /api/v1/service-identities/{name}", "`DELETE /service-identities/{name}`"},
	{"DELETE /api/v1/service-identities/{name}", "`DELETE /service-identities/{name}`"},
	{"POST /api/v1/service-identities/{name}/sponsors", "`POST /service-identities/{name}/sponsors`"},
	{"DELETE /api/v1/service-identities/{name}/sponsors/{principal}", "`DELETE /service-identities/{name}/sponsors/{principal}`"},
	{"GET /api/v1/inbound-federation", "`PUT /inbound-federation`"},
	{"PUT /api/v1/inbound-federation", "`PUT /inbound-federation`"},
	{"POST /api/v1/inbound-trusts", "`POST /inbound-trusts`"},
	{"GET /api/v1/inbound-trusts", "`GET /inbound-trusts`"},
	{"GET /api/v1/inbound-trusts/{id}", "`DELETE /inbound-trusts/{id}`"},
	{"DELETE /api/v1/inbound-trusts/{id}", "`DELETE /inbound-trusts/{id}`"},
	{"POST /api/v1/tokens/{id}/move", "`POST /tokens/{id}/move`"},
	// Workload bindings (0.10): standing authority over a service identity, the security tier's.
	{"POST /api/v1/workload-bindings", "the `/workload-bindings` routes"},
	{"GET /api/v1/workload-bindings", "the `/workload-bindings` routes"},
	{"DELETE /api/v1/workload-bindings/{id}", "the `/workload-bindings` routes"},
	// Member drives (0.9): the admin list and delete of the drives people create are SUPER.
	{"GET /api/v1/drives/member", "the `/drives/member` routes"},
	{"DELETE /api/v1/drives/member/{id}", "the `/drives/member` routes"},
	{"PUT /api/v1/drives/member/{id}/team", "the `/drives/member` routes"},
	// Kept machines (0.10): the admin list and delete of the machines people keep are SUPER.
	{"GET /api/v1/machines/kept", "the `/machines/kept` routes"},
	{"DELETE /api/v1/machines/kept/{id}", "the `/machines/kept` routes"},
}

// docTierUndocumented names the gated routes the tier table does not cover, each
// with the reason it is not covered yet. It is a RATCHET, not an exemption list:
// a route here is admitted debt, and a NEW gated route that lands in neither
// list fails the completeness check below rather than going unnoticed.
//
// Every other gated route the completeness check has surfaced is rowed in
// docs/OPERATIONS.md and listed in docTierRows above. What stays here is
// admitted debt; there is none today.
var docTierUndocumented = map[string]string{}

// TestOperationsTierTableMatchesRouteMatrix pins the "What admin-only still
// means" table — the section the doc's own intro sends a
// reader to for "who can change what" — to the router's real classification.
//
// Through 0.6 every gated route was operatorOnly and the table could say "admin
// only" about all of them. 0.7 added securityOps (admin OR security_admin) and
// moved ten routes onto it, including the four that decide a workspace's egress
// ceiling and the whole /permissions family; the table kept marking them admin
// only, so an operator deciding whether to delegate the new tier read that it
// could not widen an egress ceiling or write the capability grant table, when it
// can do both. A doc that is wrong about a delegation boundary is a security
// defect in slow motion, and nothing failed when it drifted.
func TestOperationsTierTableMatchesRouteMatrix(t *testing.T) {
	rows := tierTableRows(t, operationsDoc(t))
	for _, dr := range docTierRows {
		rc, ok := routeMatrix[dr.route]
		if !ok {
			t.Errorf("the tier table names %q, which the route matrix does not classify", dr.route)
			continue
		}
		want, ok := docTierGate[rc.class]
		if !ok {
			t.Errorf("route %s is class %q — the tier table documents only the three gated classes", dr.route, rc.class)
			continue
		}
		var got []string
		for _, row := range rows {
			if strings.Contains(row.surface, dr.token) {
				got = append(got, row.gate)
			}
		}
		if len(got) != 1 {
			t.Errorf("%s: the tier table names %s in %d rows, want exactly 1", dr.route, dr.token, len(got))
			continue
		}
		// The gate cell LEADS with the tier and may append a rationale after it
		// (the drives rows do). Match the tier as a prefix: the two tier strings
		// are not prefixes of each other, so this still fails on a wrong tier —
		// it only tolerates the document's habit of explaining itself in place.
		if !strings.HasPrefix(got[0], want) {
			t.Errorf("%s is %s in the router, but the tier table gates %s as %q, want it to lead with %q",
				dr.route, rc.class, dr.token, got[0], want)
		}
	}

	// The reverse direction, which is what makes this a guard rather than a
	// spot-check (R1). Everything above asks "are the rows we listed
	// right"; this asks "is every gated route listed", which is what the
	// section claims to be. Without it the list was 22 of 59 and a re-tiering
	// could land in routeMatrix with no doc row and nothing to say so — exactly
	// how four operator-topology reads became admin-only in silence.
	covered := map[string]bool{}
	for _, dr := range docTierRows {
		covered[dr.route] = true
	}
	for route, rc := range routeMatrix {
		if !docTierGated(rc.class) {
			continue
		}
		if covered[route] || docTierUndocumented[route] != "" {
			continue
		}
		t.Errorf("%s is gated (%s) and the tier table does not cover it. An operator reads that "+
			"table to decide what to delegate, so a gated surface missing from it is a delegation boundary "+
			"nobody can see. Name it in docTierRows with the token that covers it, or add it to "+
			"docTierUndocumented with the reason and file the row for the docs pass", route, rc.class)
	}

	// …and the debt list must not rot. An entry naming a route the table now
	// covers, or one the router no longer gates, is a stale licence to omit.
	for route, why := range docTierUndocumented {
		rc, ok := routeMatrix[route]
		if !ok || !docTierGated(rc.class) {
			t.Errorf("docTierUndocumented names %q (%s), which the router no longer gates — drop the entry", route, why)
			continue
		}
		if covered[route] {
			t.Errorf("docTierUndocumented names %q, which docTierRows now covers — drop the entry", route)
		}
	}
}

type tierRow struct{ surface, gate string }

// tierTableRows returns the body rows of the "What admin-only still means"
// markdown table on docs/operations/admin-only-writes.md.
func tierTableRows(t *testing.T, doc string) []tierRow {
	t.Helper()
	i := strings.Index(doc, "**What admin-only still means**")
	if i < 0 {
		t.Fatal(`docs/operations/admin-only-writes.md has no "What admin-only still means" section`)
	}
	var rows []tierRow
	started := false
	for _, line := range strings.Split(doc[i:], "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			if started {
				break // the table ended
			}
			continue
		}
		started = true
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) != 2 {
			t.Fatalf("tier table row is not two columns: %q", line)
		}
		surface, gate := strings.TrimSpace(cells[0]), strings.TrimSpace(cells[1])
		if surface == "Surface" || strings.HasPrefix(surface, "---") {
			continue // header / separator
		}
		rows = append(rows, tierRow{surface: surface, gate: gate})
	}
	if len(rows) == 0 {
		t.Fatal("no rows parsed from the tier table")
	}
	return rows
}

// TestOperationsDocDescribesThreeRoleAuthz pins the prose around that table:
// the role model itself, the rule that folds two matching map entries into one
// role, and the two paragraphs that justify a gate by naming the tier the gated
// route sits on. Each was written against the pre-0.7 two-role router and each
// stayed literally true-sounding after the third role landed, which is why no
// test caught them.
func TestOperationsDocDescribesThreeRoleAuthz(t *testing.T) {
	doc := unwrapped(roleDerivationDoc(t))

	// deriveRole can return three roles, so the manual cannot describe two.
	for _, role := range []string{oidc.RoleAdmin, oidc.RoleSecurityAdmin, oidc.RoleUser} {
		if !oidc.ValidRole(role) {
			t.Fatalf("%q is no longer a role — revisit this guard, not the doc", role)
		}
		if !strings.Contains(doc, role) {
			t.Errorf("docs/operations/who-gets-in.md never names the derivable role %q", role)
		}
	}
	pages, err := filepath.Glob("../../docs/operations/*.md")
	if err != nil || len(pages) == 0 {
		t.Fatalf("find operations task pages: %v", err)
	}
	for _, page := range append(pages, "../../docs/OPERATIONS.md") {
		body, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, stale := range []struct{ claim, why string }{
			{"a real two-role model",
				"deriveRole derives three roles (oidc.ValidRole)"},
			{"**Any match resolving to `admin` wins** over one resolving to `member`",
				"the fold is roleRank's three ranks: user < security_admin < admin"},
			{"both already `operatorOnly`",
				"approved-egress and denied-egress are registered on securityOps (routes.go)"},
			{"(all `operatorOnly` except the last)",
				"the four /permissions routes are mounted on securityOps (mountPermissionRoutes)"},
		} {
			if strings.Contains(unwrapped(string(body)), unwrapped(stale.claim)) {
				t.Errorf("%s still claims %q — %s", page, stale.claim, stale.why)
			}
		}
	}
	// And it must say what the fold actually is, not merely stop being wrong.
	if !strings.Contains(doc, "`user` < `security_admin` < `admin`") {
		t.Error(`docs/operations/who-gets-in.md's "Deriving the role" never states roleRank's order (user < security_admin < admin)`)
	}
}

// TestEnvDocRoleMapNamesTheSecurityTier is the ENV.md half of the same drift:
// WARDYN_OIDC_ROLE_MAP's row is where an admin reads what values a `value=role`
// pair may take, and it listed only the pre-0.7 two. The role map is the ONLY
// way a session reaches security_admin (oidc.RoleSecurityAdmin's doc), so a row
// that never names the value documents the tier out of existence.
func TestEnvDocRoleMapNamesTheSecurityTier(t *testing.T) {
	b, err := os.ReadFile("../../docs/ENV.md")
	if err != nil {
		t.Fatalf("read docs/ENV.md: %v", err)
	}
	var row string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "| `WARDYN_OIDC_ROLE_MAP`") {
			row = line
			break
		}
	}
	if row == "" {
		t.Fatal("docs/ENV.md has no WARDYN_OIDC_ROLE_MAP row")
	}
	if !strings.Contains(row, oidc.RoleSecurityAdmin) {
		t.Errorf("ENV.md's WARDYN_OIDC_ROLE_MAP row never names %q, the only role value this map can grant that nothing else can", oidc.RoleSecurityAdmin)
	}
}
