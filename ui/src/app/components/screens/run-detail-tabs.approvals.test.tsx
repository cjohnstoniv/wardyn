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
import { MemoryRouter, Route, Routes } from "react-router-dom";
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
  // the REAL derivation, not a stub — every other test here leaves
  // listAuditMock at its default `[]`, which the real function already reads
  // as "no exit code" (identical to the old stub); only its own test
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
import { RUNS_ROW_WORD } from "../wardyn/copy/runs-landing";
import { POLICY_TAB } from "./run-detail/policy-tab-copy";
import { AUDIT } from "./audit-copy";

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
    expect(bar).toHaveTextContent(RUNS_ROW_WORD.WAITING_FOR_ADMIN);
    expect(within(bar).queryByRole("button", { name: "Review" })).toBeNull();
    expect(screen.queryByText("Waiting on you to decide.")).toBeNull();
    // The header chip offers no Review, and the Approvals tab names an admin, not "Waiting on you".
    expect(screen.getByTestId("pending-approval-chip-text")).not.toHaveTextContent("Review");
    await userEvent.setup({ pointerEventsCheck: 0 }).click(await screen.findByRole("tab", { name: /approvals/i }));
    expect(await screen.findByRole("region", { name: RUNS_ROW_WORD.WAITING_FOR_ADMIN })).toBeInTheDocument();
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

// /audit is run-scoped for a member (empty 200 without ?run_id=),
// so the Audit tab's "open full Audit" link must carry the run — a bare /audit
// drops a member on a feed that can never fill. The full-page Audit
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

// The Recordings library is Admin view only and hidden from a security
// admin, so its link renders for an admin alone.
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

// the Approvals tab used to pull the WHOLE fleet's list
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

// the hero pane's notice had three arms — loading/idle,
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
    expect(await screen.findByText(POLICY_TAB.sourceInline)).toBeInTheDocument();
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

// A field whose key was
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
    expect(target).toHaveAttribute("title", AUDIT.ERASED_HINT);
    expect(target).toHaveClass("text-muted-foreground");
    expect(target).not.toHaveClass("font-mono");
    expect(screen.getByText("reason: Erased")).toHaveAttribute(
      "title",
      AUDIT.ERASED_HINT,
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
