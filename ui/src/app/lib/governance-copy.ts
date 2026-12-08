/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Governance copy canon (0.7, governance profiles + the three-tier admin
// model) — the frozen canonical-strings tables from
// docs/design/governance-prompt.md §7.2-§7.9, transcribed verbatim. The
// /governance screen (profiles, assignments, resolved preview), the member's
// two display moments, the positioning slogan and the directory combobox read
// these instead of retyping the copy, so the shipped wording can't drift from
// the reviewed mock.
//
// Pure TS — no React, no fetch, no DOM. Same discipline as permissions-copy.ts
// (permissions.tsx:11-13) and people-access-copy.ts: the components that
// consume this add NO copy of their own.
//
// governance-copy.test.ts PARSES §7.2-§7.9's tables back out of the prompt doc
// and compares all 85 keys below against them, so a swapped hyphen, a dropped
// ellipsis or a new doc row fails a gate instead of shipping.
//
// Backtick-mono rule (§7 header note): a backticked substring inside a frozen
// string (an env var, a wire field, a literal value) is PLAIN TEXT here — the
// mono span is a DISPLAY concern the consuming component applies (the
// access-panel.tsx withMono precedent), uniformly at EVERY recurrence of that
// substring, never baked into the string. A profile NAME is never mono: it is
// a human-chosen label, and the strings below already spell the double quotes
// it is rendered inside.

import { PEOPLE } from "./people-access-copy";
import { SIGNIN_HELP_LINK_LABEL } from "./sign-in-copy";
import { GROUPS_READ_AT_SIGNIN } from "./groups-copy";
import {
  AUTONOMY_LEVEL_ORDER,
  AUTONOMY_RUBRIC_ROW_KEYS,
  type AutonomyLevel,
  type AutonomyRubric,
  type AutonomyBoundKey,
  type AutonomyRubricRowKey,
  type RunLimits,
} from "./api/governance";
import { GOVERNANCE_NAV_TITLE } from "./nav-copy";

// §7.1 — reused canon, referenced never re-frozen
//
// These already exist and are IMPORTED, not retyped. Re-exported from here so
// a governance surface has one import site and cannot accidentally grow a
// second home for a string that already has one:
//
//   PERM.COL_WHO / FIELD_WHO / COL_ADDED / SUBJECT_USER / SUBJECT_GROUP /
//   SUBJECT_ALL / HINT_USER / HINT_GROUP / HINT_ALL / REMOVE — the assignments
//     table's "Who" column, its three subject kinds, and their hints.
//   PEOPLE.CANCEL / ROLE_ADMIN / ROLE_USER / FIELD_VALUE / ADD_CTA /
//     FIELD_ROLE.
//   PREVIEW.FIELD_CLAIMS / FIELD_CLAIMS_HINT — the resolved preview takes the
//     claims a token would carry, which is exactly what the People step's
//     preview takes, so it renders those two verbatim (§7.3). Two labels for
//     one accepted shape is how they drift apart.
//   ACCESS_STATE.FETCH_FAILED_RETRY — the Retry beside GOVERNANCE's own
//     FETCH_FAILED_TITLE / _BODY (§7.5).
export { PERM } from "./permissions-copy";
export { ACCESS_STATE, PEOPLE, PREVIEW } from "./people-access-copy";

// The rest of §7.1 is reused AT ITS OWN HOME, not through here — each already
// lives beside the component that draws it, and a re-export would only add an
// import hop: MEMBER_GETTING_STARTED.* and the nav labels (wardyn/copy.ts,
// app-shell.tsx), the setup-layout heading, New Run's "Policy" section title,
// PolicyPanel's saved-policy cards and preflight hint, SafetyMeter's eyebrow +
// grades, relativeTime (lib/format.ts), CC_META labels, the launch-warning
// toast title, and runs_create_validate.go's codex-cli explicit-hold refusal.
//
// DELIBERATELY ABSENT — the strings the SERVER emits. §7.1's second table
// freezes eleven Go format strings that this module does NOT carry, because
// the console renders them FROM THE WIRE, verbatim, and a second copy here
// would be a claim rather than canon:
//   - the still-assigned delete refusal (409, handleDeleteGovernanceUnit)
//     — GOVERNANCE.DELETE_RESTRICT_BODY below is the CLIENT-SIDE PRE-FILL
//       only; it names a count, which is knowable only client-side. On the
//       race path the client believed the count was zero, so it renders the
//       shipped 409, which carries no count and must not grow one (§7.4);
//   - "invalid ceiling: " + governanceGrantWithinCeiling's five cause legs
//     (internal/api/governance_grantbound.go) — free-form prose already naming
//     the failing leg, the grant kind, the secret, the host and both TTLs.
//     GOVERNANCE.GRANT_BOUND_TITLE below is a HEADING over that message, not a
//     replacement for it; freezing CAUSE_* clauses here would have meant
//     specifying a structured cause on the wire for copy polish;
//   - governanceOmissionWarnings' five omission warnings (internal/api/
//     governance.go), returned on the write response's `Warnings []string` as
//     INDEPENDENT list items in the response's own order — which is why
//     GOVERNANCE.OMISSION_TITLE has no OMISSION_BODY twin.
//
// MEMBER below is the one place that shape is inverted: §7.7's eight strings
// are server-composed too, but §7 froze them as canon keys, so they are
// transcribed here as the wording the Go side must emit — the same
// belt-and-braces ACCESS_ERROR.EMAIL_KEY_REFUSED already uses against
// access.go's accessEmailKeyRefused const. See MEMBER's own note.

// §7.2-§7.5 — GOVERNANCE, the admin screen

export const GOVERNANCE = {
  // ---- §7.2 the profiles block ----
  // TITLE is ONE string for two places — the NAV_ITEMS label and the screen
  // heading — the way every other nav entry already works. There is no second
  // "Governance profiles" label. Lives in nav-copy.ts (see its own comment)
  // so app-shell's eager sidebar isn't the reason this whole table ships early.
  TITLE: GOVERNANCE_NAV_TITLE,
  LEAD: "Named ceilings, assigned to people and groups.",
  HOW_TITLE: "How governance works",
  HOW_BODY:
    "A profile stands alone or narrows a base. An assigned profile replaces the deployment ceiling for its subjects; anyone with no assignment keeps the deployment ceiling.",
  PROFILES_TITLE: "Profiles",
  PROFILES_LEAD:
    "A profile is one ceiling: the policy every run under it is bounded by, plus the launch modes its subjects may not use at all.",
  COL_NAME: "Name",
  COL_ASSIGNED: "Assigned to",
  COL_LIMITS: "Limits",
  // COL_GRADE's cell renders the embedded SafetyMeter's own vocabulary
  // (Safety · Safest / Guarded / Elevated / Weakest) and COL_UPDATED the
  // shipped relativeTime helper — both existing canon (§7.1), neither
  // re-frozen here.
  COL_GRADE: "Grade",
  COL_UPDATED: "Updated",
  NEW_CTA: "New profile",
  EDIT: "Edit",
  DELETE: "Delete",
  ASSIGNED_NONE: "Not assigned",
  // Inline pluralisation, the shape PERM.ENFORCE_ON_BODY already uses — not a
  // second pluralisation helper (§7.2).
  ASSIGNED_COUNT: (n: number) => `${n} subject${n === 1 ? "" : "s"}`,
  // ADDITION to §7.2 (R4/F032): the Limits cell must also account for a run
  // quota, not just the three BOOLEAN doors — otherwise a profile whose one
  // limit is a run quota reads "None" while denyUserRunQuota (internal/api/
  // runs_create_validate.go) still refuses that member's fourth run with a
  // 422. Same inline pluralisation as ASSIGNED_COUNT; the wording tracks the
  // server's own "too many runs at once".
  LIMIT_QUOTA_LABEL: (n: number) => `Max ${n} run${n === 1 ? "" : "s"} at once`,
  LIMITS_NONE: "None",
  EMPTY_TITLE: "No profiles yet",
  EMPTY_BODY: "Everyone runs under the deployment ceiling from WARDYN_DEFAULT_POLICY. Add a profile to give a group its own.",
  EDITOR_TITLE_NEW: "New profile",
  EDITOR_TITLE_EDIT: (name: string) => `Edit "${name}"`,
  FIELD_NAME: "Name",
  NAME_HINT:
    "What this profile is called on the assignments below, and in the run of anyone assigned to it. Names are unique.",
  // ---- 0.8.6 profile composition (mock packet M3, S5) ----
  FIELD_BASE: "Base",
  BASE_HINT: "A profile with a base can only narrow it. Edits to the base flow through to this profile.",
  BASE_NONE: "None — standalone",
  BASE_DEPLOYMENT: "Deployment ceiling",
  BASE_TOO_DEEP: "Can't be the base: the chain would be deeper than 3 profiles.",
  BASE_DESCENDANT: "Can't be the base: it is based on this profile.",
  OVERLAY_LEAD: "Only what you set to Narrow changes anything. The rest is inherited and follows the base.",
  OVERLAY_NARROW: "Narrow",
  OVERLAY_LIMITS_MOVED:
    "This profile's own limits and rubric were moved into the narrowing rows below, so they still apply on top of the base. Review them before saving.",
  PROFILE_FOLDED:
    "This profile's base and narrowing rows were folded into its own policy and limits, so what binds today still binds. Review them before saving.",
  OVERLAY_INHERITED: (v: string) => `Inherited: ${v}`,
  EFFECTIVE_TITLE: "Effective ceiling and limits",
  EFFECTIVE_LEAD: "What runs under this profile are bounded by: the base, narrowed here. Read-only.",
  BASE_CHIP: (name: string) => `Base · ${name}`,
  REFUSED_OVERLAY_INVALID: "This narrows past its base",
  REFUSED_CYCLE: "This would make a loop of bases",
  REFUSED_DEPTH: "This chain would be deeper than 3 profiles",
  REFUSED_UNSATISFIABLE: "A profile based on this one would be left with nothing allowed",
  REFUSED_HAS_CHILDREN: "Other profiles are based on this one",
  CEILING_TITLE: "Ceiling",
  CEILING_LEAD:
    "Every run under this profile is bounded by this spec. A member's own policy is clamped to it, and so is a saved policy they pick.",
  CEILING_MOUNTS_LOCKED: "Only a super admin can see or change a mount's host path. You can keep or remove the mount.",
  LIMITS_TITLE: "Limits",
  LIMITS_LEAD:
    "Some of what a run can do routes around the ceiling entirely. Deny it here instead.",
  LIMIT_EXEC_LABEL: "Deny exec runs",
  LIMIT_EXEC_HINT: "task_mode=exec runs a command with no agent, so no tool rule is ever consulted.",
  LIMIT_INTERACTIVE_LABEL: "Deny interactive runs",
  LIMIT_INTERACTIVE_HINT:
    "An interactive run is supervised at the attach pane rather than by rules. A run with no task comes up interactive too, and is refused the same way.",
  // r16 T2-e: what the two doors also turn off. Said after LIMIT_INTERACTIVE_HINT, and as the hint of the Deny UI apps row.
  LIMIT_INTERACTIVE_INBOUND: "Inbound ports are turned off too, since a port can serve a shell.",
  LIMIT_UI_APPS_HINT: "Also turns off inbound ports.",
  // #3943: what a limit set later does to a session already open. Said after each row's hint.
  LIMIT_INTERACTIVE_OPEN: "A desktop, terminal or inbound browser session already open closes within about a minute, and an open desktop sign-in ends. An SSH connection made with an SSH key is not closed: it runs until it disconnects.",
  LIMIT_UI_APPS_OPEN: "An app window already open closes within about a minute.",
  GRADE_NOTE: "Grades this ceiling as written — advisory, the same meter the policy editor shows.",
  SAVE: "Save profile",
  LIMIT_DRIVE_LABEL: "Deny mounting a user drive",
  LIMIT_DRIVE_HINT:
    "A run under this profile cannot mount the person's drive, even when one is allocated to them.",
  // ADDITION to §7.2: the three integer limits LimitRow (a Switch) cannot
  // carry — max_concurrent_runs (R4/F032), MaxEphemeralDiskMiB and
  // MaxDriveSizeMiB (§5.6/§6.3-§6.4). One zero rule across all three: 0
  // means no limit under this profile.
  LIMIT_CONCURRENT_LABEL: "Concurrent runs",
  // F4-F8: LimitNumberRow's numberField renders 0 as blank — 0 IS "no limit"
  // on the wire, but "0 means..." named a value the field can't display.
  // "Leave blank" is what the operator can do.
  LIMIT_CONCURRENT_HINT: "How many runs a person under this profile may have going at once. Leave blank for no limit.",
  LIMIT_EPHEMERAL_LABEL: "Largest ephemeral scratch (MiB)",
  LIMIT_EPHEMERAL_HINT:
    "Binds a run's requested scratch size, not a run that requests none. Leave blank for no limit under this profile.",
  LIMIT_DRIVE_SIZE_LABEL: "Largest drive (MiB)",
  LIMIT_DRIVE_SIZE_HINT:
    "Clamps the drive size a person under this profile resolves to. On a share it bounds the number shown, not the share. Leave blank for no limit.",
  LIMIT_MODEL_TOKENS_LABEL: "Model tokens per run",
  LIMIT_MODEL_TOKENS_HINT:
    "The most tokens one run under this profile may spend on model calls; its proxy refuses model calls once they are used. Leave blank for no limit.",
  LIMIT_MODEL_RPM_LABEL: "Model calls per minute, per run",
  LIMIT_MODEL_RPM_HINT: "How many model calls one run under this profile may make in a minute. Leave blank for no limit.",
  SAVE_ERROR: "Couldn't save this profile.",
  // ---- deny-f4 (mock packet M3): the profile's contact, shown to the people it refuses ----
  CONTACT_TITLE: "Access requests",
  CONTACT_LEAD:
    "Shown to the people this profile binds when it refuses them, and to their runs. Put nothing here they may not share. A base's contact is never used. With none set, they see the deployment's contact, if there is one.",
  CONTACT_OWNER: "Owner",
  CONTACT_OWNER_HINT: "Who owns this profile, such as a team name.",
  CONTACT_EMAIL: "Email",
  CONTACT_EMAIL_HINT: "One address, with no name and no list.",
  CONTACT_URL: "Request link",
  CONTACT_URL_HINT: "An https: page, or one mailto: address. Where the Request access link goes.",
  CONTACT_TEXT: "Request instructions",
  CONTACT_TEXT_HINT: "Shown when there is no link or email.",
  CONTACT_URL_REFUSED: "Use an https: link or a single mailto: address, with nothing after it.",

  // ---- §7.3 assignments and the resolved preview ----
  ASSIGN_TITLE: "Assignments",
  ASSIGN_LEAD: "Who runs under which profile. One profile applies to a person — never two merged together.",
  PRECEDENCE:
    "The most specific assignment wins: a person beats a group, a group beats a user type, and a user type beats everyone. Within a person, the sign-in subject beats the email. Between groups, the higher priority wins, then the profile name.",
  // EFFECT_NOTE and SIGNIN_NOTE are two halves of ONE fact and render
  // together; their subjects differ and getting them backwards is the trap.
  // An ASSIGNMENT is a row the resolver re-reads on every run, so a new one
  // binds at the member's next RUN. A person's GROUP MEMBERSHIP is read once,
  // at sign-in, so moving someone between groups binds only at their next
  // SIGN-IN — and for an API token, only at its next mint. Deliberately NOT
  // PERM.SNAPSHOT_BODY reused: that string ends on the grants rule, which is
  // false here (what lags is a CEILING, and it lags a sign-in, not a request).
  EFFECT_NOTE: "Takes effect on their next run. A run already dispatched keeps the ceiling it started with.",
  SIGNIN_NOTE: GROUPS_READ_AT_SIGNIN,
  COMBINE_TITLE: "How assignments combine",
  COL_PROFILE: "Profile",
  COL_PRIORITY: "Priority",
  // The same em dash PEOPLE.ADDED_CHART_NA renders, kept as its OWN key
  // because the two mean different things (no priority in this tier vs no
  // console-tracked add time) and one must be able to change without the
  // other (§7.1).
  PRIORITY_NA: "—",
  PRIORITY_HINT: "Breaks ties between groups a person is in. Higher wins. It is ignored for a person and for everyone.",
  ADD_TITLE: "Assign a profile",
  ADD_CTA: "Assign profile",
  FIELD_PROFILE: "Profile",
  PROFILE_PLACEHOLDER: "Pick a profile",
  FIELD_PRIORITY: "Priority",
  UNASSIGN_CONFIRM: (who: string, name: string) =>
    `Remove "${name}" from ${who}? Their next run is bounded by whatever else matches them, or by the deployment ceiling if nothing does.`,
  EMPTY_ASSIGN_TITLE: "No assignments yet",
  EMPTY_ASSIGN_BODY: "A profile with no assignment bounds nobody. Assign one to a group to start.",
  PREVIEW_TITLE: "Resolved profile",
  PREVIEW_LEAD:
    "Paste the roles, groups, or email a person's token would carry, choose their user type, and see which profile would bind their runs.",
  // The same lead when no user-type picker is shown (no custom user type exists), so it does not point at a control that is not there.
  PREVIEW_LEAD_NO_TYPES: "Paste the roles, groups, or email a person's token would carry, and see which profile would bind their runs.",
  PREVIEW_USER_TYPE_LABEL: "User type",
  PREVIEW_USER_TYPE_HINT: "The type the person signs in as. Most people sign in as Standard user.",
  PREVIEW_RUN_CTA: "Resolve",
  // {matched} names the matching row in the table's own vocabulary ("a group
  // assignment", "a user assignment", "the everyone assignment"). The preview
  // resolves the claims AS TYPED — it is not a person lookup and can never say
  // a live person's groups (sessions are stateless cookies with no
  // server-side row), which is why there is no stale-snapshot arm here: that
  // surfaces where it actually bites, at the member's own launch, as
  // MEMBER.DENIED_STALE_GROUPS.
  PREVIEW_RESULT: (name: string, matched: string) => `These claims resolve to "${name}" — matched by ${matched}.`,
  // ADDITION to §7.3 (0.7 implementation): §7.3's prose names PREVIEW_RESULT's
  // three {matched} values verbatim — "a group assignment", "a user
  // assignment", "the everyone assignment" — but its TABLE freezes only the
  // template. They are the assignments table's own vocabulary and there is
  // exactly one correct set, so they are keyed here rather than retyped at the
  // one call site (governance/memberships.tsx's MATCHED_LABEL). Noted as an
  // addition in the campaign report, the same way permissions-copy.ts's
  // ENFORCE_OFF_TITLE was.
  MATCHED_USER: "a user assignment",
  MATCHED_GROUP: "a group assignment",
  // 0.8: the user type tier (user > group > user type > all), in the same
  // shape as its neighbours. Not in §7.3's prose, which predates user types.
  MATCHED_USER_TYPE: "a user type assignment",
  MATCHED_ALL: "the everyone assignment",
  PREVIEW_RESULT_DEFAULT: "These claims resolve to the deployment ceiling — no assignment matches them.",
  PREVIEW_RESULT_UNKNOWN: "Couldn't resolve this — try again.",
  PREVIEW_PORTAL_PINS: "This preview checks membership. A portal can choose a different unit for a run.",
  PREVIEW_NOT_SAVED: "Nothing here is saved.",

  // ---- §7.4 write refusals and the omission warning ----
  // GRANT_BOUND_TITLE and OMISSION_TITLE are HEADINGS OVER SERVER TEXT, not
  // replacements for it — see the §7.1 note at the top of this file.
  GRANT_BOUND_TITLE: "These grants go past the deployment ceiling",
  // Shown only when the profiles list reports ASSIGNED_COUNT = 0; otherwise
  // the dialog opens pre-filled with DELETE_RESTRICT_* and its confirm
  // disabled (§2.4).
  DELETE_CONFIRM: (name: string) => `Delete "${name}"? It isn't assigned to anyone, so nobody's ceiling changes.`,
  DELETE_RESTRICT_TITLE: "This profile is still assigned",
  DELETE_RESTRICT_BODY: (name: string, n: number) =>
    `"${name}" still has ${n} assignment${n === 1 ? "" : "s"}. Deleting it would widen those subjects back to the deployment ceiling without anyone deciding that — remove the assignments first.`,
  OMISSION_TITLE: "Compared with the deployment ceiling",
  // Q6's acknowledge-before-save variant only. The recommended variant renders
  // OMISSION_TITLE over the warning list after a SUCCESSFUL save and never
  // blocks it.
  OMISSION_ACK: "I understand this profile takes these away.",

  // ---- §7.5 states ----
  // Retry is ACCESS_STATE.FETCH_FAILED_RETRY (§7.1, re-exported above). There
  // is no "governance not configured" state: with no profiles the feature is
  // not unconfigured, it is empty, and EMPTY_TITLE / EMPTY_BODY say so.
  FETCH_FAILED_TITLE: "Couldn't load governance profiles",
  FETCH_FAILED_BODY:
    "Something went wrong reaching the server. Profiles that are already assigned still bound every run — this list just can't show them right now.",
} as const;

// Governance -> Runner credentials (packet M-RN-4, DP1/DP2; docs/design/governance-prompt.md §7.14): the
// local_credential_delivery editor. Approved strings, plus the pending ones marked F1649-P<n>, which the owner
// has not answered; governance-copy.test.ts parses §7.14 back out and compares every approved key.
export const DELIVERY = {
  TAB: "Runner credentials",
  LEAD: "How a credential your organisation holds can reach a run on a person's own runner. Anything not allowed here can't go to a runner, and runs that need it run on your organisation's runners. A person's own key or sign-in always works on their runner.",
  MODE: {
    via_org: "Keep in the organisation",
    runner_resident: "Store on the runner",
    refuse: "Don't allow",
  },
  MODE_HINT: {
    via_org: "The runner sends this traffic to Wardyn, which adds the credential. The person can use it during the run but never sees it.",
    runner_resident: "Wardyn hands it to the runner's system keychain for the run. The person can read it.",
    refuse: "Runs that need it run on your organisation's runners.",
  },
  LOCAL_DELIVERY: {
    via_org: "Stays in your org",
    runner_resident: "Stored on your runner",
    refuse: "Not available on your runner",
  },
  COL_CREDENTIAL: "Credential",
  COL_PEOPLE_SEE: "People see",
  POSTURE_TITLE: "Require on the runner",
  POSTURE_MDM: "Managed by MDM",
  POSTURE_DISK: "Disk encrypted",
  OS_MIN: (os: string) => `Lowest ${os}`,
  OS_NAME: {
    darwin: "macOS",
    windows: "Windows",
    linux: "Linux",
  },
  POSTURE_REPORTED: "Reported by each runner, not verified.",
  RESIDENT_HONESTY: "A person who administers their own computer can read a credential stored on it. Pair this with short-lived or rotated secrets.",
  RESIDENT_FLOOR: "A run whose barrier floor covers this credential still can't use it on a runner: a runner's barrier is reported, not verified.",
  NOT_IN_RELEASE: "Not used in this release",
  RUNNERS_OFF_NOTE: "Runners are off, so nothing here applies yet. You can set it now; it takes effect when runners are turned on.",
  EXCEPTIONS_NOTE: "Each row is the default for every runner. A trust class can have an exception, shown under its row; on that class's runners the exception wins.",
  EXCEPTION_CHIP: "Exception",
  EXCEPTION_KEPT: "Kept as stored when you save. This screen can't change exceptions yet.",
  EXCEPTION_PEOPLE_SEE: (trust: string, outcome: string) => `${trust}: ${outcome}`,
  CLASS: {
    api_key: "Header API keys",
    bedrock_bearer: "Shared Amazon Bedrock API keys",
    aws_sso_bearer: "Shared AWS sign-ins",
    azure_foundry_token: "Shared Azure Foundry sign-ins",
    bedrock_role_credentials: "AWS role credentials",
    env_secret: "Secrets as environment variables",
    file_secret: "Secrets as files",
    ssh_key: "Organisation SSH keys",
    git_pat_broker: "Git tokens through the Git broker",
    git_pat_helper: "Git tokens through the credential helper",
    github_token: "GitHub App tokens",
    ado_minted_pat: "Azure DevOps tokens Wardyn mints",
    oauth_subscription: "Claude subscriptions",
    cloud_sts: "Cloud credentials (STS)",
  },
  CLASS_HINT: {
    api_key: "Model and service keys sent in a header.",
    bedrock_bearer: "A Bedrock API key your organisation holds.",
    aws_sso_bearer: "An AWS sign-in captured once for everyone.",
    azure_foundry_token: "An Azure sign-in captured once for everyone. Each person's own Azure Foundry sign-in isn't this.",
    bedrock_role_credentials: "Credentials the agent signs requests with itself.",
    env_secret: "Organisation secrets set in the sandbox's environment.",
    file_secret: "Organisation secrets written into the sandbox as files.",
    ssh_key: "Keys the run uses for Git over SSH.",
    git_pat_broker: "Tokens Wardyn's Git route adds to requests.",
    git_pat_helper: "Tokens handed to git inside the sandbox.",
    github_token: "Installation tokens Wardyn mints for a run.",
    ado_minted_pat: "Tokens minted from a person's Azure DevOps sign-in.",
  },
  FIXED_OWN: "Always the person's own",
  FIXED_CLOUD_STS: "Never on a runner: needs attestation a laptop sandbox doesn't have.",
  BOUND_NO_VIA_ORG: "Can't stay in the organisation: the run reads it inside the sandbox.",
  BOUND_NO_RESIDENT_GITHUB: "Can't be stored on a runner: it would skip branch rules and push review.",
  BOUND_NOT_BUILT: "Not available yet",
  SAVE: "Save",
  SAVED: "Saved. New runs use this; runs already going keep what they started with.",
  REFUSED_TITLE: "This can't be saved as written",
  CHANGE_KIND: "Runner credentials",
  FETCH_FAILED_TITLE: "Couldn't load runner credentials",
  FETCH_FAILED_BODY: "Something went wrong reaching the server. The policy already saved still applies — this page just can't show it right now.",
  /** pending F1649-P1: recommended text until the owner answers. */
  ADO_RESIDENT_HINT: "Each Azure DevOps connection must also allow this before its tokens are stored on a runner.",
  /** pending F1649-P2: recommended text until the owner answers. */
  OS_MIN_HINT: "Leave all three empty for no minimum. Once you set one, a runner on an OS you left empty can't use this.",
  /** pending F1649-P4: recommended text until the owner answers. */
  OS_MIN_INVALID: "Use a version such as 15.0 or 10.0.22631.",
} as const;

// Governance -> Baseline hosts (egress_baseline.go): the hosts the autonomy rubric and the risk grade treat
// as baseline, beside the built-in public set. Rendered by components/screens/governance/egress-baseline.tsx.
export const BASELINE = {
  TAB: "Baseline hosts",
  LEAD: "Hosts your organisation vouches for. Wardyn grades a run's egress and its API keys against a built-in list of public model, code and package hosts, plus the hosts here: allowlisting only these doesn't make a run's egress open, and an API key sent to one of them isn't a powerful secret. Nothing is listed until you add it, so grading doesn't change on its own.",
  HOSTS_LABEL: "Exact hosts",
  HOSTS_HINT: "One hostname per line, for example llm.corp.example. No wildcards, ports or IP addresses. Covers only the host named, not its subdomains.",
  SUFFIXES_LABEL: "Internal host suffixes",
  SUFFIXES_HINT: "One per line. Each must already be an internal host in site config; it covers that host only, not the hosts under it — list each of those under Exact hosts.",
  // Under the suffixes box, one line per entry as typed: the reach an entry has before it is saved (#2130).
  COVERS: (entry: string) => `${entry} covers ${entry} only, not the hosts under it (*.${entry}).`,
  SAVE: "Save hosts",
  SAVED: "Saved. New runs are graded with these hosts; runs already going keep the level they started with.",
  REFUSED_TITLE: "This can't be saved as written",
  FETCH_FAILED_TITLE: "Couldn't load the baseline hosts",
  FETCH_FAILED_BODY: "Something went wrong reaching the server. The hosts already saved still apply — this page just can't show them right now.",
} as const;

// 0.8.6 four-eyes on governance writes (mock packet M3, S2-S4) — the Changes tab, its drawer and the
// submitted-for-approval note shown at every covered write site. Approved strings; the console adds none
// of its own. The server's own sentence on a refused decision renders verbatim under DECIDE_REFUSED_TITLE.
export const CHANGES = {
  TAB: "Changes",
  TAB_COUNT: (n: number) => `Changes · ${n}`,
  // The tab when the server cut the list (X-Wardyn-Truncated): more wait than the rows it sent.
  TAB_COUNT_CUT: (n: number) => `Changes · ${n}+`,
  LEAD: "Changes and requests waiting for approval. A change applies when it has the approvals its kind needs, never counting its proposer. A request needs one person.",
  // Above the list when the server says it cut it (X-Wardyn-Truncated): the 500 newest the viewer may see.
  TRUNCATED: "Showing the first 500 matching changes.",
  COL_CHANGE: "Change",
  COL_TARGET: "Target",
  COL_BY: "Proposed by",
  COL_PROPOSED: "Proposed",
  COL_EXPIRES: "Expires",
  COL_APPROVALS: "Approvals",
  APPROVED: (have: number, required: number) => `${have} of ${required} approved`,
  // The marks a row carries for the viewer, and the filters that keep the rows with each mark.
  NEEDS_YOU: "Needs you",
  WAITING_ON_OTHERS: "Waiting on others",
  YOU_PROPOSED: "You proposed",
  YOU_APPROVED: "You approved",
  // A request, or a change with no minimum in force, has no count: one person decides.
  ONE_PERSON_DECIDES: "One person decides",
  FILTER_NEEDS_YOU: "Needs you",
  FILTER_WAITING: "Waiting on others",
  // PROPOSED: what an empty "Needs you" or "Waiting on others" filter says.
  FILTER_EMPTY_NEEDS_YOU: "Nothing needs you right now",
  FILTER_EMPTY_WAITING: "Nothing is waiting on others",
  // A held organization runner removal reads as a sentence, with who decides it under it.
  ORG_RUNNER_REMOVE: (runner: string, pool: string) => `Remove organization runner ${runner} from ${pool}`,
  SUPER_ADMIN_DECIDES: "A super admin decides this.",
  // By target_kind. A kind this console predates shows its raw name.
  KIND: {
    governance_unit: "Profile",
    governance_membership: "Assignment",
    capability_grant: "Capability grant",
    capability_enforcement: "Capability enforcement",
    capability_availability: "Capability availability",
    user_type_priority: "User type priority",
    role_mapping: "Role mapping",
    delegate: "Portal registration",
    delegate_admission: "Portal admission change",
    portal_issuer_retire: "Portal issuer retirement",
    key_domain_assignment: "Key domain assignment",
    egress_baseline: "Egress baseline",
    runner_pool_use_policy: "Runner pool use policy",
    remote_runner_people_policy: "Available to people's pools",
    service_identity: "Service identity",
    runner_trust: "Runner trust class",
    run_node_record: "Node record",
    local_credential_delivery: DELIVERY.CHANGE_KIND,
    governance_boundary: "Wardyn boundary",
    governance_restriction: "Restriction",
    workspace_owning_unit: "Workspace unit",
    component_owning_unit: "Component unit",
    org_recording: "Recording level",
    governance_envelope: "Platform envelope",
    governance_unit_deciders: "Deciders",
    governance_elevation: "Elevation",
    governance_image_request: "Image",
    governance_unit_admin: "Unit admin",
    approval_rule: "Approval rule",
    agent_rules: "Agent rules",
    governance_approval_counts: "Approvals needed",
    // PROPOSED: the label for a held change to the assistant's settings.
    assistant_settings: "Assistant settings",
  } as Record<string, string>,
  // By op. An op this console predates shows its raw name.
  OP: {
    create: "New",
    update: "Edit",
    delete: "Delete",
    upsert: "Set",
    replace: "Replace",
    set: "Set",
  } as Record<string, string>,
  // PROPOSED: the empty state's title and body.
  EMPTY_TITLE: "Nothing is waiting for approval",
  EMPTY_BODY: "A covered governance change applies when it has the approvals its kind needs, never counting its proposer. It waits here until then.",
  // The empty state's one door: the decided changes are in the audit trail (#2907, owner option B).
  EMPTY_CTA: "Open the audit trail →",
  META: (who: string, when: string, expires: string) => `Proposed by ${who} ${when} · expires ${expires}`,
  DIFF_FIELD: "Field",
  DIFF_BEFORE: "Before",
  DIFF_AFTER: "After",
  DIFF_UNSET: "Not set",
  DIFF_FULL: "Show full before and after",
  ASSIGNED_PROFILE: "Profile this assigns",
  REASON_LABEL: "Reason for your decision (optional)",
  REASON_HINT: "Kept on the change and in the audit trail.",
  APPROVE: "Approve",
  REJECT: "Reject",
  OWN_NOTE: "You proposed this change, so someone else must approve it. Rejecting it withdraws it.",
  DECIDE_REFUSED_TITLE: "Couldn't decide this change",
  TOAST_APPROVED: "Change approved",
  TOAST_REJECTED: "Change rejected",
  SUBMITTED_TITLE: "Submitted for approval",
  SUBMITTED_BODY: "Nothing has changed yet. It applies when someone else approves it, and expires if nobody does.",
  SUBMITTED_LINK: "View in Changes",
} as const;

// The member-drive door: the profile limit that refuses CREATING a drive
// (deny_member_drives), beside LIMIT_DRIVE_LABEL's door on mounting one. Not in
// governance-prompt.md's frozen tables, so a separate export.
export const MEMBER_DRIVE_DOOR = {
  LABEL: "Can't create drives",
} as const;

// The background-watch door: the profile limit that refuses watching a background macOS run's desktop
// (deny_background_desktop_watch). Also not in the frozen tables.
export const BACKGROUND_WATCH_DOOR = {
  LABEL: "Deny watching background desktops",
  HINT: "Stops people watching a background macOS run's desktop. A watch that is open ends within a minute. Deny interactive runs and Deny UI apps stop it too.",
} as const;

// The allowed-models limit: the hosted models a run under a profile may ask for. A blank list is no limit (there is
// no deny-all value), so the same box says so in its hint, and a composed profile's row says what Narrow needs.
// Outside the frozen tables, like the two doors above.
export const ALLOWED_MODELS = {
  /** The row label, and the chip's prefix. */
  LABEL: "Allowed models",
  PLACEHOLDER: "One model per line",
  HINT: "The models a run under this profile may ask your model providers for, one per line, written exactly as the provider names them. Local models keep their own lists. Leave blank for no limit.",
  /** The small model is never added for the admin. */
  SMALL_HINT: "Claude Code also asks a small model for background work. List it too, or those requests are refused.",
  /** Under the box while it is not empty. */
  READS_NOTE:
    "While this is set, the run's proxy reads each model request to check its model, and the run trusts a certificate Wardyn makes for that run. A request for any model not listed is refused.",
  /** A composed profile's hint when the base lists models. */
  NARROW_HINT: "Only models in the inherited list can stay. Remove the ones this profile should not use.",
  /** A composed profile's hint when the base limits no models. */
  NARROW_HINT_OPEN: "Choose which models this profile allows. Leave Narrow off for no limit.",
  /** Narrow is on and the box is empty. */
  NARROW_EMPTY: "Add at least one model, or turn Narrow off. An empty list here narrows nothing.",
  STRIP_TITLE: "Models your providers use",
  ADD: (model: string) => `Add ${model}`,
  SMALL_TAG: "small model",
  NO_SMALL: (provider: string) => `${provider} sets no small model, so Claude Code asks for its own. Add that model's name above if you want it allowed.`,
  NOT_HELD: (provider: string) => `${provider} picks its model in the session. Wardyn does not know which, so add the names by hand.`,
  /** The profiles list's chip: the names up to three, then a count. */
  CHIP: (models: string[]) => `Allowed models: ${models.length <= 3 ? models.join(", ") : models.length}`,
  /** New Run Review. Fill {models} with one slot; the caller sets each name in mono. */
  REVIEW_LINE: (models: string) => `Your organisation limits the models this run may use: ${models}.`,
  REVIEW_READS: "The run's proxy reads each model request to check its model.",
  REVIEW_OFF_LIST: (harness: string, provider: string, model: string) =>
    `${harness} on ${provider} is set to use ${model}, which is not on that list. Its requests will be refused.`,
  /** The run page's card. */
  CARD_TITLE: "Allowed models",
  CARD_REFUSED: "A request for any other model is refused by this run's proxy.",
  CARD_FIXED: "This is the list the run started with. Changing the profile does not change a run that is going.",
  OPEN_PROFILE: "Open profile",
  /** An Audit row's chip: every refusal of this gate, whatever the cause text says. */
  AUDIT_REFUSED: "Refused: model limit",
} as const;

// §7.6-§7.7 — MEMBER

// §7.6's two moments render ONLY when a profile is assigned. With no
// assignment there is no chip, no line and no placeholder — today's screens
// byte-for-byte, the same absent-row doctrine the resolver follows. GS_CHIP
// follows MEMBER_GETTING_STARTED.BARRIER_CHIP's `Label · value` shape exactly.
//
// §7.7's eight are SERVER-COMPOSED: writeError bodies and warnings[] entries
// the console renders verbatim off the wire. They are frozen here as the
// wording the Go side must emit — the belt-and-braces
// ACCESS_ERROR.EMAIL_KEY_REFUSED already uses — and they follow the in-tree
// writeError convention (a lowercase-opening clause naming the wire field or
// the thing refused), not a console-styled sentence. Two are the enforcement
// lane's, adopted byte-exact rather than re-worded:
//   - DENIED_STALE_GROUPS is groupsSnapshotStaleMsg (internal/api/
//     governance.go) verbatim, wire prefix included. It beats the
//     console-voiced draft on the one thing that matters: it names BOTH
//     remedies, so it cannot mislead an API-token holder whose groups were
//     stamped at mint. PERM.STALE_GROUPS stays the advisory line about a
//     MISSING PERMISSION and is not reworded.
//   - WARN_GRANT_DROPPED is reintersectGovernanceGrants' warning, which fires
//     when a redeploy removes a pairing from WARDYN_DEFAULT_POLICY that a
//     stored profile still names: the grant is dropped rather than the run
//     failed, and the member is told.
//     WARN_PUSH_RULES_DROPPED is its push_rules mirror (droppedPushRulesWarning,
//     same file), fired at the same resolve seam (#272).
// DENIED_CODEX_HOLD sits BESIDE, never replaces, runs_create_validate.go's
// existing explicit-hold refusal (§7.1) — one refuses a hold the caller asked
// for, the other a hold their profile derived. WARN_STORED_CLAMPED is the
// HEADER warning only: composer.Clamp's own per-field warnings ride the same
// warnings[] list and say WHAT changed.
export const MEMBER = {
  // ---- §7.6 the two display moments ----
  CEILING_PROFILE: (name: string) =>
    `Bounded by "${name}", the governance profile your admin assigned you. Your policy is clamped to it.`,
  GS_CHIP: (name: string) => `Governance · ${name}`,
  GS_BODY: (name: string) => `Your runs are bounded by "${name}". What you can change is what it leaves open.`,

  // ---- §7.7 refusals and warnings ----
  DENIED_TASK_MODE_EXEC: (name: string) =>
    `task_mode=exec is not allowed by your governance profile "${name}" — an exec run carries no agent and no tool approvals, so nothing supervises it. Launch with an agent instead.`,
  DENIED_INTERACTIVE: (name: string) =>
    `interactive runs are not allowed by your governance profile "${name}", and a request with no task comes up interactive too. Launch with a task, and without --interactive.`,
  DENIED_SEED_AUTO_TOOLS: (name: string) =>
    `seed_auto_tools is not allowed by your governance profile "${name}": its tool rules hold or deny, and the pre-attach seed runs before any human is at the pane. Launch without it.`,
  DENIED_CODEX_HOLD: (name: string) =>
    `codex-cli is not supported under your governance profile "${name}": its tool rules hold or deny, and codex-cli has no external tool-approval contract. Launch a different agent.`,
  WARN_STORED_CLAMPED: (policy: string, name: string) =>
    `saved policy "${policy}" was clamped to your governance profile "${name}"`,
  WARN_WORKSPACE_DENIED: (host: string, name: string) =>
    `workspace host "${host}" is denied by your governance profile "${name}" — the run launches, but that host is refused at the proxy`,
  WARN_GRANT_DROPPED: (name: string, kind: string, reason: string) =>
    `governance profile "${name}": dropped ${kind} grant no longer within the deployment's eligible grants (${reason})`,
  WARN_PUSH_RULES_DROPPED: (name: string) =>
    `governance profile "${name}": push_rules dropped — this profile's ceiling sets none, so the deployment default's content rules do not apply to members of it`,
  DENIED_STALE_GROUPS:
    "groups_snapshot_stale: your group membership snapshot is missing or was truncated at sign-in, and this deployment assigns governance profiles by group — sign in again (or re-mint your API token) so your ceiling can be resolved",

  // The two CAPABILITY refusals, which is why — alone in this group — they name
  // no profile: they fire whether or not the caller has one. Both close a door a
  // member could otherwise walk through AFTER the explicit check had already run
  // (denyUserSeededImage, runs_create_validate.go; handleCreateWorkspace,
  // workspaces.go). The `{id}` below is a literal route segment, not a parameter.
  DENIED_SEEDED_IMAGE: (image: string) =>
    `image ${image} comes from your own workspace's base image and is not granted to you — ask an admin to grant the exact image ref, or launch with the agent's convention image`,
  DENIED_WORKSPACE_LLM_CRED:
    "llm_cred is operator-only — an admin binds a workspace's model/harness credential (PUT /workspaces/{id}/llm-cred); create your workspace without it and ask for the binding",
} as const;

// §7.8 — POSITIONING

// Four words carrying the combination the product actually has: sandbox depth,
// org-level governance, the org's own infrastructure, and no paywall. The
// long-form variant keeps its sentence shape and drops the keys-only frame.
// "Governed" is a mechanism the console demonstrates, not a compliance claim.
// The released videos narrate the old line and lag this change (§2.7).
export const POSITIONING = {
  HERO_SLOGAN: "Sandboxed. Governed. Self-hosted. Free.",
  SETUP_SUBTITLE: "Governed sandboxes for anything you run — on your own infrastructure, free.",
} as const;

// §7.9 — DIRECTORY

// SUGGEST_ROW's {displayName} is plain text and {detail} is mono (an email, an
// object id, an app-role value) — the row is the one place both appear
// together, and the mono half is what gets stored. GROUP_PICKED_CHIP shows the
// NAME while the field's value is the object id; GROUP_VALUE_NOTE is what
// stops that from being a lie, and is why the group case gets a chip at all
// while a user's email needs none.
//
// Absent mode has no string: with no directory configured the endpoint answers
// with its unconfigured code and the control IS the plain input — no note, no
// banner, no disabled state, nothing for a reader to act on. SEARCHING and
// MIN_CHARS_HINT are frozen here but their DISPLAY behaviour is Q7.
export const DIRECTORY = {
  // RE-EXPORTED, never retyped: §7.9 freezes this as the picker option, the
  // table chip AND the mapped-role label — one string for all three — and puts
  // its home next to PEOPLE.ROLE_ADMIN / PEOPLE.ROLE_USER, which is why it
  // is title case AS THE CHIP; a sentence takes its lowercase
  // (people-access-prompt.md §7.2, access-panel.tsx's roleLabelInSentence).
  // Two homes for one frozen label is how they drift
  // (people-access-copy.ts:41-50 says so).
  ROLE_SECURITY_ADMIN: PEOPLE.ROLE_SECURITY_ADMIN,
  SUGGEST_ROW: (displayName: string, detail: string) => `${displayName} — ${detail}`,
  GROUP_PICKED_CHIP: (displayName: string) => `Group · ${displayName}`,
  GROUP_VALUE_NOTE: "Stored as the group's object id — the name is what your directory calls it today.",
  SEARCHING: "Searching your directory…",
  MIN_CHARS_HINT: "Type at least 2 characters to search your directory.",
  NO_MATCHES: "No matches in your directory. Type the value yourself if you know it.",
  LOOKUP_FAILED: "Couldn't check your directory — type the value yourself.",
} as const;

// #96/#93 — the autonomy rubric (0.8, #77). Transcribed verbatim from #96's
// mock (autonomy-launch.html surface 1, a scratchpad, never landed in this
// repo). #768 backfilled docs/design/governance-prompt.md §7.10-§7.13 from
// THIS module rather than the mock — the owner's 2026-09-23 ruling on #768
// makes the strings as shipped here (in #339) canon — so governance-copy.
// test.ts now parses §7.10-§7.13 back out the same way it parses §7.2-§7.9
// above. Two rulings from #96's review (recorded on #96, applied here rather
// than in the mock, which froze before they were made):
//
//   1. bound_by is a LIST. A tie at the resolved level names EVERY cause, not
//      the first — autonomyBoundSentence below composes it.
//   2. The profiles-list chip (LIMITS_CHIP.AUTONOMY) names the STRICTEST cap,
//      not merely that a rubric exists — the detail is unreadable in a
//      tooltip on a phone or by keyboard, so it goes on screen.

// ---- the profile editor's Rubric section (profile-rubric.tsx) ----
export const RUBRIC = {
  HEADING: "Autonomy rubric",
  INTRO:
    "Cap how much a run may do on its own, by the posture it launches with. A run gets the lowest level any matching row sets. Rows left at No cap restrict nothing.",
  EMPTY_NOTE: "No row sets a cap, so this profile leaves autonomy exactly as it is today.",
  NOCAP: "No cap",
  GROUP_EGRESS: "Network reach",
  GROUP_SECRETS: "Secrets",
  GROUP_BARRIER: "Barrier",
  GROUP_BARRIER_HINT: "The enforced barrier — “confinement class” in the API and the docs.",
  GROUP_COMPONENTS: "Custom components",
  // key -> [row label, why]. Iterate AUTONOMY_RUBRIC_ROW_KEYS for a stable,
  // Go-matching order rather than Object.keys.
  ROWS: {
    egress_open: ["Open", "The run can reach hosts beyond the baseline, or everything."],
    egress_reviewed: ["Reviewed", "New hosts are approved on first use."],
    egress_sealed: ["Sealed", "Baseline hosts only."],
    secrets_powerful: ["Powerful", "The run carries a credential that can write."],
    secrets_baseline: ["Baseline", "The run carries credentials, none of them write-capable."],
    secrets_none: ["None", "The run carries no credential."],
    confinement_cc1: ["Fence (CC1)", "Shared kernel."],
    confinement_cc2: ["Wall (CC2)", "gVisor userspace kernel."],
    confinement_cc3: ["Vault (CC3)", "Kata microVM."],
    self_defined_component: ["Defined by the launcher", "The run uses a component its launcher defined. This can only tighten the organisation's own cap on these runs."],
  } as Record<AutonomyRubricRowKey, [label: string, why: string]>,
  SET_NOTE: (n: number, level: string) => `${n} of 10 rows set a cap. The lowest is ${level}.`,
} as const;

// foldAutonomyRubric summarizes a WHOLE rubric for display — every row that
// sets a cap, and the lowest level among them — the same fold the profile
// editor's footer note and the profiles-list chip both need. Distinct from
// the SERVER's per-run FoldAutonomy (internal/composer/autonomy.go): that one
// folds the three rows ONE run's posture selects; this one is an
// admin-facing "what is the strictest this profile could ever cap at", over
// every row that is set, which is exactly what the mock's editor footer and
// list chip compute.
export function foldAutonomyRubric(rubric: AutonomyRubric | null | undefined): {
  setKeys: AutonomyRubricRowKey[];
  lowest: AutonomyLevel | null;
} {
  const setKeys = AUTONOMY_RUBRIC_ROW_KEYS.filter((k) => !!rubric?.[k]);
  let lowest: AutonomyLevel | null = null;
  for (const k of setKeys) {
    const level = rubric![k]!;
    if (lowest === null || AUTONOMY_LEVEL_ORDER.indexOf(level) < AUTONOMY_LEVEL_ORDER.indexOf(lowest)) {
      lowest = level;
    }
  }
  return { setKeys, lowest };
}

// ---- the profiles list chip (governance-screen.tsx) ----
export const LIMITS_CHIP = {
  // Ruling 2 (#96 review): the STRICTEST cap, on the chip face — not merely
  // that a rubric exists, and not behind a tooltip. `label` is the strictest
  // level's AUTONOMY_META label (e.g. "Attended"), looked up by the caller.
  AUTONOMY: (label: string) => `Autonomy: ${label} at the strictest`,
  // #2111/#2506: the limits the list had no chip for, so a profile bounding only
  // one of them no longer reads "None". New wording (the editor shows these four
  // as mono wire keys); frozen in governance-prompt.md §7.11, awaiting approval.
  UI_APPS: "Deny UI apps",
  PLACEMENT: (placement: string) => `No ${placement} runs`,
  CPU: "Max CPU (millicores)",
  MEMORY: "Max memory (MiB)",
  // A profile that sets any confinement floor: without it, a profile bounding only floors showed an empty cell.
  CONFINEMENT_FLOORS: "Confinement floors",
} as const;

// RL-14 (0.8, #579) — the profile editor's Run limits section
// (long-holds-design.md rev 4 §2.2/§6, long-holds-packet.html "Run limits for
// a user type"). Transcribed from the mock packet, the same way RUBRIC above
// is: the packet lives in a scratchpad, not docs/, so these are pinned
// directly in governance-copy.test.ts rather than parsed out of a doc.
//
// The seven fields ride on GovernanceLimits (embedding types.RunLimits) via
// the profile a person is assigned to — the packet's "for a user type" is
// where this rides once user types exist (a separate, not-yet-built design);
// today a profile is the only assignable ceiling, so the section is titled
// plainly rather than naming a concept this console doesn't have yet.
export const RUN_LIMITS = {
  SECTION_TITLE: "Run limits",
  MAX_END_LABEL: "Longest a run can be set to last",
  MAX_END_HINT: "Measured from now. People extend before it ends. Leave blank for no limit.",
  DEFAULT_END_LABEL: "Default end",
  ALLOW_NO_END_LABEL: "Allow no end",
  ALLOW_NO_END_HINT:
    "Runs keep going until someone ends them. They still pause when nobody is there, and keep their memory. Set a concurrent-run limit too.",
  MAX_WAIT_LABEL: "Longest wait for a decision",
  MAX_WAIT_HINT:
    "How long a run may keep a request open (a push, a tool call, a new site, a sign-in) before it's refused. Tool calls wait at most 27 hours.",
  DEFAULT_WAIT_LABEL: "Default wait",
  USER_CHANGES_LABEL: "People may change their run's end and wait",
  USER_CHANGES_HINT:
    "Anyone can extend within the limit. This also lets them shorten it, choose no end, and change the wait.",
  PAUSE_IDLE_LABEL: "Pause a run nobody is using after",
  PAUSE_IDLE_HINT:
    "No typing, no network traffic (downloads in progress count), and a quiet CPU. Leave blank to pause only runs waiting for a decision.",
  // The editor's unit picker has no visible label of its own; this is its
  // accessible name, so it never shares the input's.
  UNIT_PICKER_LABEL: (label: string) => `${label}: unit`,
} as const;

// The units a run-limit duration is written in, largest first — the packet's
// own examples ("30 days", "8 hours", "30 minutes"), plus seconds for a value
// only the API can produce. The chip below and the editor's unit picker share
// this one table.
export const RUN_LIMIT_UNITS = [
  { sec: 86400, one: "day", many: "days" },
  { sec: 3600, one: "hour", many: "hours" },
  { sec: 60, one: "minute", many: "minutes" },
  { sec: 1, one: "second", many: "seconds" },
] as const;

export type RunLimitUnit = (typeof RUN_LIMIT_UNITS)[number];

// runLimitUnit is the largest unit a seconds value is a whole number of — so
// 1800 reads "30 minutes", never "1 hour" or "0 hours".
export function runLimitUnit(sec: number): RunLimitUnit {
  return RUN_LIMIT_UNITS.find((u) => sec % u.sec === 0)!;
}

function humanizeRunLimitSec(sec: number): string {
  const u = runLimitUnit(sec);
  const n = sec / u.sec;
  return `${n} ${n === 1 ? u.one : u.many}`;
}

// setsRunLimits is whether a profile sets ANY of the seven run-limit fields —
// not just the three runLimitsChip names. A profile with only a default end
// still ends every run, so the Limits column must not read "None" for it (the
// R4/F032 class: a limit that binds while the list says there is none).
export function setsRunLimits(l: RunLimits): boolean {
  return !!(
    l.max_end_ahead_sec ||
    l.default_end_sec ||
    l.allow_no_end ||
    l.max_wait_sec ||
    l.default_wait_sec ||
    l.user_changes_limits ||
    l.pause_idle_after_sec
  );
}

// runLimitsChip composes the profiles-list summary chip the packet's
// "Summary chip" line previews ("Ends within 30 days · waits up to 8 hours ·
// people may change these") — the same "category · value" join MEMBER.GS_CHIP
// uses. Only the fields actually SET contribute a clause (0/false is "no
// limit" everywhere else in this module, and a clause claiming a bound that
// doesn't exist would be a lie); null when the profile sets none of the three.
// Whether the list reads "None" is setsRunLimits' call, not this one's.
export function runLimitsChip(l: RunLimits | undefined): string | null {
  if (!l) return null;
  const parts: string[] = [];
  if (l.max_end_ahead_sec) parts.push(`Ends within ${humanizeRunLimitSec(l.max_end_ahead_sec)}`);
  if (l.max_wait_sec) parts.push(`waits up to ${humanizeRunLimitSec(l.max_wait_sec)}`);
  if (l.user_changes_limits) parts.push("people may change these");
  return parts.length ? parts.join(" · ") : null;
}

// ---- deny-f4 (mock packet M10 S4): the Request access remedy beside a policy refusal.
// request_text is shown verbatim and has no key.
export const POLICY_REMEDY = {
  OWNER: (owner: string) => `Owned by ${owner}`,
  LINK: SIGNIN_HELP_LINK_LABEL,
  EMAIL: (address: string) => `Email ${address}`,
  SEP: " · ",
} as const;

// ---- the New Run rail's Autonomy section + the run header (new-run-rail.tsx
// / run-detail-summary-header.tsx) ----
export const AUTONOMY_RAIL = {
  HEADING: "Autonomy",
  NO_CAP: "Your organization's profile sets no autonomy rubric, so nothing caps this run.",
  NO_PROFILE: "No governance profile applies to you, so nothing caps this run.",
  DERIVED_HOLD_NOTE: "Every tool call in this run will wait for your confirmation.",
  PROFILE_LINE: (p: string) => `From the ${p} governance profile.`,
} as const;

// Per-cause fragments — the single source both AUTONOMY_BOUND's one-cause
// sentences and autonomyBoundSentence's tied-cause composition read from, so
// the two can never say something different about the same row.
const AUTONOMY_BOUND_DETAIL: Record<AutonomyBoundKey, { dimension: string; detail: string }> = {
  egress_open: { dimension: "network reach", detail: "it can reach hosts beyond the baseline" },
  egress_reviewed: { dimension: "network reach", detail: "new hosts are approved on first use" },
  egress_sealed: { dimension: "network reach", detail: "baseline hosts only" },
  secrets_powerful: { dimension: "secrets", detail: "it carries a credential that can write" },
  secrets_baseline: { dimension: "secrets", detail: "it carries credentials, none of them write-capable" },
  secrets_none: { dimension: "secrets", detail: "it carries none" },
  confinement_cc1: { dimension: "barrier", detail: "Fence, confinement class CC1" },
  confinement_cc2: { dimension: "barrier", detail: "Wall, confinement class CC2" },
  confinement_cc3: { dimension: "barrier", detail: "Vault, confinement class CC3" },
  self_defined_component: { dimension: "custom components", detail: "your governance profile limits runs that use components you defined" },
  // The org's cap on runs that use a component the launcher defined; the Go
  // reason names it "your organisation's rule for runs that use your own custom components".
  custom_component: { dimension: "custom components", detail: "your organisation limits runs that use components you defined" },
};

// One sentence per cause — frozen, byte for byte, from the mock round's
// strings table. What the rail renders when bound_by carries exactly one
// cause (the common case: only one axis actually bound the level).
export const AUTONOMY_BOUND: Record<AutonomyRubricRowKey, string> = Object.fromEntries(
  AUTONOMY_RUBRIC_ROW_KEYS.map((k) => [
    k,
    `Bound by this run's ${AUTONOMY_BOUND_DETAIL[k].dimension}: ${AUTONOMY_BOUND_DETAIL[k].detail}.`,
  ]),
) as Record<AutonomyRubricRowKey, string>;

function joinAnd(items: string[]): string {
  if (items.length <= 1) return items[0] ?? "";
  return `${items.slice(0, -1).join(", ")} and ${items[items.length - 1]}`;
}

// A cause's own detail can carry a comma of its own (confinement's "Fence,
// confinement class CC1"), so joining multiple details with plain ", " reads
// ambiguously about where one detail ends and the next begins — a three-way
// tie could read as four comma-separated fragments. Semicolons disambiguate
// unconditionally, so a tied detail list uses them instead of joinAnd's
// comma-plus-"and" shape.
function joinDetails(items: string[]): string {
  if (items.length <= 1) return items[0] ?? "";
  return items.join("; ");
}

// autonomyBoundSentence composes AutonomyResolution.bound_by into the rail's
// one sentence — ruling 1 (#96 review): every tied cause is named, never just
// bound_by[0]. A single cause renders AUTONOMY_BOUND's frozen sentence
// unchanged; a tie composes across the fragments so the dimensions and their
// details each read as their own list rather than retyping a sentence per
// combination (nine rows tie in at most 2^3 - 1 = 7 shapes — a table would
// have to enumerate all of them and would still drift from AUTONOMY_BOUND the
// day a fragment's wording changes).
export function autonomyBoundSentence(causes: AutonomyBoundKey[]): string {
  if (causes.length === 0) return AUTONOMY_RAIL.NO_CAP;
  if (causes.length === 1) {
    const only = AUTONOMY_BOUND_DETAIL[causes[0]];
    return `Bound by this run's ${only.dimension}: ${only.detail}.`;
  }
  // Two causes can share a dimension (the profile's and the organisation's cap on custom components): name it once.
  const dims = [...new Set(causes.map((c) => AUTONOMY_BOUND_DETAIL[c].dimension))];
  const details = causes.map((c) => AUTONOMY_BOUND_DETAIL[c].detail);
  return `Bound by this run's ${joinAnd(dims)}: ${joinDetails(details)}.`;
}
