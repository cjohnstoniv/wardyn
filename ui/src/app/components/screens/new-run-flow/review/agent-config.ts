/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which drives a draft marks to load their agent config, as Review and the Save as template dialog name them: each
// drive's name, whether others write it, and where the mark came from (the draft's origin, or the person).

import { AGENT_CONFIG, DRIVE_AGENT_CONFIG_OFF } from "../../../wardyn/copy/agent-config";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import type { MeDriveCatalogue } from "../../../../lib/api/me-drives";
import type { RunAttachment } from "../../../../lib/types/new-run-contract";
import type { NewRunDraft, NewRunOrigin, RunIntent } from "../draft/run-intent";
import { clearAgentConfig } from "../lenses/files-lens";
import { driveOthersWrite } from "../steps/files/file-items";
import type { RefusalFix } from "./mcp-refusal-fix";

export interface MarkedDrive {
  /** The catalogue id; "" for the older drive flag when the catalogue has no legacy drive to name. */
  id: string;
  name: string;
  /** Where the mark came from, in the words Review says it; absent when the draft cannot tell. */
  source?: string;
  /** Others write this drive too, so whoever can write it decides what the run loads. */
  othersWrite: boolean;
}

export interface MarkFacts {
  attachments?: readonly RunAttachment[];
  catalogue?: MeDriveCatalogue | null;
}

/** The origin's own words for a mark it loaded and the person left alone. */
function originWords(origin: NewRunOrigin): string | undefined {
  switch (origin.kind) {
    case "template": return AGENT_CONFIG.REVIEW_FROM_TEMPLATE(origin.name);
    case "again": return AGENT_CONFIG.REVIEW_FROM_AGAIN;
    case "import": return AGENT_CONFIG.REVIEW_FROM_DOCUMENT;
    default: return undefined;
  }
}

const markedIn = (intent: RunIntent, id: string, legacy: boolean): boolean =>
  (intent.drives ?? []).some((d) => d.drive_id === id && d.agent_config === true) || (legacy && intent.drive?.enabled === true && intent.drive.agent_config === true);

/** Every drive the intent marks, the older drive flag included, in the order the request holds them. */
export function markedDrives(draft: Pick<NewRunDraft, "intent" | "base" | "origin">, facts: MarkFacts = {}): MarkedDrive[] {
  const { intent, base, origin } = draft;
  const catalogueKnown = !!facts.catalogue;
  const catalogue = facts.catalogue?.drives ?? [];
  const legacyId = catalogue.find((d) => d.legacy)?.id;
  const entries: { id: string; legacy: boolean }[] = [];
  if (intent.drive?.enabled && intent.drive.agent_config) entries.push({ id: legacyId ?? "", legacy: true });
  for (const d of intent.drives ?? []) if (d.agent_config) entries.push({ id: d.drive_id, legacy: d.drive_id === legacyId });
  return entries.map(({ id, legacy }) => {
    const known = id ? catalogue.find((d) => d.id === id) : undefined;
    const served = facts.attachments?.find((a) => a.kind === "drive" && (id ? a.drive_id === id : !a.drive_id));
    // A mark the person left as the origin loaded it is the origin's; any other is theirs.
    // An import's base is empty, so the document itself is what it loaded.
    const unchanged = markedIn(origin.kind === "import" && origin.loaded ? origin.loaded : base, id, legacy);
    return {
      id,
      name: served?.name ?? known?.name ?? (id || NR_FILES.KIND_USER_DRIVE),
      source: unchanged ? originWords(origin) : AGENT_CONFIG.REVIEW_ADDED,
      // A catalogue not read (still loading, or failed) cannot say who writes the drive, so it is taken as written by others.
      othersWrite: catalogueKnown ? driveOthersWrite(known) : true,
    };
  });
}

/**
 * The server's refusal for a draft that marks a drive while the organisation's switch is off: Review's own sentence,
 * naming the marked drives, and the button that takes the marks off (the drives stay attached).
 */
export function agentConfigRefusal(refusal: { text: string; reason: string } | null, marked: readonly MarkedDrive[]): { text?: string; fixes: RefusalFix[] } {
  if (refusal?.reason !== DRIVE_AGENT_CONFIG_OFF) return { fixes: [] };
  return {
    ...(marked.length > 0 && { text: AGENT_CONFIG.REFUSED(marked.map((m) => m.name)) }),
    fixes: marked.length > 0 ? [{ label: AGENT_CONFIG.REFUSED_FIX(marked.length), remove: clearAgentConfig }] : [],
  };
}
