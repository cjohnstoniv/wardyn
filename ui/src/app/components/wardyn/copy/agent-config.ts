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

  /** Settings > Workspace providers > Storage. */
  SWITCH: "Let runs load agent config from drives",
  SWITCH_HINT:
    "A run loads a drive's skills, agents, commands and CLAUDE.md or AGENTS.md only when its launch marks that drive. Off refuses those launches. Queued and scheduled runs check again when they start; a run already started keeps what it loaded.",
} as const;

/** The server's reason when the organisation's switch is off and a launch marks a drive (internal/api/reasons_agent_config.go). */
export const DRIVE_AGENT_CONFIG_OFF = "drive_agent_config_off";
