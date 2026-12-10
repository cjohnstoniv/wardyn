/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Walls for the runs that start on one runner (in My runner and in the Runners drawer). `fetch` is stubbed and
// answers by method and path, so the path, the query and the body of every request reach the assertions. The strings
// are written out, not read from the copy module, so a drift in them fails this suite.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { aheadByHours } from "../../../lib/test-clock";
import type { RunnerView } from "../../../lib/types/runners";

// My runner's own reads, not the walls': the walls card is the one under test.
const listMineMock = vi.fn();
vi.mock("../../../lib/api/runners", () => ({
  RUNNERS_DISABLED: "runners_disabled",
  runners: { listMine: (...a: unknown[]) => listMineMock(...a), revoke: vi.fn(), revokeMine: vi.fn(), claim: vi.fn(), updateMine: vi.fn() },
}));
vi.mock("../../../lib/api/runner-pools", () => ({
  runnerPools: new Proxy({}, { get: () => async () => ({ pools: [] }) }),
  remoteRunners: { listMine: async () => [] },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { OperatorProvider } from "../../wardyn/operator-context";
import { RunnerDrawer } from "../runners/runner-drawer";
import { MyRunnerCard } from "./my-runner-card";
import { RunnerWallsCard } from "./runner-walls-card";
import { YOUR_WALLS } from "../../wardyn/copy/personal-walls";

interface Call {
  method: string;
  path: string;
  /** The path with its query, as the request named it. */
  url: string;
  body: { spec?: Record<string, unknown>; version?: number } | undefined;
}
let calls: Call[];
// Answers a request; undefined is the default answer for its method.
let answer: (c: Call) => Response | Error | undefined;

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const refuse = (status: number, error: string, reason: string) => json(status, { error, reason });
const walls = (c: Call): boolean => /\/walls(\?|$)/.test(c.url);
const wallsCalls = (method?: string) => calls.filter((c) => walls(c) && (!method || c.method === method));

const CONFLICT = "The runner's walls are at another version. Reload them and try again.";
const UNENFORCED = "allowed_domains: walls for a runner bind a run when it starts on that runner, so they can deny sites, block desktop directions, keep credentials out, refuse every push and raise the recording level; allowed_domains can't be set here yet. Set it in your own walls or in the policy.";

beforeEach(() => {
  calls = [];
  answer = () => undefined;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      const call: Call = { method, url, path: new URL(url, "http://wardyn.test").pathname, body: typeof init?.body === "string" ? JSON.parse(init.body) : undefined };
      calls.push(call);
      const given = answer(call);
      if (given instanceof Error) throw given;
      if (given) return given;
      if (!walls(call)) return json(200, { status: "ok", version: "0.10.0", cli_sign_in: true });
      if (method === "GET") return json(200, { spec: {} });
      if (method === "DELETE") return new Response(null, { status: 204 });
      return json(200, { spec: call.body?.spec ?? {}, version: 1 });
    }),
  );
  listMineMock.mockReset();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const SPEC = { denied_domains: ["ads.example.net"], recording: "screen_actions" };
const mountCard = (org = false) => render(<RunnerWallsCard runnerId="r-1" org={org} />);
const sectionHeading = () => screen.queryByRole("heading", { name: "Walls for runs on this runner" });
const alertText = () => screen.getByRole("alert").textContent;
const save = (user: ReturnType<typeof userEvent.setup>) => user.click(screen.getByRole("button", { name: "Save walls" }));
const removeAll = async (user: ReturnType<typeof userEvent.setup>) => {
  await user.click(screen.getByRole("button", { name: "Remove all walls" }));
  const dialog = await screen.findByRole("alertdialog");
  await user.click(within(dialog).getByRole("button", { name: "Remove all walls" }));
  return dialog;
};

describe("the form: five sections", () => {
  it("draws the five sections a runner's walls enforce and nothing the write refuses", async () => {
    mountCard();
    const never = await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    expect(never).toHaveAttribute("placeholder", "Add a site");
    expect(screen.getByRole("switch", { name: YOUR_WALLS.REFUSE_PUSH })).toBeInTheDocument();
    for (const label of [YOUR_WALLS.NEVER, "Clipboard and files", "Credentials kept out", "Pushes", "Record at least"]) expect(screen.getAllByText(label).length).toBeGreaterThan(0);
    for (const gone of [YOUR_WALLS.SITES_ONLY, "Tool rules", YOUR_WALLS.GITHUB_CAPS, YOUR_WALLS.ADO_CAPS, "Stop when idle", "Barrier at least", "When a site is not listed", "Paths never pushed"]) {
      expect(screen.queryByText(gone)).toBeNull();
    }
    expect(screen.queryByTestId("walls-deny-paths")).toBeNull();
    expect(screen.queryByRole("textbox", { name: "Path 1" })).toBeNull();
    expect(screen.getAllByRole("checkbox")).toHaveLength(4);
  });

  it("draws Record at least as a radio group whose line is the voice's with No minimum, and Terminal's once picked", async () => {
    const user = userEvent.setup();
    mountCard();
    const group = await screen.findByRole("radiogroup", { name: "Record at least" });
    expect(within(group).getAllByRole("radio")).toHaveLength(3);
    expect(screen.getByText("Runs on this runner are recorded at the level their policy or organisation sets.")).toBeInTheDocument();
    await user.click(within(group).getByRole("radio", { name: "Terminal" }));
    expect(screen.getByText("Records terminal sessions only. No screen.")).toBeInTheDocument();
    expect(screen.queryByText("Runs on this runner are recorded at the level their policy or organisation sets.")).toBeNull();
    expect(screen.queryByText(/Your runs are recorded/)).toBeNull();
  });
});

describe.each([
  ["a person's runner", false],
  ["an organisation's runner", true],
])("%s", (_name, org) => {
  it("draws the walls did not load, with Retry in place of the form; Retry reads again", async () => {
    const user = userEvent.setup();
    answer = () => new Error("down");
    mountCard(org);
    expect(await screen.findByText("Couldn't load this runner's walls.")).toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: YOUR_WALLS.NEVER })).toBeNull();
    expect(screen.queryByRole("button", { name: "Save walls" })).toBeNull();
    expect(sectionHeading()).toBeInTheDocument();
    answer = () => undefined;
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER })).toBeInTheDocument();
    expect(wallsCalls("GET")).toHaveLength(2);
  });

  it("draws Save failed as one alert line, the sentence only: no answer, then a refusal", async () => {
    const user = userEvent.setup();
    mountCard(org);
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    answer = (c) => (c.method === "PUT" ? new TypeError("Failed to fetch") : undefined);
    await save(user);
    await waitFor(() => expect(alertText()).toBe("Couldn't save this runner's walls."));
    answer = (c) => (c.method === "PUT" ? refuse(422, UNENFORCED, "runner_walls_unenforced") : undefined);
    await save(user);
    await waitFor(() => expect(alertText()).toBe(UNENFORCED));
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull();
  });

  it("draws a walls_invalid refusal that names a section under that section", async () => {
    const user = userEvent.setup();
    mountCard(org);
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    answer = (c) => (c.method === "PUT" ? refuse(400, "invalid walls: denied_domains[0]: not a host", "walls_invalid") : undefined);
    await save(user);
    expect(await screen.findByText("denied_domains[0]: not a host")).toBeInTheDocument();
    expect(screen.getByRole("alert").textContent).toBe("denied_domains[0]: not a host");
  });

  it("draws changed since read with Reload on a Save: one GET, the alert cleared", async () => {
    const user = userEvent.setup();
    mountCard(org);
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    answer = (c) => (c.method === "PUT" ? refuse(409, CONFLICT, "runner_walls_conflict") : undefined);
    await save(user);
    await waitFor(() => expect(alertText()).toBe(CONFLICT));
    const gets = wallsCalls("GET").length;
    answer = () => undefined;
    await user.click(screen.getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(wallsCalls("GET")).toHaveLength(gets + 1);
  });

  it("draws changed since read on Remove all walls inside the confirm, with Reload there; Reload sends one GET and closes it", async () => {
    const user = userEvent.setup();
    answer = (c) => (c.method === "GET" ? json(200, { spec: SPEC, version: 4 }) : undefined);
    mountCard(org);
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    answer = (c) => (c.method === "DELETE" ? refuse(409, CONFLICT, "runner_walls_conflict") : c.method === "GET" ? json(200, { spec: SPEC, version: 6 }) : undefined);
    const dialog = await removeAll(user);
    await waitFor(() => expect(within(dialog).getByRole("alert").textContent).toBe(CONFLICT));
    const gets = wallsCalls("GET").length;
    await user.click(within(dialog).getByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(wallsCalls("GET")).toHaveLength(gets + 1);
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

describe("the empty note, the confirm and the saved line", () => {
  it("shows the empty note and no Remove all walls while no version is saved", async () => {
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    expect(screen.getByText("No walls set. Runs on this runner follow their own policy.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Remove all walls" })).toBeNull();
    expect(screen.getByText("Limits for every run that starts on this runner. They only narrow what a run already gets.")).toBeInTheDocument();
  });

  it("uses the runner's own confirm and saved line, never Your walls'", async () => {
    const user = userEvent.setup();
    answer = (c) => (c.method === "GET" ? json(200, { spec: SPEC, version: 4 }) : undefined);
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    expect(screen.queryByText("No walls set. Runs on this runner follow their own policy.")).toBeNull();
    await save(user);
    expect(await screen.findByRole("status")).toHaveTextContent("Saved. Runs that start on this runner from now on use these walls.");
    await user.click(screen.getByRole("button", { name: "Remove all walls" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText("Remove this runner's walls?")).toBeInTheDocument();
    expect(within(dialog).getByText("Runs that start on this runner go back to their own policy.")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Cancel" })).toBeInTheDocument();
    for (const never of [/Remove all your walls\?/, /the CLI/, /Runs you start/, /A restarted run/]) expect(screen.queryByText(never)).toBeNull();
  });
});

describe("the version the card holds", () => {
  it("the GET's version is the PUT's", async () => {
    const user = userEvent.setup();
    answer = (c) => (c.method === "GET" ? json(200, { spec: {}, version: 4 }) : undefined);
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await waitFor(() => expect(wallsCalls("PUT")).toHaveLength(1));
    expect(wallsCalls("PUT")[0].body).toEqual({ spec: {}, version: 4 });
  });

  it("a GET with no version sends version 0", async () => {
    const user = userEvent.setup();
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await waitFor(() => expect(wallsCalls("PUT")).toHaveLength(1));
    expect(wallsCalls("PUT")[0].body?.version).toBe(0);
  });

  it("after a Save the next one names the version the PUT answered", async () => {
    const user = userEvent.setup();
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await screen.findByRole("status");
    await save(user);
    await waitFor(() => expect(wallsCalls("PUT")).toHaveLength(2));
    expect(wallsCalls("PUT").map((c) => c.body?.version)).toEqual([0, 1]);
  });

  it("Remove all walls draws after a first Save, and its DELETE names that version", async () => {
    const user = userEvent.setup();
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    expect(screen.queryByRole("button", { name: "Remove all walls" })).toBeNull();
    await save(user);
    await screen.findByRole("status");
    expect(screen.getByRole("button", { name: "Remove all walls" })).toBeInTheDocument();
    await removeAll(user);
    await waitFor(() => expect(wallsCalls("DELETE")).toHaveLength(1));
    expect(wallsCalls("DELETE")[0].url).toMatch(/\/walls\?version=1$/);
  });

  it("after the DELETE answers 204 the empty note is back and the next Save names version 0", async () => {
    const user = userEvent.setup();
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await screen.findByRole("status");
    await removeAll(user);
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(screen.getByText("No walls set. Runs on this runner follow their own policy.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Remove all walls" })).toBeNull();
    await save(user);
    await waitFor(() => expect(wallsCalls("PUT")).toHaveLength(2));
    expect(wallsCalls("PUT")[1].body?.version).toBe(0);
  });

  it("after a 409 and Reload, the next Save names the reloaded version", async () => {
    const user = userEvent.setup();
    let reads = 0;
    answer = (c) => {
      if (c.method === "GET") return json(200, { spec: {}, version: ++reads === 1 ? 4 : 6 });
      if (c.method === "PUT" && c.body?.version === 4) return refuse(409, CONFLICT, "runner_walls_conflict");
      return undefined;
    };
    mountCard();
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await user.click(await screen.findByRole("button", { name: "Reload" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(wallsCalls("GET")).toHaveLength(2);
    await save(user);
    await waitFor(() => expect(wallsCalls("PUT")).toHaveLength(2));
    expect(wallsCalls("PUT").map((c) => c.body?.version)).toEqual([4, 6]);
  });

  it.each([
    ["a person's runner", false, /\/me\/runners\/r-1\/walls(\?version=1)?$/],
    ["an organisation's runner", true, /^\/api\/v1\/runners\/r-1\/walls(\?version=1)?$/],
  ])("every request of %s goes to its own route", async (_name, org, shape) => {
    const user = userEvent.setup();
    mountCard(org);
    await screen.findByRole("textbox", { name: YOUR_WALLS.NEVER });
    await save(user);
    await screen.findByRole("status");
    await removeAll(user);
    await waitFor(() => expect(wallsCalls("DELETE")).toHaveLength(1));
    expect(wallsCalls().map((c) => c.method)).toEqual(["GET", "PUT", "DELETE"]);
    for (const c of wallsCalls()) {
      expect(c.url).toMatch(shape);
      if (org) expect(c.url).not.toContain("/me/");
      else expect(c.url).toContain("/me/");
    }
  });
});

function runner(over: Partial<RunnerView> = {}): RunnerView {
  const none = { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 };
  return {
    id: "r-1",
    name: "laptop-7",
    state: "claimed",
    owner: "alice",
    owner_kind: "person",
    trust_class: "personal",
    online: true,
    key_fingerprint: "SHA256:fp",
    key_fingerprint_abbreviated: false,
    created_at: aheadByHours(-72),
    claimed_at: aheadByHours(-71),
    kind: "self_hosted",
    limits: null,
    usage: { online: true, in_use: none, available: none, disk_capped: true },
    pools: [],
    ...over,
  };
}

describe("My runner", () => {
  const mountMine = async (rows: RunnerView[]) => {
    listMineMock.mockResolvedValue(rows);
    const user = userEvent.setup();
    const view = render(
      <MemoryRouter initialEntries={["/account"]}>
        <OperatorProvider operator={false} securityOperator={false} operatorResolved principal="alice">
          <MyRunnerCard />
        </OperatorProvider>
      </MemoryRouter>,
    );
    await user.click(await screen.findByRole("button", { name: /^My runner/ }));
    return view;
  };

  it("draws the walls inside a claimed runner's row, with no registered line of its own", async () => {
    await mountMine([runner()]);
    const section = (await screen.findByRole("heading", { name: "Walls for runs on this runner" })).closest("[data-runner-walls]") as HTMLElement;
    expect(section.closest("li")).toHaveTextContent("laptop-7");
    expect(section.textContent).not.toMatch(/Registered/);
    expect(await within(section).findByRole("textbox", { name: YOUR_WALLS.NEVER })).toBeInTheDocument();
    expect(wallsCalls().map((c) => c.url)).toEqual(["/api/v1/me/runners/r-1/walls"]);
  });

  it("draws none on a waiting or a revoked runner's row, and reads nothing for them", async () => {
    await mountMine([
      runner({ id: "r-w", name: "mbp-ben", state: "unclaimed", online: false, claim_expires_at: aheadByHours(23), claimed_at: undefined }),
      runner({ id: "r-x", name: "old-box", state: "revoked", online: false, revoked_at: aheadByHours(-5) }),
    ]);
    await screen.findByText("mbp-ben");
    await screen.findByText("old-box");
    expect(document.querySelector("[data-runner-walls]")).toBeNull();
    expect(wallsCalls()).toHaveLength(0);
  });
});

describe("the Runners drawer", () => {
  const open = (r: RunnerView, securityOperator = true) =>
    render(
      <OperatorProvider operator securityOperator={securityOperator} operatorResolved principal="sam@example.com">
        <RunnerDrawer runner={r} onClose={vi.fn()} onChanged={vi.fn()} onOpenPool={vi.fn()} />
      </OperatorProvider>,
    );
  const ORG = runner({ id: "r-eks", name: "eks-prod-runners", owner: undefined, owner_kind: "org", trust_class: "org_cluster" });

  it("draws the section for an organisation's claimed runner and a security operator, after Trust and before Pools", async () => {
    open(ORG);
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByRole("textbox", { name: YOUR_WALLS.NEVER });
    const section = dialog.querySelector("[data-runner-walls]") as HTMLElement;
    const trust = dialog.querySelector("[data-trust]") as HTMLElement;
    const pools = dialog.querySelector("[data-pools]") as HTMLElement;
    expect(trust.compareDocumentPosition(section) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(section.compareDocumentPosition(pools) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(wallsCalls().map((c) => c.url)).toEqual(["/api/v1/runners/r-eks/walls"]);
  });

  it.each([
    ["501", () => refuse(501, "This deployment keeps no walls for runners.", "runner_registration_unavailable")],
    ["404 runner_not_found", () => refuse(404, "runner not found", "runner_not_found")],
  ])("draws no heading and no element on a GET answered %s", async (_name, reply) => {
    answer = (c) => (walls(c) ? reply() : undefined);
    open(ORG);
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(wallsCalls("GET")).toHaveLength(1));
    await within(dialog).findByText("Trust class");
    await new Promise((r) => setTimeout(r, 20));
    expect(sectionHeading()).toBeNull();
    expect(dialog.querySelector("[data-runner-walls]")).toBeNull();
  });

  it.each([
    ["an unclaimed organisation's runner", runner({ ...ORG, state: "unclaimed", claimed_at: undefined, online: false }), true],
    ["a revoked organisation's runner", runner({ ...ORG, state: "revoked", revoked_at: aheadByHours(-5), online: false }), true],
    ["a person's runner", runner({ id: "r-p", owner_kind: "person" }), true],
    ["an organisation's runner, a viewer who is not a security operator", ORG, false],
  ])("draws no section and reads nothing for %s", async (_name, r, securityOperator) => {
    open(r, securityOperator);
    await screen.findByRole("dialog");
    await new Promise((res) => setTimeout(res, 20));
    expect(sectionHeading()).toBeNull();
    expect(document.querySelector("[data-runner-walls]")).toBeNull();
    expect(wallsCalls()).toHaveLength(0);
  });
});
