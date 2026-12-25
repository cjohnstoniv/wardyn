// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// routes builds the chi router: every mount point, middleware group, and the
// role/ownership gate each route sits behind. Split out of server.go (which
// owns Config/Server/New/New's small helpers) so the route TABLE — the thing
// most likely to be read/audited/extended — stays a single, self-contained
// file. See internal/api/authz_test.go's chi.Walk-enumerated matrix for the
// authoritative, always-current classification of every route below.
func (s *Server) routes() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	// Outside the Recoverer, so a request whose handler panicked is still timed (metrics_latency.go).
	r.Use(s.timeRoute)
	// Security: do NOT install middleware.RealIP. It overwrites r.RemoteAddr from
	// the client-supplied X-Forwarded-For / X-Real-IP headers with no
	// trusted-proxy allowlist, and r.RemoteAddr is persisted as the append-only
	// audit source_ip (handlePostDecision / handleGroundtruthEvents). Trusting
	// those headers would let any caller reaching the internal/groundtruth
	// endpoints FORGE the source_ip in the audit log. We keep r.RemoteAddr as the
	// real TCP peer instead. Handler's trustedProxyClient reads X-Forwarded-For
	// ONLY from a peer in the explicit WARDYN_TRUSTED_PROXIES allowlist.
	r.Use(middleware.Recoverer)
	r.Use(s.securityHeaders, s.dropInboundOnWrite, s.gatewayMintOffGate)

	r.Get("/healthz", s.handleHealthz)
	// Readiness: proves Postgres is reachable, not just that the process is up
	// (see handleReadyz's doc comment). Deliberately a separate endpoint from
	// /healthz, which liveness/startup keep using.
	r.Get("/readyz", s.handleReadyz)
	// Prometheus scrape surface. Admin-gated (NOT anonymous like /healthz): it
	// reports operational volumes, and the public API fails closed without a
	// credential — a scrape_config carries the admin token in an `authorization:`
	// header. Registered OUTSIDE /api/v1 with its own middleware chain, so it
	// needs the admin (requireOperator) gate explicitly — it is not swept up by
	// the operatorOnly group below. A member reading it would learn operational
	// volumes (run counts, approval decisions) about every OTHER user's runs.
	r.With(s.humanOrAdminAuth, s.requireOperator).Get("/metrics", s.handleMetrics)

	// Human SSO (OIDC): login/callback. Mounted only when configured. These are
	// unauthenticated by design (they bootstrap the session). Sign-OUT is not
	// here: it is POST /api/v1/auth/logout below, inside humanOrAdminAuth.
	if s.cfg.OIDC != nil {
		r.Get("/auth/login", s.cfg.OIDC.LoginHandler)
		// A sign-in whose subject is a reserved principal is refused; that and
		// one refused over its user type (ambiguous or unknown) are auth.fail
		// rows. The oidc package stays audit-agnostic.
		r.Get("/auth/callback", s.cfg.OIDC.CallbackHandlerWithDenials(s.isReservedPrincipal, s.auditSignInDenied))
		// The identity provider's back-channel logout, authenticated by its signed logout token
		// and absent unless WARDYN_OIDC_BACKCHANNEL_LOGOUT is on.
		if s.cfg.OIDC.BackchannelLogoutEnabled() {
			r.Post("/auth/backchannel-logout", s.backchannelLogout())
		}
		// Its front-channel twin, absent unless WARDYN_OIDC_FRONTCHANNEL_LOGOUT is on (signin_denied.go).
		s.mountFrontchannelLogout(r)
	}

	// SCIM Users (scim_users.go): its own bearer, outside /api/v1 and every human gate.
	s.mountSCIMRoutes(r)

	r.Route("/api/v1", func(r chi.Router) {
		// Public admin-gated surface.
		r.Group(func(r chi.Router) {
			r.Use(s.humanOrAdminAuth, s.expectedPrincipalGuard, s.auditStrictIntent) // strict audit's intent row, once the caller is known (audit_strict.go)
			// operatorOnly and securityOps are two gate values over this one authenticated group (chi's With is what
			// Group is built from). operatorOnly is the super-admin role gate (requireOperator); securityOps admits admin OR
			// security_admin. A route on either is authenticated as before, then refused with 403 for a signed-in member.
			// A route on neither stays member-reachable: a member may USE the product and reach their OWN runs
			// (getRunForInspectOrStop), while configuring the deployment and touching credential MATERIAL are admin acts.
			// Maintenance hazard: With() SNAPSHOTS the group's middleware slice, so these two lines must stay immediately
			// after the group's last r.Use, or a later-added Use applies to r's routes but silently NOT to them.
			// Which addend registers a route is not listed here and no counts are restated: authz_test.go's chi.Walk matrix
			// asserts the class of every route, and a number written here would drift from it.
			operatorOnly := r.With(s.requireOperator)
			// securityOps is the second admin tier: admin OR security_admin (isSecurityOperator, http.go). It is authority over
			// the verdict and the org's ceilings (approvals, audit verify, org allow/denylist, session and token revoke, observed-egress
			// promotion, governance profiles) and never reach INTO a run, credential material or the host. It is not a rung below
			// operatorOnly: the tiers overlap and do not nest, and a security admin's SSH key and attach ticket still stamp `member`.
			// New routes default to operatorOnly. No capability kind reaches the admin tier: capAllowed / capGranted short-circuit on
			// isOperator ALONE (capabilities.go), so a security admin is capability-bounded like a member, which is what makes
			// /permissions delegable. Revoke's {"all":true} arm may hit a super admin by design (TestSecurityAdminRevokesSuperAdmin).
			// WHY THE OPERATOR-TOPOLOGY READS ARE NOT HERE: GET /site-config, /sources and /sources/{id} carry a proxy password ref,
			// a database-password key and a local_dir /srv path, i.e. credential material and the host; GET /base-images serves this
			// tier prewrapped rows only. GET /workspaces{,/{id},/build,/observed-egress} and /workloads{,/{name}} WITHHOLD that axis
			// per reader instead (workspaceReadSecurity, redactWorkloadIntentForRead) and keep the egress axis; widening the
			// narrowed reads to match is the wrong fix.
			securityOps := r.With(s.requireSecurityOperator)
			r.Post("/runs", s.handleCreateRunRoute)
			// Bytes a run is given by reference (run_inputs.go); not on delegationAllowed, so a portal has no door.
			r.Post("/run-inputs", s.handleUploadRunInput)
			r.Delete("/run-inputs/{id}", s.handleDeleteRunInput)
			// Dry-run of the create-run resolution + gating: same resolveRunPolicy
			// chokepoint (real 4xx errors), the enforced confinement class, and the
			// deterministic setup checklist — mints/persists/dispatches nothing. The
			// New Run fires it on its own as the body settles. Advisory on the server: it never
			// refuses a launch itself, but the console holds Launch over a refusal this
			// endpoint gave for the exact same body less than 60 seconds ago.
			r.Post("/runs/preflight", s.handlePreflightRun)
			r.Post("/runs/policy-preview", s.handlePolicyPreview)
			r.Get("/runs", s.handleListRuns)
			r.Get("/runs/{id}", s.handleGetRun)
			r.Get("/runs/{id}/events", s.handleRunEvents)              // same gate as GET /runs/{id}
			r.Get("/runs/{id}/output", s.handleRunOutput)              // same gate as GET /runs/{id}
			r.Get("/runs/{id}/output/stream", s.handleRunOutputStream) // the same gate as /output, followed
			// A waiting sign-in's device code: the owner only (getRunForEntry, run_sign_in.go).
			r.Get("/runs/{id}/sign-in", s.handleRunSignIn)
			s.mountRunLeaseRoutes(r)
			r.Get("/runs/{id}/grants", s.handleListGrants)
			r.Get("/runs/{id}/clones", s.handleRunClones)    // same gate as GET /runs/{id}
			r.Get("/runs/{id}/policy", s.handleGetRunPolicy) // owner or admin; not on the delegation list
			// The run's Files panel (#2967): the person who may enter the run only (desktopRun).
			r.Get("/runs/{id}/desktop/files", s.handleListDesktopFiles)
			r.Put("/runs/{id}/desktop/files/{name}", s.handleUploadDesktopFile)
			r.Get("/runs/{id}/desktop/files/{name}", s.handleDownloadDesktopFile)
			s.mountDesktopSignInRoutes(r) // sign-ins in a VM's desktop (#2972)
			// The run's Azure DevOps tokens: owner or admin; not on the delegation list.
			r.Get("/runs/{id}/ado-tokens", s.handleListRunADOTokens)
			// Resume a paused run (#572): owner or SUPER admin — handleResumeRun.
			r.Post("/runs/{id}/resume", s.handleResumeRun)
			r.Post("/runs/{id}/pause", s.handlePauseRun)
			s.registerRunMoveRoutes(r)
			r.Post("/runs/{id}/exec", s.handleRunExec) // one command, as an SSH exec runs it, by the person who may enter the run (run_exec.go)
			// Recording Mode: synthesize a reusable least-privilege sandbox profile
			// from what this run actually did (advisory, read-only — mints nothing).
			r.Post("/runs/{id}/profile", s.handleSynthesizeProfile)

			// Live-run evidence reads for the run-detail cockpit. All are OWNER-OR-ADMIN
			// via getRunForInspectOrStop (a foreign run 404s — no existence oracle), same gate
			// as GET /runs/{id} above, and READ-ONLY: they mint nothing, open no new
			// network path (invariant 3), and change no run state.
			r.Get("/runs/{id}/files", s.handleRunFiles)
			r.Get("/runs/{id}/resources", s.handleRunResources)
			r.Get("/runs/{id}/model-usage", s.handleRunModelUsage)     // stored token counts; reads a finished run too
			r.Get("/runs/{id}/containment", s.handleGetRunContainment) // same gate as GET /runs/{id}
			r.Get("/runs/{id}/attach-holder", s.handleAttachHolder)
			// The one WRITE in that set: displacing whoever currently holds the
			// run's tmux PTY. Audited (session.takeover, actor + previous holder)
			// because it takes a live session away from another human. The run's
			// OWNER only, or a super admin on a run with no personal owner
			// (mayEnterRun); any other super admin gets 403 run_owner_only.
			r.Post("/runs/{id}/attach/takeover", s.handleAttachTakeover)
			// Ends the run and brings its computer folder back first: the run's OWNER ONLY
			// (ownsRun, no admin bypass), as it writes onto that person's computer
			// (run_computer_folder_bring_back.go). Off unless WARDYN_COMPUTER_FOLDERS is set.
			r.Post("/runs/{id}/computer-folder/bring-back", s.handleBringComputerFolderBack)

			// Single-use WS attach tickets: browsers cannot put the admin
			// bearer on a WebSocket handshake, so the UI first POSTs here
			// (through THIS authenticated group) and presents the returned
			// 30s ticket as ?ticket= on the attach WS below.
			//
			// The run's OWNER rather than operator-only: the ticket mints a live interactive PTY (or UI
			// session) inside a RUNNING sandbox — keystrokes, and whatever the agent's injected credentials left
			// on screen — which is strictly more than "launch a run", and a member may hold one for a run THEY
			// created (a foreign run 404s, no existence oracle). A super admin gets one only for a run with no
			// personal owner (mayEnterRun); on a person's run they get 403 run_owner_only (#1476).
			r.Post("/runs/{id}/attach-ticket", s.handleAttachTicket)
			// The three lines above are each issue #658's pre-0.8 alias; their 0.8 names (mounted alongside,
			// same handlers, kept one minor — docs/sdk.md "Renamed in 0.8") are factored out of this
			// already-long function into mountRenamedRunRoutes, called once, below.
			s.mountRenamedRunRoutes(r)
			s.mountInboundTicketRoutes(r)   // a browser's ticket to one inbound app, for its owner or a named caller (inbound_ticket.go)
			s.mountRunPreviewRoutes(r)      // a run's preview URLs: list, create or change, revoke, and the ticket that opens one (run_previews.go)
			s.mountBackgroundWatchRoutes(r) // the ticket to watch a background macOS run's desktop, view only (run_background_watch.go)
			s.mountSupportRoutes(r)         // an admin's request to help in a run, and its owner's answer (support_grant.go)
			// Approvals: reading the queue is a member act (own runs only — see
			// handleListApprovals), DECIDING is OWNER-OR-ADMIN rather than
			// operator-only: the decision IS the live authorization over an
			// egress/credential escalation, but a member may decide one raised by
			// a run THEY own — decide() enforces it (a foreign approval 404s, no
			// existence oracle). The sandbox can only ever REQUEST one (machine
			// audience, /internal/approvals below), so this cannot starve an agent
			// of anything it could previously do for itself.
			r.Get("/approvals", s.handleListApprovals)
			// A held push's complete path list, with the approval's own
			// visibility (handleGetPushPathList).
			r.Get("/approvals/{id}/paths", s.handleGetPushPathList)
			r.Post("/approvals/{id}/approve", s.handleApproveApproval)
			r.Post("/approvals/{id}/deny", s.handleDenyApproval)
			// Close on an approval raised under a policy no longer in force: the deny's checks, then a close that
			// never decides (approvals_close_stale.go). Its own route, so a server without it answers 404, not a deny.
			r.Post("/approvals/{id}/close-stale", s.handleCloseStaleApproval)
			// "Needs you": a human_takeover request's three verbs, under the attach entry rule
			// (approvals_takeover.go), never approve/deny.
			r.Post("/approvals/{id}/take-over", s.handleTakeOverApproval)
			r.Post("/approvals/{id}/hand-back", s.handleHandBackApproval)
			r.Post("/approvals/{id}/decline", s.handleDeclineTakeover)

			r.Get("/audit", s.handleQueryAudit)
			// Uncapped NDJSON bulk export beside the capped, paginated read above —
			// per-principal evidence ("everything developer X did") in one request.
			r.Get("/audit/export", s.handleExportAudit)
			// Tamper-evidence sweep over the audit hash chain (migration 0047), plus the sandbox sweep: one per tier.
			s.adminRoutes(operatorOnly, securityOps)
			s.mountRunnerRevokeRoutes(r, securityOps)                    // runner_revoke.go: the security tier, or the runner's own owner
			s.mountRunnerPoolRoutes(r, operatorOnly, securityOps)        // runner_pools.go: 501 until the pool storage lands
			s.registerWindowsLicenceRoutes(r, operatorOnly, securityOps) // windows_licences.go: pools and holders SUPER, images the security tier
			s.registerOrgSiteRoutes(r, operatorOnly, securityOps)        // org_sites.go: adds refused while features.org_sites is off
			s.mountWorkloadRoutes(r, securityOps)                        // workloads.go: the caller's own workloads; the bindings are the security tier's
			s.mountRunnerInventoryRoutes(r, operatorOnly, securityOps)
			s.mountOrgRunnerRoutes(securityOps) // runner_registration.go: org runner mint, claim and trust
			s.mountTemplateRoutes(r, operatorOnly)
			r.Get("/me", s.handleMe)
			// #1197: the shell's two nav badges in one small object, replacing
			// the two 1000-row reads App.tsx used to poll. classMember, scoped to
			// the caller's own view exactly as GET /runs?view= and GET /approvals
			// are (handleMeAttention's own doc).
			r.Get("/me/attention", s.handleMeAttention)
			// The drive catalogue New Run attaches from: only the caller's own
			// grants, no host path (user_drives_catalogue.go).
			r.Get("/me/drives", s.handleListMeDrives)
			// Own effective capability set — member-safe (classMember): every
			// route AROUND this one on /permissions below is operator-only, but
			// a member reading only their OWN grants (ListCapabilityGrantsFor,
			// scoped to their own subjects) discloses nothing about anyone else.
			r.Get("/me/capabilities", s.handleMeCapabilities)
			// SSH gateway key registry (sshkeys.go): self-service, any authenticated
			// human — scoped to their OWN principal at the store, so this is
			// deliberately on r, not operatorOnly (see sshkeys.go's package doc).
			// Deliberately this one small, localized block rather than a mount of
			// its own.
			r.Get("/me/scm-access", s.handleGetSCMAccess) // #386, scmaccess.go: /me/ssh-keys' self-service shape
			s.mountADOOwnPATRoutes(r)                     // ado_own_pat.go: the caller's own Azure DevOps token
			s.mountGitHubOwnPATRoutes(r)                  // gh_own_pat.go: the caller's own GitHub token
			r.Get("/me/ssh-keys", s.handleListSSHKeys)
			r.Post("/me/ssh-keys", s.handleAddSSHKey)
			r.Delete("/me/ssh-keys/{fingerprint}", s.handleDeleteSSHKey)
			s.mountAccountRoutes(r, securityOps)
			// Sign-out. The console POSTs /api/v1/auth/logout, so the POST has to be
			// mounted HERE: a root GET /auth/logout alone leaves the POST unrouted
			// (404), the HttpOnly session cookie alive, and the next probe silently
			// re-signing the operator in. Nil-OIDC (local/token mode) is a safe
			// no-op — see handleLogout.
			r.Post("/auth/logout", s.handleLogout)
			// Revoke-a-human-now — mounted only when the store is wired
			// (same "if s.cfg.X != nil" pattern as the Secrets block below),
			// which cmd/wardynd does exactly when OIDC is configured (there is
			// nothing to revoke without an OIDC session mechanism). securityOps:
			// cutting a compromised human's live sessions is the time-critical
			// half of incident response, and it hands the actor nothing — a
			// revocation only ever SUBTRACTS reach.
			if s.cfg.SessionRevocations != nil {
				securityOps.Post("/sessions/revoke", s.handleRevokeSessions)
			}
			// First-run setup readiness. MUST stay in this humanOrAdminAuth group
			// (anonymous non-local => 401): it enumerates providers/keys/CLIs
			// (capability disclosure) and must never sit on the public /healthz.
			r.Get("/setup/status", s.handleSetupStatus)

			// The setup flow's mutating endpoints (the onboarding mark).
			s.mountSetupMutationRoutes(operatorOnly)

			// Policy management (gated to authenticated humans — a valid SSO
			// session or the admin token). WRITES are additionally operator-only:
			// a signed-in MEMBER can read policies but not CRUD
			// them; an ADMIN can. Every spec is validated before it is persisted
			// (fail closed); writes are audited.
			operatorOnly.Post("/policies", s.handleCreatePolicy)
			r.Get("/policies", s.handleListPolicies)
			// Static route: chi matches this before the {id} wildcard below, so
			// "default" never reaches parseIDParam as a bogus policy UUID.
			r.Get("/policies/default", s.handleGetDefaultPolicy)
			r.Get("/policies/{id}", s.handleGetPolicy)
			operatorOnly.Put("/policies/{id}", s.handleUpdatePolicy)
			operatorOnly.Delete("/policies/{id}", s.handleDeletePolicy)
			// Policy risk grade: the deterministic composer.Grade assessment for a
			// bare spec, with no run attached and nothing persisted — the policy
			// panel's live safety meter. Member-accessible like the reads above
			// (mirrors /runs/preflight), not operator-only: a member may see the
			// risk of a spec they cannot necessarily save.
			r.Post("/policies/grade", s.handleGradePolicy)
			// Launch presets (#1143): named bundles of run-create fields. See
			// presets.go for the read/write split.
			s.mountPresetRoutes(r, operatorOnly)
			s.mountRunScheduleRoutes(r) // repeating schedules, owner-scoped in the handlers (run_schedule_repeat.go)

			// Workspace management (onboarding of local dirs + repos a run may attach), for authenticated humans. The
			// CRUD/scan/build routes are OWNER-OR-ADMIN, not admin-only: a member creates workspaces they own (owned_by is
			// stamped from the session) and may edit/delete/scan/build THEIR OWN. The check lives INSIDE each handler
			// (getWorkspaceForWrite / getWorkspaceForRead), as the /runs block does; an operator-owned workspace (owned_by='')
			// still answers a member's mutation with 403. A route that widens an egress ceiling, binds credential material or
			// writes the host stays gated, split across both tiers: approved-egress, denied-egress and
			// record/{task}/promote-egress are securityOps; llm-cred, requirements, reassign, env-as-code/write and RECORD are
			// operatorOnly. The securityOps three carry no in-handler tier check (scopedWorkspaceWrite and
			// getWorkspaceUnchecked authorize nothing beyond existence), so the router is the whole gate. RECORD launches an
			// interactive sandbox (open egress, local_dir bind, clone credential, operator LLM credential) and stamps
			// CreatedBy = the CALLER, which defeats the foreign-sandbox attach guard; it is not an egress decision.
			// Source library and base-image catalog routes (sources.go) take the same posture as the workspaces block.
			s.mountLibraryRoutes(r, operatorOnly, securityOps)

			r.Post("/workspaces", s.handleCreateWorkspace)
			r.Get("/workspaces", s.handleListWorkspaces)
			r.Get("/workspaces/{id}", s.handleGetWorkspace)
			r.Put("/workspaces/{id}", s.handleUpdateWorkspace)
			r.Delete("/workspaces/{id}", s.handleDeleteWorkspace)
			r.Post("/workspaces/{id}/scan", s.handleScanWorkspace)
			// Workspace image build (the wizard's Build step): status is a
			// member-tier read like the other workspace GETs; kicking a build is
			// owner-or-admin — the builder runs WARDYN-GENERATED recipes from the
			// scanned profile, never member free-text (contrast devcontainer_repo,
			// which stays unconditionally operator-only).
			r.Get("/workspaces/{id}/build", s.handleGetWorkspaceBuild)
			r.Post("/workspaces/{id}/build", s.handleBuildWorkspace)
			// Operator-owned egress approvals (promotion of the scanner's
			// content-derived suggestions; see handleSetApprovedEgress).
			securityOps.Put("/workspaces/{id}/approved-egress", s.handleSetApprovedEgress)
			securityOps.Put("/workspaces/{id}/owning-unit", s.handleSetWorkspaceOwningUnit)
			// Denied-egress twin (Phase 4 revocation) — the only way to undo a
			// `deny · always` decision, including curing an already-bricked
			// workspace (H5); see handleSetDeniedEgress's doc comment for why its
			// validator is deliberately narrower than the approved-egress one above.
			securityOps.Put("/workspaces/{id}/denied-egress", s.handleSetDeniedEgress)
			// Bind (or clear) the workspace/container's model/harness creds — a run
			// that picks it inherits them (applyWorkspaceCreds). Scoped write.
			operatorOnly.Put("/workspaces/{id}/llm-cred", s.handleSetWorkspaceLLMCred)
			// Requirements contract (secrets/egress/write-access a run against
			// this workspace needs); folded into a run's resolved policy by
			// runs_create.go's applyWorkspaceRequirements. Scoped write.
			operatorOnly.Put("/workspaces/{id}/requirements", s.handleSetWorkspaceRequirements)
			// Least-privilege telemetry: egress hosts runs using this workspace
			// were denied — promotion candidates (see handleObservedEgress).
			r.Get("/workspaces/{id}/observed-egress", s.handleObservedEgress)
			// New Run's branch picker: launch tier (mayLaunchWorkspace), uniform 404,
			// per-person limiter; see workspace_branches.go.
			r.Get("/workspaces/{id}/branches", s.handleListWorkspaceBranches)
			// Record Mode: launch one task's OPEN recording sandbox (learn what
			// the task actually uses; see handleRecordWorkspace), then promote
			// the observed-allowed hosts into ApprovedEgress (operator one-click).
			// Offboarding (decision O6): return a departed member's owned
			// workspace to the operator (owned_by=""). Admin-only HERE rather
			// than in the handler so the refusal is a constant 403 that never
			// varies with whether the id exists — owning a workspace does not
			// let a member disown it.
			operatorOnly.Post("/workspaces/{id}/reassign", s.handleReassignWorkspace)
			operatorOnly.Post("/workspaces/{id}/record", s.handleRecordGoverned)
			securityOps.Post("/workspaces/{id}/record/{task}/promote-egress", s.handlePromoteRecordEgress)
			// Committable env-as-code (devcontainer.json/AGENTS.md) from the
			// scanned profile. GET re-generates it any time (repo workspaces have
			// no host path to write into); the write route is local-dir-only and
			// writes it into the host source dir (see handleWriteEnvAsCode).
			r.Get("/workspaces/{id}/env-as-code", s.handleGetEnvAsCode)
			operatorOnly.Post("/workspaces/{id}/env-as-code/write", s.handleWriteEnvAsCode)

			s.mountSecretRoutes(r, operatorOnly, securityOps)
			s.mountComponentRoutes(r, operatorOnly, securityOps) // components_routes.go: saved components, the caller's and the organisation's

			// Site config: the operator-wide baseline every run inherits (upstream proxy secret ref, per-ecosystem
			// artifact-registry overrides, default SCM hosts). GET/PUT only: there is one config row, and every write is
			// validated and audited (site_config.write). humanOrAdminAuth is AUTHENTICATION only, so the PUT is operatorOnly
			// (the blast radius is corp-wide). GET is operatorOnly for the SAME reason: it returns the whole document the PUT
			// replaces, so UpstreamProxySecretRef and every integrations[].secrets[].secret_name are credential REFS, and
			// UpstreamProxyURL, ScmHosts and EgressRedirects are internal topology. The console degrades rather than breaks:
			// both callers wrap this GET in .catch() and render with a null config (settings-screen.tsx, setup-screen.tsx).
			// Widening to securityOps later is a one-line move; narrowing after the fact is the regression nobody notices.
			operatorOnly.Get("/site-config", s.handleGetSiteConfig)
			operatorOnly.Put("/site-config", s.handlePutSiteConfig)
			// Live connectivity probes (site_config_probe.go): launch a throwaway one-shot sandbox and actually traverse the
			// upstream proxy / egress redirect. securityOps, NOT the PUT's tier: they are NON-MUTATING, writing no config and
			// binding no credential, and answer "does the baseline this deployment already declares work". The PUT stays
			// operatorOnly because it replaces the WHOLE document, integration credential refs included.
			// Extracted into a mount because routes() sits AT the funlen ratchet (.golangci.yml, 150 non-comment lines): a
			// new route family here has to free its line by extracting an existing block first.
			s.mountSiteConfigProbeRoutes(securityOps)
			// Workspace providers, the agent roster and the model providers it
			// defaults to — see mountProviderRoutes. One MOUNT, attached with no
			// blank line, for the ratchet reason just above.
			s.mountProviderRoutes(r, operatorOnly)
			s.mountAssistantRoutes(r)

			// Effective integration set (stored ∪ legacy-derived) with live capabilities (integrations.go,
			// setup_integrations.go). Read-only and member-class, deliberately NOT the posture of the site-config GET above:
			// that sibling is operatorOnly because a secret NAME is a credential REF, and this route serves the very rows
			// that document embeds. What makes the wider tier honest is the PROJECTION: a non-operator is answered
			// userSafeIntegration's view (setup_integrations.go) - identity, kind, disabled, default_for and the live
			// capability matrix, its reasons scrubbed of anything withheld - with secrets[], egress[], config and docs
			// dropped. The launch card picks an integration by identity; the credential refs and the internal hosts do not
			// cross it. GET /setup/status publishes the same rows through the same projection.
			r.Get("/integrations", s.handleListIntegrations)
			// Integration writes: PUT creates-or-replaces a stored row, DELETE
			// removes one. operatorOnly — same corp-wide blast radius as
			// site-config's PUT (setup_integrations.go).
			//
			// There is deliberately no test-connection route: the Settings cards
			// state what is STORED and say so plainly ("Wardyn stores this — it
			// doesn't dial the provider to check it"), which is the honest claim
			// for a credential nobody has used yet. A real run is the real test.
			operatorOnly.Put("/integrations/{id}", s.handlePutIntegration)
			operatorOnly.Delete("/integrations/{id}", s.handleDeleteIntegration)

			// Permissioning (migration 0042) — four routes, all
			// securityOps; the tier argument is on the helper below.
			s.mountPermissionRoutes(securityOps)
			// Access / role mappings (migration 0051): the
			// console's Getting Started -> People editor over the store half of
			// internal/auth/oidc's RoleMappingSource. All four routes are
			// operatorOnly (access.go's mountAccessRoutes) — this bounds who
			// derives admin at all, not a single member's capability set, so
			// unlike /permissions there is no member-safe read to carve out.
			// SUPER even for the two READS, and the contrast with
			// /permissions right above is the point: a security admin who could
			// write role mappings would simply map themselves to admin, and the
			// GET leaks the operator-email target list. This is the one admin
			// surface the tier must not be able to see or touch.
			s.mountAccessRoutes(operatorOnly)
			// Directory autocomplete: the read behind every "who" picker (the governance assignment subject and the
			// People-step mapping value). securityOps, NOT the operatorOnly of the /access routes above: those WRITE who
			// derives admin, this only READS the directory, and the security admin who authors assignments needs to look up
			// the group they are binding. It still discloses org structure, so it is gated rather than on r. Registered
			// UNCONDITIONALLY: an unset connector answers a distinct 503, so the console can tell "not configured" from
			// "no such route", and TestAuthzMatrix's every-conditional-route-mounted doctrine has nothing to arrange.
			securityOps.Get("/access/directory/search", s.handleDirectorySearch)

			// Governance profiles: named, ASSIGNABLE ceilings and the rows binding them to a user/group/everyone, so one
			// deployment can run two groups under two policies. Profile authoring IS the security-admin duty, which a unit
			// admin holds for their own units only, so all but the promotion sit behind requireUnitScope on r
			// (mountGovernanceRoutes, governance.go). The group a mount function receives is decided HERE, never by its
			// parameter's name: mountGovernanceRoutes still NAMES its first parameter `operatorOnly`. Authoring a profile is
			// not self-exemption: effectiveCeiling's short-circuit keys on isOperator, so a security admin's own runs stay
			// bound by whichever profile (or DefaultPolicy) applies to them. POST /governance/check, the dry run, answers
			// with the profile THE RESOLVER picks, so the console never re-implements the precedence rule.
			s.mountGovernanceRoutes(securityOps, r)

			// User drives: the storage an admin registers and allocates, and the per-run flag a member mounts theirs with.
			// Seven routes SPLIT across both tiers (issue #168, and the list in #2827). Creating, updating and removing the
			// drive itself write a HOST PATH (host_root) or a cluster storage class and stay operatorOnly, because "never the
			// host" is what separates the two admin tiers. Granting an allocation, revoking one and previewing whose drive
			// resolves are securityOps: none of the three names a host path. The list is securityOps too; the handler blanks
			// host_root and storage_class for a non-super admin. Registered UNCONDITIONALLY (mountUserDriveRoutes' own doc), so
			// TestAuthzMatrix has nothing to arrange. mountUserDriveFamily (user_drives_reclaim.go) joins the family's two
			// halves and adds POST /drives/{id}/reclaim.
			s.mountUserDriveFamily(r, operatorOnly, securityOps)
			s.mountKeptMachineRoutes(r, operatorOnly) // kept_machines.go: a person's own kept machines; the super admin's list and delete
			s.mountRecordingRoutes(r)
			s.mountWallsRoutes(r) // walls_routes.go: the Walls view's topology, run walls and live streams
		})

		// Interactive attach (WebSocket). Its own group: browsers cannot put
		// the admin bearer on a WS handshake, so this route ALSO accepts a
		// single-use ?ticket= minted via POST /runs/{id}/attach-ticket above
		// (ticketOrHumanAuth falls through to humanOrAdminAuth when no ticket
		// is presented — OIDC-cookie and CLI bearer attach are unchanged). The
		// handler upgrades to a WebSocket and relays a live PTY from a RUNNING
		// sandbox. The interactive shell is bounded by the same L0 egress +
		// confinement envelope as the agent (invariant 3) and the principal —
		// the ticket's MINTER for ticket auth — is recorded for attribution
		// (invariant 4).
		r.Group(func(r chi.Router) {
			r.With(s.ticketOrHumanAuthFor("")).Get("/runs/{id}/attach", s.handleAttachWS)
			r.With(s.ticketOrHumanAuthFor(ticketPurposeAttachForward)).Get("/runs/{id}/attach/forward", s.handleAttachForward) // one TCP connection to the sandbox's loopback, by ticket only; off unless the operator turns it on (attach_forward.go)
		})
		s.mountSSHTicketDoor(r) // GET /runs/{id}/ssh: SSH over a WebSocket by an SSH ticket in a header, no other credential (sshgateway_ticket.go)

		r.Group(s.mountInternalRoutes) // the sidecar surface (run-token bearer)
		s.mountGatewayIdentityRoute(r) // and its one door gated before internalAuth
		s.mountTokenRecoverRoute(r)    // no auth middleware: it verifies an expired run token itself
		s.mountRunnerPeerRoute(r)      // no auth middleware: replica to replica, only under HA with the internal listener

		// Ground-truth ingest surface (host-sensor bearer, aud=wardyn-groundtruth).
		// SEPARATE auth group from the run-token internal surface above: the
		// host eBPF sensor's token is audit-write-only and is rejected by the
		// mint/approval endpoints. This is the SECOND of the three audit streams
		// (Postgres self-report + PTY replay are the others).
		r.With(s.internalAuthGroundtruth).Post("/internal/groundtruth", s.handleGroundtruthEvents)

		// Hybrid enrolment: anonymous enrol, the wdd_ device routes and the admin
		// device routes, each in its own group — see mountDeviceRoutes.
		s.mountDeviceRoutes(r)
		s.mountRunnerRegistrationRoutes(r)
		s.mountInboundExchangeRoute(r) // a provider token swapped for an inbound token, no credential (inbound_exchange.go)
		s.mountCLISignInRoutes(r)      // wardyn login: anonymous request, token and refresh; the approve page and Signed-in CLIs
		s.mountRunnerStreamRoutes(r)
		s.mountDelegationRoutes(r)   // a portal acting for a person (delegation*.go, #1142)
		s.mountPortalIssuerRoutes(r) // the issuer-portal registry's admin routes (portal_issuer_*.go)
		s.mountBrandingRoutes(r)     // console branding: anonymous reads, SUPER writes (branding.go)
	})

	s.mountUI(r)
	return r
}

// mountRunLeaseRoutes registers a run's end/wait change, its title, its kill,
// its revive and its egress edit on r — carved out of routes() purely for funlen.
func (s *Server) mountRunLeaseRoutes(r chi.Router) {
	// The run's end and wait (#569): owner or SUPER admin, clamped to the
	// run's captured limits — handleSetRunEndAndWait.
	r.Patch("/runs/{id}", s.handleSetRunEndAndWait)
	// The run's title (#1197 L2): OWNER ONLY (ownsRun, no admin bypass), any
	// run state, unlike the lease PATCH above — see run_title.go's own doc
	// comment for why this stays a separate route.
	r.Patch("/runs/{id}/title", s.handleSetRunTitle)
	// The setup the run was launched with, for Run again: OWNER ONLY like the
	// title (ownsRun, no admin bypass), any run state (launch_intent.go).
	r.Get("/runs/{id}/launch-intent", s.handleGetLaunchIntent)
	r.Post("/runs/{id}/kill", s.handleKillRun)
	// A child run under this run: its owner only, never an admin (run_children.go).
	r.Post("/runs/{id}/children", s.handleStartChildRun)
	s.mountRunReviveRoutes(r) // revive and the live egress edit, owner or super admin (run_egress_edit.go)
	s.mountRunMCPRoutes(r)    // the run page's MCP servers: list, restart and stop (run_mcp_sandbox_routes.go)
	// Desktop sign-ins (#2972): the run's creator only, off unless
	// WARDYN_DESKTOP_SIGNINS=on (run_desktop_signin.go).
	r.Post("/runs/{id}/desktop-signin", s.handleBeginDesktopSignin)
	r.Post("/runs/{id}/desktop-signin/shares", s.handleShareDesktopSignin)
	r.Post("/runs/{id}/desktop-signin/end", s.handleEndDesktopSignin)
}

// mountSecretRoutes mounts secret management: write/delete/list only. Values are NEVER readable through the API
// (read paths are the broker and the internal injection-resolve endpoint, both audited).
// WRITE/DELETE are self-service, not admin-only: any signed-in human manages their OWN row (handlePutSecret and
// handleDeleteSecret scope by secretOwnerFromRequest); an operator's own row is the "" namespace. A member can never
// reach another member's row (Store.For(owner) never resolves it) or the four Bedrock/SigV4 names (still
// operator-only). Admin cross-principal reads/deletes go through ?owner=; a PUT refuses it. The LIST stays
// viewer-readable, names only. Erasing a person's credentials, and the inventory of who holds one for which model
// provider, are on the security tier: one only removes reach, the other returns metadata only.
func (s *Server) mountSecretRoutes(r, operatorOnly, securityOps chi.Router) {
	if s.cfg.Secrets == nil {
		return
	}
	r.Put("/secrets/{name}", s.handlePutSecret)
	r.Delete("/secrets/{name}", s.handleDeleteSecret)
	r.Get("/secrets", s.handleListSecrets)
	s.mountExplicitSecretRoutes(r, operatorOnly)
	securityOps.With(s.refuseSubjectPrincipalParam).Delete("/people/{principal}/credentials", s.handleErasePersonCredentials)
	securityOps.Get("/model-providers/credentials", s.handleCredentialInventory)
}

// mountPermissionRoutes registers the capability-grant family: which of the powers a MEMBER already has they may
// actually use. GET returns the whole grant table + enforcement map in one call.
// All four are on securityOps: this IS the org allow/denylist primitive, bounding every member's blast radius, and
// it is delegable ONLY because of the no-capability-reaches-admin invariant stated on securityOps in routes(). A
// security admin may write their own grants here; every write is audited and none widens isOperator. The
// member-safe read of a caller's OWN effective set is GET /me/capabilities, on the plain authenticated group.
// Split out of routes() because routes() sits at golangci funlen's 150-line cap (ignore-comments, blank lines
// counted), so an added statement there has to buy its space from somewhere.
func (s *Server) mountPermissionRoutes(securityOps chi.Router) {
	securityOps.Get("/permissions", s.handleGetPermissions)
	securityOps.Post("/permissions/grants", s.handleUpsertCapabilityGrant)
	securityOps.Delete("/permissions/grants/{id}", s.handleDeleteCapabilityGrant)
	securityOps.Put("/permissions/enforcement", s.handlePutCapabilityEnforcement)
	// The value is the rest of the path: an image ref carries slashes.
	securityOps.Get("/permissions/availability/{kind}/*", s.handleGetAvailability)
	securityOps.Put("/permissions/availability/{kind}/*", s.handlePutAvailability)
	// Explain (K4) reads this same table at a NAMED subject rather than the
	// caller's own: still securityOps, never wider.
	securityOps.Get("/permissions/explain", s.handleExplainCapabilities)
	securityOps.Get("/governance/egress-baseline", s.handleGetEgressBaseline)
	securityOps.Put("/governance/egress-baseline", s.handlePutEgressBaseline)
	securityOps.Get("/governance/list-sources", s.handleListListSources)
	securityOps.Put("/governance/list-sources/{name}", s.handlePutListSource)
	securityOps.Delete("/governance/list-sources/{name}", s.handleDeleteListSource)
	securityOps.Post("/governance/list-sources/{name}/credentials", s.handleStageListCredential)
	securityOps.Put("/governance/list-sources/{name}/credential", s.handleActivateListCredential)
	securityOps.Delete("/governance/list-sources/{name}/credentials/{id}", s.handleRetireListCredential)
	securityOps.Get("/governance/boundary", s.handleGetBoundary)
	securityOps.Put("/governance/boundary", s.handlePutBoundary)
	securityOps.Get("/governance/approval-counts", s.handleGetApprovalCounts)
	securityOps.Put("/governance/approval-counts", s.handlePutApprovalCounts)
	securityOps.Get("/governance/recording", s.handleGetRecording)
	securityOps.Put("/governance/recording", s.handlePutRecording)
	s.mountGovernanceRestrictionRoutes(securityOps)
	s.mountAgentRulesRoutes(securityOps) // an organisation's rules for each agent harness (agent_rules.go)
	securityOps.Get("/governance/approval-rules", s.handleListApprovalRules)
	securityOps.Post("/governance/approval-rules/dry-run", s.handleApprovalRuleDryRun)
	securityOps.Put("/governance/approval-rules/{name}", s.handlePutApprovalRule)
	securityOps.Delete("/governance/approval-rules/{name}", s.handleDeleteApprovalRule)
	securityOps.Get("/governance/credential-delivery", s.handleGetCredentialDelivery)
	securityOps.Put("/governance/credential-delivery", s.handlePutCredentialDelivery)
}

// adminRoutes registers the two admin-gated maintenance routes — one per tier,
// which is why it takes both routers (the same two-router shape
// mountAccountRoutes and mountLibraryRoutes already use).
//
// Split out of routes() rather than inlined: routes() sits exactly at golangci
// funlen's 150-line cap, so ANY addition to it fails `make lint` — a step of
// the required `build` context. A helper is the honest answer; padding the cap
// for one route is not.
func (s *Server) adminRoutes(operatorOnly chi.Router, securityOps chi.Router) {
	// securityOps: the tamper-evidence verdict over the audit hash chain is the
	// evidence the security tier's whole job rests on, and the tier's charter
	// promises them "verify the audit chain" in words. Gated at all — unlike the two
	// paginated /audit reads in routes(), which scope themselves per-principal
	// — because the verdict counts every row in the deployment, and
	// whole-fleet audit VOLUME is the same disclosure that keeps /metrics
	// gated. Operator-INVOKED by design: wardynd never verifies at boot.
	s.mountAuditChainRoutes(securityOps)
	// Fleet capacity (runs_capacity.go): configured reservations summed from the run rows.
	// securityOps because it reconstructs nothing GET /runs?view=admin does not already show
	// that tier; fleet volume stays off members. No exec and no runner call.
	securityOps.Get("/admin/runs/capacity", s.handleRunCapacity)
	// Retention (migration 0123): the policy and every partition's eligibility, and the attested drop.
	s.mountAuditRetentionRoutes(securityOps)
	// User types (migration 0071_user_types): defining a type is the same
	// security-tier duty as authoring a governance profile; deciding who IS a
	// type stays on the operatorOnly /access routes.
	s.mountUserTypeRoutes(securityOps)
	// Key domains (migration 0121): which declared domain a person's next
	// principal-key generation is wrapped under.
	s.mountKeyDomainRoutes(securityOps)
	s.mountApprovalNotifyRoutes(securityOps)
	s.mountPostQuantumRoutes(securityOps) // pq_posture.go: where each link's key exchange stands
	// Sandbox sweep. SUPER, because it drives the RUNNER (Status then StopSandbox) across every run in the deployment,
	// plus the credential revoke cascade for each: host reach over the whole fleet from one call, and the host is an
	// axis securityOps never reaches. The per-run kill is bounded to a run the caller names and audits per run; this
	// audits one row for the batch. Foreign-run termination is NOT the argument: the security tier has that axis
	// deliberately (ownsRunOrAdmin is isSecurityOperator, helpers.go; TestSecurityAdminCanStopAForeignRun), and the
	// sweep never touches a live run: SweepTerminalSandboxes skips every non-terminal row and reaps only the sandbox
	// of a run that has ALREADY ended (TestSweepTerminalSandboxes_TearsDownOrphanedLiveSandbox). Not wired at boot
	// (sweepOrphanedSandboxes covers that, see reconcile.go) and not a ticker; see handleSweepSandboxes.
	operatorOnly.Post("/admin/sandboxes/sweep", s.handleSweepSandboxes)
	s.mountDriveAndRunAdminRoutes(operatorOnly)
}

// mountInternalRoutes is the internal sidecar surface: every route here is
// authenticated by a run token (internalAuth), and the run is the token's.
func (s *Server) mountInternalRoutes(r chi.Router) {
	r.Use(stampRaiseArrival, s.mcpSandboxAuth, s.internalAuth)
	r.Post("/internal/decisions", s.handlePostDecision)
	// A must-record send's reservation, from the run's proxy before it sends (internal_egress_reserve.go). Not a
	// terminal-grace door: a run that is over reserves nothing.
	r.Post("/internal/egress/reserve", s.handleEgressReserve)
	r.Post("/internal/otlp/v1/traces", s.handleInternalOTLPTraces)
	// The proxy's "bytes moved" presence signal (#572), run from the token.
	r.Post("/internal/activity", s.handleInternalActivity)
	r.Post("/internal/proxy/loaded", s.handleInternalProxyLoaded)
	// A run proxy's first-seen MCP tool digests, from the run's token (internal_mcp_tool_digests.go).
	r.Post("/internal/mcp/tool-digests", s.handleInternalMCPToolDigests)
	// The in-guest kernel sensor's events and silence notices, from the run's own proxy (guest_sensor.go).
	r.Post("/internal/guest-sensor", s.handleGuestSensorEvents)
	r.Post("/internal/guest-sensor/silence", s.handleGuestSensorSilence)
	r.Post("/internal/approvals", s.handleInternalRequestApproval)
	r.Get("/internal/approvals/{id}", s.handleInternalGetApproval)
	// wardyn-toolgate's give-up (#811) and a keyed MCP call's send record (approvals_mcp_call_send.go).
	s.mountInternalApprovalSettleRoutes(r)
	r.Post("/internal/credentials/mint", s.handleInternalMint)
	// The run's own inputs, fetched by its proxy and staged by the server before the task starts (run_inputs_internal.go).
	r.Get("/internal/run-inputs/{runID}", s.handleInternalRunInputs)
	r.Get("/internal/run-inputs/{runID}/{inputID}", s.handleInternalRunInput)
	// A run starts a child run under itself (run_children.go); the token names the parent.
	r.Post("/internal/runs/children", s.handleInternalStartChildRun)
	// It reads and kills only its own children (run_children_internal.go).
	r.Get("/internal/runs/children/{id}", s.handleInternalGetChildRun)
	r.Post("/internal/runs/children/{id}/kill", s.handleInternalKillChildRun)
	// The run proxy's sign-in lane asks whether a credential is the run's
	// open sign-in's (run_desktop_signin.go).
	r.Post("/internal/desktop-signin/check", s.handleInternalDesktopSigninCheck)
	// via_org egress (design 0.9 §7.3): a local run's request for a via_org
	// destination, served by the organisation; via_org.go.
	s.mountViaOrgRoute(r)
	// The assistant's run reads its person's turns and posts its events (assistant_internal.go).
	s.mountAssistantInternalRoutes(r)

	// Token renew: POST /api/v1/internal/token/renew
	// The per-run proxy re-issues its own (short-TTL) run token before it
	// lapses, authenticated by the CURRENT token. Without this producer a
	// run outliving the 1h TTL loses every /internal/* call. NOT forwarded
	// by any brokered local route — the sandbox cannot reach it.
	r.Post("/internal/token/renew", s.handleInternalTokenRenew)

	// Injection resolve: returns the formatted secret value for an
	// api_key grant. SECURITY: this path must NEVER be forwarded by a
	// wardyn-proxy brokered local route — the proxy calls it directly
	// at startup; the sandbox has no network path to it (the brokered
	// routes forward only mint/approvals/recordings, by construction).
	if s.cfg.Secrets != nil {
		r.Get("/internal/injection/{grantID}", s.handleInternalInjection)
	}

	// Recording upload: PUT /api/v1/internal/recordings/{runID}
	// wardyn-rec POSTs the finished cast from inside the agent container.
	// Registered with no store too, so a relayed upload reaches internalAuth
	// and the relay binding and is answered recording_off (saveRecording),
	// never refused by the relay's route filter as an unknown route.
	r.Put("/internal/recordings/{runID}", s.handleUploadRecording)
	r.Put("/internal/recordings/{runID}/parts/{part}", s.handleUploadRecordingPart)

	// Scan-result upload: PUT /api/v1/internal/scan-results/{runID}
	// wardyn-scan PUTs the workspace ScanFacts from inside a governed scan
	// run (via the proxy's brokered scan-result route, which injects the
	// run token). Cross-run uploads are rejected (token run id must match
	// the path run id).
	r.Put("/internal/scan-results/{runID}", s.handleUploadScanResult)

	// SSO-token upload: PUT /api/v1/internal/sso-token/{runID}
	// wardyn-aws-sso PUTs the captured AWS SSO token cache from inside the
	// aws-sso container-login run (via the proxy's brokered sso-token
	// route, which injects the run token). Same cross-run guard as scan;
	// the run-kind check is harnessLoginTask + awsSSOAgent instead of a
	// governed workspace run.
	if s.cfg.Secrets != nil {
		r.Put("/internal/sso-token/{runID}", s.handleUploadSSOToken)
	}
}
