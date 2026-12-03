/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Agent config from a drive: the words of the approved frames (the drive picker, the team drive, Review, the
// Save as template line and the Storage switch). Loading a drive's skills, agents, commands and memory files is the
// run's `agent_config` mark on one drive; the switch that allows it is storage.user_drive.no_agent_config.

/** "A", "A and B", "A, B and C". */
export const nameList = (names: readonly string[]): string =>
  names.length < 2 ? (names[0] ?? "") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;

const ORG_OFF = "Your organisation has turned off agent config from drives.";

const drivesWord = (n: number): string => (n === 1 ? "1 drive" : `${n} drives`);

export const AGENT_CONFIG = {
  /** The checkbox in the drive's Edit dialog, and the switch's name on the card. */
  LABEL: "Load agent config",
  HINT:
    "Takes skills, agents, commands and CLAUDE.md or AGENTS.md from the drive's .claude, .codex and .agents folders when the run starts. Anything the image or the repository already has wins.",
  /** The chip on the drive's card. */
  CHIP: "Loads agent config",
  /** Under the checkbox, and on the card while it is ticked, for a drive others can write. */
  TEAM_WRITERS: "Everyone who can write this drive decides what your run loads.",
  /** Under the disabled checkbox, when the organisation's switch is off. */
  ORG_OFF,

  /** The chip on each of Review's attachment rows. */
  REVIEW_CHIP: "Agent config",
  REVIEW_CHANGE: "Change",
  REVIEW_ADDED: "added by you",
  REVIEW_FROM_TEMPLATE: (name: string) => `from the template ${name}`,
  REVIEW_FROM_AGAIN: "from the run you are running again",
  REVIEW_FROM_DOCUMENT: "from the run document",
  /** Review's line above the setup card, up to the drives it names. */
  REVIEW_LEAD: (n: number) => `Loads agent config from ${drivesWord(n)}:`,
  /** Anyone who can write the drives of a team: said once, with the drive names in bold between the two halves. */
  WRITERS_LEAD: "Anyone who can write",
  WRITERS_TAIL: "decides what it loads.",

  /** Review's blocker when the organisation's switch is off and the draft marks a drive. */
  REFUSED: (names: readonly string[]) =>
    `${ORG_OFF} ${nameList(names)} ${names.length === 1 ? "is" : "are"} marked to load it.`,
  REFUSED_FIX: (n: number) => (n === 1 ? "Don't load it" : "Don't load them"),

  /** The Save as template line, the drives the template marks in bold between the two halves. */
  SAVE_LEAD: "Runs from this template load agent config from",
  SAVE_TAIL: "People who use it see this on Review before they launch.",

  /** The run page: what the sandbox reported for each drive that asked (Option A, counts as reported). */
  RUN_TITLE: "Agent config from drives",
  RUN_COUNT: (n: number) => (n === 1 ? "1 drive" : `${n} drives`),
  RUN_WAITING_CHIP: "Waiting",
  RUN_WAITING: "Waiting for the sandbox to say what it installed.",
  RUN_UNKNOWN_CHIP: "Unknown state",
  RUN_UNKNOWN: "The sandbox reported a state this page does not know, so nothing is said about what it installed.",
  RUN_LOADED_CHIP: "Loaded",
  RUN_PARTIAL_CHIP: "Partial",
  RUN_REFUSED_CHIP: "Not loaded",
  RUN_NONE_CHIP: "None",
  RUN_NONE: "This drive holds no agent config.",
  RUN_NOT_REPORTED_CHIP: "Not reported",
  RUN_NOT_REPORTED: "Wardyn got no outcome, so it may or may not have loaded. Older images do not report.",
  /** "Agent config: 4 installed, 1 already there." */
  RUN_LOADED: (installed: number, already: number) => `Agent config: ${installed} installed${already > 0 ? `, ${already} already there` : ""}.`,
  /** "Agent config: 2 installed, 1 could not be installed. What was installed stays." */
  RUN_PARTIAL: (installed: number, already: number, failed: number) =>
    `Agent config: ${installed} installed${already > 0 ? `, ${already} already there` : ""}, ${failed} could not be installed. What was installed stays.`,
  RUN_REFUSED: (reason: string | undefined) => (reason ? `Nothing from this drive was installed: ${reason}.` : "Nothing from this drive was installed."),
  RUN_NOTE: "What the sandbox reported when it started. A move or a restart installs again, and is not shown here.",

  /** Settings > Workspace providers > Storage. */
  SWITCH: "Let runs load agent config from drives",
  SWITCH_HINT:
    "A run loads a drive's skills, agents, commands and CLAUDE.md or AGENTS.md only when its launch marks that drive. Off refuses those launches. Queued and scheduled runs check again when they start; a run already started keeps what it loaded.",
} as const;

/** After "Nothing from this drive was installed:", by the installer's refusal reason. */
export const AGENT_CONFIG_REFUSED_REASON: Record<string, string> = {
  path: "its path is not one Wardyn mounts",
  link: "it holds a link or special file",
  limit: "it is over the limit of 8192 files, 16 folders deep or 128 MiB",
  deadline: "reading the run's drives took over 60 seconds",
  changed: "a file changed while it was being read",
  unreadable: "a file in it could not be read",
  stage: "the sandbox could not prepare the copy",
};

/** The server's reason when the organisation's switch is off and a launch marks a drive (internal/api/reasons_agent_config.go). */
export const DRIVE_AGENT_CONFIG_OFF = "drive_agent_config_off";
