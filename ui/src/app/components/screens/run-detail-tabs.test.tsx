/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Split from run-detail.test.tsx (#195): that file was over the 800-line test
// gate. The hero-pane/cockpit-state and recording-selection describes stay
// there; the Approvals/Audit/Recordings-tab describes, the onClone refusal,
// the failure-hint chip and the failed-recording-fetch case live here.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { HttpError } from "../../lib/api/core";

const getRunMock = vi.fn();
const getPolicyMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => getRunMock(...a),
    getPolicy: (...a: unknown[]) => getPolicyMock(...a),
    getGrants: vi.fn().mockResolvedValue([]),
    killRun: vi.fn(),
    // The cockpit's evidence widgets poll these. They reject here so the rail
    // renders its degraded states — this suite is about the cockpit's own
    // layout decisions, not the widgets (widgets.test.tsx owns those).
    getFiles: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getResources: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getModelUsage: vi.fn().mockResolvedValue({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
    getAttachHolder: vi.fn().mockResolvedValue({ held: false }),
    takeoverAttach: vi.fn(),
  },
}));
// Run again: a run that kept its setup opens by id; the default is "kept none".
const readIntentMock = vi.fn().mockRejectedValue(new HttpError(404, "no setup", "launch_intent_not_found"));
vi.mock("./new-run-flow/steps/shape/shape-sources", () => ({
  launchIntentSource: { read: (...a: unknown[]) => readIntentMock(...a) },
}));
const listApprovalsMock = vi.fn().mockResolvedValue([]);
vi.mock("../../lib/api/approvals", () => ({
  approvals: {
    listApprovals: (...a: unknown[]) => listApprovalsMock(...a),
    approve: vi.fn(),
    deny: vi.fn(),
  },
}));
const listAuditMock = vi.fn().mockResolvedValue([]);
// Settable so the exec-labeling test below can flip the run's task mode;
// undefined = a harness run (the default every other test wants).
const auditMocks = vi.hoisted(() => ({
  taskMode: undefined as string | undefined,
  ending: undefined as { kind: string; action: string } | undefined,
}));
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
  egressFromAudit: () => [],
  gatewayCallId: (await importOriginal<typeof import("../../lib/api/audit")>()).gatewayCallId,
  // attachSessions (run-detail.tsx) canonicalizes before comparing — the
  // REAL mapping, as in run-detail.test.tsx's mock (C-02).
  canonicalAuditAction: (await importOriginal<typeof import("../../lib/api/audit")>()).canonicalAuditAction,
  // F6-F2: the REAL derivation, not a stub — every other test here leaves
  // listAuditMock at its default `[]`, which the real function already reads
  // as "no exit code" (identical to the old stub); only F6-F2's own test
  // seeds a run.complete row and needs the real scan to see it.
  exitCodeFromAudit: (await importOriginal<typeof import("../../lib/api/audit")>()).exitCodeFromAudit,
  // B4b: the request-scoped half of the run, off its run.create row —
  // task_mode included (it replaced taskModeFromAudit here), plus the fields a
  // clone needs that the run record never held.
  createRequestFromAudit: () => ({ task_mode: auditMocks.taskMode }),
  // The failure block reads the run's ending off the same trail. Mocked to
  // "nothing to explain" by default so every existing case here keeps its
  // exact layout; failure-block.test.tsx exercises the real derivation.
  runEndingFromAudit: () => auditMocks.ending,
}));
afterEach(() => {
  auditMocks.taskMode = undefined;
  auditMocks.ending = undefined;
});
const getRecordingMock = vi.fn().mockResolvedValue(null);
vi.mock("../../lib/api/recordings", () => ({
  // Resolves, rather than a bare vi.fn() returning undefined: a FINISHED run on
  // Overview now fetches its cast on mount (the hero pane replays in place), so
  // a mock that is not thenable takes the whole screen down.
  recordings: { getRecording: (...a: unknown[]) => getRecordingMock(...a) },
}));
vi.mock("../../lib/api/health", () => ({
  health: { health: vi.fn().mockResolvedValue({}) },
}));
// review U-01: the header's clone door (onClone) must toast, not navigate,
// when cloneFromAudit refuses — asserted against the real sonner mock below,
// not a stub that swallows the call silently.
vi.mock("sonner", () => ({ toast: { warning: vi.fn(), error: vi.fn(), success: vi.fn() } }));

import { RunDetailScreen } from "./run-detail";
import { toast } from "sonner";
import { RUN_COCKPIT } from "../wardyn/copy";

beforeEach(() => {
  // review R-07: clears toast.warning/error/success's call history too — the
  // U-01 test asserts `toHaveBeenCalledWith`, not `…Times(1)`, so without
  // this an earlier test toasting the same string would let it pass
  // vacuously.
  vi.clearAllMocks();
  getRunMock.mockReset();
  getPolicyMock.mockReset();
  getPolicyMock.mockResolvedValue({
    run_id: "run-1",
    state: "not_yet",
    source: { kind: "inline" },
    redacted: false,
    changes: [],
    complete: true,
  });
  listApprovalsMock.mockReset();
  listApprovalsMock.mockResolvedValue([]);
  listAuditMock.mockReset();
  listAuditMock.mockResolvedValue([]);
  getRecordingMock.mockReset();
  getRecordingMock.mockResolvedValue(null);
});

const RUN = {
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "audit the egress proxy",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://wardyn.local/agent-run/run-1",
  runner_target: "docker",
  interactive: false,
};

function renderRun(run: Record<string, unknown>) {
  getRunMock.mockResolvedValue(run);
  return render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <Routes>
        <Route path="/runs/:id" element={<RunDetailScreen />} />
      </Routes>
    </MemoryRouter>,
  );
}

// hasWorkspace must cover workspace_id, not just workspace_ids: a record/
// verify step run carries the former only (its workspace_ids is always
// empty — see runHasWorkspace's doc in lib/types/runs.ts), and the server's
// rule-5 tie-break accepts `always` there. Reading workspace_ids alone showed
// Always disabled with the false reason "this run isn't attached to one".
describe("RunDetailScreen — hasWorkspace covers workspace_id, not just workspace_ids", () => {
  it("a record/verify-shaped run (workspace_id set, workspace_ids empty) offers Always", async () => {
    listApprovalsMock.mockResolvedValue([
      {
        id: "a1",
        run_id: "run-1",
        kind: "egress_domain",
        state: "PENDING",
        requested_at: new Date().toISOString(),
        requested_scope: { host: "api.github.com" },
      },
    ]);
    renderRun({ ...RUN, state: "RUNNING", workspace_ids: [], workspace_id: "ws-1" });

    const strip = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(strip).getAllByRole("button", { name: /more options/i })[0]);

    const always = await screen.findByRole("button", { name: /^Always/ });
    expect(always).not.toBeDisabled();
    expect(screen.queryByText(/isn't attached to one/i)).not.toBeInTheDocument();
  });

  it("an ordinary run with neither field set still shows Always disabled, with why", async () => {
    listApprovalsMock.mockResolvedValue([
      {
        id: "a1",
        run_id: "run-1",
        kind: "egress_domain",
        state: "PENDING",
        requested_at: new Date().toISOString(),
        requested_scope: { host: "api.github.com" },
      },
    ]);
    renderRun({ ...RUN, state: "RUNNING" });

    const strip = await screen.findByTestId("live-approvals");
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(within(strip).getAllByRole("button", { name: /more options/i })[0]);

    const always = await screen.findByRole("button", { name: /^Always/ });
    expect(always).toBeDisabled();
    expect(screen.getByText(/isn't attached to one/i)).toBeInTheDocument();
  });
});

// D9: a pre-agent-start failure (mount failure, etc.) never gets an exit code
// at all — failure_hint is the only place that run says why. Bare server
// text, no prefix (the state badge already says "Failed").
describe("RunDetailScreen — failure-hint chip", () => {
  it("a FAILED run with failure_hint shows the bare server text", async () => {
    renderRun({ ...RUN, state: "FAILED", failure_hint: "image not found on daemon" });
    expect(await screen.findByText("image not found on daemon")).toBeInTheDocument();
  });

  it("a FAILED run without failure_hint shows no hint chip", async () => {
    renderRun({ ...RUN, state: "FAILED" });
    await screen.findByText("Failed");
    expect(screen.queryByText("image not found on daemon")).not.toBeInTheDocument();
  });
});

// P-85: the queued run's end sentence, then a muted line saying which wall preset version changed. Rendered whole page.
describe("RunDetailScreen — a queued run whose wall preset changed (P-85)", () => {
  const ended = { ...RUN, state: "FAILED", failure_hint: "The policy this run used changed while it waited. Start it again to review it." };
  const line = () => screen.queryByTestId("wall-preset-queued-changed");

  it("names the preset and both versions when its version changed", async () => {
    renderRun({ ...ended, wall_preset: { id: "o1", name: "Docs triage", scope: "org", version: 3, changed: { version: 4 } } } as typeof RUN);
    expect(await screen.findByText(/The policy this run used changed/)).toBeInTheDocument();
    expect(line()).toHaveTextContent("The run was queued with the Docs triage wall preset, version 3. It was at version 4 when the run would have started.");
  });

  it("says the preset is no longer available when it went", async () => {
    renderRun({ ...ended, wall_preset: { id: "o1", name: "Docs triage", scope: "org", version: 3, changed: { gone: true } } } as typeof RUN);
    await screen.findByText(/The policy this run used changed/);
    expect(line()).toHaveTextContent("The run was queued with the Docs triage wall preset, version 3. It was no longer available to this run when it would have started.");
  });

  it("names nothing for a personal preset read by a non-owner, which carries its scope alone", async () => {
    renderRun({ ...ended, wall_preset: { scope: "person", changed: { version: 5 } } } as typeof RUN);
    await screen.findByText(/The policy this run used changed/);
    expect(line()).toBeNull();
    expect(document.body).not.toHaveTextContent(/queued with the/);
  });
});

// review U-01: onClone shares run-card.tsx's cloneRun refusal via
// cloneFromAudit — an unreadable run.create row (here, listAuditMock's own
// default: an empty trail) must toast and never navigate, exactly like the
// Runs-list kebab. Red-first: before the hoist, onClone read
// runPrefill(run, createRequestFromAudit(audit)) directly and always
// navigated, audit or no audit.
describe("RunDetailScreen — onClone refuses on an unreadable audit row (review U-01)", () => {
  it("toasts CLONE_UNREADABLE and does not navigate when the audit trail carries no run.create row", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "COMPLETED" });
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
          <Route path="/runs/new" element={<div>NEW RUN PAGE</div>} />
        </Routes>
      </MemoryRouter>,
    );

    const cloneBtn = await screen.findByRole("button", { name: "Start a run like this one" });
    await user.click(cloneBtn);

    await waitFor(() =>
      expect(toast.warning).toHaveBeenCalledWith(
        "This run's launch settings couldn't be read — its clone would start from defaults, so it was not opened.",
      ),
    );
    expect(screen.queryByText("NEW RUN PAGE")).not.toBeInTheDocument();
  });

  it("opens Run again by id, never the audit fallback, when the run kept its setup", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "COMPLETED" });
    readIntentMock.mockResolvedValueOnce({ run_id: RUN.id, document: { intent: {} } });
    vi.mocked(toast.warning).mockClear();
    const user = userEvent.setup();
    const Where = () => <div>{useLocation().pathname + useLocation().search}</div>;
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
          <Route path="/runs/new" element={<Where />} />
        </Routes>
      </MemoryRouter>,
    );

    await user.click(await screen.findByRole("button", { name: "Start a run like this one" }));

    expect(await screen.findByText(`/runs/new?again=${RUN.id}&step=review`)).toBeInTheDocument();
    expect(toast.warning).not.toHaveBeenCalled();
  });

  it("a failed read of a kept setup stays on the page and says so, never the audit clone", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "COMPLETED" });
    readIntentMock.mockRejectedValueOnce(new HttpError(503, "unavailable"));
    const user = userEvent.setup();
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
          <Route path="/runs/new" element={<div>NEW RUN PAGE</div>} />
        </Routes>
      </MemoryRouter>,
    );

    await user.click(await screen.findByRole("button", { name: "Start a run like this one" }));

    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(
        "Couldn't read this run's saved setup, so Run again was not opened. Try again.",
        expect.anything(),
      ),
    );
    expect(screen.queryByText("NEW RUN PAGE")).not.toBeInTheDocument();
    expect(toast.warning).not.toHaveBeenCalled();
  });
});

// The run page reads a trail's oldest page and, past LIST_LIMIT rows, its newest. The Audit tab says what those two
// leave out, and says nothing when they hold every event.
// 15s suite default, not vitest's 5s: the capped case renders a 1000-row audit
// list and then drives a userEvent click through it — under a second alone, but
// deterministically over the 5s ceiling when all 79 files run in parallel.
// Same rationale (and the same 1000-row feed) as audit.test.tsx's suite timeout.
describe("RunDetailScreen — Audit tab truncation cue", { timeout: 15_000 }, () => {
  function auditEvent(i: number) {
    return {
      id: `e${i}`,
      time: new Date().toISOString(),
      actor_type: "agent",
      actor: "spiffe://wardyn/agent",
      action: "kernel.process.exec",
      outcome: "success",
      run_id: "run-1",
    };
  }

  const page = (from: number, to: number) => Array.from({ length: to - from }, (_, i) => auditEvent(from + i));

  it.each([
    ["one page", page(0, 1), [], null, "1 event"],
    ["two pages that meet", page(0, 1000), page(500, 1500), null, "1500 events"],
    ["a middle left out", page(0, 1000), page(1500, 1510), "Showing the first 1000 and the newest 10 events for this run. Events between them may be missing.", "at least 1010 events"],
    ["a newest page that failed", page(0, 1000), null, "Showing the first 1000 events for this run. Later events couldn't be loaded.", "at least 1000 events"],
  ])("says what is missing with %s", async (_n, oldest, newest, note, count) => {
    listAuditMock.mockImplementation((_id: string, f?: { newest?: boolean }) =>
      !f ? Promise.resolve(oldest) : !f.newest ? Promise.resolve([]) : newest ? Promise.resolve(newest) : Promise.reject(new Error("down")),
    );
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    expect(await screen.findByText(new RegExp(`Append-only · ${count} for this run`))).toBeInTheDocument();
    if (note) expect(screen.getByText(note)).toBeInTheDocument();
    else expect(screen.queryByText(/^Showing the first/)).not.toBeInTheDocument();
    // A page that could not be read can be asked for again.
    expect(screen.queryAllByRole("button", { name: "Retry" })).toHaveLength(newest ? 0 : 1);
  });
});

// M5: a tool call the run's own tool_rules answered creates no approval card, so
// the audit trail is the only place that decision is visible — and it rides an
// egress row whose target is the control plane. The tab must say who decided.
describe("RunDetailScreen — Audit tab names a rule-decided tool call", () => {
  it("renders the decision and the rule, not the control-plane host", async () => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) =>
      Promise.resolve(
        action
          ? []
          : [
              {
                id: "e1",
                time: new Date().toISOString(),
                actor_type: "system",
                actor: "proxy",
                action: "egress.allow",
                outcome: "allow",
                run_id: "run-1",
                target: "wardynd:8080",
                data: { rule_source: "policy:tool-allow" },
              },
            ],
      ),
    );
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    expect(await screen.findByText("Decided by rule")).toBeInTheDocument();
    expect(screen.getByText("policy:tool-allow")).toBeInTheDocument();
    expect(screen.queryByText("wardynd:8080")).not.toBeInTheDocument();
  });
});

// A trail that could not be read is not a run with no events.
describe("RunDetailScreen — Audit tab whose read failed", () => {
  const auditTab = async () => userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /audit/i }));

  it("says so and offers a retry, which reads the trail again", async () => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) => (action ? Promise.resolve([]) : Promise.reject(new Error("audit store down"))));
    renderRun({ ...RUN, state: "COMPLETED" });
    await auditTab();
    expect(await screen.findByText(RUN_COCKPIT.auditLoadError)).toBeInTheDocument();
    expect(screen.queryByText("No events yet")).not.toBeInTheDocument();
    expect(screen.queryByText(/0 events for this run/)).not.toBeInTheDocument();
    listAuditMock.mockResolvedValue([]);
    await userEvent.setup({ pointerEventsCheck: 0 }).click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("No events yet")).toBeInTheDocument();
  });
});

// #2917: below sm a run's audit row is two lines, the target on its own line; from sm up it is one line.
describe("RunDetailScreen — Audit tab row shape", () => {
  it("keeps the target in the row but lets it wrap onto its own line below sm", async () => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) =>
      Promise.resolve(
        action
          ? []
          : [
              {
                id: "e1",
                time: new Date().toISOString(),
                actor_type: "system",
                actor: "wardynd",
                action: "run.create",
                outcome: "success",
                run_id: "run-1",
                target: "ws-target-1",
              },
            ],
      ),
    );
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    const row = await screen.findByTestId("run-audit-row");
    const target = within(row).getByTestId("run-audit-target");
    expect(target).toHaveTextContent("ws-target-1");
    expect(row.className).toContain("flex-wrap");
    expect(row.className).toContain("sm:flex-nowrap");
    expect(target.className).toContain("basis-full");
    expect(target.className).toContain("sm:basis-0");
  });
});

// #3035: the run's Audit tab speaks the Audit screen's words; the raw key stays on hover.
describe("RunDetailScreen — Audit tab wording", () => {
  const base = { time: new Date().toISOString(), actor_type: "system", actor: "wardynd", outcome: "success", run_id: "run-1" };

  async function openAuditTab(rows: Record<string, unknown>[], run: typeof RUN = RUN) {
    listAuditMock.mockImplementation((_id: string, action?: unknown) => Promise.resolve(action ? [] : rows));
    renderRun(run);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));
    return screen.findAllByTestId("run-audit-row");
  }

  it("shows the sentence with the raw key on hover, and blanks the run's own id", async () => {
    const [own, other] = await openAuditTab([
      { ...base, id: "e1", action: "run.create", target: "run-1" },
      { ...base, id: "e2", action: "egress.allow", target: "pypi.org", actor_type: "proxy" },
    ]);
    const action = within(own).getByTestId("run-audit-action");
    expect(action).toHaveTextContent("Created the run");
    expect(action).toHaveAttribute("title", "Created the run\nrun.create");
    expect(within(own).getByTestId("run-audit-target").textContent).toBe("");
    expect(within(own).getByTestId("run-audit-target").querySelector("[title]")).toBeNull();

    expect(within(other).getByTestId("run-audit-action")).toHaveTextContent("Allowed egress to");
    expect(within(other).getByTestId("run-audit-action")).toHaveAttribute("title", "Allowed egress to pypi.org\negress.allow");
    expect(within(other).getByTestId("run-audit-target")).toHaveTextContent("pypi.org");
  });

  // P-70: a push refused for deny_all names the run's wall preset when the policy view says that preset added deny_all.
  const denyAll = { ...base, id: "e9", action: "egress.deny", target: "github.com", actor_type: "proxy", outcome: "deny", data: { rule_source: "brokered:git:push-deny-all" } };
  const withPreset = { ...RUN, wall_preset: { id: "o1", name: "Docs triage", scope: "org", version: 2 } } as unknown as typeof RUN;
  const viewOf = (wall_preset: unknown) => getPolicyMock.mockResolvedValue({ run_id: "run-1", state: "recorded", source: { kind: "default" }, redacted: false, changes: [], complete: true, wall_preset });

  it("names a saved preset under a deny-all refusal when its policy view says it added deny_all", async () => {
    viewOf({ id: "o1", name: "Docs triage", scope: "org", version: 2, narrowed: ["push_rules"], added: { push_rules: ["deny_all"] } });
    const [row] = await openAuditTab([denyAll], withPreset);
    expect(within(row).getByTestId("run-audit-target")).toHaveTextContent("Refused: every push");
    expect(await within(row).findByTestId("wall-preset-refusal-line")).toHaveTextContent("Refused by this run's Docs triage wall preset.");
  });

  it.each([
    ["the preset narrowed push paths only", { id: "o1", name: "Docs triage", scope: "org", version: 2, narrowed: ["push_rules"], added: { denied_domains: ["x"] } }],
    ["a personal preset read by a non-owner", { scope: "person" }],
  ])("names no preset under a deny-all refusal when %s", async (_n, wall_preset) => {
    viewOf(wall_preset);
    const [row] = await openAuditTab([denyAll], withPreset);
    await waitFor(() => expect(getPolicyMock).toHaveBeenCalled());
    expect(within(row).getByTestId("run-audit-target")).toHaveTextContent("Refused: every push");
    expect(within(row).queryByTestId("wall-preset-refusal-line")).toBeNull();
  });

  it("does not read the policy view for a run with no wall preset, or with no deny-all refusal", async () => {
    getPolicyMock.mockClear();
    await openAuditTab([denyAll]);
    await openAuditTab([{ ...base, id: "e10", action: "egress.allow", target: "pypi.org", actor_type: "proxy" }], withPreset);
    expect(getPolicyMock).not.toHaveBeenCalled();
  });

  it("says a declined agent output cast could not be saved, with a failure badge and its reason; a saved session is unchanged", async () => {
    const [failed, saved] = await openAuditTab([
      { ...base, id: "e6", action: "session.recording.write", target: "run-1~agent", outcome: "failure", data: { session: "agent", reason: "no_tail" } },
      { ...base, id: "e7", action: "session.recording.write", target: "run-1~console-1", data: { session: "console-1" } },
    ]);
    expect(within(failed).getByTestId("run-audit-action")).toHaveTextContent("Could not save the terminal recording");
    expect(within(failed).getByTestId("run-audit-outcome")).toHaveTextContent("failure");
    expect(within(failed).getByTestId("run-audit-detail")).toHaveTextContent("reason: no_tail");
    expect(within(saved).getByTestId("run-audit-action")).toHaveTextContent("Recorded the terminal session");
    expect(within(saved).queryByTestId("run-audit-outcome")).toBeNull();
    expect(within(saved).queryByTestId("run-audit-detail")).toBeNull();
  });

  it("badges a transfer and a failed step with the recorded outcome", async () => {
    const [cut, exec] = await openAuditTab([
      { ...base, id: "e11", action: "egress.git.transfer", target: "git.example", outcome: "failure", data: { ending: "cut" } },
      { ...base, id: "e12", action: "run.exec", target: "", outcome: "failure", data: { reason: "agent_start", error: "Start agent exec" } },
    ]);
    expect(within(cut).getByTestId("run-audit-action")).toHaveTextContent("Interrupted git transfer with");
    expect(within(cut).getByTestId("run-audit-outcome")).toHaveTextContent("failure");
    expect(within(exec).getByTestId("run-audit-action")).toHaveTextContent("Could not confirm the agent task started");
    expect(within(exec).getByTestId("run-audit-outcome")).toHaveTextContent("failure");
    expect(within(exec).getByTestId("run-audit-detail")).toHaveTextContent("Start agent exec");
  });

  it("reads an egress row with no target as the Audit screen does", async () => {
    const [row] = await openAuditTab([{ ...base, id: "e3", action: "egress.deny", target: "", actor_type: "proxy", outcome: "deny" }]);
    expect(within(row).getByTestId("run-audit-action")).toHaveTextContent("Denied egress to");
    expect(within(row).getByTestId("run-audit-target")).toHaveTextContent("an unknown host");
  });

  // r15 T2-f: an inbound row says allow or deny and carries its request on a line of its own; no credential, no caller.
  it("shows an inbound call's decision and request, and says no caller for a refusal that had no credential", async () => {
    const [allow, deny] = await openAuditTab([
      { ...base, id: "e4", action: "inbound.allow", target: "api", actor: "service:billing", data: { method: "GET", path: "/v1/invoices", via: "token", caller: "service:billing" } },
      { ...base, id: "e5", action: "inbound.deny", target: "api", actor: "", outcome: "denied", data: { reason: "credential_invalid", via: "token", method: "POST", path: "/v1/refunds" } },
    ]);
    expect(within(allow).getByTestId("run-audit-outcome")).toHaveTextContent("allow");
    expect(within(allow).getByTestId("run-audit-detail")).toHaveTextContent("GET /v1/invoices · via token · caller service:billing");
    expect(within(allow).queryByText("no caller")).not.toBeInTheDocument();
    expect(within(deny).getByTestId("run-audit-outcome")).toHaveTextContent("deny");
    expect(within(deny).getByTestId("run-audit-detail")).toHaveTextContent("reason credential_invalid · via token · POST /v1/refunds");
    expect(within(deny).getByText("no caller")).toBeInTheDocument();
  });

  // The call id a row went to a gateway under: a line under the sentence, copied whole; a row without it is as it was.
  it("shows the gateway call id on an egress row with a copy button, and nothing on a row without one", async () => {
    const id = "3f2a1c70-8e4b-4d19-a6f2-5b0c7de19a44";
    const rows = await openAuditTab([
      { ...base, id: "e6", action: "egress.allow", target: "gateway.example.com", actor_type: "agent", data: { gateway_call_id: id } },
      { ...base, id: "e7", action: "egress.deny", target: "gateway.example.com", actor_type: "agent", outcome: "denied", data: {} },
      { ...base, id: "e8", action: "egress.allow", target: "evil.example.com", actor_type: "agent", data: { gateway_call_id: "<img src=x onerror=alert(1)>" } },
      { ...base, id: "e9", action: "run.create", target: "run-1", data: { gateway_call_id: id } },
    ]);
    const [withId, without, hostile, other] = rows;
    expect(within(withId).getByTestId("run-audit-call-id")).toHaveTextContent(`Call id ${id}`);
    for (const row of [without, hostile, other]) expect(within(row).queryByTestId("run-audit-call-id")).not.toBeInTheDocument();
    expect(hostile.querySelector("img")).toBeNull();
    expect(without.className).toContain("sm:flex-nowrap");
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    await userEvent.click(within(withId).getByRole("button", { name: "Copy call id" }));
    expect(writeText).toHaveBeenCalledWith(id);
  });
});

// #2925: the empty card has the populated list's width, so the content does not jump between tabs.
describe("RunDetailScreen — Approvals tab empty card", () => {
  it("is capped at the populated list's width", async () => {
    renderRun({ ...RUN, state: "COMPLETED" });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /approvals/i }));
    const card = await screen.findByTestId("run-approvals-empty");
    expect(card).toHaveTextContent("No approvals for this run");
    expect(card.className).toContain("max-w-3xl");
  });
});
