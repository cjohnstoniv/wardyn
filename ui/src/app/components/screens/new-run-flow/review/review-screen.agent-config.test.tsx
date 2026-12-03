/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Review and agent config from drives (approved frames 2 and 3, option B): one line above the setup card naming each
// drive that loads it and where the mark came from, a chip on each row, the blocker when the organisation's switch is
// off, and Change opening the first marked drive's Edit.
import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { OperatorProvider } from "../../../wardyn/operator-context";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { AGENT_CONFIG, DRIVE_AGENT_CONFIG_OFF } from "../../../wardyn/copy/agent-config";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import type { MeDrive, MeDriveCatalogue } from "../../../../lib/api/me-drives";
import type { PreflightResult } from "../../../../lib/types/preflight";
import type { RunAttachment } from "../../../../lib/types/new-run-contract";
import type { RunIntent } from "../draft/run-intent";
import { NEW_RUN_SCREENS, NewRunRoute, useNewRunDispatch, useNewRunDraft, type Seed, type SeedLoaders } from "../new-run-route";
import { ReviewScreen } from "./review-screen";

const { checks, wfetchMock } = vi.hoisted(() => ({ checks: { current: {} as Record<string, unknown> }, wfetchMock: vi.fn() }));
vi.mock("../draft/use-intent-checks", () => ({
  useDraftIdentity: () => ({ principal: "alice", resolved: true, revision: 1, authGeneration: 0 }),
  useIntentChecks: () => checks.current,
}));
vi.mock("../../../../lib/api/core", async (orig) => ({ ...(await orig<typeof import("../../../../lib/api/core")>()), wfetch: (...a: unknown[]) => wfetchMock(...a) }));

const TEMPLATE_ID = "22222222-2222-4222-8222-222222222222";
const RUN_ID = "11111111-1111-4111-8111-111111111111";
const INERT = Object.fromEntries(Object.keys(NEW_RUN_SCREENS).map((name) => [name, () => null])) as unknown as typeof NEW_RUN_SCREENS;
const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });

const SKILLS: MeDrive = {
  id: "33333333-3333-4333-8333-333333333333", name: "Platform skills", section: "user", source: "team", backend: "docker_volume",
  target: "/home/agent/drives/platform-skills", writable: false, enforcement: "none", legacy: false, owned: false, team: true, shared_with: ["platform-team"],
};
const MINE: MeDrive = {
  id: "44444444-4444-4444-8444-444444444444", name: "My drive", section: "user", source: "personal", backend: "docker_volume",
  target: "/home/agent/drive", writable: true, enforcement: "none", legacy: false, owned: true, team: false,
};
const CATALOGUE: MeDriveCatalogue = { drives: [SKILLS, MINE], pool_checked: true };
const BASE: RunIntent = {
  shape: "environment", experience: "interactive", runner_pool_id: "pool-general", image: "registry.example/app:1",
  start_folder: { kind: "attachment", drive_id: SKILLS.id },
};
const TEMPLATE: RunIntent = { ...BASE, drives: [{ drive_id: SKILLS.id, read_only: true, agent_config: true }, { drive_id: MINE.id }] };

const attachment = (d: MeDrive, over: Partial<RunAttachment> = {}): RunAttachment =>
  ({ kind: "drive", drive_id: d.id, name: d.name, target: d.target, read_only: !d.writable, starts_here: false, ...over });
const answered = (pre: PreflightResult | null, over: Record<string, unknown> = {}) => ({
  generation: 5, preflightRead: { generation: 5, at: Date.now() - 1000 }, preflight: vi.fn(), preflightResult: pre, preflightError: null,
  preflightReason: "", preflightField: "", preview: { result: null, retry: vi.fn() }, ...over,
});

const Probe = () => {
  const d = useNewRunDraft();
  return <p data-testid="draft">{JSON.stringify({ intent: d.intent, open: d.guided.openEditDrive })}</p>;
};
const Where = () => <p data-testid="path">{useLocation().search}</p>;
const now = () => JSON.parse(screen.getByTestId("draft").textContent!) as { intent: RunIntent; open?: string };

/** Marks My drive after the seed, as the person does on Files. */
function Marks({ children }: { children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const [done, setDone] = React.useState(false);
  React.useEffect(() => {
    dispatch({ type: "edit", apply: (i) => ({ ...i, drives: [...(i.drives ?? []), { drive_id: MINE.id, agent_config: true }].filter((d, n, all) => all.findIndex((x) => x.drive_id === d.drive_id) === n).map((d) => (d.drive_id === MINE.id ? { ...d, agent_config: true } : d)) }) });
    setDone(true);
  }, [dispatch]);
  return done ? children : null;
}

function open(intent: RunIntent, o: { via?: "template" | "again"; mark?: boolean; catalogue?: MeDriveCatalogue | null; groups?: string[] } = {}) {
  const loaders: SeedLoaders = {
    template: async (): Promise<Seed> => ({ origin: { kind: "template", id: TEMPLATE_ID, revision: 1, name: "Frontend investigation", templateKind: "template" }, intent }),
    again: async (): Promise<Seed> => ({ origin: { kind: "again", runId: RUN_ID, title: "Nightly" }, intent }),
  };
  wfetchMock.mockImplementation(async (path: string, init?: { method?: string }) => {
    if (path.startsWith("/me/drives")) return json(CATALOGUE);
    if (path === "/me/walls") return json({ spec: {} });
    if (path === "/templates" && init?.method !== "POST") return json({ templates: [], publish: { org: false, groups: o.groups ?? [], group_labels: { "g-1": "Platform" }, groups_unverified: false } });
    if (path.startsWith("/templates/")) return json({ document: { needs_setup: [] } });
    throw new Error(`unexpected ${path}`);
  });
  const Review = (p: React.ComponentProps<typeof ReviewScreen>) => (
    <><ReviewScreen {...p} driveCatalogue={o.catalogue === undefined ? CATALOGUE : o.catalogue} ownDriveIds={new Set([MINE.id])} /><Probe /></>
  );
  const door = o.via === "again" ? `again=${RUN_ID}` : `template=${TEMPLATE_ID}&rev=1`;
  render(
    <MemoryRouter initialEntries={[`/runs/new?${door}`]}>
      <OperatorProvider operator={false} principal="alice">
        <Routes>
          <Route path="/runs/new" element={<><NewRunRoute loaders={loaders} screens={{ ...INERT, files: () => <Probe />, review: (p) => (o.mark ? <Marks><Review {...p} /></Marks> : <Review {...p} />) }} /><Where /></>} />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
}
const line = () => screen.findByTestId("agent-config-line");

beforeEach(() => {
  checks.current = answered({ ...SCENARIO_PREFLIGHT.member, attachments: [attachment(SKILLS, { agent_config: true }), attachment(MINE)] } as PreflightResult);
});
afterEach(() => {
  cleanup();
  wfetchMock.mockReset();
});

describe("Review: the line above the setup card", () => {
  it("names a template's marked team drive with its source and who decides what it loads", async () => {
    open(TEMPLATE);
    const l = await line();
    expect(l).toHaveTextContent(`${AGENT_CONFIG.REVIEW_LEAD(1)} Platform skills, from the template Frontend investigation.`);
    expect(l).toHaveTextContent("Anyone who can write Platform skills decides what it loads.");
  });

  it("names the person's own drive as added by you, beside the template's", async () => {
    open(TEMPLATE, { mark: true });
    await waitFor(() => expect(screen.getByTestId("agent-config-line")).toHaveTextContent(AGENT_CONFIG.REVIEW_LEAD(2)));
    expect(screen.getByTestId("agent-config-line")).toHaveTextContent(
      "Loads agent config from 2 drives: Platform skills, from the template Frontend investigation, and My drive, added by you.",
    );
    // Only the team drive is written by others.
    expect(screen.getByTestId("agent-config-line")).toHaveTextContent("Anyone who can write Platform skills decides what it loads.");
  });

  it("says the run you are running again, for a mark the kept launch held", async () => {
    open({ ...BASE, drives: [{ drive_id: MINE.id, agent_config: true }] }, { via: "again" });
    expect((await line())).toHaveTextContent(`My drive, ${AGENT_CONFIG.REVIEW_FROM_AGAIN}.`);
    expect(screen.getByTestId("agent-config-line")).not.toHaveTextContent("Anyone who can write");
  });

  it("is not there when no drive is marked", async () => {
    checks.current = answered({ ...SCENARIO_PREFLIGHT.member, attachments: [attachment(SKILLS)] } as PreflightResult);
    open({ ...BASE, drives: [{ drive_id: SKILLS.id, read_only: true }] });
    await screen.findByRole("button", { name: /Launch run/ });
    expect(screen.queryByTestId("agent-config-line")).toBeNull();
    expect(screen.queryByText(AGENT_CONFIG.REVIEW_CHIP)).toBeNull();
  });

  it("puts a chip on the marked rows of What it works on, and none on the others", async () => {
    open(TEMPLATE);
    await line();
    const rows = document.querySelector("[data-review-group=work]") as HTMLElement;
    expect(within(rows).getAllByText(AGENT_CONFIG.REVIEW_CHIP)).toHaveLength(1);
  });

  it("Change opens Files with the first marked drive's Edit asked for", async () => {
    open(TEMPLATE);
    await userEvent.click(await within(await line()).findByRole("button", { name: AGENT_CONFIG.REVIEW_CHANGE }));
    expect(now().open).toBe(SKILLS.id);
    expect(screen.getByTestId("path").textContent).toContain("step=files");
  });
});

describe("Review: the organisation's switch is off", () => {
  beforeEach(() => {
    checks.current = answered(null, { preflightError: "This organisation does not let a run take agent config from a drive.", preflightReason: DRIVE_AGENT_CONFIG_OFF, preflightField: "" });
  });

  it("holds Launch with the frame's sentence naming the drive, and Don't load it unmarks it, keeping the drive attached", async () => {
    open(TEMPLATE);
    const blockers = await waitFor(() => {
      const el = document.getElementById("nr-blockers") as HTMLElement;
      expect(el).toHaveTextContent(AGENT_CONFIG.REFUSED(["Platform skills"]));
      return el;
    });
    expect(screen.getByRole("button", { name: /Launch run/ })).toBeDisabled();
    await userEvent.click(within(blockers).getByRole("button", { name: AGENT_CONFIG.REFUSED_FIX(1) }));
    await waitFor(() => expect(now().intent.drives).toEqual([{ drive_id: SKILLS.id, read_only: true }, { drive_id: MINE.id }]));
  });

  it("names every marked drive and offers one button for them all", async () => {
    open(TEMPLATE, { mark: true });
    await waitFor(() => expect(document.getElementById("nr-blockers")).toHaveTextContent(AGENT_CONFIG.REFUSED(["Platform skills", "My drive"])));
    expect(within(document.getElementById("nr-blockers")!).getByRole("button", { name: AGENT_CONFIG.REFUSED_FIX(2) })).toBeInTheDocument();
  });
});

describe("Review: Save as template names what the saved template marks", () => {
  // No markedFor is injected: the line is the screen's own wiring, over the draft the dialog filters.
  const saveLine = async () => {
    await userEvent.click(await screen.findByRole("button", { name: NR_REVIEW.SAVE_TEMPLATE }));
    return within(await screen.findByRole("dialog"));
  };

  it("names both marked drives for Only me, then only the shared one once the audience is a group", async () => {
    open(TEMPLATE, { mark: true, groups: ["g-1"] });
    await line();
    const dialog = await saveLine();
    expect(await dialog.findByTestId("save-as-agent-config")).toHaveTextContent(`${AGENT_CONFIG.SAVE_LEAD} Platform skills and My drive.`);
    await userEvent.selectOptions(dialog.getByLabelText("Available to"), "Platform group");
    const note = dialog.getByTestId("save-as-agent-config");
    expect(note).toHaveTextContent(`${AGENT_CONFIG.SAVE_LEAD} Platform skills. ${AGENT_CONFIG.SAVE_TAIL}`);
    expect(note).not.toHaveTextContent("My drive");
    // The dialog's filtered draft is what the line names, not the draft behind it: Review still marks both.
    expect(now().intent.drives).toEqual([{ drive_id: SKILLS.id, read_only: true, agent_config: true }, { drive_id: MINE.id, agent_config: true }]);
  });

  it("names no drive once the part that holds them is left out of a subset", async () => {
    open(TEMPLATE, { groups: ["g-1"] });
    await line();
    const dialog = await saveLine();
    expect(await dialog.findByTestId("save-as-agent-config")).toHaveTextContent("Platform skills");
    await userEvent.click(dialog.getByRole("radio", { name: "Choose a subset" }));
    await userEvent.click(dialog.getByRole("checkbox", { name: /What it works on/i }));
    expect(dialog.queryByTestId("save-as-agent-config")).toBeNull();
  });
});
