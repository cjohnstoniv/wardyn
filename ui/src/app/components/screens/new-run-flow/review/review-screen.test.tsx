/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { setField } from "../../../../../test/set-field";
import { OperatorProvider } from "../../../wardyn/operator-context";
import { NR_HARNESSES } from "../../../wardyn/copy/new-run/harnesses";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { isStepSectionHeading } from "../../../../lib/test-dom";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_SHAPE } from "../../../wardyn/copy/new-run/shape";
import { NR_TEMPLATES } from "../../../wardyn/copy/new-run/templates";
import { health } from "../../../../lib/api/health";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import { SCENARIO_ACCESS } from "../../../../lib/new-run-fixtures/scenarios/tools";
import { CODEX, MCP_LOCAL } from "../../../../lib/new-run-fixtures/scenarios/tools-harness";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import { mcpLocalRef } from "../steps/tools/catalogue-edits";
import type { PreflightResult } from "../../../../lib/types/preflight";
import { PREFLIGHT_FRESH_MS } from "../draft/launch-gate";
import type { RunIntent } from "../draft/run-intent";
import { NEW_RUN_SCREENS, NewRunRoute, useNewRunDraft, type Seed, type SeedLoaders } from "../new-run-route";
import { ReviewScreen } from "./review-screen";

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
// Two agents in an Autonomous run: the first one's task is the workload's, the second one's its own.
const TWO_AGENTS: RunIntent = {
  ...AGENT, experience: "background",
  workload: { kind: "agent_task", agent: "claude-code", task: "Fix the build" },
  tools: [{ id: "claude-code", kind: "harness" }, { id: "codex-cli", kind: "harness", task: "Write the tests" }],
};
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
const ctrlEnter = () => fireEvent.keyDown(document, { key: "Enter", ctrlKey: true });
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

describe("Review: a draft that keeps its work folder at the drive limit (#1991)", () => {
  const AT_LIMIT = { drives: [], pool_checked: true, create: { allowed: false, reason: "limit_reached", count: 3, limit: 3, keep_work_folder: true } };

  it("holds Launch with the limit sentence, what else to do, and a way back to Files", async () => {
    open({ ...AGENT, keep_work_folder: true }, { drives: AT_LIMIT });
    await ready();
    const link = await within(blockerList()).findByRole("button", { name: NR_FILES.KEEP_LIMIT(3, 3) });
    expect(blockerList()).toHaveTextContent(NR_FILES.KEEP_LIMIT_HINT);
    expect(launch()).toBeDisabled();
    await userEvent.click(link);
    expect(path()).toContain("step=files");
  });

  it("Check again reads the catalogue again, so a drive deleted since clears the limit", async () => {
    const user = userEvent.setup();
    let reads = 0;
    open({ ...AGENT, keep_work_folder: true }, { drives: AT_LIMIT, drivesFn: () => (reads++ === 0 ? AT_LIMIT : { ...AT_LIMIT, create: { allowed: true, count: 2, limit: 3, keep_work_folder: true } }) });
    await ready();
    await within(blockerList()).findByRole("button", { name: NR_FILES.KEEP_LIMIT(3, 3) });
    checks.current = answered(null);
    await user.click(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })[0]);
    await waitFor(() => expect(within(blockerList()).queryByRole("button", { name: NR_FILES.KEEP_LIMIT(3, 3) })).toBeNull());
    expect(reads).toBe(2);
  });

  it("says nothing of it for a draft that does not keep the folder, and reads no drives for it", async () => {
    open(AGENT, { drives: AT_LIMIT });
    await ready();
    expect(blockerList()).toBeEmptyDOMElement();
    expect(wfetchMock.mock.calls.some(([p]) => String(p).startsWith("/me/drives"))).toBe(false);
  });

  it("says nothing of it while the person is under the limit", async () => {
    open({ ...AGENT, keep_work_folder: true }, { drives: { ...AT_LIMIT, create: { allowed: true, count: 1, limit: 3, keep_work_folder: true } } });
    await ready();
    await waitFor(() => expect(wfetchMock.mock.calls.some(([p]) => String(p).startsWith("/me/drives"))).toBe(true));
    expect(blockerList()).toBeEmptyDOMElement();
  });
});

describe("Review Launch gate (U11)", () => {
  it.each([
    ["no answer yet", answered(null)],
    ["an answer for another body", { ...answered(SCENARIO_PREFLIGHT.member), generation: GENERATION + 1 }],
    ["a fresh answer beside a missing setup item", answered(SCENARIO_PREFLIGHT.app)],
  ])("%s keeps Launch shut, described by the blocker list, and Ctrl+Enter does nothing", async (_case, state) => {
    checks.current = state;
    const onLaunch = vi.fn();
    open(AGENT, { onLaunch });
    await ready();
    expect(launch()).toBeDisabled();
    expect(launch()).toHaveAttribute("aria-describedby", "nr-blockers");
    expect(blockerList()).toHaveTextContent(/\S/);
    ctrlEnter();
    fireEvent.click(launch());
    expect(onLaunch).not.toHaveBeenCalled();
  });

  it("opens on a clean, current, fresh check, by click and by Ctrl+Enter", async () => {
    const onLaunch = vi.fn();
    open(AGENT, { onLaunch });
    await ready();
    expect(launch()).toBeEnabled();
    expect(blockerList()).toBeEmptyDOMElement();
    ctrlEnter();
    expect(onLaunch).toHaveBeenCalledTimes(1);
    fireEvent.click(launch());
    expect(onLaunch).toHaveBeenCalledTimes(2);
  });

  describe("the Azure DevOps sign-in item", () => {
    const ADO_ITEM = { id: "repo_credential:azure_devops:acme", kind: "repo_credential", label: "Sign in to Azure DevOps", required_by: "acme", status: "missing", fix: { action: "sign_in", target: "azure_devops" } };
    const accessWith = (setup: unknown[]) => ({ ...SCENARIO_ACCESS.member, setup });
    const previewWith = (setup: unknown[]) => ({ result: { spec: {}, source: { name: "Default" }, pending: [], warnings: [], repository_access: [], access: accessWith(setup) }, retry });
    const withAdo = { ...SCENARIO_PREFLIGHT.member, access: accessWith([ADO_ITEM]) } as unknown as PreflightResult;

    it("leaves Launch open when the policy preview shows no such item, so the launch refusal opens the door", async () => {
      checks.current = answered(withAdo, 1000, { preview: previewWith([]) });
      open(AGENT);
      await ready();
      expect(launch()).toBeEnabled();
    });

    it("holds Launch when the preview shows the same item, which the Tools step then offers", async () => {
      checks.current = answered(withAdo, 1000, { preview: previewWith([ADO_ITEM]) });
      open(AGENT);
      await ready();
      expect(launch()).toBeDisabled();
    });
  });

  describe("a server that starts from a command", () => {
    const LOCAL = mcpLocalRef("docs-search", "npx -y @example/mcp-server@1.4.2", ["docs.example.com"], { secret_name: "docs-token", delivery: { mode: "header", host: "docs.example.com" } });
    const withRule: RunIntent = { ...AGENT, components: [LOCAL], tools: [{ id: "codex-cli", kind: "harness", tool_rules: [{ tool: "mcp__docs-search__write_page", effect: "allow" }] }] };
    const access = { ...SCENARIO_ACCESS.member, harnesses: [CODEX], rows: [{ ...MCP_LOCAL, mcp: { ...MCP_LOCAL.mcp!, policy_mode: "same" } }] };
    const previewWith = { result: { spec: {}, source: { name: "Default" }, pending: [], warnings: [], repository_access: [], access }, retry };
    const REFUSED = "build-host-1 can't start an MCP server in its own sandbox. Choose a runner that can, or remove docs-search.";
    const refused = (reason: string, text: string) => answered(null, 1000, { preview: previewWith, preflightRead: { generation: GENERATION, at: Date.now() - 1000 }, preflightError: text, preflightReason: reason });

    it("leaves Launch open under a rule, and names the server in the Access group with its summary and access lines", async () => {
      checks.current = answered(SCENARIO_PREFLIGHT.member, 1000, { preview: previewWith });
      open(withRule);
      await ready();
      expect(launch()).toBeEnabled(); expect(blockerList()).toBeEmptyDOMElement();
      const inAccess = group("access");
      for (const text of ["Own sandbox \u00b7 Same as the run \u00b7 1 more host declared \u00b7 0.5 CPU, 512 MiB", NR_TOOLS.MCP_PROXY_CHECKS, NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com"])]) expect(inAccess.getByText(text)).toBeTruthy();
      expect(inAccess.getByText(NR_TOOLS.MCP_OWN_CHIP, { selector: "span" })).toBeTruthy();
    });

    it.each(["Choose another runner", "Remove"])("holds Launch with the server's sentence and its two fixes; %s works", async (fix) => {
      checks.current = refused("mcp_own_sandbox_unsupported", REFUSED);
      open({ ...AGENT, components: [LOCAL] });
      await ready();
      expect(launch()).toBeDisabled();
      const list = within(blockerList());
      expect(list.getByText(REFUSED)).toBeTruthy();
      expect(list.getAllByRole("button").map((b) => b.textContent).filter((t) => t !== REFUSED)).toEqual([NR_TOOLS.MCP_FIX_RUNNER, NR_TOOLS.MCP_FIX_REMOVE("docs-search")]);
      fireEvent.click(list.getByRole("button", { name: fix === "Remove" ? NR_TOOLS.MCP_FIX_REMOVE("docs-search") : NR_TOOLS.MCP_FIX_RUNNER }));
      if (fix === "Remove") expect(intentNow().components).toBeUndefined();
      else expect(path()).toContain("step=run");
    });
  });

  it("leaves Launch open on a model credential refusal, so the launch refusal opens the sign-in door", async () => {
    checks.current = answered(null, 1000, {
      preflightRead: { generation: GENERATION, at: Date.now() - 1000 },
      preflightError: "Your AWS sign-in no longer works.",
      preflightReason: "model_credential",
      preflightRefusal: { body: {}, provider: "bedrock-sso", setupItems: [] },
    });
    open(AGENT);
    await ready();
    expect(launch()).toBeEnabled();
    expect(blockerList()).toBeEmptyDOMElement();
  });

  it("keeps the setup items a model credential refusal carries as blockers", async () => {
    checks.current = answered(null, 1000, {
      preflightRead: { generation: GENERATION, at: Date.now() - 1000 },
      preflightError: "Your AWS sign-in no longer works.",
      preflightReason: "model_credential",
      preflightRefusal: { body: {}, provider: "bedrock-sso", setupItems: SCENARIO_PREFLIGHT.app.setup_items },
    });
    open(AGENT);
    await ready();
    expect(launch()).toBeDisabled();
    expect(within(blockerList()).getAllByRole("listitem").map((li) => li.textContent)).toEqual(["deploy-key"]);
  });

  it("offers Check again while shut, reads both again, and announces once Launch opens", async () => {
    const user = userEvent.setup();
    checks.current = answered(null);
    open(AGENT);
    // #3043: the stale result carries its own Check again inside the blocker card; the footer keeps one too.
    await ready();
    const inCard = within(blockerList()).getByRole("button", { name: NR_REVIEW.CHECK_AGAIN });
    expect(screen.getAllByRole("button", { name: NR_REVIEW.CHECK_AGAIN })).toHaveLength(2);
    await user.click(inCard);
    expect(preflight).toHaveBeenCalledTimes(1);
    expect(retry).toHaveBeenCalledTimes(1);
    checks.current = answered(SCENARIO_PREFLIGHT.member);
    await user.click(screen.getByRole("button", { name: NR_REVIEW.VIEW_YAML }));
    expect(await screen.findByText(NR_REVIEW.CHECKED_ANNOUNCE)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: NR_REVIEW.CHECK_AGAIN })).toBeNull();
  });
});

describe("Review: Add a secret that is not stored (#2108)", () => {
  const NPM = { id: "secret:npm_token", kind: "secret", label: "Secret: npm_token", required_by: "Application", status: "missing", fix: { action: "add_secret", secret_name: "npm_token" } };
  const withItems = (items: unknown[]) => ({ ...SCENARIO_PREFLIGHT.member, setup_items: items }) as unknown as PreflightResult;

  it("a blocker for a named missing secret has Add beside its link; the dialog starts empty and names only the secret", async () => {
    checks.current = answered(withItems([NPM]));
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    const list = within(blockerList());
    expect(list.getByRole("button", { name: "Secret: npm_token" })).toBeInTheDocument();
    await user.click(list.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));

    const dialog = await screen.findByRole("dialog", { name: "Secret: npm_token" });
    const token = within(dialog).getByLabelText(NR_TOOLS.TOKEN_LABEL);
    expect(token).toHaveAttribute("type", "password");
    expect(token).toHaveValue("");
    expect(within(dialog).getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM })).toBeDisabled();
  });

  it("saving stores the secret under the item's name, announces it, and asks the server again; Launch stays shut until it answers", async () => {
    checks.current = answered(withItems([NPM]));
    setSecretMock.mockResolvedValue(undefined);
    vi.spyOn(health, "whoami").mockResolvedValue(null);
    const user = userEvent.setup();
    open(AGENT);
    await ready();
    await user.click(within(blockerList()).getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    const dialog = await screen.findByRole("dialog", { name: "Secret: npm_token" });
    setField(within(dialog).getByLabelText(NR_TOOLS.TOKEN_LABEL), "s3cret");
    await user.click(within(dialog).getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));

    await waitFor(() => expect(setSecretMock).toHaveBeenCalledWith("npm_token", "s3cret", { scope: "personal", createOnly: true, person: "alice" }));
    expect(await screen.findByText(NR_TOOLS.TOKEN_SAVED)).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(preflight).toHaveBeenCalledTimes(1);
    expect(retry).toHaveBeenCalledTimes(1);
    // The server has not yet said it is stored: the blocker and the shut Launch stand.
    expect(launch()).toBeDisabled();
    expect(within(blockerList()).getByRole("button", { name: "Secret: npm_token" })).toBeInTheDocument();
  });

  it("offers no Add on a blocker that is not a named add-secret fix", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.app);
    open(AGENT);
    await ready();
    expect(within(blockerList()).queryByRole("button", { name: NR_TOOLS.SETUP_ADD })).toBeNull();
  });

  it("a shut Launch run is aria-disabled and wears the grey disabled fill, not a dimmed teal", async () => {
    checks.current = answered(withItems([NPM]));
    open(AGENT);
    await ready();
    expect(launch()).toBeDisabled();
    expect(launch()).toHaveAttribute("aria-disabled", "true");
    expect(launch().className).toContain("dark:disabled:bg-muted");
    expect(launch().className).toContain("dark:disabled:text-muted-foreground");
  });

  it("an open Launch run is not aria-disabled", async () => {
    open(AGENT);
    await ready();
    expect(launch()).toBeEnabled();
    expect(launch()).not.toHaveAttribute("aria-disabled");
  });
});

describe("Review sections", () => {
  it("#3044: Run setup is the one StepSection card, with the groups as rows inside it and the status as its marker", async () => {
    open(AGENT, { via: "template" });
    await ready();
    const heading = screen.getByRole("heading", { name: NR_REVIEW.SETUP_TITLE });
    expect(isStepSectionHeading(heading)).toBe(true);
    const card = heading.closest("section") as HTMLElement;
    expect(card.querySelectorAll("[data-review-group]").length).toBeGreaterThan(1);
    // The marker is a status mark like the group rows draw, with its word beside it: never a pill.
    const mark = within(card).getByTestId("review-status-mark");
    expect(mark).toHaveTextContent(new RegExp(`^(${NR_REVIEW.BADGE_COMPLETE}|${NR_REVIEW.BADGE_ATTENTION}|${NR_REVIEW.BADGE_CHECK})$`));
    expect(mark.className).not.toMatch(/rounded-(full|md)|border|bg-/);
    expect(mark.querySelector("svg")).not.toBeNull();
  });
});

describe("Review blockers", () => {
  it("lists them in the design's order, links each to its fix, and keeps Launch shut", async () => {
    const user = userEvent.setup();
    checks.current = answered(SCENARIO_PREFLIGHT.app, 1000, { preflightError: "None of your runners is online.", preflightReason: "runner_offline" });
    const { shape: _shape, ...noShape } = AGENT;
    open({ ...noShape, legacy_extra: 1 } as RunIntent, { via: "template", needs: [{ field: "inline_policy.model_provider" }] });
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(5));
    const items = within(blockerList()).getAllByRole("listitem").map((li) => li.textContent);
    expect(items).toEqual([
      NR_SHAPE.SHAPE_REQUIRED,
      NR_REVIEW.BLOCKER_UNSUPPORTED("legacy_extra"),
      NR_TEMPLATES.NEEDS_SETUP("Model provider"),
      "None of your runners is online.",
      "deploy-key",
    ]);
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKERS_MANY(5));
    expect(launch()).toBeDisabled();
    await user.click(within(blockerList()).getByRole("button", { name: NR_SHAPE.SHAPE_REQUIRED }));
    await waitFor(() => expect(path()).toContain("step=shape"));
  });

  it("shows the blocker mark, not the check, on the group of the field a refusal names", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.member, 1000, { preflightError: "Not available on your runner.", preflightReason: "placement_credential" });
    open(AGENT);
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    const blocked = Array.from(document.querySelectorAll("[data-review-group][data-blocked]")).map((g) => g.getAttribute("data-review-group"));
    expect(blocked).toEqual(["where"]);
    expect(group("where").getByText(NR_REVIEW.BADGE_ATTENTION)).toBeInTheDocument();
  });

  // The server names the field (errorBody.field): the machine kind links to the Run step, a harness to Harnesses,
  // and the run's size stays on Review, under Limits, with no link away. Without the field, placement_capability
  // would send all three to Tools.
  it.each<[field: string, step: string | null, group: string | null]>([
    ["machine_kind", "step=run", "where"],
    ["harness", "step=harnesses", null],
    ["resources", null, "limits"],
  ])("routes a macOS VM placement refusal naming %s to where that field is changed", async (field, step, group) => {
    const user = userEvent.setup();
    const text = "This Mac has no room for another macOS VM right now.";
    checks.current = answered(SCENARIO_PREFLIGHT.member, 1000, { preflightError: text, preflightReason: "placement_capability", preflightField: field });
    open(AGENT);
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    const blocked = Array.from(document.querySelectorAll("[data-review-group][data-blocked]")).map((g) => g.getAttribute("data-review-group"));
    // A harness has no Review field of its own: its blocker marks the groups the Harnesses step edits.
    expect(blocked).toEqual(group ? [group] : ["run", "tools"]);
    const link = within(blockerList()).queryByRole("button", { name: text });
    if (!step) return expect(link).toBeNull();
    await user.click(link!);
    await waitFor(() => expect(path()).toContain(step));
  });

  it("holds Launch for harnesses no one image carries together, and links to the Harnesses step", async () => {
    const user = userEvent.setup();
    const status = {
      harnesses: [{ id: "claude-code", display: "Claude Code" }, { id: "codex-cli", display: "Codex CLI" }],
      harness_sets: [["claude-code", "gemini-cli"]],
    };
    open(TWO_AGENTS, { status });
    await ready();
    const sentence = NR_HARNESSES.NO_COMBINATION("Claude Code", "Codex CLI");
    await waitFor(() => expect(within(blockerList()).getByRole("button", { name: sentence })).toBeInTheDocument());
    expect(launch()).toBeDisabled();
    await user.click(within(blockerList()).getByRole("button", { name: sentence }));
    await waitFor(() => expect(path()).toContain("step=harnesses"));
  });

  it("holds nothing when one declared image carries every harness", async () => {
    open(TWO_AGENTS, { status: { harnesses: [], harness_sets: [["claude-code", "codex-cli"]] } });
    await ready();
    await waitFor(() => expect(wfetchMock).toHaveBeenCalledWith("/setup/status", expect.anything()));
    await act(async () => {});
    expect(launch()).toBeEnabled();
  });

  // #3043: the pool-required refusal points at the Where row, which then says there is no pool.
  it("makes Where it runs read 'No pool chosen yet' when the pool-required refusal points at it", async () => {
    checks.current = answered({ ...SCENARIO_PREFLIGHT.member, runner_pool: undefined }, 1000, { preflightError: NR_RUN.POOL_HELP, preflightReason: "runner_pool_required" });
    open({ ...AGENT, runner_pool_id: undefined });
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    expect(group("where").getByText(NR_REVIEW.WHERE_NONE)).toBeInTheDocument();
  });

  // #3044: Review is one card of flat rows whose titles are sentence-case text, not a caps eyebrow.
  it("draws each group title as a sentence-case heading in one card", async () => {
    open(AGENT);
    await ready();
    const title = screen.getByRole("heading", { name: NR_REVIEW.GROUP_WHERE });
    expect(title).toHaveTextContent(NR_REVIEW.GROUP_WHERE);
    expect(title.className).not.toContain("label-eyebrow");
    expect(document.querySelectorAll("[data-review-group]").length).toBeGreaterThan(1);
    expect(new Set(Array.from(document.querySelectorAll("[data-review-group]")).map((g) => g.parentElement)).size).toBe(1);
  });

  it("says the check is over a minute old, with Check again, when the only thing wrong is a stale result", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.member, PREFLIGHT_FRESH_MS + 1);
    open(AGENT);
    await ready();
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKER_EXPIRED);
    expect(blockerList()).toHaveTextContent(NR_REVIEW.BLOCKERS_ONE);
    // #3043: nothing specific is to blame, so the chip and the card are amber, every group keeps its tick.
    expect(screen.getByText("Check needed")).toBeInTheDocument();
    expect(screen.queryByText(NR_REVIEW.BADGE_ATTENTION)).toBeNull();
    expect(screen.getByTestId("review-status-mark")).toHaveAttribute("data-tone", "warning");
    expect(blockerList().firstElementChild?.className).toContain("warning");
    expect(document.querySelector("[data-review-group][data-blocked]")).toBeNull();
  });

  it("keeps the chip red and reads Needs attention when a blocker names a group", async () => {
    checks.current = answered(SCENARIO_PREFLIGHT.member, 1000, { preflightError: "Not available on your runner.", preflightReason: "placement_credential" });
    open(AGENT);
    await ready();
    await waitFor(() => expect(within(blockerList()).getAllByRole("listitem")).toHaveLength(1));
    expect(screen.getByTestId("review-status-mark")).toHaveAttribute("data-tone", "danger");
    expect(screen.getByTestId("review-status-mark")).toHaveTextContent(NR_REVIEW.BADGE_ATTENTION);
    expect(screen.queryByText("Check needed")).toBeNull();
    expect(within(blockerList()).queryByRole("button", { name: NR_REVIEW.CHECK_AGAIN })).toBeNull();
    expect(blockerList().firstElementChild?.className).toContain("danger");
  });
});
