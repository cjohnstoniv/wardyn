/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Run-detail Output tab (mock packets M8 and M-O): every string the panel shows.
import { clockTime } from "../../../lib/format";

export const RUN_OUTPUT = {
  tab: "Output",
  eyebrow: "Output",
  sourceStdout: "Command output",
  sourcePane: "Last screen of this session",
  sourceRecording: "From recording",
  live: "live · refreshing",
  final: "final",
  capturedAt: (t: string) => `Captured ${clockTime(t)}`,
  copyLabel: "Copy output",
  emptyLive: "Nothing printed yet.",
  emptyFinal: "This run printed nothing.",
  globalsOnly:
    "Part of this capture was masked without this run's own secrets, so a secret given to this run may appear unmasked.",
  // Names no cause: the wire's gap flag carries none.
  captureGap: "Some or all of this run's output could not be recovered.",
  // A recording row says this in place of `incomplete`: final means capture
  // stopped updating, never that everything the run printed arrived.
  recordingRecovered: "Recovered from the available recording. Full output delivery could not be verified.",
  incomplete: "This capture may be missing its last lines.",
  // Offered once the automatic rechecks of an incomplete or gap capture are spent; one read per press.
  refresh: "Check again for the complete output",
  truncated: "Showing the end only — earlier output wasn't kept.",
  paneCaption:
    "This is the last screen of this session, not a full record. Wardyn captured it just before stopping the run, and the sandbox draws it, so read it as the sandbox's account.",
  loading: "Loading output…",
  cliHint: "Also from the CLI:",
  // The Overview pane keeps the Copy button, the agent filter and the source details in the tab.
  openTab: "Open the Output tab →",
  offTitle: "Run output is off on this deployment",
  // The env var renders mono at the call site: offDescPre + offEnvVar + offDescPost.
  offDescPre: "No run on this server keeps its output — set ",
  offEnvVar: "WARDYN_EXEC_OUTPUT_TAIL=true",
  offDescPost: " to turn it on.",
  savingTitle: "Saving this run's output…",
  savingDesc: "It shows here in a few seconds.",
  notKeptTitle: "No output kept for this run",
  notKeptDesc:
    "Runs that ended before this server kept output, or that it lost track of, have none to show.",
  expiredTitle: "This run's output has been deleted",
  expiredDesc: "This deployment deletes kept output after a set number of days.",
  erasedTitle: "This run's output was erased",
  erasedDesc: "It was removed at a person's erasure request and can't be restored.",
  interactiveTitle: "No last screen to show",
  interactiveDesc:
    "An interactive run keeps its last screen only when Wardyn stops it for you, and only the run's owner or an operator sees it.",
  interactiveNoneDesc:
    "Nothing was kept from this interactive session: it did not end through a Wardyn stop, and recording is off on this deployment.",
  // The server's own sentence for a run Wardyn did stop, with no snapshot taken
  // (interactiveNothingKept, internal/api/run_output.go).
  interactiveStoppedDesc: "Nothing is kept from this interactive session, and recording is off on this deployment.",
  interactiveLiveTitle: "No last screen yet",
  interactiveLiveDesc: "This session is still open. Wardyn keeps its last screen if it stops the run.",
  interactiveLink: "Open the Recording tab →",
  notCapturedTitle: "No command output",
  // The server's sentence for a reader whose run has a recording it can open (internal/api/run_output.go). It is the
  // console's only sign that the Recording tab has something: the refusal's reason is the same for a reader whose
  // recording is missing or not yet written, and for anyone who may not be told, so their sentences get no link.
  notCapturedRecordingHeld: "No command output is available here. You can open the run's recording.",
  // The sentence a server from before that change sends. It claims the recording holds the output with no proof, so the
  // console shows the neutral sentence in its place.
  notCapturedLegacy: "Output isn't captured for Kubernetes runs yet. The run's recording has it.",
  notCapturedNeutral: "No command output is available for this run.",
  maskTitle: "Output held back",
  maskUnavailable: "This server can't confirm this run's secrets are masked right now, so it isn't showing the output.",
} as const;

// F2MULTI-3: the Agents panel and the output filter on a run with two or more agents.
export const RUN_AGENTS = {
  title: "Agents",
  summaryRunning: (n: number, running: number, finished: number) => `${n} agents · ${running} running, ${finished} finished`,
  summaryFailed: (n: number, failed: number) => `${failed} of ${n} agents failed, so the run failed.`,
  summaryAllFinished: (n: number) => (n === 2 ? "Both agents finished." : `All ${n} agents finished.`),
  exitRule: "The run ends when every agent has finished; it fails if any agent fails.",
  filterLabel: "Show output from",
  filterAll: "All agents",
  // A claim about the shown output only: it never says the agent printed nothing.
  agentEmpty: (name: string) => `No lines from ${name} in this output.`,
} as const;
