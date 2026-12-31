/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Workspace providers copy canon (0.7.2) — the frozen canonical-strings tables
// from docs/design/workspace-providers-prompt.md §7.2-§7.5 + §7.7, transcribed
// verbatim. The /providers screen (Git tab, Storage tab, the card, the funnel
// step, the Agents tab), the workspace-row "not an enabled provider" state, and
// the run-detail "Effective policy" widget all read these instead of retyping
// the copy, so the shipped wording can't drift from the reviewed mock.
//
// Pure TS — no React, no fetch, no DOM. Same discipline as user-drives-copy.ts
// and governance-copy.ts: the components that consume this add NO copy of
// their own.
//
// workspace-providers-copy.test.ts PARSES §7.2-§7.5 + §7.7 back out of the
// prompt doc and compares all 94 keys below against them (§7.6 is STAGING —
// field-report strings owned by other lanes — and is excluded, the way this
// doc's own header says: `/^### 7\.[2-57]\b/`), so a swapped hyphen, a dropped
// ellipsis or a new doc row fails a gate instead of shipping.
//
// Backtick-mono rule (§7 header note): a backticked substring inside a frozen
// string (a URL, a wire value, a secret or env name, a field) is PLAIN TEXT
// here — the mono span is a DISPLAY concern the consuming component applies,
// uniformly at every recurrence, never baked into the string.
//
// §7.1's REUSED canon (S.GIT_FOOTER, CAPABILITY.*, LANE_META.*, PERM.*,
// DRIVES.*, GOV.*, MEMBER_GETTING_STARTED.*, ...) is imported by the consuming
// screens directly from its own home — never re-exported here, and never
// re-frozen (§5 #1, #10): this module carries no HONESTY key and no second
// wording of where a credential goes.
//
// DELIBERATELY ABSENT — §7.1's second table (server-composed admin-facing
// refusals and run-time details: PROVIDERS_400.*, ADMIT.OPERATOR/LANE_DROPPED/
// LEGACY_HOST, DRIVES.DISABLED/CEILING, the two claim-refusal replacements,
// the agent_providers 400s, the injection rule's 403, the brokered:llm
// details). Those are rendered from the wire, verbatim, one Go constants block
// per lane — a second copy here would be a claim rather than canon (§5 #3,
// #10). PROVIDER_MEMBER below is the one place that shape is inverted: its
// three strings are server-composed too, but §7 froze them as canon keys (the
// DRIVE_MEMBER precedent in user-drives-copy.ts), so they are transcribed here
// as the wording the Go side must emit.

import { absoluteTime } from "./format";
import { UNSAVED_GUARD } from "../components/wardyn/copy/shell";
// The model-access POLICY export moved to lib/model-access.ts (0.7.6) —
// re-exported here so every existing import site is untouched. They had to
// leave: this module carries the whole AGENTS copy table, and the shell's eager
// graph now reads that policy, which put 16 kB of copy into the entry chunk
// (bundle-split.test.ts). Copy lives here; the rule lives there.
export { MODEL_ACCESS_ACTIONABLE } from "./model-access";

// §7.2-§7.5 — PROVIDERS, the admin screen

export const PROVIDERS = {
  // ---- §7.2 the screen header + the Git tab ----
  // TITLE is one string for four places — the screen heading, the Settings
  // card's title, the funnel step's summary card, and the tier row — the way
  // DRIVES.TITLE serves its four.
  TITLE: "Workspace providers",
  LEAD: "Where work can come from, and how big it can get. Enable a git provider to bound which repositories a run may clone; set the storage ceilings every run and every drive is held to.",
  GIT_TITLE: "Git providers",
  GIT_LEAD:
    "With no provider rows, any host with a stored credential can be cloned. Add a row to bound a host to the addresses you list; a row turned off refuses its host.",
  STORAGE_TAB: "Storage",
  KIND_GITHUB: "GitHub",
  KIND_AZURE_DEVOPS: "Azure DevOps",
  FIELD_ENABLED: "Enabled",
  ROW_ABSENT_HINT: "Not configured. Its host follows the legacy list, if listed there — every address on it, no bound.",
  ROW_DISABLED_HINT: "Off: this host is refused. Turn it on to admit the addresses below again.",
  // The off row's neutral chip. Its own key rather than ROW_DISABLED_HINT
  // sliced at its colon (the AGENT_ROW_DISABLED_CHIP precedent) — a reworded
  // hint must not silently reword a chip.
  ROW_DISABLED_CHIP: "Off",
  ADD_ROW_CTA: "Add provider",
  // Two keys, not one sentence split at its question mark: Radix's
  // AlertDialog renders a title and a description, and slicing one frozen
  // string on "? " reflows a canon edit into the wrong slot (or dumps the
  // whole sentence into the title).
  REMOVE_CONFIRM_TITLE: (kind: string) => `Remove the ${kind} row?`,
  REMOVE_CONFIRM_BODY:
    "Its host goes back to the legacy list — admitted if listed there, with no address bound. Stored credentials stay.",
  FIELD_BASE_URLS: "Allowed addresses",
  BASE_URLS_HINT: "One per line, over HTTPS. A repository is admitted when its URL starts with one of these.",
  // The sentence must not claim "at least one path segment": display.tsx
  // deliberately does NOT require one on a self-hosted host (a bare
  // `https://git.corp.example` GHES-style host is valid) — only the two
  // well-known hosts constrain the path, and only dev.azure.com REQUIRES one.
  BASE_URL_INVALID:
    "Must be an https:// URL with a host; an organisation path where the host is shared (github.com/<org>, dev.azure.com/<org>) — no port, no credentials, no trailing wildcard.",
  // The ZERO-address arm of the same pre-attempt mirror: the server refuses a
  // row with no base URLs outright (validateWorkspaceProviders' own "name at
  // least one address"), so an emptied field is invalid rather than a saveable
  // no-op — BASE_URL_INVALID's sentence diagnoses a typed LINE and reads wrong
  // for none.
  BASE_URLS_REQUIRED: "Name at least one address. A row with none admits nothing and is refused at save.",
  FIELD_LANES: "Permitted lanes",
  LANES_HINT: "Which credential a run may use for this provider. Turning one off does not delete its stored secret.",
  // #381: Azure DevOps DOES publish a token-lifecycle API (it's the PAT lane's
  // path there) — the stale claim was that no comparable API exists at all.
  // What's actually true today: Wardyn hasn't built a repo-scoped App-style
  // broker against it, so say that without promising a lane that isn't built.
  LANE_APP_UNAVAILABLE: "Not available: the App broker mints repository-scoped tokens for github.com only — Wardyn doesn't broker Azure DevOps's own token API this way (yet). Use the PAT lane there.",
  LANE_SSH_UNAVAILABLE:
    "Not available: SSH over port 443 is offered for github.com and dev.azure.com only — a self-hosted host clones over HTTPS.",
  // #380 F5: the CONSOLE half of the SSH path-scoping ceiling — an SSH clone
  // URL carries no org path, so it admits the whole host regardless of what
  // this row's addresses declare (internal/api/workspace_providers.go's
  // sshLaneExceedsPathScope, the same server rule that refuses this at save).
  // Shown as the checkbox's OWN disabled-reason (never a raw server 400)
  // whenever the row's SSH-capable addresses all carry a path — which, for
  // Azure DevOps, is EVERY legal row: its org segment is mandatory, so this
  // lane is never selectable there. Leaving lanes at their default still
  // clones over SSH host-wide, with the runtime warning unaffected.
  LANE_SSH_PATH_SCOPED:
    "Not available: this row's addresses carry an organisation path, and SSH has none to bound — it would admit the whole host. Leave lanes at their default, or drop the path.",
  // The credential lanes are keyed by the host of the row's FIRST address. With
  // no parseable address there is no host, so there is no secret name to store
  // under: every lane renders disabled with this reason rather than defaulting
  // the host — the default wrote an Azure DevOps PAT into git-pat-github-com.
  LANES_NEED_ADDRESS: "Add an allowed address first — a credential is stored under its host.",
  LEGACY_OPEN_TITLE: "No git provider rows",
  LEGACY_OPEN_BODY: "Runs clone whatever host has a credential stored, as they do today. Add a provider to bound that to addresses you name.",
  LEGACY_OPEN_OTHER_HOSTS: "A GitLab or Bitbucket token has no provider row yet — store and rotate it on the Secrets page.",
  // #460 (Q460): reworded from #217's provider-specific sentence to the one
  // banner shape every 412 conflict now shares (saved-elsewhere-banner.tsx).
  SAVED_ELSEWHERE_TITLE: "Someone else saved this first",
  SAVED_ELSEWHERE_BODY:
    "Your copy is out of date, so saving it would overwrite their change. Copy your edits somewhere safe, then reload and redo them.",
  SAVED_TOAST: "Providers saved.",
  // Inline pluralisation — the PERM.ENFORCE_ON_BODY shape, not a second
  // helper (§5 #9). Stays on the page as an amber note until the next save,
  // in addition to the transient toast.
  SAVED_NARROWED: (n: number) =>
    n === 1
      ? `${n} onboarded source is now outside every enabled provider — runs can't clone it until an admin widens the addresses or turns its host on.`
      : `${n} onboarded sources are now outside every enabled provider — runs can't clone them until an admin widens the addresses or turns their host on.`,
  SAVE_CTA: "Save providers",
  SAVE_ERROR: "Couldn't save these providers.",
  // SAVE_REFUSED_TITLE heads every 400 the tab can meet, over the server's
  // text (§7.1's second table, unparsed); SAVE_ERROR is the unreachable-server
  // arm, not a refusal.
  SAVE_REFUSED_TITLE: "These providers can't be saved as written",
  // Replaces the Add-workspace dialog's hint that named the retired
  // GitHostCard.
  ADD_WORKSPACE_REPO_HINT: "Cloned into the sandbox when a run starts. Private repos use the credential stored under Settings → Providers for their host.",

  // ---- §7.3 the Storage tab ----
  EPHEMERAL_TITLE: "Ephemeral scratch",
  EPHEMERAL_LEAD: "The writable layer a run gets when it mounts no drive. It is wiped when the sandbox exits.",
  FIELD_DEFAULT_DISK: "Default size (MiB)",
  // F4-F8 (Appendix A V8, reclassified Low copy): numberField (storage-tab.tsx)
  // renders 0 as blank — the control is correct (0 IS "unbounded" on the wire,
  // runs_dispatch_ceiling.go), but "0 leaves..." named a value the field can't
  // display. "Leave blank" is what the operator can actually do.
  DEFAULT_DISK_HINT:
    "Fills a run that asks for no size. Leave blank for such a run to run unbounded — the maximum below binds requests, not silence.",
  FIELD_MAX_DISK: "Maximum size (MiB)",
  MAX_DISK_HINT: "A run asking for more is clamped to this, not refused. Leave blank for no ceiling.",
  // Renders under all three disk fields (the two here and the profile
  // editor's MaxEphemeralDiskMiB row) whenever the enforcement word is not
  // `filesystem` — read from /setup/status's runner block, the AUTHORING
  // daemon's driver, never a laptop's (§6.2).
  DOCKER_UNCAPPED_WARN:
    "This host's storage driver cannot enforce a size. A number filled or clamped from here runs uncapped, with a warning on the run; a size a policy or a profile writes still fails the run at create on this host.",
  DRIVE_CEILING_TITLE: "Drive ceiling",
  FIELD_DRIVES_ENABLED: "User drives",
  DRIVES_ENABLED_HINT:
    "Off means this deployment offers no drives: nothing is mounted and every drive write is refused. Existing drives and allocations are kept.",
  // DRIVES_OFF_BANNER MOVED to DRIVES.DRIVES_OFF_BANNER
  // (user-drives-copy.ts) — the banner it describes renders on /drives, and
  // that module already owns every other string that screen renders.
  FIELD_MAX_DRIVE: "Largest drive (MiB)",
  MAX_DRIVE_HINT:
    "An allocation or override above this is refused at write and clamped at resolve. Leave blank for no ceiling.",
  // Renders once, as the plain note under FIELD_MAX_DRIVE. The drives
  // HONESTY sentence (DRIVES.HONESTY) stays on /drives, unchanged.
  CEILING: "A ceiling bounds what an admin may allocate. It does not bound what the volume will hold.",

  // ---- §7.4 write refusals and states (console-rendered half) ----
  FETCH_FAILED_TITLE: "Couldn't load workspace providers",
  FETCH_FAILED_BODY:
    "Something went wrong reaching the server. The providers already saved still bound every run — this page just can't show them right now.",
  // Renders on the workspace row and as the New Run Workspace <Select>'s
  // reason line, from the server's per-source `admitted` flag (U3's wire).
  CARD_NOT_ADMITTED: "Not an enabled git provider — runs can't clone this until an admin enables its host.",
  // REHOME_TITLE MOVED to DRIVES.REHOME_TITLE (user-drives-copy.ts) — the
  // re-home confirm dialog it heads lives on /drives, not this screen.

  // ---- §7.5 the card, the step, and the entry points ----
  CARD_LEAD: "Which git hosts a run may clone, and the storage ceilings it works inside.",
  CARD_EMPTY: "No providers enabled",
  CARD_PROVIDERS: (n: number) => `${n} git provider${n === 1 ? "" : "s"}`,
  CARD_AGENTS: (n: number) => `${n} agent${n === 1 ? "" : "s"}`,
  CARD_SUMMARY: (providers: string, agents: string) => `${providers} · ${agents}`,
  CARD_OPEN: "Manage providers",
  STEP_LABEL: "Providers",
  STEP_HEADING: "What runs can be built from",
  STEP_BADGE_READY: (n: number) => `Ready · ${n} provider${n === 1 ? "" : "s"}`,
  STEP_BADGE_READY_AGENTS: (n: number) => `Ready · ${n} agent${n === 1 ? "" : "s"}`,
} as const;

// §7.4 (member table) — PROVIDER_MEMBER

// Server-composed member doors (the DRIVE_MEMBER precedent in
// user-drives-copy.ts): keyed in the module AND byte-checked against the Go
// literal in workspace-providers-copy.test.ts. A member meets these on the
// launch path; the console renders them verbatim under its own heading. NEVER
// names a base URL, a host list, or another person (§5 #2).
export const PROVIDER_MEMBER = {
  ADMIT_MEMBER: "This repository's host is not an enabled git provider — ask an admin",
  AGENT_NOT_ENABLED: (id: string) => `agent: "${id}" is not an enabled agent on this deployment — ask an admin`,
  LLM_MECHANISM_DEAD: (mechanism: string, ts: string) =>
    `This run's model access is configured as ${mechanism}, and that credential expired at ${ts} and could not be renewed — sign in again under Settings → Model provider. Wardyn does not substitute a different model provider.`,
} as const;

// §7.7 — AGENTS

// The Agents tab (C-UI, W4), the member's Getting Started "Model access" chip,
// the New Run agent picker, and the run-detail "Effective policy" widget. Kept
// here (not a separate module) because §7 froze it in the SAME prompt doc as
// PROVIDERS, over the SAME two-column table shape `parseFrozenTables` clones —
// a second file would be a second parser for one doc. `AGENTS_TITLE` /
// `AGENTS_LEAD` / `AGENT_ROW_DISABLED_HINT` are prefixed so no
// key collides with PROVIDERS across the one cross-namespace lookup the test
// uses; the row's own Enabled switch reuses `PROVIDERS.FIELD_ENABLED`.
export const AGENTS = {
  AGENTS_TITLE: "Agents",
  AGENTS_LEAD:
    "Which coding agents this Wardyn offers, and the model provider each one uses by default. Every credential is each person's own.",
  AGENT_ROW_DISABLED_HINT: "Off: runs naming this agent are refused, and it shows as unavailable in New run.",
  // Sign-ins in a desktop (#2972, board R11-2972-DesktopSignIns).
  FIELD_DESKTOP_SIGN_INS: "Sign-ins in a desktop",
  DESKTOP_SIGN_INS_ALLOWED: "Allowed",
  DESKTOP_SIGN_INS_NOT_ALLOWED: "Not allowed",
  DESKTOP_SIGN_INS_HINT:
    "Allowed: a sign-in made in a desktop is kept in that machine's memory until it shuts down, and the agent can use it. Not allowed: a desktop running this agent keeps no sign-ins.",
  MECHANISM_NONE: "None — the image brings its own",
  MECHANISM_BEDROCK_BEARER: "Bearer key",
  MECHANISM_BEDROCK_SSO: "SSO sign-in",
  FIELD_SSO_START_URL: "AWS access portal start URL",
  // Replaces the login pane's start-URL FIELD when the sign-in runs under a
  // per_user row: the server signs in against the row's stored sso_start_url and
  // IGNORES a typed one, so the field was a control with no effect.
  SSO_START_URL_MANAGED: "Your admin set this organization's access portal. Your sign-in uses it — there is nothing to enter here.",
  ADMIN_OWN_CHIP_NOTE: "This is your own sign-in — the same one a member makes. Under a shared credential it is the one everyone uses.",
  // The picker item's sub-line for a disabled row (the plan's fragment,
  // sentence-cased per CONSOLE-RULES §10).
  UNAVAILABLE: "Not enabled by your admin",
  MODEL_ACCESS_LIVE: "Model access · Your AWS sign-in",
  MODEL_ACCESS_EXPIRING: "Model access · Expiring",
  MODEL_ACCESS_EXPIRING_ACTION: (ts: string) => `Sign in again before ${ts}`,
  MODEL_ACCESS_EXPIRED: "Model access · Signed out",
  MODEL_ACCESS_NOT_CONFIGURED: "Model access · Not signed in",
  MODEL_ACCESS_SHARED_EXPIRED: "Model access · Your admin's credential expired",
  MODEL_ACCESS_SHARED_EXPIRED_ACTION: "Your admin's model credential expired — ask them to reconnect it",
  // #158: the admin-token principal's own answer ("this caller is a
  // mechanism, not a person") — neutral tone, no action, since there is
  // nothing for a mechanism to sign in as.
  MODEL_ACCESS_NOT_APPLICABLE: "Model access · Not applicable",
  SIGN_IN_AWS: "Sign in to AWS",
  // Renders under the JSON policy field only when a parse succeeds and
  // min_confinement_class names no class; precedence is unchanged.
  FLOOR_UNPARSEABLE: (value: string) => `"${value}" isn't a barrier class, so this policy sets no floor — the barrier above is what launches.`,
  EFFECTIVE_TITLE: "Effective policy",
  EFFECTIVE_LEAD: "What launch narrowed, one line each. Your policy is what you wrote; this is what ran.",
  // The "nothing was narrowed" arm, read by BOTH the run-detail widget and the
  // New Run rail's preflight block — one key so the two can't drift into two
  // spellings of the same sentence.
  EFFECTIVE_NONE: "No adjustments.",
  // The 201's advisory `warnings[]`. #125: launch always navigates straight to
  // the run, in the same tick, so this title no longer lives in the New Run
  // rail — it is REUSED verbatim on the run page's own advisory block
  // (RUN_DETAIL in wardyn/copy/run-cockpit.ts), one string so the two can't
  // spell "launched with a warning" two different ways.
  LAUNCH_WARNING_TITLE: "Run launched with a warning",
  // The off row's neutral chip. Its own key rather than AGENT_ROW_DISABLED_HINT
  // sliced at its colon — a reworded hint must not silently reword a chip.
  AGENT_ROW_DISABLED_CHIP: "Off",
  // The row's default model provider (packet MP-C, G1–G3). DEFAULT_OPTION
  // shows the name once when it equals the kind label (packet MP-A, QA-5).
  FIELD_DEFAULT_PROVIDER: "Default model provider",
  NO_PROVIDER: (harness: string) => `No model provider is set up for ${harness} — add one under Model providers.`,
  ONLY_PROVIDER: (name: string, harness: string) => `${name} — the only provider ${harness} can use.`,
  DEFAULT_OPTION: (name: string, kind: string) => (name === kind ? name : `${name} · ${kind}`),
  DEFAULT_HINT: "What a new run uses unless the person chooses another.",
} as const;

// The server's action line as the READER's clock renders it — the one place the
// console re-composes a server sentence, and only this one.
//
// `expiring`'s action carries an RFC3339 UTC stamp ("Sign in again before
// 2026-09-19T14:03:22Z", internal/api/modelaccess.go), which a person in
// another timezone misreads — and since 0.7.6 that state rides a banner on
// every screen for its whole 24-hour window. The template re-composed here is
// the SAME frozen §7.7 string the server formats, so only the instant changes.
// Every other state, and an `expiring` from a daemon too old to send
// `deadline`, renders verbatim.
//
// It lives HERE, beside the template, rather than in lib/model-access.ts: this
// module carries the whole AGENTS table, and lib/model-access.ts is imported by
// the shell's eager graph — one reference to AGENTS from there put 16 kB of copy
// into the entry chunk (bundle-split.test.ts). Its two callers are both lazy
// screens.
export function modelAccessActionLine(
  access: { state?: string; action?: string; deadline?: string } | undefined | null,
): string {
  if (!access?.action) return "";
  if (access.state === "expiring" && access.deadline) {
    return AGENTS.MODEL_ACCESS_EXPIRING_ACTION(absoluteTime(access.deadline));
  }
  return access.action;
}


// AGENTS_EXTRA — shipped copy, frozen by #206, not part of the byte-parity
// §7.7 table above — workspace-providers-copy.test.ts's byte-check parses
// only PROVIDERS/PROVIDER_MEMBER/AGENTS out of the doc, so a NEW export
// beside it (never inside it) is what keeps that gate meaningful. These rows
// started as a draft in docs/design/workspace-providers-prompt.md, the same
// doc §7.2-§7.5/§7.7 above were transcribed from.
export const AGENTS_EXTRA = {
  // The roster pin labels, reused by the provider editor's Bedrock SSO fields.
  FIELD_SSO_ACCOUNT_ID: "Pinned AWS account id",
  FIELD_SSO_ROLE_NAME: "Pinned IAM role name",
} as const;

// PROVIDERS_EXTRA — shipped copy, frozen by #206, not part of the
// byte-parity §7.2 table — kept in a separate export for the same reason
// AGENTS_EXTRA is (the byte-check parses only PROVIDERS/PROVIDER_MEMBER/
// AGENTS out of the doc).
export const PROVIDERS_EXTRA = {
  // F4-F3 (Appendix A V8, corrected verdict): the keep-draft-mounted 412
  // banner's SECOND control — discards the admin's own unsaved edits and
  // reloads the server's version. NO "Save over theirs" arm: a security
  // document is never last-writer-wins from this banner. #217: now a ghost
  // button, not the banner's only exit — Copy my changes sits before it.
  DISCARD_AND_RELOAD: "Discard mine and reload",
  // The same banner on a screen that has already reloaded the saved version by the time it shows
  // (Runner credentials): nothing is left to reload, so it says what the screen now holds.
  SAVED_ELSEWHERE_RELOADED_BODY:
    "Your copy is out of date, so saving it would overwrite their change. The screen now shows what they saved. Copy your edits somewhere safe, then make them again.",
  DISCARD_RELOADED: "Dismiss",
  // #460 (Q460-3): the 412 banner's FIRST control — reversed from #217's
  // "changed fields only" rule. It now copies the WHOLE document as the
  // editor holds it (saved-elsewhere-banner.tsx), so nothing typed is left
  // out of what "Copy my changes" saves.
  CONFLICT_COPY: "Copy my changes",
  CONFLICT_COPIED_TOAST: "Changes copied",
  // #217/#460: beside Save whenever the draft differs from what loaded — the
  // same fact the unsaved-navigation guard (lib/use-unsaved-guard.tsx) is
  // armed on, and the same text every dirty chip on this screen shows
  // (reused from wardyn/copy/shell.ts's UNSAVED_GUARD.DIRTY_CHIP, its home —
  // see that constant's own comment for why).
  UNSAVED_MARKER: UNSAVED_GUARD.DIRTY_CHIP,
  // F6-F6: PUT /site-config's dangling_secret_refs, surfaced in the
  // Corporate-network save toast — an ADDITIONAL warning beside whatever
  // success toast the saving step already shows, never a replacement for it.
  // Disconnect on a stored git credential asks first: the value is write-only, so it cannot be shown again.
  DISCONNECT_CREDENTIAL_BODY:
    "The stored value is deleted from Wardyn and can't be shown again. Runs that clone with it stop working until you connect a new one. This cannot be undone.",
  SAVED_DANGLING_REFS: (refs: string[]) =>
    `Saved, but ${refs.length === 1 ? "this secret isn't" : "these secrets aren't"} stored: ${refs.join(", ")}.`,
} as const;

// MEMBER_DRIVES — the two Storage controls for people creating their own drives
// (site config storage.user_drive.member_create), plus the size each one gets
// on Kubernetes. Not in the frozen §7 doc
// tables, so a separate export beside them, as PROVIDERS_EXTRA is.
export const MEMBER_DRIVES = {
  FIELD_ENABLED: "Let people create their own drives",
  FIELD_MAX: "Drives per person",
  FIELD_SIZE: "Size of each drive",
  SIZE_HINT: "Each person's drive gets this much space.",
} as const;

// ADO_ENTRA_EDITOR / ADO_GROUP_COPY / ADO_CAP_COPY — the Azure DevOps row's
// Entra section (entra-editor.tsx), transcribed from the approved G1 mock's
// strings table. Not in the frozen §7 doc tables, so separate exports, the
// way PROVIDERS_EXTRA is. The mock's "See Part 2." (a pointer inside the review
// packet itself) is left off PER_RUN_POINTER.
export const ADO_ENTRA_EDITOR = {
  SECTION_TITLE: "Azure DevOps sign-in (Entra)",
  SECTION_LEAD:
    "Each person signs in as themselves; Wardyn keeps each person's sign-in in its secret store. One organisation per deployment — a second Entra row is refused.",
  FIELD_TENANT: "Tenant ID",
  FIELD_TENANT_HINT: "The Entra directory this organisation signs in against.",
  FIELD_CLIENT: "Client ID",
  FIELD_CLIENT_HINT: "The app registration’s application (client) ID.",
  REST_TOGGLE: "Allow REST API calls",
  REST_TOGGLE_HINT:
    "Off restricts every run on this row to git only — clone and push. On allows the capabilities below through the same proxy gate.",
  // A token Wardyn creates can stay in a self-hosted runner's keystore for the run (row.entra.runner_resident),
  // and a second switch (runner_resident_sandbox) has no effect in this version: no run reads it, the server refuses
  // to turn it on, and it shows only where it was stored on. Off by default.
  RUNNER_TOGGLE: "Allow tokens to be held on a person's own runner",
  RUNNER_TOGGLE_HINT:
    "Off by default. Lets the runner's proxy hold a token Wardyn mints for a run, in its memory only, where the delivery policy also allows it. Saved and audited.",
  SANDBOX_TOGGLE: "Also put the token in the sandbox (no effect in this version)",
  SANDBOX_TOGGLE_HINT: "It has no effect in this version: the sandbox holds only a placeholder either way. Needs the switch above.",
  // A token Wardyn mints can also stay in wardynd for the run while the runner's proxy sends the traffic through the
  // server (row.entra.runner_via_org). It applies to minted tokens only. Off by default.
  VIA_ORG_TOGGLE: "Allow on runners via the server",
  VIA_ORG_TOGGLE_HINT:
    "Off by default. The runner sends the run's Azure DevOps traffic to Wardyn, which adds the token; the runner never holds it. Also needs “Keep in the organisation” for Azure DevOps tokens Wardyn mints, under Governance → Runner credentials.",
  CEILING_TITLE: "What runs may ever do",
  CEILING_LEAD:
    "The ceiling. Unchecking one here removes it everywhere — from the default profile below, from a member's own saved policy, and from what a person can ever approve mid-run.",
  CEILING_LEAD_ADO:
    "Each row is one Azure DevOps permission; the grey line under it is Azure DevOps' own name for it — the scope Wardyn asks Entra for, then the permission as Project settings shows it. People are asked to consent only to the scopes of the rows on this ceiling.",
  DEFAULT_TITLE: "What a run gets by default",
  DEFAULT_LEAD:
    "The profile every run on this row starts with, before any saved policy narrows it. Bound to the ceiling above — a capability off the ceiling can't be a default, so its box is disabled here, not just unchecked. Read-and-contribute is the obvious default; nothing High risk ever defaults on.",
  DEFAULT_EMPTY_HINT: "Nothing checked means Read code and View projects & teams.",
  HIGH_RISK_WARN:
    "Rows marked High risk can affect repositories, people or runs beyond this one. Grant them deliberately, not as part of a default.",
  HIGH_RISK_BADGE: "High risk",
  DEFAULT_OFF_CEILING_TIP: "Off the ceiling — check it above first",
  DEFAULT_HIGH_RISK_TIP: "On the ceiling, but never defaulted — grant per run instead",
  PER_RUN_POINTER_LEAD: "Policies → Azure DevOps access.",
  PER_RUN_POINTER: "A member's own saved policy can narrow this further, per run — never past the ceiling above.",
  READ_ONLY_NOTE: "You can see this configuration but not change it. Ask an administrator with access to Workspace providers.",
  ERROR_TITLE: "These providers can't be saved as written.",
  ERROR_DEFAULT_OFF_CEILING: (name: string) =>
    `“${name}” is a default but isn't on the ceiling — uncheck it as a default, or put it back on the ceiling.`,
} as const;

// The seven groups of lib/ado-capabilities.ts — Azure DevOps' own services —
// as the approved per-area mock names them. The ceiling draws `name` and
// `lead`; the default section and the member's editor draw `name` alone.
export const ADO_GROUP_COPY: Record<string, { name: string; lead: string }> = {
  repos: { name: "Repos", lead: "Code, branches and pull requests." },
  boards: { name: "Boards", lead: "Work items, queries and boards." },
  wiki: { name: "Wiki", lead: "Project and code wikis." },
  pipelines: { name: "Pipelines", lead: "Builds, releases, service connections and the library." },
  artifacts: { name: "Artifacts", lead: "Feeds and packages." },
  test_plans: { name: "Test Plans", lead: "Test plans, runs and results." },
  organization: { name: "Organization", lead: "Projects, people, and reporting across every area." },
};

// Every grantable capability's name, consequence line and grey Azure DevOps
// line (the scope Wardyn asks Entra for, then the permission as Azure DevOps'
// Project settings shows it), verbatim from the approved mock's strings table.
// The keys mirror adoscope's grantable set; workspace-providers-copy.test.ts
// reads internal/adoscope/capability.go and fails when the two diverge.
export const ADO_CAP_COPY: Record<string, { name: string; consequence: string; ado: string }> = {
  code_read: {
    name: "Read code",
    consequence: "Clone, fetch and browse repositories, commits, branches, pull requests and branch policies; search code.",
    ado: "ADO: vso.code — Git repositories: Read",
  },
  code_write: {
    name: "Push to the run's own branch",
    consequence: "Push commits and move branches — nothing outside this run's own branch unless its policy allows any branch.",
    ado: "ADO: vso.code_write — Contribute, Create branch",
  },
  pr: {
    name: "Contribute to pull requests",
    consequence: "Open, update, comment on, vote on and complete pull requests — without bypassing a branch policy.",
    ado: "ADO: vso.code_write — Contribute to pull requests",
  },
  pr_create: {
    name: "Open & update pull requests",
    consequence: "Open, update, comment on, label and abandon pull requests. No vote, no completion.",
    ado: "ADO: vso.code_write — Contribute to pull requests",
  },
  pr_vote: {
    name: "Vote on pull requests",
    consequence:
      "Approve, reject or reset a vote, add or remove reviewers, post statuses and resolve comment threads. Each can count toward a branch policy's required reviewers.",
    ado: "ADO: vso.code_write — Contribute to pull requests",
  },
  pr_complete: {
    name: "Complete pull requests",
    consequence: "Complete a pull request or set it to complete automatically, without bypassing a branch policy.",
    ado: "ADO: vso.code_write — Contribute to pull requests",
  },
  policy_admin: {
    name: "Edit branch policies",
    consequence:
      "Create, change or delete branch policies (required reviewers, build validation) — affects every future push and pull request, not just this run's.",
    ado: "ADO: vso.code_write — Edit policies",
  },
  policy_bypass: {
    name: "Bypass policies when completing pull requests",
    consequence: "Complete a pull request without its required reviewers or checks.",
    ado: "ADO: vso.code_write — Bypass policies when completing pull requests",
  },
  repo_admin: {
    name: "Create, rename and delete repositories",
    consequence: "Create, rename, import into or delete a repository — other people's work included.",
    ado: "ADO: vso.code_manage — Create repository, Rename repository, Delete repository",
  },
  work_read: {
    name: "View work items",
    consequence: "Read work items, queries, boards, backlogs, areas and iterations; run queries and search work items.",
    ado: "ADO: vso.work — View work items in this node",
  },
  work_write: {
    name: "Edit work items",
    consequence: "Create and update work items — their fields, comments, links and attachments — and saved queries.",
    ado: "ADO: vso.work_write — Edit work items in this node",
  },
  work_admin: {
    name: "Delete work items & manage work tracking",
    consequence:
      "Delete, restore or permanently destroy work items, and change area and iteration paths, fields and tags for everyone.",
    ado: "ADO: vso.work_write — Delete and restore work items, Permanently delete work items, Delete this node, Delete field from organization",
  },
  wiki_read: {
    name: "Read wikis",
    consequence: "Read wiki pages, their history and attachments; search wikis.",
    ado: "ADO: vso.wiki — Read (on the wiki's repository)",
  },
  wiki_write: {
    name: "Edit wikis",
    consequence: "Create, edit and delete wiki pages.",
    ado: "ADO: vso.wiki_write — Contribute (on the wiki's repository)",
  },
  build_read: {
    name: "View builds & pipelines",
    consequence: "Read pipelines, runs, builds, logs and artifacts.",
    ado: "ADO: vso.build — View builds, View build pipeline",
  },
  build_execute: {
    name: "Queue builds",
    consequence:
      "Queue a pipeline run, cancel it, or update a build's properties — the pipeline itself runs as its own identity.",
    ado: "ADO: vso.build_execute — Queue builds, Stop builds, Update build information",
  },
  build_admin: {
    name: "Edit build pipelines",
    consequence: "Create, change or delete a pipeline definition — what every future run executes.",
    ado: "ADO: vso.build_execute — Edit build pipeline, Delete build pipeline",
  },
  release_read: {
    name: "View releases",
    consequence: "Read classic release pipelines, releases and their stages.",
    ado: "ADO: vso.release — View releases, View release pipeline",
  },
  release_execute: {
    name: "Create releases & deploy",
    consequence: "Create a release, deploy it to a stage, or delete a release.",
    ado: "ADO: vso.release_execute — Create releases, Manage deployments, Delete releases",
  },
  release_admin: {
    name: "Edit release pipelines",
    consequence:
      "Create, change or delete a release pipeline, and answer release approvals — what every future release deploys.",
    ado: "ADO: vso.release_manage — Edit release pipeline, Delete release pipeline, Manage release approvers",
  },
  serviceendpoint_read: {
    name: "View service connections",
    consequence: "Read service connection names, types and settings.",
    ado: "ADO: vso.serviceendpoint — Service connections: Reader",
  },
  serviceendpoint_admin: {
    name: "Manage service connections",
    consequence: "Create or change a service connection, including the cloud credential it holds.",
    ado: "ADO: vso.serviceendpoint_manage — Service connections: Administrator",
  },
  library_read: {
    name: "View variable groups & secure files",
    consequence: "Read variable groups and secure-file details.",
    ado: "ADO: vso.variablegroups_read, vso.securefiles_read — Library: Reader",
  },
  packaging_read: {
    name: "Read feeds & packages",
    consequence: "List feeds, and download or restore packages.",
    ado: "ADO: vso.packaging — Feed Reader",
  },
  packaging_write: {
    name: "Publish packages",
    consequence: "Publish, promote, deprecate or unlist a package version.",
    ado: "ADO: vso.packaging_write — Feed Publisher (Contributor)",
  },
  packaging_manage: {
    name: "Delete packages & manage feeds",
    consequence: "Delete or unpublish package versions, and create, change or delete feeds, views and their permissions.",
    ado: "ADO: vso.packaging_manage — Feed Owner",
  },
  test_read: {
    name: "View test plans & results",
    consequence: "Read test plans, suites, cases, runs and results.",
    ado: "ADO: vso.test — View test runs",
  },
  project_read: {
    name: "View projects & teams",
    consequence: "Read projects, teams and your own profile.",
    ado: "ADO: vso.project, vso.profile — View project-level information",
  },
  identity_read: {
    name: "Read users & groups",
    consequence: "Read the organisation's users, groups, memberships and licences, and directory identities.",
    ado: "ADO: vso.graph, vso.identity, vso.memberentitlementmanagement — Identity: Read",
  },
  project_admin: {
    name: "Manage projects & teams",
    consequence: "Create, rename, change or delete a project or a team.",
    ado: "ADO: vso.project_manage — Create new projects, Rename team project, Delete team project",
  },
  security_admin: {
    name: "Manage permissions & identities",
    consequence: "Change who can do what across the whole organisation — permissions, groups, directory identities.",
    ado: "ADO: vso.security_manage, vso.graph_manage, vso.identity_manage — Manage permissions",
  },
};
