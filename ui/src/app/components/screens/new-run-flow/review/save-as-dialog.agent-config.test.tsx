/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Save as template and agent config (approved frame 5): one line naming the drives the saved template marks, for
// everyone who uses it. A shared template leaves the saver's own drives out, and their marks with them.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { AGENT_CONFIG } from "../../../wardyn/copy/agent-config";
import type { MeDrive } from "../../../../lib/api/me-drives";
import type { Template, TemplatePublish } from "../../../../lib/types/templates";
import type { RunIntent } from "../draft/run-intent";
import { markedDrives } from "./agent-config";
import { SaveAsDialog, type SaveAsDialogProps } from "./save-as-dialog";

afterEach(cleanup);

const MANAGER: TemplatePublish = { org: false, groups: ["g-1"], group_labels: { "g-1": "Platform" }, groups_unverified: false };
const drive = (id: string, name: string, over: Partial<MeDrive> = {}): MeDrive => ({
  id, name, section: "user", source: "personal", backend: "docker_volume", target: `/home/agent/drives/${id}`, writable: true,
  enforcement: "none", legacy: false, owned: true, team: false, ...over,
});
const catalogue = { drives: [drive("mine", "My drive"), drive("team", "Platform skills", { owned: false, team: true, source: "team", shared_with: ["platform-team"] })], pool_checked: true };
const INTENT = {
  experience: "background", runner_pool_id: "p1",
  drives: [{ drive_id: "mine", agent_config: true }, { drive_id: "team", read_only: true, agent_config: true }],
} as unknown as RunIntent;

function setup(over: Partial<SaveAsDialogProps> = {}) {
  const props: SaveAsDialogProps = {
    open: true, onOpenChange: vi.fn(), kind: "template", intent: INTENT, hasBlockers: false, publish: MANAGER, onSaved: vi.fn(),
    save: vi.fn<NonNullable<SaveAsDialogProps["save"]>>().mockResolvedValue({ id: "t1" } as Template), ownDriveIds: new Set(["mine"]),
    markedFor: (intent) => markedDrives({ intent, base: {}, origin: { kind: "scratch" } }, { catalogue }), ...over,
  };
  render(<SaveAsDialog {...props} />);
  return props;
}
const note = () => screen.queryByTestId("save-as-agent-config");

describe("Save as template: the agent config line", () => {
  it("for Only me names every marked drive, and who can write the team one", () => {
    setup();
    expect(note()).toHaveTextContent(`${AGENT_CONFIG.SAVE_LEAD} My drive and Platform skills. ${AGENT_CONFIG.SAVE_TAIL}`);
    expect(note()).toHaveTextContent("Anyone who can write Platform skills decides what it loads.");
  });

  it("for a shared audience names only the drives that stay, the saver's own mark going with their drive", async () => {
    setup();
    await userEvent.selectOptions(screen.getByLabelText("Available to"), "Platform group");
    expect(note()).toHaveTextContent(`${AGENT_CONFIG.SAVE_LEAD} Platform skills. ${AGENT_CONFIG.SAVE_TAIL}`);
    expect(note()).not.toHaveTextContent("My drive");
  });

  it("is not shown when no drive is marked, and not for a policy", () => {
    setup({ intent: { ...INTENT, drives: [{ drive_id: "team" }] } as RunIntent });
    expect(note()).toBeNull();
    cleanup();
    setup({ kind: "policy" });
    expect(note()).toBeNull();
  });

  it("is not shown when the part that holds the drives is left out of a subset", async () => {
    setup();
    await userEvent.click(screen.getByRole("radio", { name: "Choose a subset" }));
    expect(note()).not.toBeNull();
    await userEvent.click(screen.getByRole("checkbox", { name: /What it works on/i }));
    expect(note()).toBeNull();
  });
});
