/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, expect, it } from "vitest";
import type { MeDrive } from "../../../../../lib/api/me-drives";
import type { RunIntent } from "../../draft/run-intent";
import { driveOthersWrite, fileItems, saveChoice, type ItemSources } from "./file-items";

const D: MeDrive = {
  id: "11111111-1111-4111-8111-111111111111", name: "Platform skills", section: "user", source: "team", backend: "docker_volume",
  target: "/home/agent/drives/platform-skills", writable: true, enforcement: "none", legacy: false, owned: false, team: false,
};
const LEGACY: MeDrive = { ...D, id: "22222222-2222-4222-8222-222222222222", name: "My drive", legacy: true, source: "personal", owned: true, target: "/home/agent/drive" };
const BASE: RunIntent = { shape: "environment", experience: "interactive", image: "registry.example/app:1" };
const src = (...drives: MeDrive[]): ItemSources => ({ rows: [], folders: [], catalogue: { drives, pool_checked: true }, attachments: [] });

describe("a drive others write (frame 2's table)", () => {
  it("is a team drive shared with a group or a unit, read-only or not, and nothing else", () => {
    expect(driveOthersWrite({ ...D, team: true, shared_with: ["platform-team"] })).toBe(true);
    expect(driveOthersWrite({ ...D, team: true, shared_with: ["platform-team"], writable: false })).toBe(true);
    expect(driveOthersWrite({ ...D, team: true, owned: true, shared_with_unit: true })).toBe(true);
    // Your own drive, shared with no one; a team drive of yours whose unit is gone.
    expect(driveOthersWrite({ ...D, team: false, owned: true })).toBe(false);
    expect(driveOthersWrite({ ...D, team: true, owned: true })).toBe(false);
    // A shared drive from the admin: each person gets their own folder on it.
    expect(driveOthersWrite({ ...D, section: "shared", team: false })).toBe(false);
    expect(driveOthersWrite(undefined)).toBe(false);
  });
});

describe("a team drive's others-write value table", () => {
  // team: true on every row; the three facts that can make others write, and what the predicate gives.
  it.each<[string, Partial<MeDrive>, boolean]>([
    ["not owned, shared with no one, no unit", { owned: false }, true],
    ["ownership not stated, shared with no one", { owned: undefined }, true],
    ["owned, shared with no one", { owned: true }, false],
    ["owned, an empty group list", { owned: true, shared_with: [] }, false],
    ["owned, unit flag off", { owned: true, shared_with_unit: false }, false],
    ["owned, shared with a group", { owned: true, shared_with: ["platform-team"] }, true],
    ["owned, shared with its unit", { owned: true, shared_with_unit: true }, true],
    ["not owned, shared with its unit", { owned: false, shared_with_unit: true }, true],
  ])("%s", (_, over, expected) => {
    expect(driveOthersWrite({ ...D, team: true, ...over })).toBe(expected);
  });

  it("is false for a drive that is not a team drive, whatever else it states", () => {
    expect(driveOthersWrite({ ...D, team: false, owned: false, shared_with: ["platform-team"], shared_with_unit: true })).toBe(false);
  });
});

describe("a card's agent config mark", () => {
  it("reads from drives[] and from the older drive flag", () => {
    const items = fileItems({ ...BASE, drive: { enabled: true, agent_config: true } }, src(LEGACY, D));
    expect(items.map((i) => [i.name, i.agentConfig])).toEqual([["My drive", true]]);
    const listed = fileItems({ ...BASE, drives: [{ drive_id: D.id, agent_config: true }, { drive_id: LEGACY.id }] }, src(LEGACY, D));
    expect(listed.map((i) => [i.name, i.agentConfig])).toEqual([["Platform skills", true], ["My drive", false]]);
  });

  it("is saved from the dialog's choice: set on a new drive, kept by an edit, cleared by unticking", () => {
    const sources = src(LEGACY, D);
    const choice = { kind: "userDrive" as const, sourceKey: D.id, path: D.target, readOnly: false, agentConfig: true };
    const added = saveChoice(choice, sources)(BASE);
    expect(added.drives).toEqual([{ drive_id: D.id, agent_config: true }]);
    const [item] = fileItems(added, sources);
    expect(saveChoice({ ...choice, readOnly: true }, sources, item)(added).drives).toEqual([{ drive_id: D.id, read_only: true, agent_config: true }]);
    expect(saveChoice({ ...choice, agentConfig: false }, sources, item)(added).drives).toEqual([{ drive_id: D.id }]);
  });

  it("marks the older drive through drives[], never beside drive", () => {
    const sources = src(LEGACY, D);
    const old: RunIntent = { ...BASE, drive: { enabled: true } };
    const [item] = fileItems(old, sources);
    const next = saveChoice({ kind: "userDrive", sourceKey: LEGACY.id, path: LEGACY.target, readOnly: false, agentConfig: true }, sources, item)(old);
    expect(next.drive).toBeUndefined();
    expect(next.drives).toEqual([{ drive_id: LEGACY.id, agent_config: true }]);
  });
});
