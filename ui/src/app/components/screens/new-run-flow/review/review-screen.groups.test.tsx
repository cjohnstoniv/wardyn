/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { setField } from "../../../../../test/set-field";
import { OperatorProvider } from "../../../wardyn/operator-context";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import { ENDS_NONE } from "../../../wardyn/copy/run-lifetime";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { NR_SHAPE } from "../../../wardyn/copy/new-run/shape";
import { NR_TEMPLATES } from "../../../wardyn/copy/new-run/templates";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { health } from "../../../../lib/api/health";
import { RUN_WAIT } from "../../../../lib/runner-pool-refusals";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import type { PreflightResult } from "../../../../lib/types/preflight";
import { intentToWire } from "../draft/intent-to-wire";
import type { RunIntent } from "../draft/run-intent";
import { NEW_RUN_SCREENS, NewRunRoute, useNewRunDraft, type Seed, type SeedLoaders } from "../new-run-route";
import { runDocumentText } from "../document/run-document";
import { ReviewScreen } from "./review-screen";
import { NR_LAUNCH_STALE } from "../../../wardyn/copy/new-run/launch";
import { NR_RUN_IN } from "../../../wardyn/copy/new-run/run-in";
import { weekdayClock } from "../../run-detail/run-ends-row";

const setSecretMock = vi.hoisted(() => vi.fn());
vi.mock("../../../../lib/api/secrets", () => ({ secrets: { setSecret: (...a: unknown[]) => setSecretMock(...a) } }));
const { checks, wfetchMock } = vi.hoisted(() => ({
  checks: { current: {} as Record<string, unknown>, params: undefined as { body: unknown } | undefined },
  wfetchMock: vi.fn(),
}));
vi.mock("../draft/use-intent-checks", () => ({
  useDraftIdentity: () => ({ principal: "alice", resolved: true, revision: 1, authGeneration: 0 }),
  useIntentChecks: (params: { body: unknown }) => {
    checks.params = params;
    return checks.current;
  },
}));
vi.mock("../../../../lib/api/core", async (orig) => ({ ...(await orig<typeof import("../../../../lib/api/core")>()), wfetch: (...a: unknown[]) => wfetchMock(...a) }));

const GENERATION = 5;
const RUN_ID = "11111111-1111-4111-8111-111111111111";
const TEMPLATE_ID = "22222222-2222-4222-8222-222222222222";
const preflight = vi.fn();
const retry = vi.fn();
const answered = (pre: PreflightResult | null, age = 1000, over: Record<string, unknown> = {}) => ({
  generation: GENERATION,
  preflightRead: pre ? { generation: GENERATION, at: Date.now() - age } : null,
  preflight,
  preflightResult: pre,
  preflightError: null,
  preflightReason: "",
  preview: { result: null, retry },
  ...over,
});

// Every screen but Review stays out of the way: Change links move the URL and nothing mounts.
const INERT = Object.fromEntries(Object.keys(NEW_RUN_SCREENS).map((name) => [name, () => null])) as unknown as typeof NEW_RUN_SCREENS;

const AGENT: RunIntent = {
  shape: "agent_task", experience: "interactive", runner_pool_id: "pool-general", no_repositories_or_drives: true,
  workload: { kind: "agent_task", agent: "claude-code" },
  tools: [{ id: "claude-code", kind: "harness" }],
  startup: { kind: "harness", tool: "claude-code", prompt: "Fix the build" },
};
const APP: RunIntent = { shape: "application", experience: "background", workload: { kind: "command", command: "make test" }, no_repositories_or_drives: true };

function Probe() {
  const draft = useNewRunDraft();
  return <p data-testid="intent">{JSON.stringify(draft.intent)}</p>;
}
function Where() {
  const l = useLocation();
  return <p data-testid="path">{l.pathname + l.search}</p>;
}
const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });

interface Open {
  /** Which door seeded the draft: a template may open Review with setup left to do. */
  via?: "again" | "template";
  query?: string;
  needs?: { field: string }[];
  onLaunch?: () => void;
  /** The read of the template's document; a template origin only. */
  templateRead?: () => Promise<Response>;
  /** GET /setup/status; Review reads the roster from it. Unset: the read fails, which stays silent. */
  status?: unknown;
  /** GET /me/drives, read only for a draft that keeps its work folder. */
  drives?: unknown;
  /** GET /me/drives, one answer per read; wins over `drives`. */
  drivesFn?: () => unknown;
  /** GET /policies/default's units, one answer per read, and GET /governance/requests beside it. */
  units?: () => { contexts: unknown[]; list: unknown };
  /** GET /me/walls: the spec the person saved, or "fail" for a read that fails. */
  walls?: Record<string, unknown> | "fail";
}
function open(intent: RunIntent, o: Open = {}) {
  const loaders: SeedLoaders = {
    template: async (): Promise<Seed> => ({ origin: { kind: "template", id: TEMPLATE_ID, revision: 1, name: "Nightly", templateKind: "template" }, intent }),
    again: async (): Promise<Seed> => ({ origin: { kind: "again", runId: RUN_ID, title: "Nightly" }, intent }),
  };
  wfetchMock.mockImplementation(async (path: string, init?: { method?: string }) => {
    if (path === "/setup/status" && o.status) return json(o.status);
    if (path.startsWith("/me/drives")) return json(o.drivesFn ? o.drivesFn() : o.drives ?? { drives: [], pool_checked: true });
    if (o.units && path.startsWith("/policies/default")) return json({ contexts: o.units().contexts });
    if (o.units && path.startsWith("/governance/requests")) return json(o.units().list);
    if (path === "/me/walls" && o.walls === "fail") throw new Error("walls unavailable");
    if (path === "/me/walls") return json({ spec: o.walls ?? {} });
    if (path === "/templates" && init?.method === "POST") return json({ id: "t9", kind: "template" });
    if (path === "/templates") return json({ templates: [], publish: { org: false, groups: [], groups_unverified: false } });
    if (path.startsWith("/templates/")) return o.templateRead ? o.templateRead() : json({ document: { needs_setup: o.needs ?? [] } });
    throw new Error(`unexpected ${path}`);
  });
  const door = o.via === "template" ? `template=${TEMPLATE_ID}&rev=1` : `again=${RUN_ID}`;
  render(
    <MemoryRouter initialEntries={[`/runs/new?${door}${o.query ?? ""}`]}>
      <OperatorProvider operator={false} principal="alice">
        <Routes>
          <Route
            path="/runs/new"
            element={<><NewRunRoute loaders={loaders} screens={{ ...INERT, review: (p) => <><ReviewScreen {...p} onLaunch={o.onLaunch} /><Probe /></> }} /><Where /></>}
          />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
}
const launch = () => screen.getByRole("button", { name: NR_REVIEW.LAUNCH_RUN });
const path = () => screen.getByTestId("path").textContent;
const blockerList = () => document.getElementById("nr-blockers") as HTMLElement;
const group = (id: string) => within(document.querySelector(`[data-review-group=${id}]`) as HTMLElement);
const intentNow = () => JSON.parse(screen.getByTestId("intent").textContent ?? "{}") as RunIntent;
const ready = async () => screen.findByRole("button", { name: NR_REVIEW.LAUNCH_RUN });

beforeEach(() => {
  checks.current = answered(SCENARIO_PREFLIGHT.member);
  preflight.mockReset();
  retry.mockReset();
});
afterEach(() => {
  cleanup();
  wfetchMock.mockReset();
  vi.restoreAllMocks();
});

describe("Review groups", () => {
  it("shows the six groups with who put each value there", async () => {
    open(AGENT);
    await ready();
    const labels = Array.from(document.querySelectorAll("[data-review-group] h3")).map((h) => h.textContent);
    expect(labels).toEqual([NR_REVIEW.GROUP_RUN, NR_REVIEW.GROUP_WHERE, NR_REVIEW.GROUP_WORK, NR_REVIEW.GROUP_TOOLS, NR_REVIEW.GROUP_ACCESS, NR_REVIEW.GROUP_LIMITS]);
    expect(document.querySelector("[data-review-group][data-blocked]")).toBeNull();
    expect(group("run").getByText(NR_REVIEW.VALUE_AGENT)).toBeInTheDocument();
    expect(group("run").getByText(NR_REVIEW.TIMING_INTERACTIVE)).toBeInTheDocument();
    expect(group("where").getByText(NR_REVIEW.WHERE_VALUE("General"))).toBeInTheDocument();
    expect(group("where").getByText(NR_REVIEW.WHERE_DETAIL("Organisation pool", 6, 10))).toBeInTheDocument();
    expect(group("where").getByText(NR_REVIEW.PROV_ORG_DEFAULT)).toBeInTheDocument();
    // #3043: provenance is a caption, not a link-coloured word that goes nowhere.
    expect(group("where").getByText(NR_REVIEW.PROV_ORG_DEFAULT).className).toContain("text-muted-foreground");
    expect(group("where").getByText(NR_REVIEW.PROV_ORG_DEFAULT).className).not.toContain("text-primary");
    expect(group("work").getByText(NR_REVIEW.WORK_NONE)).toBeInTheDocument();
    expect(group("tools").getByText(NR_REVIEW.HARNESS_STARTS)).toBeInTheDocument();
    expect(group("tools").getByText("Fix the build")).toBeInTheDocument();
    expect(group("tools").getByText(NR_SHAPE.SOURCE_AGAIN)).toBeInTheDocument();
    expect(group("limits").getByText(NR_SHARED.JOIN(NR_SHARED.CPU("2"), NR_SHARED.MIB("4,096")))).toBeInTheDocument();
  });

  it("shows attached drives (drives[]) by name, path and access, counts them before the server answers, and lists them as kept", async () => {
    const DRIVE = "11111111-1111-4111-8111-111111111111";
    const SHARE = "22222222-2222-4222-8222-222222222222";
    const withDrives: RunIntent = {
      ...AGENT, no_repositories_or_drives: undefined, drives: [{ drive_id: DRIVE }, { drive_id: SHARE }],
      start_folder: { kind: "attachment", drive_id: DRIVE },
    };
    checks.current = answered({
      ...SCENARIO_PREFLIGHT.member,
      attachments: [
        { kind: "drive", drive_id: DRIVE, name: "Your drive", target: "/home/agent/drive", read_only: false, starts_here: true },
        { kind: "drive", drive_id: SHARE, name: "Data team share", target: "/home/agent/shared/data-team-share", read_only: true, starts_here: false },
      ],
    } as unknown as PreflightResult);
    open(withDrives);
    await ready();
    const work = group("work");
    expect(work.getByText(NR_REVIEW.WORK_ITEMS(2))).toBeInTheDocument();
    expect(work.getByText("Data team share")).toBeInTheDocument();
    expect(work.getByText("/home/agent/shared/data-team-share")).toBeInTheDocument();
    expect(work.getByText(NR_FILES.ACCESS_READ)).toBeInTheDocument();
    cleanup();
    checks.current = answered(null);
    open(withDrives);
    await screen.findAllByText(NR_REVIEW.GROUP_WORK);
    await waitFor(() => expect(group("work").getByText(NR_REVIEW.WORK_ITEMS(2))).toBeInTheDocument());
  });

  it.each([
    ["an ask over the cap is shown held to it", { ends_after_sec: 36_000 }, "2 hours"],
    ["no end shows as No end when the answer allows it", { no_end: true }, ENDS_NONE],
  ])("Limits summary: %s", async (_name, ask, text) => {
    const limits = { lifetime_sec: { default: { value: 3600 }, cap: { value: 7200 } }, no_end_allowed: true };
    checks.current = answered({ ...SCENARIO_PREFLIGHT.member, limits } as unknown as PreflightResult);
    open({ ...AGENT, ...ask });
    await ready();
    expect(group("limits").getByText(NR_REVIEW.LIMITS_VALUE("2", "4,096", text))).toBeInTheDocument();
  });

  it("shows a document-only field as a read-only row with its Run document chip, no Change on the row", async () => {
    open({ ...AGENT, image: "example/base:1", ends_after_sec: 3600 });
    await ready();
    const where = group("where");
    expect(where.getByText("image")).toBeInTheDocument();
    expect(where.getByText("example/base:1")).toBeInTheDocument();
    expect(where.getByText(NR_REVIEW.DOC_ONLY_CHIP)).toBeInTheDocument();
    const limits = group("limits");
    expect(limits.getByText("ends_after_sec")).toBeInTheDocument();
    expect(limits.getByText(NR_REVIEW.LIMITS_VALUE("2", "4,096", "1 hour"))).toBeInTheDocument();
    expect(within(document.querySelector("[data-review-group=where]") as HTMLElement).getAllByRole("button", { name: new RegExp(NR_REVIEW.CHANGE) })).toHaveLength(1);
  });

  it("opens a group's Change as a disclosure that closes again", async () => {
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    const change = screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_WORK}` });
    expect(change).toHaveAttribute("aria-expanded", "false");
    await user.click(change);
    const close = screen.getByRole("button", { name: `${NR_REVIEW.CLOSE} ${NR_REVIEW.GROUP_WORK}` });
    expect(close).toHaveAttribute("aria-expanded", "true");
    await user.click(screen.getByRole("button", { name: NR_REVIEW.EDIT_FILES }));
    expect(path()).toContain("step=files");
  });

  it("edits the CPU and memory in place and the draft follows; text it cannot read holds Launch and Done", async () => {
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_LIMITS}` }));
    setField(screen.getByLabelText(NR_REVIEW.CPU_LABEL), "0.5");
    setField(screen.getByLabelText(NR_REVIEW.MEMORY_LABEL), "1536");
    expect(intentNow().resources).toEqual({ cpu_millis: 500, memory_mib: 1536 });
    setField(screen.getByLabelText(NR_REVIEW.CPU_LABEL), "abc");
    expect(screen.getByLabelText(NR_REVIEW.CPU_LABEL)).toHaveAttribute("aria-invalid", "true");
    // The draft keeps the last valid CPU, so neither Launch nor Done goes on over the field that shows something else.
    expect(intentNow().resources?.cpu_millis).toBe(500);
    expect(within(blockerList()).getByText(NR_REVIEW.BLOCKER_LIMITS)).toBeInTheDocument();
    expect(launch()).toBeDisabled();
    expect(screen.getByRole("button", { name: NR_REVIEW.DONE })).toBeDisabled();
    // An emptied field holds too; closing the editor drops the text and the hold.
    setField(screen.getByLabelText(NR_REVIEW.CPU_LABEL), "");
    expect(launch()).toBeDisabled();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CLOSE} ${NR_REVIEW.GROUP_LIMITS}` }));
    expect(within(blockerList()).queryByText(NR_REVIEW.BLOCKER_LIMITS)).toBeNull();
  });

  it("takes memory as Review prints it, and holds Launch over a fraction", async () => {
    const user = userEvent.setup();
    open({ ...AGENT, resources: { cpu_millis: 2000, memory_mib: 4096 } });
    await ready();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_LIMITS}` }));
    setField(screen.getByLabelText(NR_REVIEW.MEMORY_LABEL), "8192.5");
    expect(launch()).toBeDisabled();
    expect(intentNow().resources?.memory_mib).toBe(4096);
    setField(screen.getByLabelText(NR_REVIEW.MEMORY_LABEL), "8,192");
    expect(intentNow().resources?.memory_mib).toBe(8192);
    expect(within(blockerList()).queryByText(NR_REVIEW.BLOCKER_LIMITS)).toBeNull();
  });

  it("reads the units to run in once, so Check again refreshes the Where row with the blockers", async () => {
    open(AGENT);
    await ready();
    expect(wfetchMock.mock.calls.filter(([p]) => String(p).startsWith("/policies/default"))).toHaveLength(1);
  });

  it("Check again reloads the unit: the Where row's end time and the blockers follow, and a failed reload says so", async () => {
    const user = userEvent.setup();
    const home = { unit_id: "u-plat", unit_name: "Platform", home: true };
    const pay = { unit_id: "u-pay", unit_name: "Payments", home: false };
    const elevation = (ends: string) => ({ id: "c1", state: "applied", kind: "elevation", unit_id: "u-pay", unit_name: "Payments", ends_at: ends, mine: true, decidable: false, deciders: [] });
    const first = new Date(Date.now() + 3 * 3_600_000).toISOString();
    const later = new Date(Date.now() + 30 * 3_600_000).toISOString();
    let answer: { contexts: unknown[]; list: unknown } | null = { contexts: [home, pay], list: { requests: [elevation(first)], offered: [], image_offered: false } };
    checks.current = answered(SCENARIO_PREFLIGHT.member, 61_000);
    open({ ...AGENT, run_in: "u-pay" }, { units: () => { if (!answer) throw new Error("down"); return answer; } });
    expect(await screen.findByText(NR_RUN_IN.REVIEW_ENDS(weekdayClock(first)))).toBeInTheDocument();
    const again = () => user.click(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })[0]);

    answer = null;
    await again();
    expect(await screen.findByText(NR_LAUNCH_STALE)).toBeInTheDocument();

    answer = { contexts: [home, pay], list: { requests: [elevation(later)], offered: [], image_offered: false } };
    await again();
    expect(await screen.findByText(NR_RUN_IN.REVIEW_ENDS(weekdayClock(later)))).toBeInTheDocument();
    expect(screen.queryByText(NR_LAUNCH_STALE)).toBeNull();

    answer = { contexts: [home], list: { requests: [], offered: [{ unit_id: "u-pay", unit_name: "Payments", max_elevation: "8h" }], image_offered: false } };
    await again();
    await waitFor(() => expect(screen.queryByText(NR_RUN_IN.REVIEW_ENDS(weekdayClock(later)))).toBeNull());
    expect(within(blockerList()).getByText(/Payments/)).toBeInTheDocument();
  });

  it("reopens Limits with the CPU the draft holds, not the row's rounded figure", async () => {
    const user = userEvent.setup();
    open({ ...AGENT, resources: { cpu_millis: 4, memory_mib: 4096 } });
    await ready();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_LIMITS}` }));
    expect(screen.getByLabelText(NR_REVIEW.CPU_LABEL)).toHaveValue("0.004");
    expect(within(blockerList()).queryByText(NR_REVIEW.BLOCKER_LIMITS)).toBeNull();
  });

  it("edits an application's command in place", async () => {
    const user = userEvent.setup();
    open(APP);
    await ready();
    expect(group("tools").getByText("make test")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_TOOLS}` }));
    setField(screen.getByLabelText(NR_REVIEW.COMMAND_LABEL), "make lint");
    expect(intentNow().workload).toEqual({ kind: "command", command: "make lint" });
  });
});

describe("Review: an application server (#1994)", () => {
  const SERVER: RunIntent = {
    shape: "application", experience: "interactive", no_repositories_or_drives: true, runner_pool_id: "pool-general",
    startup: { kind: "command", command: "npm run dev" },
    inline_policy: { ui_apps: [{ name: "web", port: 3000, path: "/" }, { name: "api", port: 8080, path: "/api" }] },
  };
  const gatewayIs = (ui_sandbox?: { enabled: boolean }) => vi.spyOn(health, "health").mockResolvedValue({ status: "ok", ...(ui_sandbox && { ui_sandbox }) });

  it("names the server, its start command and each port, and opens Launch with the gateway on", async () => {
    gatewayIs({ enabled: true });
    open(SERVER);
    await ready();
    await waitFor(() => expect(launch()).toBeEnabled());
    expect(screen.getByText(NR_REVIEW.SETUP_APPLICATION_SERVER)).toBeInTheDocument();
    const run = group("run");
    expect(run.getByText(NR_REVIEW.VALUE_APPLICATION)).toBeInTheDocument();
    expect(run.getByText(NR_REVIEW.TIMING_APPLICATION_SERVER)).toBeInTheDocument();
    const rows = Array.from(document.querySelectorAll<HTMLElement>("[data-app]"));
    expect(rows.map((r) => r.textContent)).toEqual([
      `web${NR_REVIEW.APP_PORT(3000)}${NR_REVIEW.APP_OPENS("/")}`,
      `api${NR_REVIEW.APP_PORT(8080)}${NR_REVIEW.APP_OPENS("/api")}`,
    ]);
    expect(group("tools").getByText("npm run dev")).toBeInTheDocument();
    expect(group("tools").getByText(NR_REVIEW.TOOLS_START_COMMAND)).toBeInTheDocument();
    expect(run.queryByText(NR_REVIEW.DOC_ONLY_CHIP)).not.toBeInTheDocument();
  });

  it("holds Launch with one blocker, on the Run group, linking to the Run step, when the gateway is off", async () => {
    gatewayIs();
    const user = userEvent.setup();
    open(SERVER);
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKERS_ONE);
    expect(within(blockerList()).getByRole("listitem")).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF);
    expect(launch()).toBeDisabled();
    const blocked = Array.from(document.querySelectorAll("[data-review-group][data-blocked]")).map((g) => g.getAttribute("data-review-group"));
    expect(blocked).toEqual(["run"]);
    await user.click(within(blockerList()).getByRole("button", { name: NR_REVIEW.BLOCKER_GATEWAY_OFF }));
    await waitFor(() => expect(path()).toContain("step=run"));
  });

  it("Check again reads /healthz again, so a gateway turned on since clears the blocker", async () => {
    const spy = gatewayIs();
    const user = userEvent.setup();
    open(SERVER);
    await ready();
    await waitFor(() => expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF));
    expect(spy).toHaveBeenCalledTimes(1);
    gatewayIs({ enabled: true });
    await user.click(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })[0]);
    await waitFor(() => expect(blockerList()).not.toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF));
  });

  it("Check again keeps the blocker while /healthz still says off", async () => {
    const spy = gatewayIs();
    const user = userEvent.setup();
    open(SERVER);
    await ready();
    await waitFor(() => expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF));
    await user.click(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })[0]);
    await waitFor(() => expect(spy).toHaveBeenCalledTimes(2));
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF);
    expect(launch()).toBeDisabled();
  });

  it("Check again does not take a failed /healthz read for off or for on: the blocker state is unchanged", async () => {
    const spy = gatewayIs();
    const user = userEvent.setup();
    open(SERVER);
    await ready();
    await waitFor(() => expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF));
    spy.mockResolvedValue({});
    await user.click(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })[0]);
    await waitFor(() => expect(spy).toHaveBeenCalledTimes(2));
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_GATEWAY_OFF);
  });

  it("does not call the gateway off before /healthz has answered, and never for a script", async () => {
    vi.spyOn(health, "health").mockResolvedValue({});
    open(SERVER);
    await ready();
    expect(blockerList()).toBeEmptyDOMElement();
    cleanup();
    gatewayIs();
    open(APP);
    await ready();
    expect(blockerList()).toBeEmptyDOMElement();
  });

  it("shows the server's clamp warning and no port rows when governance strips the apps", async () => {
    gatewayIs({ enabled: true });
    const warning = 'dropped 2 ui_app(s) denied by governance profile "Platform team": web:3000,api:8080';
    checks.current = answered({ ...SCENARIO_PREFLIGHT.member, warnings: [warning] }, 1000, {
      preview: { result: { spec: {}, source: { name: "Default" }, pending: [], warnings: [], repository_access: [] }, retry },
    });
    open(SERVER);
    await ready();
    expect(screen.getByText(warning)).toBeInTheDocument();
    expect(document.querySelector("[data-app]")).toBeNull();
    expect(screen.queryByText(NR_REVIEW.APP_OPENS("/"))).not.toBeInTheDocument();
  });

  it("shows the ports the policy preview kept, not the ones asked for", async () => {
    gatewayIs({ enabled: true });
    checks.current = answered(SCENARIO_PREFLIGHT.member, 1000, {
      preview: { result: { spec: { ui_apps: [{ name: "web", port: 3000, path: "/" }] }, source: { name: "Default" }, pending: [], warnings: [], repository_access: [] }, retry },
    });
    open(SERVER);
    await ready();
    expect(Array.from(document.querySelectorAll("[data-app]")).map((r) => r.getAttribute("data-app"))).toEqual(["web"]);
  });

  it("edits the start command in place", async () => {
    gatewayIs({ enabled: true });
    const user = userEvent.setup();
    open(SERVER);
    await ready();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_TOOLS}` }));
    setField(screen.getByLabelText(NR_REVIEW.COMMAND_LABEL), "pnpm dev");
    expect(intentNow().startup).toEqual({ kind: "command", command: "pnpm dev" });
  });

  it("blocks Launch on a bad port with the Run step's sentence", async () => {
    gatewayIs({ enabled: true });
    open({ ...SERVER, inline_policy: { ui_apps: [{ name: "web", port: 70000 }, { name: "api", port: 70000 }] } });
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    expect(blockerList()).toHaveTextContent(NR_RUN.PORT_INVALID);
    expect(launch()).toBeDisabled();
  });

  it.each([
    ["a repeated name", [{ name: "web", port: 3000 }, { name: "web", port: 3001 }], "Two applications are named web. Give each its own name."],
    ["a name the server refuses", [{ name: "Web App", port: 3000 }], "Use lower-case letters, numbers and dashes, up to 32 characters, starting and ending with a letter or number."],
    ["a path the server refuses", [{ name: "web", port: 3000, path: "//host" }], 'Start the path with a single /, with no host and no "..".'],
  ])("blocks Launch on %s with the Run step's sentence", async (_what, ui_apps, text) => {
    gatewayIs({ enabled: true });
    open({ ...SERVER, inline_policy: { ui_apps } });
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    expect(within(blockerList()).getByRole("listitem")).toHaveTextContent(text);
    expect(launch()).toBeDisabled();
  });
});

describe("Review notices", () => {
  it("states the pool at its limit in the server's sentence", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.full);
    open(AGENT);
    await ready();
    expect(screen.getByText(RUN_WAIT.AT_CAPACITY("CI jobs", 40))).toBeInTheDocument();
  });

  it("states what narrowed the request, with its source", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.governed);
    open({ ...AGENT, resources: { cpu_millis: 16000, memory_mib: 16384 } });
    await ready();
    expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
    expect(screen.getByText(`${NR_REVIEW.NARROWED_APPLIES("8 CPU · 8,192 MiB")} ${NR_REVIEW.NARROWED_TAIL_CEILING}`)).toBeInTheDocument();
  });

  it("lists the preflight's warnings before launch", async () => {
    checks.current = answered({ ...SCENARIO_PREFLIGHT.member, warnings: ["inline_policy: a grant was dropped by your ceiling"] });
    open(AGENT);
    await ready();
    expect(screen.getByText("inline_policy: a grant was dropped by your ceiling")).toBeInTheDocument();
  });
});

describe("Review raw views", () => {
  it("shows the draft's real run document and toggles by replacing the URL", async () => {
    const user = userEvent.setup();
    open(AGENT, { query: "&step=review&view=yaml" });
    await screen.findByRole("heading", { name: NR_REVIEW.RAW_TITLE("YAML") });
    expect(document.querySelector("pre code")?.textContent).toBe(runDocumentText(AGENT, "yaml"));
    await user.click(screen.getByRole("button", { name: NR_REVIEW.VIEW_JSON }));
    await screen.findByRole("heading", { name: NR_REVIEW.RAW_TITLE("JSON") });
    expect(JSON.parse(document.querySelector("pre code")?.textContent ?? "")).toEqual({ api_version: "wardyn/v1", kind: "Run", intent: AGENT });
    expect(path()).toContain("view=json");
    await user.click(screen.getByRole("button", { name: NR_REVIEW.EDIT_FORMAT("JSON") }));
    expect(path()).toContain("step=document");
    expect(path()).toContain("format=json");
  });
});

describe("Review Save as", () => {
  it("reads who it can be shared with, saves without touching the draft, and announces it", async () => {
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    await user.click(screen.getByRole("button", { name: NR_REVIEW.SAVE_TEMPLATE }));
    const dialog = await screen.findByRole("dialog");
    expect(wfetchMock.mock.calls.some(([p, i]) => p === "/templates" && (i as { method?: string } | undefined)?.method === "GET")).toBe(true);
    setField(within(dialog).getByLabelText(NR_SAVE.NAME_LABEL), "Nightly");
    await user.click(within(dialog).getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByText(NR_SAVE.SAVED(NR_SHAPE.TEMPLATE_LABEL))).toBeInTheDocument();
    expect(intentNow()).toEqual(AGENT);
  });

  it("saves a policy as a policy", async () => {
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    await user.click(screen.getByRole("button", { name: NR_REVIEW.SAVE_POLICY }));
    expect(await screen.findByRole("dialog")).toHaveTextContent(NR_SAVE.TITLE_POLICY);
  });
});

// #2864: below sm the footer is a phone bar and the two Save actions sit behind More; the menu runs the same handlers.
describe("Review phone bar", () => {
  it("offers both Save actions in the More menu, which open the same dialogs", async () => {
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    await user.click(screen.getByRole("button", { name: NR_REVIEW.MORE_ARIA }));
    await user.click(await screen.findByRole("menuitem", { name: NR_REVIEW.SAVE_POLICY }));
    expect(await screen.findByRole("dialog")).toHaveTextContent(NR_SAVE.TITLE_POLICY);
  });

  it("keeps Launch run the footer's primary button and marks the footer for the phone bar", async () => {
    open(AGENT);
    await ready();
    const footer = screen.getByTestId("step-footer");
    expect(within(footer).getByRole("button", { name: NR_REVIEW.LAUNCH_RUN })).toBeInTheDocument();
    expect(within(footer).getByRole("button", { name: NR_REVIEW.MORE_ARIA })).toBeInTheDocument();
  });
});

describe("Review requests", () => {
  it("sends no body while the draft has a local issue, and the serialised draft once it is clean", async () => {
    open({ ...AGENT, tools: [] });
    await ready();
    expect(checks.params?.body).toBeNull();
    cleanup();
    open(AGENT);
    await ready();
    expect(checks.params?.body).toEqual(intentToWire(AGENT).body);
  });
});

describe("Review template setup read", () => {
  const needs = [{ field: "inline_policy.model_provider" }];
  const shut = () => {
    expect(launch()).toBeDisabled();
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_STALE);
  };

  it("keeps Launch shut while the template's setup is still being read", async () => {
    open(AGENT, { via: "template", templateRead: () => new Promise<Response>(() => {}) });
    await ready();
    shut();
  });

  it("keeps Launch shut when the read fails, and Check again reads it again", async () => {
    const user = userEvent.setup();
    let calls = 0;
    open(AGENT, { via: "template", templateRead: () => (++calls === 1 ? Promise.reject(new Error("offline")) : Promise.resolve(json({ document: { needs_setup: [] } }))) });
    await ready();
    await waitFor(() => expect(calls).toBe(1));
    shut();
    await user.click(screen.getByRole("button", { name: NR_REVIEW.CHECK_AGAIN }));
    await waitFor(() => expect(launch()).toBeEnabled());
    expect(calls).toBe(2);
    expect(blockerList()).toBeEmptyDOMElement();
  });

  it("still lists what the template left to set once it is read", async () => {
    open(AGENT, { via: "template", needs });
    await waitFor(() => expect(blockerList()).toHaveTextContent(NR_TEMPLATES.NEEDS_SETUP("Model provider")));
    expect(launch()).toBeDisabled();
  });
});

describe("Review provenance", () => {
  const FILES = ["workspace_mounts"];
  const withProvenance = (source: object) =>
    answered({ ...SCENARIO_PREFLIGHT.member, provenance: [{ field: FILES[0], value: "/work", source, effect: "added" }] } as PreflightResult);

  it("names a Run again value's origin, not the person", async () => {
    open(AGENT);
    await ready();
    expect(group("work").getByText(NR_SHAPE.SOURCE_AGAIN)).toBeInTheDocument();
    expect(group("work").queryByText(NR_REVIEW.PROV_ADDED)).toBeNull();
  });

  it("names the template a value came from", async () => {
    open(AGENT, { via: "template" });
    await ready();
    expect(group("work").getByText(NR_SHARED.JOIN(NR_SHAPE.SOURCE_TEMPLATE, "Nightly"))).toBeInTheDocument();
    expect(group("tools").getByText(NR_SHARED.JOIN(NR_SHAPE.SOURCE_TEMPLATE, "Nightly"))).toBeInTheDocument();
  });

  it("takes the server's provenance row over the draft's account", async () => {
    checks.current = withProvenance({ kind: "policy", name: "Platform team" });
    open(AGENT);
    await ready();
    expect(group("work").getByText(NR_SHARED.JOIN(NR_REVIEW.PROV_SOURCE_POLICY, "Platform team"))).toBeInTheDocument();
    cleanup();
    checks.current = withProvenance({ kind: "person" });
    open(AGENT);
    await ready();
    expect(group("work").getByText(NR_REVIEW.PROV_ADDED)).toBeInTheDocument();
    cleanup();
    checks.current = withProvenance({ kind: "model_provider" });
    open(AGENT);
    await ready();
    expect(group("tools").getByText(NR_REVIEW.PROV_MODEL_PROVIDER)).toBeInTheDocument();
  });

  it("shows the person's own pick as theirs once they change it, and not the template's ask as theirs", async () => {
    const user = userEvent.setup();
    open({ ...AGENT, resources: { cpu_millis: 2000, memory_mib: 4096 } });
    await ready();
    expect(group("limits").getByText(NR_SHAPE.SOURCE_AGAIN)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_LIMITS}` }));
    setField(screen.getByLabelText(NR_REVIEW.CPU_LABEL), "1");
    expect(group("limits").getByText(NR_REVIEW.PROV_SELECTED)).toBeInTheDocument();
  });

  it("does not call a template's narrowed ask the person's", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.governed);
    open({ ...AGENT, resources: { cpu_millis: 16000, memory_mib: 16384 } });
    await ready();
    expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
    expect(screen.queryByText(new RegExp(NR_REVIEW.PROV_ADDED))).toBeNull();
  });
});

describe("Review Files and Limits detail", () => {
  it("reads the main drive's enforcement from the run's pool and its size from the applied amount", async () => {
    const pre = SCENARIO_PREFLIGHT.member;
    const pool = { id: pre.runner_pool!.id, name: pre.runner_pool!.name, scope: "organization", availability: "available", main_drive: { enforcement: "none", basis: "substrate", keep: { supported: false }, drive_mounts: true } };
    checks.current = answered({ ...pre, main_drive: { applied_mib: 20480, basis: "default", soft: true }, runner_pools: [pool] } as unknown as PreflightResult);
    open(AGENT);
    await ready();
    expect(group("work").getByText(NR_REVIEW.MAIN_DRIVE("20 GiB"))).toBeInTheDocument();
    expect(group("work").getByText(NR_FILES.NOT_ENFORCED)).toBeInTheDocument();
    // #3043: the main drive is said once, by its sub-card; the Files step's summary sentence is not repeated above it.
    expect(group("work").getAllByText(/Main drive/)).toHaveLength(1);
    expect(group("work").queryByText(/the main drive is deleted when the run ends/i)).toBeNull();
    expect(group("work").queryByText(/starts in/i)).toBeNull();
  });

  it("opens the limits editor on what was asked for, not the narrowed amount", async () => {
    const user = userEvent.setup();
    checks.current = answered(SCENARIO_PREFLIGHT.governed);
    open({ ...AGENT, resources: { cpu_millis: 16000, memory_mib: 16384 } });
    await ready();
    await user.click(screen.getByRole("button", { name: `${NR_REVIEW.CHANGE} ${NR_REVIEW.GROUP_LIMITS}` }));
    expect(screen.getByLabelText(NR_REVIEW.CPU_LABEL)).toHaveValue("16");
    expect(screen.getByLabelText(NR_REVIEW.MEMORY_LABEL)).toHaveValue("16384");
  });
});
