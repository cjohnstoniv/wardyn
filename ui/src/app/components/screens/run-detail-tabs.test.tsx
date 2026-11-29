/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Split from run-detail.test.tsx (#195): that file was over the 800-line test
// gate. The hero-pane/cockpit-state and recording-selection describes stay
// there; the Approvals/Audit/Recordings-tab describes, the onClone refusal,
// the failure-hint chip and the failed-recording-fetch case live here.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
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
import { RUN_COCKPIT, SECURITY_ONLY_REASON } from "../wardyn/copy";
import { OperatorProvider } from "../wardyn/operator-context";
import { ATTRIBUTED_RULE_SOURCES } from "../wardyn/audit-decision";
import { toast } from "sonner";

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

// The run-detail Audit tab's own fetch is capped at LIST_LIMIT
// (server: auditPerRunDefaultLimit) and returned oldest-first — a chatty run's
// later events can silently fall off the end. A capped page must say so; a
// page under the cap must not.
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

  it("shows a truncation cue when the per-run window hits the 1000 cap", async () => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) =>
      Promise.resolve(action ? [] : Array.from({ length: 1000 }, (_, i) => auditEvent(i))),
    );
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    expect(await screen.findByText(/truncated, oldest-first/i)).toBeInTheDocument();
  });

  it("shows no truncation cue under the cap", async () => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) =>
      Promise.resolve(action ? [] : [auditEvent(1)]),
    );
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    await screen.findByText(/1 event for this run/i);
    expect(screen.queryByText(/truncated, oldest-first/i)).not.toBeInTheDocument();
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

// A pending git credential mint is admin-only: the Runs list says "Waiting for an admin", so the run page must
// not tell a member it is their turn.
describe("RunDetailScreen — who the pending decision waits on", () => {
  const MINT = {
    id: "a1",
    run_id: "run-1",
    kind: "credential",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    requested_scope: { secret_name: "deploy-token", username: "ci" },
  };

  function renderAs(operator: boolean) {
    listApprovalsMock.mockResolvedValue([MINT]);
    getRunMock.mockResolvedValue({ ...RUN, state: "RUNNING" });
    return render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={operator} securityOperator={operator} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
  }

  it("a member sees Waiting for an admin, and the Overview bar offers no Review", async () => {
    renderAs(false);
    expect(await screen.findByTestId("run-status-sentence")).toHaveTextContent("Waiting for an admin.");
    const bar = await screen.findByTestId("decision-bar");
    expect(bar).toHaveTextContent("Waiting for an admin");
    expect(within(bar).queryByRole("button", { name: "Review" })).toBeNull();
    expect(screen.queryByText("Waiting on you to decide.")).toBeNull();
    // The header chip offers no Review, and the Approvals tab names an admin, not "Waiting on you".
    expect(screen.getByTestId("pending-approval-chip-text")).not.toHaveTextContent("Review");
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /approvals/i }));
    expect(await screen.findByRole("region", { name: "Waiting for an admin" })).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Waiting on you" })).toBeNull();
  });

  it("an admin sees it is their turn, with Review", async () => {
    renderAs(true);
    expect(await screen.findByTestId("run-status-sentence")).toHaveTextContent("Waiting on you to decide.");
    const bar = await screen.findByTestId("decision-bar");
    expect(bar).toHaveTextContent("1 decision needs you");
    expect(within(bar).getByRole("button", { name: "Review" })).toBeInTheDocument();
    expect(screen.getByTestId("pending-approval-chip-text")).toHaveTextContent("Review");
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /approvals/i }));
    expect(await screen.findByRole("region", { name: "Waiting on you" })).toBeInTheDocument();
  });
});

// The Runs list's Review button opens a run on its Approvals tab (?tab=approvals).
describe("RunDetailScreen — ?tab= picks the opening tab", () => {
  function renderAt(search: string) {
    getRunMock.mockResolvedValue({ ...RUN, state: "RUNNING" });
    return render(
      <MemoryRouter initialEntries={[`/runs/run-1${search}`]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
        </Routes>
      </MemoryRouter>,
    );
  }

  it("opens on Approvals when asked", async () => {
    renderAt("?tab=approvals");
    expect(await screen.findByRole("tab", { name: /approvals/i })).toHaveAttribute("aria-selected", "true");
  });

  it("ignores a tab it does not know", async () => {
    renderAt("?tab=nonsense");
    expect(await screen.findByRole("tab", { name: /overview/i })).toHaveAttribute("aria-selected", "true");
  });
});

// #2924: the requested scope of a pending tool call wraps, so the command being decided on is fully on screen.
describe("RunDetailScreen — Approvals tab requested scope", () => {
  it("wraps a long command instead of scrolling it out of sight", async () => {
    listApprovalsMock.mockResolvedValue([
      {
        id: "a1",
        run_id: "run-1",
        kind: "tool_call",
        state: "PENDING",
        requested_at: new Date().toISOString(),
        requested_scope: { tool: "Bash", command: "rm -rf node_modules && pnpm install --frozen-lockfile" },
      },
    ]);
    renderRun({ ...RUN, state: "RUNNING" });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /approvals/i }));

    const pre = (await screen.findAllByText(/rm -rf node_modules/))
      .map((el) => el.closest("pre"))
      .find((el): el is HTMLPreElement => el !== null);
    expect(pre).toBeDefined();
    expect(pre!.parentElement!.className).toContain("[&_pre]:whitespace-pre-wrap");
    expect(pre!.parentElement!.className).toContain("[&_pre]:break-all");
  });
});

// W25-W25.2-3: /audit is run-scoped for a member (empty 200 without ?run_id=),
// so the Audit tab's "open full Audit" link must carry the run — a bare /audit
// drops a member on a feed that can never fill. M-1b: the full-page Audit
// screen is admin-only now, at /admin/audit.
describe("RunDetailScreen — open full Audit link", () => {
  it("carries the run id into /admin/audit", async () => {
    renderRun(RUN);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    expect(await screen.findByRole("link", { name: /open full audit/i })).toHaveAttribute(
      "href",
      "/admin/audit?run_id=run-1",
    );
  });

  it("neg: a user gets no link — the full Audit screen is Admin view only", async () => {
    getRunMock.mockResolvedValue(RUN);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} securityOperator={false} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /audit/i }));

    expect(await screen.findByRole("button", { name: /make a policy from this run/i })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /open full audit/i })).not.toBeInTheDocument();
  });
});

// M-1b: the Recordings library is Admin view only and hidden from a security
// admin until F1, so its link renders for an admin alone.
describe("RunDetailScreen — Recordings library link", () => {
  const CAST = { run_id: "run-1", header: { version: 2, width: 80, height: 24 }, events: [], cast: "" };

  function renderAs(operator: boolean, securityOperator: boolean) {
    getRunMock.mockResolvedValue({ ...RUN, state: "COMPLETED" });
    getRecordingMock.mockResolvedValue(CAST);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={operator} securityOperator={securityOperator} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
  }

  it("an admin gets the link to /admin/recordings", async () => {
    renderAs(true, true);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /recording/i }));
    expect(await screen.findByRole("link", { name: "Recordings library" })).toHaveAttribute("href", "/admin/recordings");
  });

  it("neg: a security admin and a user get no link", async () => {
    for (const [op, sec] of [[false, true], [false, false]] as const) {
      renderAs(op, sec);
      const user = userEvent.setup({ pointerEventsCheck: 0 });
      await user.click(await screen.findByRole("tab", { name: /recording/i }));
      expect(await screen.findByText(/Recorded when the run's runner supports session capture/)).toBeInTheDocument();
      expect(screen.queryByRole("link", { name: "Recordings library" })).not.toBeInTheDocument();
      cleanup();
    }
  });
});

// R4-F002: the Approvals tab used to pull the WHOLE fleet's list
// (listApprovals("")) and filter in the browser — i.e. AFTER the server's
// requested_at DESC window — so past LIST_LIMIT lifetime approvals a run's own
// holds vanished from its own detail page, PENDING badge and all
// (handleListApprovals in internal/api/approvals.go). The fetch must carry ?run_id=.
describe("RunDetailScreen — its approvals are scoped server-side", () => {
  it("asks /approvals for THIS run, so an old run past the list window still shows its holds", async () => {
    // The honest server: an un-scoped read answers with the newest window,
    // which for an old run contains none of its rows.
    listApprovalsMock.mockImplementation((_state: unknown, runId: unknown) =>
      Promise.resolve(
        runId === "run-1"
          ? [
              {
                id: "ap-old",
                run_id: "run-1",
                kind: "egress_domain",
                requested_scope: { host: "unlisted.example" },
                state: "PENDING",
                requested_at: new Date().toISOString(),
              },
            ]
          : [],
      ),
    );
    renderRun(RUN);

    const tab = await screen.findByRole("tab", { name: /approvals/i });
    expect(tab).toHaveTextContent("1");
    expect(listApprovalsMock).toHaveBeenCalledWith("", "run-1");
  });
});

// ui-member-cluster review sweep: canDecideApproval on this tab reads
// securityOperator (the SECURITY tier — admin OR security admin,
// authorizeUserDecision's early return), not plain isOperator — so the
// refusal chip must name SECURITY_ONLY_REASON, not OPERATOR_ONLY_REASON,
// which undersells who the gate actually admits.
describe("RunDetailScreen — the Approvals tab's decision gate names the security tier, not plain admin", () => {
  const toolCallApproval = {
    id: "a1",
    run_id: "run-1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date().toISOString(),
    requested_scope: { tool: "x" },
  };

  it("a security_admin (non-operator) decides a tool_call — no refusal chip at all", async () => {
    getRunMock.mockResolvedValue(RUN);
    listApprovalsMock.mockResolvedValue([toolCallApproval]);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} securityOperator={true} principal="sec-admin">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /approvals/i }));

    expect(await screen.findByRole("button", { name: "Deny" })).not.toBeDisabled();
    expect(screen.queryByText(SECURITY_ONLY_REASON)).not.toBeInTheDocument();
  });

  // Neg: a plain member (neither operator nor security_admin) on the same
  // tool_call kind still gets refused — now naming BOTH roles that would work.
  it("neg: a plain member still gets refused, with the tier's own reason", async () => {
    getRunMock.mockResolvedValue(RUN);
    listApprovalsMock.mockResolvedValue([toolCallApproval]);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} securityOperator={false} principal="someone-else">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /approvals/i }));

    expect(await screen.findByText(SECURITY_ONLY_REASON)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Deny" })).toBeDisabled();
  });
});

// R4-F004: the hero pane's notice had three arms — loading/idle,
// recordingDisabled, else recordingMissing — so a FAILED getRecording fell
// through to "This run has no captured terminal session", a statement about the
// RUN made from a fetch that never established it. The Recording tab, fed by
// the same recState, said "Couldn't load this run's recording." — one failed
// fetch, two contradictory answers, and the one on the DEFAULT tab was false.
describe("RunDetailScreen — a failed recording fetch is not a claim about the run", () => {
  it("says the recording could not be loaded, never that the run has none", async () => {
    getRecordingMock.mockRejectedValue(new Error("recording store unreachable"));
    renderRun({ ...RUN, state: "COMPLETED", interactive: true });

    const pane = await screen.findByTestId("run-terminal-pane");
    await waitFor(() => expect(pane).toHaveTextContent(RUN_COCKPIT.recordingError));
    expect(pane).not.toHaveTextContent(RUN_COCKPIT.recordingMissing);
  });

  it("still says the run has none when the fetch SUCCEEDS with no cast", async () => {
    getRecordingMock.mockResolvedValue(null);
    renderRun({ ...RUN, state: "COMPLETED", interactive: true });

    const pane = await screen.findByTestId("run-terminal-pane");
    await waitFor(() => expect(pane).toHaveTextContent(RUN_COCKPIT.recordingMissing));
  });
});

// The Policy tab (#1425): between Approvals and Audit, read only when opened,
// and reachable from the identity rail's Policy row.
describe("RunDetailScreen — the Policy tab", () => {
  it("sits between Approvals and Audit", async () => {
    renderRun(RUN);
    await screen.findByRole("tab", { name: /audit/i });
    const names = screen.getAllByRole("tab").map((t) => t.textContent?.trim());
    expect(names.slice(1, 4)).toEqual(["Approvals", "Policy", "Audit"]);
  });

  it("requests nothing until it is opened", async () => {
    renderRun(RUN);
    await screen.findByRole("tab", { name: /policy/i });
    expect(getPolicyMock).not.toHaveBeenCalled();
    await userEvent.setup({ pointerEventsCheck: 0 }).click(screen.getByRole("tab", { name: /policy/i }));
    expect(await screen.findByText("Started from a policy written for this run.")).toBeInTheDocument();
    expect(getPolicyMock).toHaveBeenCalledTimes(1);
    expect(getPolicyMock).toHaveBeenCalledWith("run-1");
  });

  // #2911: in the light theme the transparent TabsList hides the primitive's white
  // active pill, so the run tabs carry their own selected treatment.
  it("every tab has a muted label and a visible fill when selected", async () => {
    renderRun(RUN);
    const tabs = await screen.findAllByRole("tab");
    expect(tabs).toHaveLength(6);
    for (const tab of tabs) {
      expect(tab).toHaveClass("text-muted-foreground", "data-[state=active]:bg-muted", "data-[state=active]:text-foreground");
    }
  });

  it("the identity rail's Policy row is a View link that opens the tab, for a run with no saved policy", async () => {
    renderRun(RUN);
    expect(RUN).not.toHaveProperty("policy_id");
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("button", { name: "View" }));
    expect(await screen.findByTestId("run-policy-tab")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: /policy/i })).toHaveAttribute("data-state", "active");
  });
});

// deny-f4: beside a refused decision the Audit tab shows who owns the run's
// policy and how to ask for a change, from the RUN's own `policy`. Only the
// refusals the policy decided carry it: a builtin guard, an evaluator error and an
// allow row never do.
describe("RunDetailScreen — Audit tab Request access remedy", () => {
  const POLICY = {
    source: "unit",
    name: "Contractors",
    owner: "Platform Security",
    request_url: "https://example.com/access",
  };
  const row = (id: string, action: string, ruleSource: string) => ({
    id,
    time: new Date().toISOString(),
    actor_type: "system",
    actor: "proxy",
    action,
    outcome: "deny",
    run_id: "run-1",
    target: `${id}.example.com`,
    data: { rule_source: ruleSource },
  });
  const open = async (run: Record<string, unknown>, rows: unknown[]) => {
    listAuditMock.mockImplementation((_id: string, action?: unknown) => Promise.resolve(action ? [] : rows));
    renderRun(run);
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /audit/i }));
  };

  it.each([...ATTRIBUTED_RULE_SOURCES])(
    "renders the remedy beside a refused %s row",
    async (source) => {
      await open({ ...RUN, policy: POLICY }, [row("a", "egress.deny", source)]);
      expect(await screen.findByText("Platform Security")).toBeInTheDocument();
      expect(screen.getByRole("link", { name: /Request access/ })).toHaveAttribute("href", "https://example.com/access");
      // The run's own policy reference has no layer, and a proxy refusal cannot know one: no wall is named.
      expect(screen.getByTestId("policy-remedy")).not.toHaveTextContent("Set by");
    },
  );

  it.each(["policy:evaluator-error", "builtin:private-ip", "builtin:dial-failed"])(
    "renders none beside a refused %s row",
    async (source) => {
      await open({ ...RUN, policy: POLICY }, [row("b", "egress.deny", source)]);
      await screen.findByText("b.example.com");
      expect(screen.queryByTestId("policy-remedy")).toBeNull();
    },
  );

  it("renders none on an allow row that shares a broker rule source, or when the run has no policy", async () => {
    await open({ ...RUN, policy: POLICY }, [row("c", "egress.allow", "brokered:git")]);
    await screen.findByText("c.example.com");
    expect(screen.queryByTestId("policy-remedy")).toBeNull();
    cleanup();
    await open(RUN, [row("d", "egress.deny", "policy:denied")]);
    await screen.findByText("d.example.com");
    expect(screen.queryByTestId("policy-remedy")).toBeNull();
  });
});

// Mock packet M4 (approved 2026-10-03), surface D: a field whose key was
// destroyed reads "Erased" on the run's own Audit tab, muted and not mono, with
// the explanation as its title. Nothing else on the row changes.
describe("RunDetailScreen — erased values on the Audit tab (M4 D)", () => {
  it("an erased target and an erased data field render as Erased, never as the wire value", async () => {
    listAuditMock.mockResolvedValue([
      {
        id: "e1",
        time: new Date().toISOString(),
        run_id: "run-1",
        actor_type: "human",
        actor: "me",
        action: "approval.decide",
        target: "[erased]",
        outcome: "success",
        data: { decision: "APPROVED", reason: "[erased]" },
      },
    ]);
    renderRun(RUN);
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /audit/i }));
    const target = await screen.findByText("Erased");
    expect(target).toHaveAttribute("title", "Erased on request. The event and its place in the log remain.");
    expect(target).toHaveClass("text-muted-foreground");
    expect(target).not.toHaveClass("font-mono");
    expect(screen.getByText("reason: Erased")).toHaveAttribute(
      "title",
      "Erased on request. The event and its place in the log remain.",
    );
    expect(screen.queryByText("[erased]")).toBeNull();
    expect(screen.getByText("Decided an approval request")).toHaveAttribute("title", "Decided an approval request — Erased\napproval.decide");
  });

  it("a row with nothing erased shows no Erased note", async () => {
    listAuditMock.mockResolvedValue([
      {
        id: "e2",
        time: new Date().toISOString(),
        run_id: "run-1",
        actor_type: "human",
        actor: "me",
        action: "approval.decide",
        target: "api.github.com",
        outcome: "success",
        data: { decision: "APPROVED", reason: "looks fine" },
      },
    ]);
    renderRun(RUN);
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /audit/i }));
    expect(await screen.findByText("api.github.com")).toBeInTheDocument();
    expect(screen.queryByText(/Erased/)).toBeNull();
  });
});
