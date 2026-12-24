/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Run cockpit (/runs/:id) — the terminal-first live-run screen. Every string
// the redesign introduces lands HERE first, so the four Terminal states and the
// evidence widgets can't drift into inventing their own vocabulary.
import { RUN_WAIT } from "./run-wait";

export const RUN_COCKPIT = {
  // --- Terminal widget, four states (design board 2d) ---
  // 1. You hold the PTY.
  driving: "you are driving",
  // There is deliberately no "drivingHint" here. One existed, unreferenced,
  // advertising "⇧⌘F for real fullscreen" — nothing binds that chord; fullscreen
  // is the header button only. A hint for a shortcut that does not exist is
  // worse than no hint, and an unrendered string is a trap waiting for someone
  // to render it. Add it back the day the chord is actually wired.
  // 2. Someone else holds it. Attach is a SHARED tmux session, so this state
  // needs its own words — without them, a second attacher just competes for
  // the same PTY silently.
  heldBy: (principal: string) => `held by ${principal}`,
  watchingReadOnly: "watching read-only — keystrokes go nowhere",
  // Does NOT assert a transport. The holder's source is on the wire
  // (AttachHolder.source, "web" | "ssh") — "from a CLI" would be wrong for the
  // very common case of a second browser tab or another operator's console,
  // sending people hunting for a terminal window that does not exist.
  heldHint:
    "Someone else is driving this session. You can watch it live, or take it from them — they get told, and it lands in the audit trail.",
  // Where the transport IS known, say it — it is the one detail that tells an
  // operator where to go look.
  heldBySource: (source: string) =>
    source === "ssh" ? "attached over SSH" : source === "web" ? "attached from a browser" : "",
  // The DISPLACED case is not the same sentence. heldHint says "someone is
  // already driving" — true when you arrive second, false and confusing when
  // you were driving and got taken over. This one describes what actually
  // happened, and says the session is intact: tmux survives, so reclaiming it
  // costs nothing but a click.
  displacedHint: (principal: string) =>
    `${principal} took over this session. Nothing was lost — the terminal is still running, and you can take it back.`,
  // Same event, but a proxy ate the close reason so we cannot name who did it.
  // It must NOT fall through to heldHint, which offers to "watch it live" and
  // "take it from them" — the socket is closed and there is no named principal
  // to take it from, so both halves of that sentence would be false.
  displacedUnknownHint:
    "Your session was taken over. Nothing was lost — the terminal is still running; reconnect to take it back.",
  takeOver: "Take over",
  // Deliberately concrete about the consequence: take-over ENDS someone's
  // session. Mirrors the confirm-required deny in live-approvals.tsx — NOT
  // "irreversible" (a deny can re-raise at `once` scope and can always be
  // undone in the workspace's egress settings at `always` scope), just a
  // consequential action that deserves a stop, same as this one.
  takeOverConfirm: (principal: string) =>
    `${principal} is driving this session now. Taking over disconnects them and records you as the holder in the audit trail.`,
  // 3. No PTY to type into — the agent drives.
  autonomous: "autonomous — the agent drives",
  // 3b. Same pane, exec task mode: a shell command ran with NO agent harness
  // (task_mode is audit-only, createRequestFromAudit) — "the agent drives" would be
  // false five ways on a run whose form said "No agent, no model".
  execNoHarness: "exec — shell command, no agent harness",
  // 4. Terminal state: the pane becomes the replay surface in place.
  finishedReplay: "run finished · replay",
  // The in-place replay pane's two empty states live HERE because the same
  // two facts are already stated by the Recording tab (states.tsx /
  // recording.tsx) — a second copy is exactly how a trailing period or a
  // dropped explanation of when a recording is produced would drift between
  // them.
  recordingLoading: "Loading the captured session…",
  recordingDisabled: "Session recording is disabled on this deployment",
  recordingMissing:
    "This run has no captured terminal session. A recording is produced once an agent process runs in the sandbox.",
  // A macOS VM run: a recording appears when a console or SSH terminal on it closes, or when a task's
  // agent finishes (its output is saved as one). An interactive run has no agent, so no agent clause.
  recordingMissingMacOS: "This run has no recording yet. One appears when a console or SSH terminal on this run closes, or when a task's agent finishes.",
  recordingMissingMacOSInteractive: "This run has no recording yet. One appears when a console or SSH terminal on this run closes.",
  // A finished run with nothing listed: not "yet", and not a claim about why.
  recordingNoneForRun: "No recording is available for this run.",
  // The THIRD fact: a fetch that FAILED establishes nothing about the run, so
  // it must not be reported as "this run has no recording". Same sentence the
  // Recording tab already shows
  // for the same failure (run-detail.tsx's RecordingTab) — hoisted here so the
  // two cannot drift, exactly like the two above it.
  recordingError: "Couldn't load this run's recording.",
  recordingStale: "Couldn't refresh. Showing this recording as last loaded; it may be missing its end.",

  // --- Evidence widgets ---
  // Same eligibility framing as the full Credential grants card, tightened for
  // a 400px rail. Grants are what the run MAY request — never live credentials.
  // It names no single delivery: an env or file secret, or a resident git_pat,
  // is readable in the sandbox, so a "minted, never seen" line would be false
  // for those grants.
  credentialsEligibility:
    "What this run may request. Most credentials are added at the proxy; the kind says whether one is readable inside the sandbox.",
  credentialDetails: "Details",
  // A metric the sandbox did not report. gVisor (Vault) presents a synthetic
  // procfs/sysfs and may withhold the cgroup files entirely — saying so is the
  // honest answer; rendering 0 would claim the sandbox is using no memory.
  metricUnavailable: "not available on this barrier",
  // #3924: a macOS VM's numbers come from inside the guest, for the whole VM, and memory's second number is what
  // the VM was given. Display only; nothing acts on them.
  sandboxGuestReported: "Reported by the macOS guest, for the whole VM. Memory is in use / the VM's allocation.",
  // RL-13 (long-holds design rev 4 §8): the Sandbox widget's disk row turns
  // this color/text on at >=80% of disk_cap_bytes — which the backend sends
  // ONLY when the deployment's driver actually enforces a disk cap, so this
  // string is never shown against a number nothing binds.
  diskNearCap: "Nearing its disk cap",
  // Follows disk_written_bytes when the Sandbox widget has no disk-used reading
  // to show: that number is every byte ever written, not space occupied now.
  diskWrittenSuffix: "written",
  // The workspace has no git work tree, so there is no diff to state. NAMES the
  // directory that was inspected when the daemon reports one: the mount target
  // is configurable per workspace source, so a bare "not a git repository"
  // cannot be told apart from "we looked in the wrong place" — and that
  // mistake is otherwise completely silent.
  // git ran and failed for a reason that is not "no work tree" — most often it
  // is not installed in the sandbox image. Names the path but does NOT assert
  // anything about the workspace, because we genuinely do not know.
  vcsUnknown: (path?: string) =>
    path
      ? `Couldn't read a diff at ${path} — git didn't run there. Check the sandbox image.`
      : "Couldn't read a diff — git didn't run in this sandbox. Check the sandbox image.",
  noVcs: (path?: string) =>
    path
      ? `No git repository at ${path} — there's no diff to show.`
      : "This workspace isn't a git repository — there's no diff to show.",
  // The substrate has no exec channel, so neither evidence read can run.
  execUnsupported: "This runner doesn't let Wardyn look inside its sandbox.",
  // Empty/degraded states shared by the two POLLING evidence widgets. They live
  // here rather than as per-file consts because both widgets need the same two
  // sentences — a duplicated literal in each file is exactly the drift this
  // module exists to prevent.
  noFilesChanged: "No files changed yet.",
  noSandboxYet: "No sandbox for this run yet.",
  // The OTHER 409: a finished run whose sandbox was torn down. Two strings for
  // two opposite facts — "yet" on a run that ended days ago read as a promise.
  sandboxGone: "This run has finished — its sandbox is gone.",
  // A transient poll failure. Deliberately not an error banner: both widgets
  // keep their last-good data on a background poll blip (the run screen's own
  // rule — see the load() catch in run-detail.tsx), so this is a quiet note,
  // not an alarm.
  loadError: "Couldn't load right now.",
  filesTruncated: "Showing a partial list — more files changed than are shown here.",

  // --- Rename (#1197 L2) ---
  // Canon strings, design.md §2.1's "Rename (run page)" row — byte-exact,
  // including the toast: it says only the TITLE changed, since the agent's
  // task is the fact a rename could otherwise be misread as touching.
  rename: "Rename",
  renamed: "Renamed. Only the title changed; the agent's task is the same.",

  // --- Command bar ---
  // The pending-approval chip. Two forms, because they are two different facts:
  // an approval merely queued vs. one that is HOLDING the sandbox right now
  // (a wait_for_review first-use gate — the connection is parked until someone
  // decides). Only the second earns the urgency, and the command bar is the one
  // place that fact is visible without scrolling or clicking.
  // Split into run-wait.ts (#498) — see that file's comment. Spread rather
  // than retyped so this stays the one definition.
  ...RUN_WAIT,
  // Phase-2 layout controls (the canvas + its edit-mode toolbar).
  layoutPreset: (preset: string) => `layout: ${preset}`,
  layoutPresets: "Layout preset",
  addWidget: "Add widget",
  editLayout: "Edit layout",
  editing: "Editing layout",
  resetLayout: "Reset to default",
  doneEditing: "Done",
  // Layout changes save themselves; these say where that stands. A failed write stays on screen, with a retry.
  layoutSaving: "Saving layout…",
  layoutSaved: "Layout saved",
  layoutRetry: "Retry",
  // Honest, not an error: the deployment's store cannot persist layouts (the
  // endpoint 501s), so the arrangement is real but session-scoped. Said ONCE,
  // inline in the toolbar — never a toast per drag.
  // THIS attempt failed and the next may not — distinct from layoutNotPersisted,
  // which is a permanent fact about the deployment.
  layoutSaveFailed: (preset: string) => `${preset} layout wasn't saved.`,
  layoutNotPersisted:
    "This deployment can't store layouts — your arrangement lasts for this session.",
  removeWidget: (label: string) => `Remove ${label}`,
  // The terminal tile's edit handle on an autonomous run, where the pane is headed Output (terminal-notice.tsx).
  outputPane: "Output",

  // --- Focus mode (design board 2c) ---
  enterFocus: "Focus",
  exitFocus: "Exit focus",
  // The dock's rail is a widget switcher, so its accessible name says which
  // widget each button shows — see DOCK_BUTTON below.
  dock: "Widget dock",
  closeDock: "Close the widget dock",
  showWidget: (label: string) => `Show ${label}`,
  // The control in a tile's header that opens the same widget in a large view (aria-label and tooltip).
  expandWidget: (label: string) => `Expand ${label}`,
  // Bottom strip. The three counts are the SAME facts the Egress and
  // Credentials widgets state, said as text you can read without opening
  // anything — which is the whole point of the strip on this board.
  egress: "egress",
  allow: (n: number) => `${n} allow`,
  held: (n: number) => `${n} held`,
  deny: (n: number) => `${n} deny`,
  failed: (n: number) => `${n} failed`,
  heldEarlier: (n: number) => `${n} held earlier`,
  credentials: "credentials",
  // Grants are ELIGIBILITY (what the run MAY request), never live credentials —
  // the same distinction credentials.tsx makes. Only a credential.mint audit
  // event with outcome "success" is a real issued credential.
  eligible: (n: number) => `${n} eligible`,
  brokered: (n: number) => `${n} brokered`,
  /** A QUEUED run's hero (the owner-approved mock): the title, then one line of place, wait and give-up. */
  queuedTitle: "Queued",
  queuedLine: (place: string, since: string, givesUp: string) => `You are ${place} · ${since} · ${givesUp}`,
  queuedSince: (time: string) => `waiting since ${time}`,
  queuedJustJoined: "just joined the line",
  queuedGivesUpIn: (wait: string) => `gives up in ${wait}`,
  queuedGivesUpAt: (time: string) => `gives up at ${time}`,
  /** The counts while part of the run's audit trail is missing: a very long trail's middle, or a read that failed. */
  countsFloor: "at least",
  countsFloorTitle: "Some of this run's audit events aren't loaded here, so the counts may be low.",
  egressIncomplete: "Some of this run's audit events aren't loaded here, so outbound connections may be missing.",
  /** Under the run's Audit tab while its trail is not whole: its middle is left out, or its newest page could not be read. */
  auditGapNote: (first: number, newest: number) =>
    newest > 0
      ? `Showing the first ${first} and the newest ${newest} events for this run. Events between them may be missing.`
      : `Showing the first ${first} events for this run. Later events couldn't be loaded.`,
  auditLoadError: "Couldn't load this run's audit events.",
  // Only the shortcuts this file actually binds. ⌘K (no command palette
  // exists) and ⌘1..4 (the tabs belong to run-detail-command-bar.tsx) are on
  // the board's strip and deliberately absent here: a hint that lies is worse
  // than no hint. Esc is the terminal's, so the strip shows the terminal's own leave chord.
  //
  // M3: the same two hints, as two labelled key chips rather than one run of
  // text — the key itself is drawn by Kbd (kbd.tsx), which spells the modifier
  // for the platform, so only the LABEL is copy. Same words, split at the
  // separator they already had.
  shortcutDock: "dock",
  shortcutExitFocus: "exit focus",
  // #3038 (R6RUN, approved 2026-10-20): the Overview's four status tiles. The labels are the widgets' own names;
  // "None yet", "Not inspectable" and "Not available" are the tile values when there is nothing to read.
  // A real reading is the bare count (Files) or percent (Sandbox); the sheet shows no unit words.
  tilesLabel: "Run status",
  tileEgress: "Egress",
  tileFiles: "Files",
  tileSandbox: "Sandbox",
  tileCredentials: "Credentials",
  tileNoneYet: "None yet",
  tileUnknown: "Unknown",
  tileNotInspectable: "Not inspectable",
  tileNotAvailable: "Not available",
  tileFilesCount: (n: number) => `${n}`,
  tileCredentialsValue: (eligible: number, minted: number, floor = false) => `${eligible} eligible · ${floor ? "at least " : ""}${minted} minted`,
} as const;

// The run page's VM desktop tile and identity card (run-surfaces review).
export const RUN_VM_PAGE = {
  gatewayUnknown: "Couldn't check whether the desktop gateway is on.",
  tryAgain: "Try again",
  // The strip above a macOS VM run's terminal while its setup runs (macos_preparing).
  settingUp:
    "Setting up this run: cloning the repository and installing the agent's tools. You can use the terminal now. The work folder fills in when setup finishes.",
  diskKeptNextStep: "It still takes room on this Mac. Tell the Mac's owner so they can remove it.",
  machineLabel: "Machine",
  machineMacOS: "macOS VM",
  machineLinux: "Linux VM",
  machineWithBase: (kind: string, base: string) => `${kind} · ${base}`,
  startedLabel: "Started",
  startedByLabel: "Started by",
} as const;

// #125 — the run page's own launch-advisory block. A launch that answers 2xx
// always navigates here in the same tick (use-launch.ts), carrying any
// advisory `warnings[]` as router state; this is where they land, in the New
// Run rail's own advisory-block shape. LAUNCH_WARNING_TITLE is deliberately
// NOT re-declared here — it is AGENTS.LAUNCH_WARNING_TITLE
// (workspace-providers-copy.ts), reused verbatim so the two surfaces can never
// spell "launched with a warning" two different ways.
export const RUN_DETAIL = {
  // Router state dies on reload — this says so, rather than letting the note
  // simply vanish with no explanation. The durable record stays the
  // run.create audit row's own clamp warnings (see the Audit tab).
  LAUNCH_WARNING_EPHEMERAL: "This note goes when you reload. The run's audit trail keeps it.",
  LAUNCH_WARNING_DISMISS: "Dismiss",
} as const;

