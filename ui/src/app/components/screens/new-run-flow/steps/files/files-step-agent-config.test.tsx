/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// New Run, Files: the "Load agent config" choice of one attached drive (approved frames 1 and 2): a checkbox in Edit under
// Access, a chip on the card, one amber sentence for a drive others can write, and the organisation's switch off.
import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { AGENT_CONFIG, DRIVE_AGENT_CONFIG_OFF } from "../../../../wardyn/copy/agent-config";
import { NR_FILES } from "../../../../wardyn/copy/new-run/files";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import { filesPreflight, MAIN_DRIVE_FACTS, SCENARIO_FILES_WORKSPACES } from "../../../../../lib/new-run-fixtures/scenarios/files";
import type { MeDrive, MeDriveCatalogue } from "../../../../../lib/api/me-drives";
import type { RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../../new-run-route";
import { FilesStep } from "./files-step";

const wfetchMock = vi.fn();
vi.mock("../../../../../lib/api/core", async (orig) => ({ ...(await orig<typeof import("../../../../../lib/api/core")>()), wfetch: (...a: unknown[]) => wfetchMock(...a) }));
const checks = vi.hoisted(() => ({ result: null as unknown, error: null as string | null, reason: "" }));
vi.mock("../../draft/use-intent-checks", () => ({
  useDraftIdentity: () => ({ principal: "alice", resolved: true, revision: 0, authGeneration: 0 }),
  useIntentChecks: (params: { body: Record<string, unknown> | null }) => ({
    preflightResult: params.body === null ? null : checks.result, preflightError: checks.error, preflightReason: checks.reason,
  }),
}));

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
const MINE: MeDrive = {
  id: "11111111-1111-4111-8111-111111111111", name: "My notes", section: "user", source: "personal", backend: "docker_volume",
  target: "/home/agent/drives/my-notes", writable: true, enforcement: "none", legacy: false, owned: true, team: false,
};
const TEAM: MeDrive = {
  id: "22222222-2222-4222-8222-222222222222", name: "Platform skills", section: "user", source: "team", backend: "docker_volume",
  target: "/home/agent/drives/platform-skills", writable: false, enforcement: "none", legacy: false, owned: false, team: true, shared_with: ["platform-team"],
};
const TEAM_TWO: MeDrive = { ...TEAM, id: "33333333-3333-4333-8333-333333333333", name: "Docs templates", target: "/home/agent/drives/docs-templates" };
const BASE: RunIntent = { shape: "application", experience: "background", workload: { kind: "command", command: "make" } };

beforeEach(() => {
  checks.result = filesPreflight(MAIN_DRIVE_FACTS.filesystem);
  checks.error = null;
  checks.reason = "";
  wfetchMock.mockImplementation(async (path: string) => {
    if (path.startsWith("/workspaces")) return json(SCENARIO_FILES_WORKSPACES.member);
    if (path.startsWith("/me/drives")) return json({ drives: [MINE, TEAM, TEAM_TWO], pool_checked: true } satisfies MeDriveCatalogue);
    if (path.startsWith("/setup/status")) return json({ runner: { driver: "", confinement_classes: [], kubernetes: false, computer_folders: false } });
    if (path.startsWith("/me/runners")) return json([]);
    throw new Error(`unexpected ${path}`);
  });
});
afterEach(() => {
  cleanup();
  wfetchMock.mockReset();
});

function Seed({ intent }: { intent: RunIntent }) {
  const dispatch = useNewRunDispatch();
  React.useEffect(() => dispatch({ type: "seed", origin: { kind: "scratch" }, intent }), [dispatch, intent]);
  return null;
}
const Drawn = () => <p data-testid="intent">{JSON.stringify(useNewRunDraft().intent)}</p>;
const drawn = (): RunIntent => JSON.parse(screen.getByTestId("intent").textContent!);
function Ask({ drive }: { drive: string }) {
  const dispatch = useNewRunDispatch();
  React.useEffect(() => dispatch({ type: "guided", patch: { openEditDrive: drive } }), [dispatch, drive]);
  return null;
}
const Asked = () => <p data-testid="asked">{String(useNewRunDraft().guided.openEditDrive)}</p>;
function show(intent: RunIntent, ask?: string) {
  render(
    <MemoryRouter>
      <NewRunDraftProvider owner="alice">
        <Seed intent={intent} />
        {ask !== undefined && <Ask drive={ask} />}
        <Asked />
        <FilesStep location={{ screen: "step", step: "files" }} go={() => {}} startFromScratch={() => {}} />
        <Drawn />
      </NewRunDraftProvider>
    </MemoryRouter>,
  );
}
const dialog = () => screen.getByRole("dialog");
const box = () => within(dialog()).getByRole("checkbox", { name: new RegExp(AGENT_CONFIG.LABEL) });
async function edit(name: string) {
  await userEvent.click(await screen.findByRole("button", { name: NR_FILES.EDIT_NAMED(name) }));
}
const card = (name: string) => screen.getAllByTestId("nr-attach-card").find((c) => within(c).queryByText(name, { selector: "strong" }))!;

describe("Load agent config on a drive's Edit dialog", () => {
  it("is off for a new drive, and ticking it marks that drive's entry and puts the chip on its card", async () => {
    show({ ...BASE, drives: [{ drive_id: MINE.id }], start_folder: { kind: "attachment", drive_id: MINE.id } });
    await edit("My notes");
    expect(box()).not.toBeChecked();
    expect(within(dialog()).getByText(AGENT_CONFIG.HINT)).toBeInTheDocument();
    await userEvent.click(box());
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: MINE.id, agent_config: true }]));
    expect(within(card("My notes")).getByText(AGENT_CONFIG.CHIP)).toBeInTheDocument();
  });

  it("keeps the mark when Access changes to Read-only, and unticking takes it off", async () => {
    show({ ...BASE, drives: [{ drive_id: MINE.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: MINE.id } });
    await edit("My notes");
    expect(box()).toBeChecked();
    await userEvent.selectOptions(within(dialog()).getByLabelText(NR_FILES.ACCESS_LABEL), "read");
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: MINE.id, read_only: true, agent_config: true }]));

    await edit("My notes");
    await userEvent.click(box());
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: MINE.id, read_only: true }]));
    expect(within(card("My notes")).queryByText(AGENT_CONFIG.CHIP)).toBeNull();
  });

  it("says who decides for a drive others write, in Edit and on the card once ticked; never for the person's own drive", async () => {
    show({ ...BASE, drives: [{ drive_id: MINE.id }, { drive_id: TEAM.id, read_only: true }], start_folder: { kind: "attachment", drive_id: MINE.id } });
    await edit("My notes");
    expect(within(dialog()).queryByText(AGENT_CONFIG.TEAM_WRITERS)).toBeNull();
    await userEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    await edit("Platform skills");
    // Shown before the box is ticked.
    expect(within(dialog()).getByText(AGENT_CONFIG.TEAM_WRITERS)).toBeInTheDocument();
    expect(within(card("Platform skills")).queryByText(AGENT_CONFIG.TEAM_WRITERS)).toBeNull();
    await userEvent.click(box());
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(within(card("Platform skills")).getByText(AGENT_CONFIG.TEAM_WRITERS)).toBeInTheDocument());
    expect(within(card("My notes")).queryByText(AGENT_CONFIG.TEAM_WRITERS)).toBeNull();
  });

  it("is greyed out with the organisation's sentence once a check was refused for the switch, unless the drive is already marked", async () => {
    checks.error = "This organisation does not let a run take agent config from a drive.";
    checks.reason = DRIVE_AGENT_CONFIG_OFF;
    show({ ...BASE, drives: [{ drive_id: MINE.id }, { drive_id: TEAM.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: MINE.id } });
    await edit("My notes");
    expect(box()).toBeDisabled();
    expect(within(dialog()).getByText(AGENT_CONFIG.ORG_OFF)).toBeInTheDocument();
    expect(within(dialog()).queryByText(AGENT_CONFIG.HINT)).toBeNull();
    await userEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // A drive already marked can still be unmarked, and the organisation's sentence is there too (frame 2).
    await edit("Platform skills");
    expect(box()).toBeChecked();
    expect(box()).toBeEnabled();
    expect(within(dialog()).getByText(AGENT_CONFIG.ORG_OFF)).toBeInTheDocument();
    expect(within(dialog()).queryByText(AGENT_CONFIG.HINT)).toBeNull();
    expect(box()).toHaveAccessibleDescription(AGENT_CONFIG.ORG_OFF);
    await userEvent.click(box());
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: MINE.id }, { drive_id: TEAM.id }]));
  });

  it("shows no organisation sentence while the switch is on", async () => {
    show({ ...BASE, drives: [{ drive_id: TEAM.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: TEAM.id } });
    await edit("Platform skills");
    expect(within(dialog()).queryByText(AGENT_CONFIG.ORG_OFF)).toBeNull();
    expect(within(dialog()).getByText(AGENT_CONFIG.HINT)).toBeInTheDocument();
  });

  it("never carries one drive's mark to another drive the person picks while editing", async () => {
    show({ ...BASE, drives: [{ drive_id: TEAM.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: TEAM.id } });
    await edit("Platform skills");
    expect(box()).toBeChecked();
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_SHARED.BACK }));
    await userEvent.click(await within(dialog()).findByRole("radio", { name: new RegExp(TEAM_TWO.name) }));
    await userEvent.click(within(dialog()).getByRole("button", { name: new RegExp(NR_SHARED.CONTINUE) }));
    expect(box()).not.toBeChecked();
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_FILES.SAVE }));
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: TEAM_TWO.id }]));
    expect(within(card("Docs templates")).queryByText(AGENT_CONFIG.CHIP)).toBeNull();
  });

  it("gives the mark back when the person returns to the drive they started from", async () => {
    show({ ...BASE, drives: [{ drive_id: TEAM.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: TEAM.id } });
    await edit("Platform skills");
    await userEvent.click(within(dialog()).getByRole("button", { name: NR_SHARED.BACK }));
    await userEvent.click(await within(dialog()).findByRole("radio", { name: new RegExp(TEAM_TWO.name) }));
    await userEvent.click(within(dialog()).getByRole("radio", { name: new RegExp(TEAM.name) }));
    await userEvent.click(within(dialog()).getByRole("button", { name: new RegExp(NR_SHARED.CONTINUE) }));
    expect(box()).toBeChecked();
  });

  it("opens the drive Review's Change asked for, once", async () => {
    show({ ...BASE, drives: [{ drive_id: MINE.id }, { drive_id: TEAM.id, agent_config: true }], start_folder: { kind: "attachment", drive_id: MINE.id } }, TEAM.id);
    await within(await screen.findByRole("dialog")).findByRole("heading", { name: NR_FILES.EDIT_NAMED("Platform skills") });
    expect(box()).toBeChecked();
    await waitFor(() => expect(screen.getByTestId("asked")).toHaveTextContent("undefined"));
    await userEvent.click(within(dialog()).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("offers no box on a repository or a folder", async () => {
    show({ ...BASE, workspaces: [{ workspace_id: "ws-payments", repos: [{ repo: "github.com/acme/payments" }] }], start_folder: { kind: "attachment", attachment: "ws-payments", repo: "github.com/acme/payments" } });
    await userEvent.click(await screen.findByRole("button", { name: NR_FILES.EDIT_NAMED("payments") }));
    expect(within(dialog()).queryByRole("checkbox", { name: new RegExp(AGENT_CONFIG.LABEL) })).toBeNull();
  });
});
