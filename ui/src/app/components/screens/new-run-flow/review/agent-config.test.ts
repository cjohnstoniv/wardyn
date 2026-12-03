/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which drives a draft marks, and what Review says of each: where the mark came from, and who else writes the drive.
import { describe, expect, it } from "vitest";
import { AGENT_CONFIG } from "../../../wardyn/copy/agent-config";
import type { MeDrive, MeDriveCatalogue } from "../../../../lib/api/me-drives";
import { draftReducer } from "../draft/draft-reducer";
import { initialDraft, type NewRunDraft, type NewRunOrigin, type RunIntent } from "../draft/run-intent";
import { markedDrives } from "./agent-config";

const TEAM: MeDrive = {
  id: "33333333-3333-4333-8333-333333333333", name: "Platform skills", section: "user", source: "team", backend: "docker_volume",
  target: "/home/agent/drives/platform-skills", writable: false, enforcement: "none", legacy: false, owned: false, team: true, shared_with: ["platform-team"],
};
const MINE: MeDrive = {
  id: "44444444-4444-4444-8444-444444444444", name: "My drive", section: "user", source: "personal", backend: "docker_volume",
  target: "/home/agent/drive", writable: true, enforcement: "none", legacy: false, owned: true, team: false,
};
const OLD: MeDrive = { ...MINE, id: "55555555-5555-4555-8555-555555555555", name: "Older drive", legacy: true };
const CATALOGUE: MeDriveCatalogue = { drives: [TEAM, MINE, OLD], pool_checked: true };
const BASE: RunIntent = { shape: "environment", experience: "interactive", image: "registry.example/app:1" };
const TEMPLATE: NewRunOrigin = { kind: "template", id: "t1", revision: 1, name: "Frontend investigation", templateKind: "template" };

const seeded = (origin: NewRunOrigin, intent: RunIntent): NewRunDraft => draftReducer(initialDraft("alice"), { type: "seed", origin, intent });

describe("an imported run document's marks", () => {
  const doc: RunIntent = { ...BASE, drives: [{ drive_id: MINE.id, agent_config: true }] };

  it("say they are from the run document, and a mark added after say added by you", () => {
    const imported = draftReducer(initialDraft("alice"), { type: "commitDoc", intent: doc });
    expect(markedDrives(imported, { catalogue: CATALOGUE }).map((m) => [m.name, m.source])).toEqual([["My drive", AGENT_CONFIG.REVIEW_FROM_DOCUMENT]]);
    const added = draftReducer(imported, { type: "edit", apply: (i) => ({ ...i, drives: [...(i.drives ?? []), { drive_id: TEAM.id, agent_config: true }] }) });
    expect(markedDrives(added, { catalogue: CATALOGUE }).map((m) => [m.name, m.source])).toEqual([
      ["My drive", AGENT_CONFIG.REVIEW_FROM_DOCUMENT],
      ["Platform skills", AGENT_CONFIG.REVIEW_ADDED],
    ]);
  });

  it("a second document replaces what the first one marked", () => {
    const first = draftReducer(initialDraft("alice"), { type: "commitDoc", intent: BASE });
    const second = draftReducer(first, { type: "commitDoc", intent: doc });
    expect(markedDrives(second, { catalogue: CATALOGUE })[0]?.source).toBe(AGENT_CONFIG.REVIEW_FROM_DOCUMENT);
  });
});

describe("the older drive flag", () => {
  const older: RunIntent = { ...BASE, drive: { enabled: true, agent_config: true } };

  it("produces a Review line with the catalogue's older drive named", () => {
    const [m] = markedDrives(seeded(TEMPLATE, older), { catalogue: CATALOGUE });
    expect(m).toMatchObject({ id: OLD.id, name: "Older drive", source: AGENT_CONFIG.REVIEW_FROM_TEMPLATE("Frontend investigation") });
  });

  it("does not produce one when the flag is off or has no agent config", () => {
    expect(markedDrives(seeded(TEMPLATE, { ...BASE, drive: { enabled: false, agent_config: true } }), { catalogue: CATALOGUE })).toEqual([]);
    expect(markedDrives(seeded(TEMPLATE, { ...BASE, drive: { enabled: true } }), { catalogue: CATALOGUE })).toEqual([]);
  });

  it("keeps the template's words with no catalogue, and a person's own mark is theirs", () => {
    expect(markedDrives(seeded(TEMPLATE, older), { catalogue: null }).map((m) => [m.id, m.source])).toEqual([["", AGENT_CONFIG.REVIEW_FROM_TEMPLATE("Frontend investigation")]]);
    const turnedOn = draftReducer(seeded(TEMPLATE, { ...BASE, drive: { enabled: true } }), { type: "edit", apply: () => older });
    expect(markedDrives(turnedOn, { catalogue: null }).map((m) => m.source)).toEqual([AGENT_CONFIG.REVIEW_ADDED]);
  });
});

describe("who else writes a marked drive", () => {
  const intent: RunIntent = { ...BASE, drives: [{ drive_id: TEAM.id, agent_config: true }, { drive_id: MINE.id, agent_config: true }] };

  it("is known from the catalogue: a team drive's others write, the person's own do not", () => {
    expect(markedDrives(seeded(TEMPLATE, intent), { catalogue: CATALOGUE }).map((m) => [m.name, m.othersWrite])).toEqual([["Platform skills", true], ["My drive", false]]);
  });

  it.each([["null (still loading or failed)", null], ["absent", undefined]])("is taken as others write while the catalogue is %s", (_, catalogue) => {
    expect(markedDrives(seeded(TEMPLATE, intent), { catalogue }).map((m) => m.othersWrite)).toEqual([true, true]);
    expect(markedDrives(seeded(TEMPLATE, { ...BASE, drive: { enabled: true, agent_config: true } }), { catalogue }).map((m) => m.othersWrite)).toEqual([true]);
  });

  it("still names the drive from what the run served when the catalogue is missing", () => {
    const [m] = markedDrives(seeded(TEMPLATE, intent), {
      catalogue: null, attachments: [{ kind: "drive", drive_id: TEAM.id, name: "Platform skills", target: TEAM.target, read_only: true, starts_here: false }],
    });
    expect(m).toMatchObject({ name: "Platform skills", othersWrite: true, source: AGENT_CONFIG.REVIEW_FROM_TEMPLATE("Frontend investigation") });
  });
});
