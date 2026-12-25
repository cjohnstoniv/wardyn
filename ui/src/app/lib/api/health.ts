/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Health/liveness, session (logout/whoami), and the operator-wide site config.
// The small "server & session" surface the shell always needs.
import { SERVER_OWNED_SITE_CONFIG_KEYS, type LocalMcpUsage, type SiteConfig } from "../types";
import type { DriveBackend, StorageEnforcement } from "./drives";
import { HttpError, LAUNCH_DEADLINE_MS, WFETCH_TIMEOUT_MS, asJson, getToken, wfetch } from "./core";
import { appURL } from "../base-path";

// GET /me's `user_drive` (0.7, migration 0054) — what this caller would mount
// if they asked for it on their next run, or null when they would mount
// nothing. Mirrors internal/api/user_drives.go's meUserDrive 1:1, omitempty
// included: an absent size_mib is "no allocation shown" (the copy module's
// _NOSIZE twins), an absent paused is false.
//
// It carries NO DOOR FIELD, deliberately: the door is a property of the
// caller's PROFILE, not of the allocation, and rides beside it as
// Me.user_drive_denied_by_unit. Folding them would make the two states the
// member surfaces exist to tell apart — "denied AND unallocated" vs "simply
// unallocated" — inexpressible.
export interface MeUserDrive {
  name: string;
  // The registry's own two unions (api/drives.ts), not a second spelling of
  // them: /me answers with the very backend and enforcement the /drives screen
  // registered, so a fifth backend added there must not typecheck here until
  // this surface has been thought about.
  backend: DriveBackend;
  /** Omitted (or 0) means no allocation is shown, never "zero bytes". */
  size_mib?: number;
  writable: boolean;
  enforcement: StorageEnforcement;
  home_name?: string;
  /** Allocated, then disabled by an admin. Omitted when false. */
  paused?: boolean;
  /** A share, which can be reached from more than one place (#113). */
  placement_eligible?: boolean;
  /** Where it mounts from, printed as it is (M10): "Organisation runners", and the bound runner when you own it. */
  mounts_from?: string;
}

// GET /me — see whoami() below for where each field comes from. One
// declaration, not two identical inline literals: a field added to the
// promise type and forgotten in the response cast is a field the console
// silently cannot read.
export interface Me {
  principal: string;
  method: string;
  operator: boolean;
  security_operator: boolean;
  role: "admin" | "security_admin" | "user";
  // The user type (0.8) this sign-in was given, with its display name and
  // description. null for the admin token, local mode and API tokens, which
  // carry none. description is omitted when the type has none (omitempty).
  user_type?: { id: string; name: string; description?: string } | null;
  email: string;
  // The IdP's display-name claim — "" outside SSO or when the IdP sent none,
  // absent on a pre-0.7.1 daemon. Display only: the header reads name, then
  // email, then principal; `principal` stays the ownership key.
  name?: string;
  // ISO timestamp the SSO session dies at, with no refresh —
  // present only for method:"sso". Absent for local/token auth, which has no
  // session to expire.
  session_expires_at?: string;
  // M3 — presentational label of this member's WARDYN_USER_WORKSPACE_ROOTS
  // /_MAP constraint (e.g. "/home/agent-projects"). null/absent when no root
  // applies (member-role-desktop.md §DECISIONS O1). Never a value to trust —
  // AddWorkspaceDialog shows it as a hint; ValidateUserMountSource enforces.
  member_local_dir_root?: string | null;
  // The caller's own user drive, null-means-no-allocation — see MeUserDrive.
  // Absent on a pre-0.7 daemon, which reads the same as "none".
  user_drive?: MeUserDrive | null;
  // THE DOOR: the governance profile's NAME when its DenyUserDrive limit
  // refuses this caller a drive, "" when it does not. Always present on a 0.7
  // daemon (never omitted), so an absent key is an older server rather than an
  // open door. Non-empty is the whole bit — and it renders even when
  // user_drive is null, the state where "ask an admin for an allocation" is
  // the wrong advice.
  user_drive_denied_by_unit?: string;
  // The user view (0.7.4; renamed in 0.8 from member_mode/"view as member" —
  // docs/OPERATIONS.md's "Renamed in 0.8" appendix): this session is an ADMIN
  // who asked to be treated as a user. Every tier field above is already
  // clamped — role reads "user", operator and security_operator read false —
  // so nothing gates on this; it exists so the shell can say which state you
  // are in and keep the way OUT on screen. Absent on a pre-0.8 daemon, which
  // reads the same as "off".
  user_view?: boolean;
  // WHICH posture of that view (0.7.5): the no-credential preview — "view as a
  // new user (not signed in)" — in which the server answers this caller's own
  // per-user model credential as absent. It implies user_view, so nothing
  // reads it to decide whether the view is on; the banner reads it to say which
  // ceilings apply. Absent on a pre-0.8 daemon, which reads the same as "the
  // plain view" — and the plain view is exactly what such a daemon is in.
  user_view_no_credential?: boolean;
  // Whether the person INSIDE the user view is stamped a super admin (admin,
  // not security_admin) — internal/api/me.go's user_view_super_admin (#1335).
  // Every tier field above is clamped in the view, so this is the one bit that
  // says whether /admin/setup would open for them; it gates only the "Set up a
  // barrier" link. Present only inside the view for an admin or security_admin;
  // absent (reads false) for everyone else and on an older daemon.
  user_view_super_admin?: boolean;
  // Whether the preview is worth offering here (0.7.5): true only where the
  // org's model-access agent row gives each person their OWN AWS sign-in. Under
  // a `shared` row the posture hides nothing, so its banner would claim a state
  // this deployment contradicts — the entry is not rendered at all, and the
  // server refuses to grant the posture as well. Absent on a pre-0.8 daemon,
  // which reads the same as "do not offer it".
  user_preview_available?: boolean;
  // The user type whose deletion turned this session's user view off, until
  // the next switch (0.8, internal/api/me.go's meUserViewDropped) — the
  // console says why it is back in the Admin view. null otherwise, including
  // on a pre-0.8 daemon.
  user_view_dropped?: { user_type: string; user_type_name?: string; reason: "deleted" } | null;
  // The type id the switch's dropdown preselects BEFORE the view is entered
  // (0.8, UT-7a/#912) — the same resolution the server applies when POST
  // /me/view names none: the admin's remembered choice, else their own
  // stamped type, else the built-in one. "" (or absent, on a pre-0.8 daemon)
  // means there is nothing to preselect — already in the view (user_type
  // above answers that case) or no admin identity to remember a choice for.
  user_view_preselect_type?: string;
  // The org's user types (id + name only), present ONLY when this caller's
  // STAMPED role -- never the clamped one -- is admin or security_admin (0.8,
  // #912 H2). This is what lets the type picker work from INSIDE the user
  // view too, where the effective role reads user and GET /user-types
  // (securityOps) would refuse it; the console reads this instead of calling
  // that route at all whenever it might be inside the view. null for anyone
  // else, including a real member, and absent on a pre-0.8 daemon.
  user_view_types?: { id: string; name: string }[] | null;
  // WHY /me COULD NOT ANSWER for this caller's drive, or "" when it could.
  // Always present on a 0.7 daemon, so an absent key is an older server rather
  // than "nothing is wrong".
  //
  // It exists because `user_drive: null` means "you have no allocation", which
  // is ADVICE — and three server states the LAUNCH path refuses with 403, 422
  // and 500 used to wear that same answer. A closed set, matching the server's
  // own vocabulary beside writeDriveError: "groups_snapshot_stale" (sign in
  // again), "unmountable" (an allocation exists and an admin must fix its
  // directory name), "drive_subject_unsupported" (no directory name is derived
  // from this sign-in name; an admin sets a home override), "unavailable" (the
  // allocation could not be read), and
  // "governance_unavailable" (the ceiling could not be read, so whether the
  // door is open is unknown — the allocation is withheld with it), and
  // "user_type_unknown" (the caller's user type was deleted after sign-in).
  //
  // Non-empty means the drive affordance must NOT be offered: the server has
  // not said the mount would work. Rendering the remedy in its place is a copy
  // change and is not wired yet — the card falls back to offering nothing,
  // which is what it already did for all four states.
  user_drive_unavailable?: string;
  // Who to ask for a change to the policy that bounds this caller
  // (internal/api/me.go's governance_contact, internal/policyref.Ref): the leaf
  // profile's published contact, or {source: "deployment"} when the deployment
  // binds them. null for an operator and whenever the ceiling could not be
  // resolved; absent on a pre-0.8.6 daemon.
  governance_contact?: PolicyRef | null;
  // The units this caller administers by a unit-admin grant (internal/api/governance_scope_read.go):
  // always present, [] for none; absent on a pre-0.10.0 daemon.
  unit_admin_of?: { unit_id: string; unit_name: string }[];
  // A service identity's reach (internal/api/me_service_reach.go): the routes
  // its token may call and what it may already launch with. Present only for a
  // service identity's token; a person's /me never carries it.
  service?: ServiceReach;
}

export interface ServiceReach {
  name: string;
  sponsor: string;
  token_expires_at?: string;
  routes: string[];
  presets: ServiceReachPreset[];
  workspaces: ServiceReachWorkspace[];
  prewrapped_prefix?: string;
}

export interface ServiceReachPreset {
  name: string;
  version: number;
}

export interface ServiceReachWorkspace {
  id: string;
  name: string;
}

// internal/policyref.Ref — the member-safe reference a refusal, /me and a run
// carry: which policy bound the person and how to ask for a change.
export interface PolicyRef {
  source: string;
  name?: string;
  owner?: string;
  email?: string;
  request_url?: string;
  request_text?: string;
  // On a refusal: the kind of layer that refused ("deployment", "unit", "personal" or "wall_preset").
  layer?: string;
  // The person changed the policy for this run, inside their ceiling.
  overridden?: boolean;
  // On a refusal: the knob it is about is locked by the layer that set it (absent until locks exist).
  locked?: boolean;
}

// Result of a real throwaway-sandbox probe (test-proxy / test-redirect) —
// never a cached or inferred verdict (T.TEST_STANDING). "bypass" is the
// redirect-only case where the mirror answered but the public endpoint is
// STILL reachable from a sandbox (T.TEST_BYPASS); "no_runner" means there's
// nothing on this host to launch the probe with (T.TEST_NORUNNER), including
// an older server with no test endpoint at all. "not_run" means a runner IS
// configured, but the throwaway sandbox that would have carried the probe
// never got to running it (e.g. an image pull failure, or a confinement
// class this host can't enforce) — nothing was learned about the network
// either way, so it must never render as blocked (T.GATE_HEAD_NOT_RUN).
// "timed_out" means the sandbox started and ran but the run never reported
// completion within the budget — the detail names the sandbox's state at the
// deadline; a runner/recording-upload fact, never a network verdict.
export interface ProxyTestResult {
  state: "reached" | "blocked" | "bypass" | "no_runner" | "not_run" | "timed_out";
  detail: string;
  elapsed_ms?: number;
  /** Which path the proxy probe actually traversed. test-proxy only; absent
   *  from redirect probes and older servers. */
  via?: "proxy" | "direct";
  /** state=blocked's captive-portal flavor: something ANSWERED, but not with
   *  the endpoint's published payload (T.TEST_INTERCEPTED's case). Same
   *  verdict as blocked, rendered apart — it sends the operator to a
   *  different person than a refused connection does. */
  intercepted?: boolean;
  /** state=reached only: the probe passed, but this run's session recording
   *  never reached the control plane — runs will complete, but recordings
   *  will be lost. Absent on a clean pass; never changes the gate (reached
   *  still unlocks Next either way). */
  warning?: string;
  /** The probe hit a caller-named URL with no known payload to verify — a
   *  reached here is the deliberately WEAKER "request completed" claim
   *  (T.CUSTOM_CAVEAT), never the builtin targets' "payloads matched". */
  custom?: boolean;
}

// PUT /api/v1/site-config's response (F6-F6, Appendix A V8): the persisted
// document plus the write's four advisory signals (site_config.go's
// siteConfigPutResponse) — none of which round-trip through GET, and none of
// which were read anywhere until this fix. `sourcesNoLongerAdmitted` mirrors
// the wire's POINTER: null means this body named no workspace_providers block
// at all (nothing to report), never the same as 0 (named one, narrowed
// nothing).
export interface SiteConfigSaveResult {
  siteConfig: SiteConfig;
  /** The saved document's ETag, for the next If-Match. */
  etag: string | null;
  danglingSecretRefs: string[];
  onboardingCompletedAtIgnored: boolean;
  appliesFrom: string;
  sourcesNoLongerAdmitted: number | null;
}

export const health = {
  // GET /api/v1/site-config — the operator-wide baseline (upstream proxy secret
  // ref / per-ecosystem artifact-registry overrides / default SCM hosts). An
  // operator who has never configured one gets the zero value ({}), not a 404 —
  // the backend treats "unconfigured" as a valid, common state; the 404 check
  // here is just defensive for an older/mid-rollout backend.
  async getSiteConfig(): Promise<SiteConfig> {
    const res = await wfetch("/site-config", { method: "GET" });
    if (res.status === 404) return {};
    return asJson<SiteConfig>(res);
  },

  // GET /api/v1/site-config/local-mcp-usage — admin only. What turning Local MCP
  // servers off would refuse, for the confirm that Save opens first.
  async getLocalMcpUsage(): Promise<LocalMcpUsage> {
    return asJson<LocalMcpUsage>(await wfetch("/site-config/local-mcp-usage", { method: "GET" }));
  },

  // The same read plus its ETag, for an editor that sends it back as If-Match
  // (#484's People-step help card) so a stale save is refused 412 rather than
  // spreading an old document over someone else's newer one.
  async getSiteConfigSnapshot(): Promise<{ siteConfig: SiteConfig; etag: string | null }> {
    const res = await wfetch("/site-config", { method: "GET" });
    const siteConfig = await asJson<SiteConfig>(res);
    return { siteConfig, etag: res.headers.get("ETag") };
  },

  // PUT /api/v1/site-config — REPLACES the whole document; callers must GET
  // first and spread onto the current value to avoid clobbering fields they
  // don't intend to change. Admin-gated server-side: a non-admin human gets a
  // 403, which surfaces here as an HttpError (via asJson) like any other write.
  //
  // HIGH fix: every writer in this codebase gets its starting `cfg` from a
  // GET (see SiteConfig.integrations' doc comment) and spreads onto it, so a
  // stored integration would otherwise ride along into the PUT body and hit
  // the server's hard 400 ("integrations are managed through their own
  // endpoints, not PUT /site-config") on every save. Strip it here, once, so
  // no caller has to remember to.
  //
  // `integrations` must not be stripped by NAME alone — a second server-owned
  // field added to the same document (onboarding_completed_at) would repeat
  // the same bug and 400 every Corporate-network save once onboarding had
  // completed. The strip is driven by SERVER_OWNED_SITE_CONFIG_KEYS
  // (lib/types/site.ts), the one list a third such field gets added to.
  //
  // `etag` (optional) is sent as If-Match; absent keeps last-writer-wins, the
  // behaviour every older caller relies on.
  async putSiteConfig(cfg: SiteConfig, etag?: string | null): Promise<SiteConfigSaveResult> {
    const body: Record<string, unknown> = { ...cfg };
    for (const k of SERVER_OWNED_SITE_CONFIG_KEYS) delete body[k];
    const res = await wfetch("/site-config", {
      method: "PUT", asPerson: true,
      ...(etag ? { headers: { "If-Match": etag } } : {}),
      body: JSON.stringify(body),
    });
    const parsed = await asJson<
      SiteConfig & {
        dangling_secret_refs?: string[];
        onboarding_completed_at_ignored?: boolean;
        applies_from?: string;
        sources_no_longer_admitted?: number | null;
      }
    >(res);
    // F6-F6 (Appendix A V8): siteConfigPutResponse's four advisory signals
    // must reach the caller — discarding them and returning void would tell
    // an admin naming a missing secret ref that their save landed cleanly.
    const { dangling_secret_refs, onboarding_completed_at_ignored, applies_from, sources_no_longer_admitted, ...siteConfig } =
      parsed;
    return {
      siteConfig,
      etag: res.headers.get("ETag"),
      danglingSecretRefs: dangling_secret_refs ?? [],
      onboardingCompletedAtIgnored: onboarding_completed_at_ignored ?? false,
      appliesFrom: applies_from ?? "",
      // A POINTER on the wire: null/absent when this body named no
      // workspace_providers block at all (nothing to report) — never
      // coalesced to 0, which would claim "narrowed nothing" for a save that
      // said nothing about providers.
      sourcesNoLongerAdmitted: sources_no_longer_admitted ?? null,
    };
  },

  // POST /api/v1/site-config/test-proxy — launches a throwaway confined probe
  // through wardyn-proxy chained to the configured upstream and reports what
  // actually happened (T.TEST_PROXY_HINT); never a cached/inferred verdict. A
  // 404 means this server build predates the endpoint — that must read as
  // "can't test here" (no_runner), never a fake pass.
  //
  // url is the deliberate escape for a host with no public internet — an
  // internal-only or air-gapped deployment points the probe at something it
  // CAN reach instead of failing the default multi-target check forever. Omit
  // it (the ordinary case) to run the default check; a rejected custom URL
  // comes back as a 400 (asJson throws), surfaced by the caller like any other
  // write failure — never papered over.
  async testProxy(url?: string): Promise<ProxyTestResult> {
    // The probe brings a sandbox up and the server holds the request for up to 90s, so it rides
    // the launch floor: the 60s default would abort it into a "control plane unreachable" error
    // in place of the honest timed_out verdict.
    const res = await wfetch(
      "/site-config/test-proxy",
      { method: "POST", ...(url ? { body: JSON.stringify({ url }) } : {}) },
      LAUNCH_DEADLINE_MS,
    );
    if (res.status === 404) {
      return { state: "no_runner", detail: "This server build has no test-proxy endpoint." };
    }
    return asJson<ProxyTestResult>(res);
  },

  // POST /api/v1/site-config/test-redirect — the same real probe, for one
  // egress redirect. A redirect has no server-side id, so it's identified by
  // its from/to pair (what the row already holds client-side).
  async testRedirect(from: string, to: string): Promise<ProxyTestResult> {
    const res = await wfetch("/site-config/test-redirect", { method: "POST", body: JSON.stringify({ from, to }) }, LAUNCH_DEADLINE_MS);
    try {
      return await asJson<ProxyTestResult>(res);
    } catch (e) {
      // The route's own 404 names a reason (the redirect is no longer saved); one without is a server that has no route.
      if (!(e instanceof HttpError) || e.status !== 404 || e.reason) throw e;
      return { state: "no_runner", detail: "This server build has no test-redirect endpoint." };
    }
  },

  // GET /healthz — liveness + trust boundary (unauthenticated; surfaced in the
  // shell so the real trust domain / identity provider are always visible).
  // ebpf_groundtruth is the kernel ground-truth stream's honest health
  // (healthz.go ebpfGroundtruthStatus): unavailable = no sensor heartbeat on record
  // (or unreadable), degraded = stale heartbeat, idle = beating with no kernel events, none
  // new in 15 minutes or none known yet, healthy = fresh beats AND new kernel events. Absent on an older daemon.
  async health(): Promise<{
    // "ok" iff the daemon actually answered — what is returned below on a
    // network error or a non-2xx has none, which is how the shell's heartbeat
    // (App.tsx) reads "control plane unreachable".
    status?: string;
    // The status of an answer that was not a readable 2xx body; absent on a real body and on no answer ({}),
    // so a caller can tell a failed answer from none without asking again.
    failedStatus?: number;
    trust_domain?: string;
    identity_provider?: string;
    runner?: string;
    // 0.7.3 F6 removed the shell's only consumer (App.tsx's confinement/
    // barrier chip) along with `ConfinementClass`. Kept here as the wire
    // mirror — same treatment as `network_policy` below.
    confinement_classes?: string[];
    ebpf_groundtruth?: { state?: string; reason?: string };
    // k8sNetpolVerdict's enum (internal/api/setup.go) — present on
    // Kubernetes only (absent on Docker, and on an older daemon). "refused" and
    // "not_proven" follow a failed re-check of the canary; both refuse new
    // sandboxes. The posture band (confinement-posture.ts) reads it, and
    // /setup/status's k8s_egress_containment check spells it out.
    network_policy?: "enforced" | "unenforced" | "acknowledged" | "refused" | "not_proven";
    // The time of the canary check that produced network_policy (RFC 3339,
    // UTC). Absent on an older daemon or runner.
    network_policy_checked_at?: string;
    // "runner" when network_policy is a connected Kubernetes runner's verdict, worse
    // than the daemon's own cluster's; absent when it is the daemon's own.
    network_policy_source?: "runner";
    // OIDC is configured, so GET /auth/login exists — the sign-in screen only
    // offers the SSO link when the server says the flow is actually mounted.
    sso?: boolean;
    // The OIDC issuer's brand when it is one the sign-in button words
    // specially: "microsoft" for Entra ID, "" for any other IdP or no OIDC.
    // Absent on an older daemon, which must read the same as "".
    sso_provider?: string;
    // token_login (#378/#379): whether the sign-in screen should offer the
    // admin-token form at all — a token is actually configured, and neither
    // sso_only nor member mode is set (internal/api/healthz.go's
    // handleHealthz). Absent on an older daemon, which must read the same as
    // `true` — the form is today's only path there and dropping it would be
    // the wrong default, not a safer one.
    token_login?: boolean;
    // sso_only mirrors WARDYN_SSO_ONLY (cmd/wardynd's validateSSOOnlyPosture):
    // true only when OIDC is configured and every other way in is refused at
    // boot. #457 dropped the sign-in screen's only client-side reader of this
    // field (a role-source caveat, removed entirely); kept as the wire
    // mirror — token_login already folds it into whether the token form
    // shows. Absent on an older daemon, which must read the same as `false`.
    sso_only?: boolean;
    // CLI sign-in (internal/types CLISignInHealthz): whether wardyn login can sign in here, whether it can
    // without a browser, and the origin device proofs are checked against. Wire mirror only; absent on an
    // older daemon.
    cli_sign_in?: boolean;
    cli_paste_sign_in?: boolean;
    cli_sign_in_origin?: string;
    // SSH gateway discovery (run-detail's "Connect via SSH" pane): absent /
    // undefined on a deployment with the gateway off (WARDYN_SSH_LISTEN
    // unset) or an older daemon — both must read as "no pane", never a
    // false-enabled guess. advertise_addr / host_key_fingerprint are both
    // non-secret (see docs/SSH.md) — the fingerprint is public by design.
    // proxy_command is the operator's advisory ssh ProxyCommand
    // (WARDYN_SSH_PROXY_COMMAND, for an estate that only lets 443 in); absent
    // when unset. The daemon never runs it, and the console shows it only
    // after applying the daemon's own boot rules (lib/ssh-proxy-command.ts).
    ssh?: { enabled?: boolean; advertise_addr?: string; host_key_fingerprint?: string; proxy_command?: string };
    // UI-sandbox gateway discovery (run-detail's "UI apps" lane): absent when
    // the gateway is off (WARDYN_UI_SANDBOX_LISTEN unset) or an older daemon —
    // both read as "no lane", never a false-enabled guess. enter_url_template
    // is the GET form (kept for compatibility); enter_post_url is the same
    // endpoint with no query string, for the POST hand-off (#1220) — the
    // console reads it to build an auto-submitted form so the single-use
    // ticket never lands in a URL. Neither composes the UI origin itself, only
    // substitutes {run}/{app}/{ticket} (internal/api/uigateway.go's
    // uiSandboxHealthz).
    ui_sandbox?: {
      enabled?: boolean;
      enter_url_template?: string;
      enter_post_url?: string;
      // bind_url: the console's pre-enter fetch that ties the ticket to this
      // browser (#1241); the gateway refuses an enter without it.
      bind_url?: string;
      host_mode?: boolean;
      // inbound_url_template: where an API client calls an inbound app, with {run} and {app} to fill in.
      inbound_url_template?: string;
    };
    // Per-pluggable-seam selection (server.go's ComponentInfo), keyed by seam
    // name ("recording", "identity", ...). recording.selected ===
    // "none" is the honest signal that THIS deployment's recording store
    // never came up (stock Helm install: persistence off) — distinct from
    // "no run has produced one yet". Absent on an older daemon, and for a
    // caller who is not signed in (internal/api/healthz.go healthzSignedIn).
    components?: Record<string, { selected?: string; available?: string[]; source?: string }>;
    // The daemon's own build (internal/api/healthz.go's deliberate anonymous
    // disclosure — a support issue or CLI/server skew after a rolling upgrade
    // has to be answerable pre-auth). Wire mirror only; not read client-side
    // yet. Absent on an older daemon.
    version?: string;
    // #484 — the admin-written help the sign-in screen shows under the four
    // refusals a person cannot clear alone. Public by design; the server drops
    // a stored value that no longer passes its check. Absent when unset, and
    // on an older daemon.
    sign_in_help_text?: string;
    sign_in_help_url?: string;
    // WARDYN_DEMO_VIDEO_BASE_URL (internal/api/healthz.go), already validated
    // at boot: the operator-run mirror the Getting Started demo episodes
    // stream from on an air-gapped deployment, where github.com is
    // unreachable. "" (the default, unset) or absent (an older daemon) both
    // mean "no mirror" — lib/demo-videos.ts's episodeUrl falls back to its
    // own hardcoded GitHub base either way.
    demo_video_base_url?: string;
    // WARDYN_CLI_ARTIFACT_BASE (internal/api/healthz.go on lane ATT-INSTALL, not on
    // main yet): the operator's internal mirror of the release assets, already
    // validated at boot (https, no userinfo/query/fragment). Absent while unset and
    // on an older daemon. The card's Get the CLI lines fetch from it when present.
    cli_artifact_base?: string;
  }> {
    let res: Response;
    try {
      // /healthz is un-prefixed (not under /api/v1), so it is the ONE call
      // that cannot go through wfetch — and therefore the one that has to
      // repeat its deadline. Without it a hung /healthz alone strands the
      // shell: useMeta only sets resolved:true once health() SETTLES, and
      // every route is gated behind that (app-shell.tsx:128-158, App.tsx's
      // roleResolved). The catch below already turns a failure into {}, which
      // is exactly how the shell reads "control plane unreachable".
      // Signed in, the body also carries components: the session cookie rides
      // on credentials:"include", and the admin token, when one is set, here.
      const token = getToken();
      res = await fetch(appURL("/healthz"), {
        credentials: "include",
        headers: token ? { Authorization: `Bearer ${token}` } : undefined,
        signal: AbortSignal.timeout(WFETCH_TIMEOUT_MS),
      });
    } catch {
      return {};
    }
    if (!res.ok) return { failedStatus: res.status };
    try {
      return (await res.json()) as Record<string, unknown>;
    } catch (e) {
      // Only a body that does not parse is an answer; a body read that broke off or ran out of time is none.
      return e instanceof SyntaxError ? { failedStatus: res.status } : {};
    }
  },

  // GET /readyz — READINESS, which is a different question from the liveness
  // /healthz answers, and R4/F066 is what it cost to read only the first one.
  //
  // handleHealthz emits `"status": "ok"` as a LITERAL (internal/api/healthz.go)
  // — it never touches the store, deliberately: liveness must not restart a pod
  // because Postgres failed over. So with wardynd up and the store down,
  // /healthz says "ok", the console's unreachable banner stays down, and every
  // polled screen keeps rendering last-good data behind its own silent
  // `.catch` — a live-looking cockpit frozen at the moment the store died,
  // which is the EXACT state App.tsx's own comment says the banner exists to
  // prevent ("without this reads exactly like a healthy quiet fleet").
  //
  // /readyz is the endpoint that already asks: it Pings the store under a 3s
  // timeout and answers 503 {"status":"error","postgres":"unreachable"}
  // (internal/api/security_headers.go:124-136). Anonymous, like /healthz
  // (routes.go:38), so the gate can read it too.
  //
  // Same {}-on-no-answer contract as health() above: a 503, a non-JSON body and
  // a dead network all resolve to an object with no `status`, so a missing
  // status:"ok" IS the not-ready verdict and no caller has to catch.
  async readyz(): Promise<{ status?: string; postgres?: string }> {
    try {
      // handleReadyz bounds its own store Ping, so the daemon itself
      // won't hang — the real risk is the TRANSPORT (an LB/ingress accepting
      // the connection with no ready backend behind it, which has no
      // Read/WriteTimeout to save it). Without a signal here, `unreachable`
      // would freeze at its LAST known value forever instead of degrading.
      // The signal alone suffices: readyz's own catch below already turns an
      // aborted fetch into {}, which is exactly the not-ready verdict.
      const res = await fetch(appURL("/readyz"), { credentials: "include", signal: AbortSignal.timeout(WFETCH_TIMEOUT_MS) });
      if (!res.ok) return {};
      return (await res.json()) as { status?: string; postgres?: string };
    } catch {
      return {};
    }
  },

  // POST /api/v1/auth/logout — terminate the server-side OIDC session.
  //
  // HIGH fix (sign-out): clearing the local admin token is not enough — the
  // OIDC session cookie is HttpOnly and lives on the server, so without this
  // call the very next auth probe (which sends the cookie) silently re-signs the
  // operator back in. We MUST tell the server to clear the session. The cookie
  // is sent via credentials:"include". Best-effort: a failed logout (server
  // error / network down) still resolves so the client can fall back to the
  // sign-in gate; we never want a hung spinner blocking sign-out.
  // R4-F107: answers whether the SERVER confirmed the sign-out. Still never
  // rejects — the caller drops the local token either way, and a hung sign-out
  // is worse than an unconfirmed one — but the caller now has something to say.
  async logout(): Promise<boolean> {
    // R4-F107: a console.error is not "surfaced". Nobody has DevTools open
    // while signing out, so a failed logout would leave the HttpOnly OIDC
    // session alive and the next reload would silently re-enter the console —
    // invisible, and on a shared machine that is the whole point of the
    // button. The log line stays (it names the status); the BOOLEAN is what
    // App.tsx turns into words.
    try {
      const res = await wfetch("/auth/logout", { method: "POST", endsSession: true });
      if (!res.ok) {
        console.error(`logout: server returned HTTP ${res.status}; session may still be active`);
        return false;
      }
      return true;
    } catch (err) {
      console.error("logout: request failed; session may still be active", err);
      return false;
    }
  },

  // POST /api/v1/me/view — turn the user view on or off for THIS session
  // (0.7.4 as "view as member"/POST /me/member-mode; renamed in 0.8 —
  // docs/OPERATIONS.md's "Renamed in 0.8" appendix, a clean break with no
  // alias). The server re-signs the session cookie, so the caller must
  // reload the whole console afterwards rather than re-rendering: every screen's
  // cached admin-shaped data was fetched under the other role.
  //
  // Throws on a non-2xx (asJson), unlike logout above: a failed toggle must not
  // be followed by a reload that lands the admin back where they started with no
  // explanation. The caller shows the error.
  //
  // The wire body is `{"view":"user"|"admin"}`, never the 0.7 boolean
  // `enabled` — `enabled` here is this function's own JS-side parameter, kept
  // for every existing caller's signature.
  //
  // noCredential (0.7.5) asks for the "view as a new user (not signed in)"
  // posture. The key is sent ONLY when it is true, and that is a
  // rolling-upgrade decision rather than tidiness: the server decodes this body
  // strictly (DisallowUnknownFields), so a console that always sent the
  // key would 400 against an older replica and break the PLAIN toggle mid-
  // upgrade. Sent only for the new posture, the old toggle keeps working and
  // only the new one fails — visibly, on the menu item that asked for it.
  //
  // userType (#912) names the type to enter as — the picker's own choice.
  // Sent only when both enabled and non-empty, the same rolling-upgrade
  // caution as noCredential above: an older replica's userViewRequest already
  // carries the field (it shipped with the type itself), but there is no
  // reason for the plain toggle to start sending a key it never needed.
  // `person`, when given: the switch follows other requests and names the person they began under.
  async setMemberMode(enabled: boolean, noCredential = false, userType?: string, person?: string): Promise<void> {
    const body: Record<string, unknown> = { view: enabled ? "user" : "admin" };
    if (noCredential) body.no_credential = true;
    if (enabled && userType) body.user_type = userType;
    const res = await wfetch("/me/view", { method: "POST", asPerson: person, body: JSON.stringify(body) });
    await asJson<{ user_view: boolean }>(res);
  },

  // GET /api/v1/me — the authenticated principal + auth method + role.
  // `operator` comes from the SAME predicate (isOperator) that gates the 25
  // operator-only routes server-side (internal/api/http.go) — never a second,
  // driftable copy of the rule. A viewer (operator:false) reads everything but
  // is refused on writes; see wardyn/operator-context.tsx for how the console
  // uses this to disable those controls instead of letting a viewer discover
  // the tier as a raw 403. `role` (B3) is the same B1-derived tier named
  // directly — three-valued since 0.7 ("admin"/"security_admin"/"user");
  // `email` is the OIDC claim (empty outside SSO).
  //
  // `security_operator` is the SECOND predicate (isSecurityOperator): admin OR
  // security_admin, gating the security-governance surfaces (approvals, audit,
  // permissions, governance profiles). `operator` deliberately stays
  // super-admin-only — the two are NOT complementary now that role has three
  // values, so gate each control on the one that matches its route.
  // `user_drive` / `user_drive_denied_by_unit` are the 0.7 member-drive
  // pair — see MeUserDrive above for why the door is a sibling field and not
  // a property of the allocation.
  async whoami(): Promise<Me | null> {
    try {
      const res = await wfetch("/me", { method: "GET" });
      if (!res.ok) return null;
      return (await res.json()) as Me;
    } catch {
      return null;
    }
  },
};
