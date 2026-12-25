/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one New Run draft. Guided, the YAML/JSON editor, templates, Run again
// and Review all read and write it; intentToWire is its only way to the wire.

import type { RunWireInput } from "../../../../lib/api/runs";
import type { DriveAttachment } from "../../../../lib/types/new-run-contract";
import type { RunPolicySpec } from "../../../../lib/types/policy";
import type { CreateRunInput } from "../../../../lib/types/run-create";
import type { RunShape } from "../../../../lib/types/runs";
import type { StartChoice } from "../../../../lib/schedule";

/** The create-request fields with the 0.9 carriers (the request half of RunWireInput). */
type CreateRunRequestFields = Extract<RunWireInput, CreateRunInput>;

/**
 * The `intent` of a wardyn/v1 `kind: Run` document. Presence-preserving: an
 * absent key means "the server decides"; explicit false, 0 and [] are choices
 * and are sent. Title and description belong to the Name dialog, the contract
 * marker to the serializer.
 */
export type RunIntent = Partial<Omit<CreateRunRequestFields, "title" | "description" | "mode_contract" | "inline_policy">> & {
  shape?: RunShape;
  /** Registry fields a document may carry that the older request type does not declare. */
  devcontainer_repo?: string;
  devcontainer_ref?: string;
  /** Drives from GET /me/drives by id (pkg/client.CreateRunRequest.Drives); never sent beside `drive`. */
  drives?: DriveAttachment[];
  /** Overlay onto the caller's default policy. Never a whole policy. */
  inline_policy?: Partial<RunPolicySpec>;
  /** The wall preset chosen for this launch (pkg/client.CreateRunRequest.WallPreset): a built-in's id or a stored preset's uuid. Chosen at each launch; never in a template. */
  wall_preset?: string;
};

export type NewRunOrigin =
  | { kind: "scratch" }
  | { kind: "template"; id: string; revision: number; name: string; templateKind: "template" | "policy" }
  | { kind: "again"; runId: string; title: string }
  /** loaded: the document as committed, so a mark it carried is told from one the person added after. base stays {} for an import. */
  | { kind: "import"; loaded?: RunIntent }
  | { kind: "composer" }
  /**
   * The assistant's draft, handed over by the composer: only its inline policy, to be completed on the steps like a
   * scratch draft. assistantSession is the session it came from; the launch names it so the run is marked as drafted
   * with it. It is never a whole run document and never an import (that door commits only after the server's read).
   */
  | { kind: "assistant"; assistantSession?: string }
  /**
   * runId is absent while the older clone door's prefill does not carry it.
   * policyDropped: the source run's inline policy was not kept, so the clone
   * falls back to the default policy; Review states it.
   */
  | { kind: "clone"; runId?: string; policyDropped?: boolean };

/** UI-only facts with no wire field. Never serialised, never saved, never sent. */
export interface GuidedFacts {
  startFrom: "scratch" | "template" | "again";
  /** The main drive size as typed; committed to the intent on blur or Continue. */
  mainDriveText: string;
  /** The person typed in the size field and it is not stored in the intent yet. A pool's fill never sets it. */
  mainDriveEdit?: boolean;
  /** The service's number fields as typed: the draft's number cannot say what text that is no number was. */
  serviceText?: Partial<Record<"port" | "interval" | "failures", string>>;
  /** The pool's default the field was filled with, while the person has not changed it. */
  mainDriveFill?: string;
  mainDriveClampNote?: string;
  /** The CPU and memory asks choosing macOS filled in, with the numbers it set and what each held before (`was`), while the person is on macOS; leaving restores only those, while each is unchanged. */
  macosFill?: { cpu_millis?: number; memory_mib?: number; was?: { cpu_millis?: number; memory_mib?: number } };
  /** The unit the size field is in: GiB, or whole MiB for a size under 0.1 GiB. Absent means GiB. */
  mainDriveUnit?: "GiB" | "MiB";
  /** Free-text ref per `${workspaceId}/${repo}` while the branch list is unavailable. */
  refText: Record<string, string>;
  /** The Files step has already chosen the person's own drive for an Environment, so a later visit does not choose it again. */
  drivePreselected?: boolean;
  /** Review's Change asks the Files step to open this drive's Edit, once: its catalogue id, "" for the older drive flag. */
  openEditDrive?: string;
  /** A launch found the chosen wall preset missing (422 wall_preset_unknown): the choice stays, as an error, until another is picked. */
  wallPresetGone?: { id: string; name: string };
  /** The server's sentence for a window on the Mac it refused, which cleared the choice; until the person chooses again. */
  windowCleared?: string;
  /** The sentence for a keep or resume a server answer proved invalid, which cleared the choice; until the person chooses again. */
  machineCleared?: string;
  /** A Run in choice the units no longer offer: the notice saying where the run goes instead. */
  runInCleared?: string;
  /** The unit last picked under Run in, by id and the name it had then, so that notice can name it. */
  runInPicked?: { unitId: string; name: string };
  /**
   * Agent text a switch to Interactive had no place for (no harness to start, a VM, Your own tools, another agent's
   * own task), by the agent it belongs to; "" is a task written before any harness. Held here, never in the intent,
   * because the server refuses it in each carrier Interactive has. A switch to Autonomous gives it back, and so does
   * starting that harness.
   */
  heldText?: Record<string, string>;
  /** The seed left a harness start, and its first message, out of a VM draft: a template saved from the draft has neither, and Save as template says so. */
  startLeftOut?: boolean;
}

export interface DocDiagnostic {
  path: string;
  line?: number;
  column?: number;
  reason?: string;
  text: string;
}

export interface DocBuffer {
  format: "yaml" | "json";
  text: string;
  diagnostics: DocDiagnostic[];
  /** The server door accepted exactly this text. */
  validated: boolean;
}

export interface NewRunDraft {
  intent: RunIntent;
  /** What the origin loaded ({} for scratch); "Only what I changed" diffs against it. */
  base: RunIntent;
  guided: GuidedFacts;
  /** Present only while the editor text differs from the serialised intent. */
  doc?: DocBuffer;
  origin: NewRunOrigin;
  /** The principal the draft belongs to. */
  owner: string;
  /** +1 on every intent change. */
  revision: number;
  /** The Name dialog's fields: never in the intent, never saved. */
  launch: { title: string; description: string };
  /** A start later, chosen on the Run step: never in the intent, never saved. Absent is Run now. */
  schedule?: StartChoice;
}

export const emptyGuided = (startFrom: GuidedFacts["startFrom"] = "scratch"): GuidedFacts => ({
  startFrom, mainDriveText: "", refText: {},
});

export function initialDraft(owner: string): NewRunDraft {
  return {
    intent: {}, base: {}, guided: emptyGuided(), origin: { kind: "scratch" }, owner, revision: 0,
    launch: { title: "", description: "" },
  };
}
