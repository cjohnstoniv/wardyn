/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Copy for the assistant: the Settings card, the person's list of providers it may use, and the one line
// that says why the assistant is not available. A {name} is filled in by the function that holds it.

export const ASSISTANT = {
  // ---- the unavailable line, one reason per state ----
  DRAFT_WITH_AI: "Draft with AI",
  OFF: "The assistant is off for your organisation.",
  OFF_LINK: "Turn it on in Settings",
  UNIT_DENIES: (provider: string) => `Your unit doesn't allow ${provider}, the assistant's model provider.`,
  NOT_CONNECTED: (provider: string) => `Connect your own credential for ${provider} to use the assistant.`,
  PROVIDER_ERROR: (provider: string) => `${provider} didn't answer. Your draft is kept. Try again in a moment.`,
  KIND_NEVER_SENT: (kind: string) => `Your organisation keeps ${kind} away from the assistant.`,
  TRY_AGAIN: "Try again",
  NO_PROVIDER: "No model provider can serve the assistant yet.",
  AT_RUN_LIMIT: "You're at your run limit. End a run to start the assistant.",

  // ---- Settings card ----
  TITLE: "AI assistant",
  LEAD: "Wardyn has no model and shares no credential for the assistant. You mark which providers on the list above may serve it; each person connects their own credential for one, and it is stored for them alone. The assistant drafts and explains; people save, propose and approve.",
  PURPOSES: "Purposes",
  COMPOSE: "Compose",
  COMPOSE_HINT: "Drafts runs, unit changes and templates from a chat.",
  REVIEW: "Review",
  REVIEW_HINT: "Explains a change waiting for approval when the person viewing it asks. It never approves.",
  PURPOSES_OFF: "Each purpose is off until you turn it on.",
  MAY_SERVE: "May serve the assistant",
  COL_PROVIDER: "Provider",
  COL_MODELS: "Models",
  LOCAL_NOTE: "A local model server keeps everything inside your network.",
  UNITS_DENY: "Units can deny a marked provider for their own people with their model provider deny list. They can't add one.",
  RUN_HISTORY: "Send run history as host counts",
  RUN_HISTORY_HINT: "Host, count and decision for the last 30 days of runs the person may read. Never prompts, output or files.",
  BUILD_FILES: "Build files the server may fetch",
  BUILD_FILES_LEAD: "Fixed by Wardyn, not a setting. Only for a repository draft, and only after a secret scan.",
  GROUP_CONTAINER: "Container and dev setup",
  GROUP_TOOLCHAIN: "Toolchain pins",
  GROUP_MANIFESTS: "Manifests",
  GROUP_LOCKFILES: "Lockfiles",
  FILES_CONTAINER: "Dockerfile, Containerfile, .devcontainer.json",
  FILES_TOOLCHAIN: ".tool-versions, .nvmrc, .python-version, .ruby-version, mise.toml, rust-toolchain.toml, global.json, runtime.txt",
  FILES_MANIFESTS: "package.json, go.mod, Cargo.toml, pyproject.toml, requirements.txt, Pipfile, composer.json, pom.xml, pubspec.yaml",
  FILES_LOCKFILES:
    "package-lock.json, yarn.lock, pnpm-lock.yaml, go.sum, Cargo.lock, poetry.lock, pdm.lock, uv.lock, Pipfile.lock, Gemfile.lock, composer.lock, mix.lock, pubspec.lock",
  BUILD_PROGRAMS:
    "Dockerfile and Containerfile are build programs, kept on purpose: the image is the point. Other build programs (Gradle build and settings files, mix.exs, Gemfile) are left out, as are files that often hold registry credentials (Maven settings.xml, .yarnrc.yml, .npmrc), compose files, CI files and Makefiles.",
  ALSO_SENT: "Also sent: these build files for a repository draft, and on review the change under review, labelled untrusted.",
  NEVER_SENT: "Never sent to the assistant",
  ADD_KIND: "Add a kind",
  REMOVE_KIND: (kind: string) => `Remove ${kind}`,
  ALWAYS_ON: "Always on",
  REDACTION:
    "Policy text is cut to what the person may read, at most the security tier, and mount sources are never sent. People named in that text become Person A, Person B, put back only in the person's browser. What a person types in the chat is sent as they type it.",
  SAVE: "Save assistant settings",

  // A provider that cannot serve the assistant shows its reason and no checkboxes.
  CANNOT_SERVE: "This provider can't serve the assistant yet.",
  BEDROCK: "Bedrock providers can't serve the assistant, because Wardyn can't inspect their prompts.",
  DEFERS_INSPECTION: "This provider leaves prompt inspection to its gateway, so it can't serve the assistant.",

  SAVED_TOAST: "Assistant settings saved.",
  SAVE_FAILED: "Couldn't save the assistant settings.",
  LOAD_FAILED: "Couldn't load the assistant settings.",

  // ---- a person's own list of providers ----
  MARKED: "Marked for the assistant",
  CONNECT_HINT:
    "The assistant uses your own credential for this provider. Wardyn's proxy adds it to the assistant's run; it never enters the sandbox.",
  DENIED_BY_UNIT: "Denied by your unit",

  // ---- the composer: what will be sent ----
  COMPOSER_TITLE: "AI composer",
  PREVIEW_TITLE: "What will be sent",
  PREVIEW_LEAD: (provider: string) =>
    `This is what ${provider} receives with your first message. Policy text is cut to what you may read, at most the security tier; people named in it become Person A, Person B. What you type is sent as you type it.`,
  // The harness's own additions, shown under the lead.
  PREVIEW_ADDITION:
    "Wardyn adds its own instructions and list of tools. Later answers may read more of the kinds of data shown here through Wardyn's read-only tools, never anything on the Never sent list.",
  // The label on a section whose text the model is told to read as data.
  UNTRUSTED: "Untrusted",
  NEVER_SENT_HEADING: "Never sent",
  NEVER_SECRETS: "Secret values",
  NEVER_CREDENTIALS: "Credential values",
  NEVER_SOURCE_FILES: "Source files",
  NEVER_AUDIT: "Audit trails",
  NEVER_MOUNTS: "Mount sources",
  NEVER_ROWS: "Per-run or per-person rows",
  KINDS_KEPT_AWAY: (kinds: string) => `Kinds your organisation keeps away: ${kinds}`,
  START: "Start",
  // Shown above the preview again after the records or the serving provider changed.
  PREVIEW_CHANGED: "What will be sent changed. Check it again.",

  // ---- the composer: starting ----
  STARTING: "Starting assistant…",
  RUN_POLICY: (provider: string) =>
    `The assistant runs as a run under your name, with a policy Wardyn writes: no mounts, no workspace, egress only to ${provider}, the harness's built-in tools off, and only Wardyn's read-only tools. Prompt inspection is always on, and its token use is counted.`,
  OPEN_RUN: "Open the assistant's run",
  FETCHING: "Fetching build files…",
  FETCH_LINE: "Only names on the fixed list, with your git access, secret-scanned before the assistant starts.",

  // ---- the composer: the chat and the draft ----
  PROVIDER_CHIP: (provider: string) => `Drafting with ${provider}`,
  CHAT_PLACEHOLDER: "Describe what the run needs…",
  SEND: "Send",
  PART_PROPOSED: "Proposed",
  DRAFT_LEAD: "The editor holds your draft. The assistant proposes parts; nothing is in the draft until you accept it.",
  LEFT_OUT: (host: string, unit: string) =>
    `Left out ${host}: the ceiling for unit ${unit} doesn't allow it, so a run could never reach it. The rest of the draft is as proposed.`,
  // The chat's end control, and what a collapsed tool line opens to.
  END: "End",
  ARGUMENTS: "Arguments",
  TOKENS_USED: "Tokens used",

  // ---- the composer: the tool trail and its audit fields ----
  TOOL_CALLS: "Tool calls",
  DRY_RUN: "Dry run · read-only",
  AUDIT_PERSON: "Person",
  AUDIT_PURPOSE: "Purpose",
  AUDIT_MODEL: "Model",
  AUDIT_PROMPT_DIGEST: "Prompt digest",
  AUDIT_OUTPUT_DIGEST: "Output digest",
  AUDIT_TOOLS: "Tools called",
  AUDIT_LINKED: "Linked change",
  TRANSCRIPT_KEPT: "The full transcript is kept with the assistant's run, under normal run retention.",

  // ---- the composer: 390 px ----
  DRAFT_BAR: (lines: number, left: number) => `Draft · ${lines} lines · ${left} left out`,
  SHOW_DRAFT: "Show draft",
  // Closes the full-height draft sheet.
  HIDE_DRAFT: "Back to chat",

  // ---- the composer: ending ----
  // The wording when a session has ended, and the way back to the first step.
  ENDED: "The assistant has ended this conversation. Your draft is kept.",
  START_AGAIN: "Start again",
  // The relay could not offer the model its tools.
  TOOLS_UNAVAILABLE: "The assistant can't use its tools on this server yet, so it stopped.",
  // The chat could not read the session's updates and stopped trying; Reconnect reads on from where it was.
  UPDATES_STOPPED: (why: string) => `Updates from the assistant stopped. ${why}`, // PROPOSED
  RECONNECT: "Reconnect", // PROPOSED

  // ---- the composer editor: parts, checks, left-out hosts and the repository step ----
  // Each string below is marked PROPOSED until the mock check records its decision.
  PART_ACCEPT: "Accept", // PROPOSED
  PART_DISCARD: "Discard", // PROPOSED
  PART_ACCEPTED: "Accepted", // PROPOSED
  PART_EDITED: "Edited by you", // PROPOSED
  PART_FROM_BUILD_FILE: "From a build file (unverified)", // PROPOSED
  PART_EDIT_DONE: "Done", // PROPOSED: not on the board
  PART_EDIT_INVALID: "That isn't valid JSON.", // PROPOSED: not on the board
  PART_EDIT_LIST: "That must be a list.", // PROPOSED: not on the board
  PART_EDIT_OBJECT: "That must be an object.", // PROPOSED: not on the board
  PART_EDIT_VALUE: "That must be one value: text, a number, or true or false.", // PROPOSED: not on the board
  DOMAIN_ENTRY_BAD: (h: string) =>
    `"${h}" is not a host the proxy can match. Write a name like example.com, *.example.com, or an IP address, each with an optional :port.`, // PROPOSED: not on the board
  RULE_HOST_WILDCARD: (h: string) => `"${h}": a rule names one exact host, never a wildcard.`, // PROPOSED: not on the board
  RULE_HOST_BAD: (h: string) => `"${h}": a rule's host is a lower-case host name or an IPv4 address, with no port, path or trailing dot.`, // PROPOSED: not on the board
  DEFAULT_FILLED: (field: string) => `The server filled in its own default for ${field}, which your draft does not set.`, // PROPOSED
  REVIEW_HELD_LEFT_OUT: "A host in your draft is left out by your ceiling. Take it out of the draft before you review the run.", // PROPOSED
  REVIEW_HELD_FIELD: (field: string) => `The server narrowed or refused ${field} in your draft. Change it or take it out before you review the run.`, // PROPOSED
  REVIEW_HELD_CHECKING: "Review opens once the checks have answered valid for this draft.", // PROPOSED
  CHANGED_SINCE: "Changed since the assistant's proposal", // PROPOSED
  YOU_CHANGED: (field: string) => `You changed ${field}. Checked again.`, // PROPOSED
  YOU_CHANGED_PENDING: (field: string) => `You changed ${field}.`, // PROPOSED: not on the board
  CHECKS: "Checks", // PROPOSED
  VALID: "Valid", // PROPOSED
  WITHIN_CEILING: "Within your ceiling", // PROPOSED
  WIDENS_DETAIL: (field: string, n: number) => `${field}: ${n} added`, // PROPOSED
  HELD_FOR: (n: number) => `Saving will be held for ${n} approvals.`, // PROPOSED
  ASK_ADMIN: "Ask an admin to allow this host", // PROPOSED
  ADMIN_ONLY: (unit: string, n: number) =>
    `Only an admin can add a host to a unit's ceiling, and people can't request one yet. Ask an admin of unit ${unit}; their change will be held for ${n} approvals.`, // PROPOSED
  REPO_WORKSPACE: "Workspace", // PROPOSED: not on the board
  REPO_SOURCE: "Repository", // PROPOSED: not on the board
  FETCH_BUILD_FILES: "Fetch build files", // PROPOSED
  // PROPOSED: the server reads from a repository in the person's workspace.
  FETCH_EXPLAIN:
    "Before the assistant starts, the server fetches only build files on a fixed list of names (manifests, lockfiles, Dockerfile) from a repository in your workspace, and checks them for known secret formats. The assistant gets no clone, no git credential and no push. Source files never reach it.",
  SEND_FILES_TITLE: (n: number, provider: string) => `Send these ${n} files to ${provider}?`, // PROPOSED
  SEND_FILES: "Send files", // PROPOSED
  FILES_SKIPPED: "Skipped", // PROPOSED: not on the board
  FILES_HELD_BACK: "Held back", // PROPOSED: not on the board
  FILE_BYTES: (n: number) => `${n} bytes`, // PROPOSED: not on the board
  // Saving a unit change or a template: the person's own button, on today's route.
  DRAFTED_WITH_AI: "Drafted with AI", // PROPOSED
  PROPOSE_CHANGE: "Propose change", // PROPOSED
  CANT_SAVE: "The assistant can't propose, save or approve. Only you can, from here, through this linked chat.", // PROPOSED: reworded from the board
  SAVED: "Saved.", // PROPOSED: not on the board
  // Replaying the last 30 days of runs under the draft's host rules.
  SIMULATE: "Simulate", // PROPOSED
  SIMULATE_LEAD: "The last 30 days of runs in units you can read, from their recorded egress decisions, as counts. Nothing runs again.", // PROPOSED
  SIMULATE_SLOW: "This can take a while.", // PROPOSED: not on the board
  REPLAY_REFUSED: (n: number, runs: number, host: string) => `${n} of ${runs} runs would be refused at ${host} by this draft.`, // PROPOSED
  REPLAY_REFUSED_ANY: (n: number, runs: number) => `${n} of ${runs} runs would be refused by this draft.`, // PROPOSED: not on the board
  UNIT_MISSING: "This profile isn't in your list, so it can't be saved here.", // PROPOSED: not on the board
  UNIT_DELETED: "This unit was deleted since the draft began, so nothing was saved.", // PROPOSED: not on the board
  TEMPLATE_MISSING: "This template isn't in your list, so it can't be saved here.", // PROPOSED: not on the board
  TEMPLATE_AUDIENCE: "An update cannot move a template to another audience. Copy the template to publish it elsewhere.", // PROPOSED: not on the board
  TEMPLATE_KIND: "An update cannot make a template another kind. Save it as a new one instead.", // PROPOSED: not on the board
  UNIT_CHANGED: "This unit changed since the draft began. The draft is checked again against it, and nothing was saved. Save again once it has.", // PROPOSED: not on the board
  DRAFT_CHANGED: "The draft changed while it was waiting to be saved. Nothing was saved. Check it and save again.", // PROPOSED: not on the board
  NOTE_NOT_NEEDED: "It applied at once, so your note was not attached to a change.", // PROPOSED: not on the board
  NO_SESSION: "This draft isn't tied to an assistant session, so it can't be saved from here.", // PROPOSED: not on the board
  REPLAY_NONE: (runs: number) => `None of the ${runs} runs counted would be refused by this draft.`, // PROPOSED: not on the board
  REPLAY_NO_RULES: "This draft has no host rules to compare.", // PROPOSED: not on the board
  REPLAY_TRUNCATED: (counted: number, inScope: number) => `Only ${counted} of ${inScope} runs were counted.`, // PROPOSED: not on the board
  REPLAY_RUN: "Run", // PROPOSED
  REPLAY_OUTCOME: "Would have been refused", // PROPOSED

  // ---- the review page: the assistant for the person reading a change ----
  // Each string below is drawn on the change-review board and marked PROPOSED until the mock check records its decision.
  REVIEW_TITLE: "Review assistant", // PROPOSED: change-review board
  REVIEW_STAMP: (provider: string, time: string) => `for you · ${provider} · ${time}`, // PROPOSED: change-review board
  REVIEW_NOTE: "Suggestions only. The assistant never approves, rejects or edits. A person decides.", // PROPOSED: change-review board
  REVIEW_AUDIT:
    "Each answer gets an audit row: you, the provider, the model, digests of the question and answer, and the tools it called. The full conversation is kept with its run, for that run's retention.", // PROPOSED: change-review board
  REVIEW_AUDIT_LINK: "Open the audit rows", // PROPOSED: change-review board
  REVIEW_EXPLAIN: "Explain like I'm new", // PROPOSED: change-review board
  REVIEW_ASK_PLACEHOLDER: "Ask about this change…", // PROPOSED: change-review board
  REVIEW_TRY_ASKING: "Try asking", // PROPOSED: change-review board
  REVIEW_Q_REFUSED: "How many runs were refused at these hosts in the last 30 days?", // PROPOSED: change-review board
  REVIEW_Q_VAULT: "What does a Vault (CC3) floor change for runs?", // PROPOSED: change-review board
  REVIEW_Q_NARROWER: "Is there a narrower way to do this?", // PROPOSED: change-review board
  REVIEW_EMPTY:
    "Nothing has been asked yet. The assistant writes only when you ask, with your own credential for a provider your organisation marked for assistants.", // PROPOSED: change-review board
  REVIEW_READS: "Reads what you can read, never more than a security admin can.", // PROPOSED: not on the board (the board's longer line is reworded)
  REVIEW_CAN_BE_WRONG: "Answers can be wrong. Check the fields it cites.", // PROPOSED: change-review board
  REVIEW_SENT_TYPED: "What you type, as you type it", // PROPOSED: change-review board
  REVIEW_SENT_CHECKS: "Check results: the verdict, risk and dry-run counts", // PROPOSED: change-review board
  REVIEW_SENT_POLICY: "Policy text, cut at the security tier at most. Mount sources are never sent.", // PROPOSED: change-review board
  REVIEW_SENT_CHANGE: "This change: its diff, note, ticket and names, marked as untrusted", // PROPOSED: change-review board
  REVIEW_SENT_HISTORY: "Run history as counts per host and decision, last 30 days", // PROPOSED: change-review board
  REVIEW_NEVER_LIST: "Secret values, credentials, mount sources, source files, audit trails, and rows about single runs or people", // PROPOSED: change-review board
  // After a reload the creation answer that named the provider is gone, and no route reads it back.
  REVIEW_PROVIDER_GONE: "Provider not shown after a reload", // PROPOSED: not on the board
  REVIEW_ENDED: "The assistant has ended this conversation.", // PROPOSED: not on the board
  REVIEW_OPEN: "Ask the review assistant", // PROPOSED: not on the board
  REVIEW_CLOSE: "Close", // PROPOSED: not on the board

  // ---- the review page: the replay against past runs ----
  REPLAY_TITLE: (unit: string) => `Last 30 days of runs under ${unit}, replayed`, // PROPOSED: change-review board
  REPLAY_LEAD: "Each run's recorded egress decisions checked against the change. Nothing runs again.", // PROPOSED: change-review board
  // k is the number of hosts the change newly allows; with none, the sentence names no hosts.
  REPLAY_SENTENCE: (n: number, k: number, m: number) =>
    `${n} ${n === 1 ? "run" : "runs"} refused today${k > 0 ? ` at the ${k} new ${k === 1 ? "host" : "hosts"}` : ""} would be allowed; ${m} allowed today would be refused.`, // PROPOSED: change-review board
  REPLAY_TILE_RUNS: "runs in 30 days", // PROPOSED: change-review board
  REPLAY_TILE_ALLOWED: "runs refused today would be allowed", // PROPOSED: change-review board
  REPLAY_TILE_REFUSED: "runs allowed today would be refused", // PROPOSED: change-review board
  REPLAY_OWNER: "Run owner", // PROPOSED: change-review board
  REPLAY_STARTED: "Started", // PROPOSED: change-review board
  REPLAY_REFUSED_AT: (host: string) => `Refused at ${host}`, // PROPOSED: change-review board
  REPLAY_ALLOWED: "Allowed", // PROPOSED: change-review board
  // Every replay answer is counted with the proposed host rules alone (basis proposed_rules_only).
  REPLAY_BASIS: "Counted with the proposed rules only, not each run's other limits.", // PROPOSED: not on the board

  // ---- the review page: the chip on a change drafted in an assistant session ----
  DRAFTED_BY_PROPOSER: "Drafted with AI by the proposer", // PROPOSED: composer board
} as const;
