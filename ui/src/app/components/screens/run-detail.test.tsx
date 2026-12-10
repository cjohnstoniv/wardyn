/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// fix: "Run not found" only ever listed archived / deleted / stale-link as
// possible reasons — never "you don't have access" — even though the Copy
// link feature two lines above (copyLink) routinely produces exactly that
// case: a member pastes a coworker's copied run link and hits this state
// because they lack access, not because the run is gone. This pins that the
// description now names that reason too (without disambiguating which case
// applies — preserves the anti-enumeration property).
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { STATES } from "../wardyn/states";
import { MemoryRouter, Route, Routes } from "react-router-dom";

const getRunMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => getRunMock(...a),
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
  // attachSessions (run-detail.tsx) canonicalizes before comparing — the
  // C-02 old/new-name pins below need the REAL mapping, not a stub.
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

import { RunDetailScreen } from "./run-detail";
import { health } from "../../lib/api/health";
import { RUN_COCKPIT, OPERATOR_ONLY_REASON } from "../wardyn/copy";
import { RUN_STARTUP } from "./run-status-detail";
import { OperatorProvider } from "../wardyn/operator-context";
import { HttpError } from "../../lib/api/core";
import { RUN_NOT_FOUND } from "../wardyn/copy/refusal";
import { RECORDING_MISSING_SESSION_TITLE } from "./run-detail/recording-tab-copy";

beforeEach(() => {
  vi.clearAllMocks();
  getRunMock.mockReset();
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

// The run's own person, as the shell's /me would provide them.
function renderOwn(run: Record<string, unknown>) {
  getRunMock.mockResolvedValue(run);
  return render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <OperatorProvider operator={true} principal="me">
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
}

it("a read the server worded shows its sentence, not the default line", async () => {
  getRunMock.mockRejectedValue(new HttpError(500, "Your sentence from the server.", "load_failed"));
  render(
    <MemoryRouter initialEntries={["/runs/run-1"]}>
      <Routes>
        <Route path="/runs/:id" element={<RunDetailScreen />} />
      </Routes>
    </MemoryRouter>,
  );
  expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
  expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
});

describe("RunDetailScreen — 'Run not found' names lack-of-access as a real reason", () => {
  it("mentions not having access alongside archived/deleted/stale-link", async () => {
    getRunMock.mockResolvedValue(undefined);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
        </Routes>
      </MemoryRouter>,
    );

    expect(await screen.findByText("Run not found")).toBeInTheDocument();
    expect(screen.getByText(/don't have access/i)).toBeInTheDocument();
  });

  // #3047: the server answers a missing run and someone else's run with the same 404, and the client reads
  // both as "no run". The card must then be the same bytes, carrying nothing that names either case.
  it("renders byte-identical refusals for a missing run and for another person's run", async () => {
    getRunMock.mockResolvedValue(undefined);
    const shown = async (id: string) => {
      const { container, unmount } = render(
        <MemoryRouter initialEntries={[`/runs/${id}`]}>
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </MemoryRouter>,
      );
      await screen.findByText("Run not found");
      const card = container.querySelector('[data-testid="refusal"]')!.outerHTML;
      unmount();
      return card;
    };
    const missing = await shown("00000000-0000-0000-0000-000000000000");
    const foreign = await shown("11111111-2222-3333-4444-555555555555");
    expect(foreign).toBe(missing);
    expect(missing).not.toMatch(/0000|1111|2222|3333|4444|5555/);
    expect(missing).toContain("Not found");
    expect(missing).toContain(RUN_NOT_FOUND.WALL);
    expect(missing).toContain(RUN_NOT_FOUND.CAN_CHANGE);
    expect(screen.queryByText("Back to Runs")).toBeNull();
  });

  it("offers one action, back to the user's runs", async () => {
    getRunMock.mockResolvedValue(undefined);
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <Routes>
          <Route path="/runs/:id" element={<RunDetailScreen />} />
          <Route path="/runs" element={<div>runs list</div>} />
        </Routes>
      </MemoryRouter>,
    );
    await screen.findByText("Run not found");
    expect(screen.getAllByRole("button")).toHaveLength(1);
    await userEvent.click(screen.getByRole("button", { name: "Back to your runs" }));
    expect(await screen.findByText("runs list")).toBeInTheDocument();
  });
});

// The cockpit's own state machine — which pane the hero shows. The four
// Terminal situations of design board 2d split across two files: states 1 and 2
// (driving / held by another client) live in attach-terminal.tsx and are pinned
// by attach-terminal.test.tsx, because only the socket knows its attach mode.
// These are the two the PARENT decides, from facts about the run.
describe("RunDetailScreen — the hero pane per run situation", () => {
  it("an autonomous run gets the Output pane, not a terminal it cannot open", async () => {
    renderRun({ ...RUN, interactive: false, state: "RUNNING" });
    // RUN_MODE.autonomous.blurb — there is no PTY to type into.
    expect(await screen.findByText(/Runs unattended/i)).toBeInTheDocument();
    // The hero pane's title; the Output TAB's trigger carries the same word.
    expect(screen.getAllByText("Output").some((el) => el.closest('[role="tab"]') === null)).toBe(true);
  });

  // Persona-review product finding #9: a run whose form said "No agent, no
  // model" must not be chipped "the agent drives". task_mode lives only in the
  // run.create audit event, so the pane derives it from the trail it already
  // holds.
  it("labels an exec-mode run honestly — a shell command, no agent harness", async () => {
    auditMocks.taskMode = "exec";
    renderRun({ ...RUN, interactive: false, state: "RUNNING" });
    expect(await screen.findByText("exec — shell command, no agent harness")).toBeInTheDocument();
    expect(screen.queryByText(/the agent drives/i)).not.toBeInTheDocument();
  });

  // #1419: an exec run is also non-interactive, so the last startup row must
  // read "command", not "task" (the same precedence as the pane chip).
  it("names the last startup step by run kind: task, command, and terminal", async () => {
    renderRun({ ...RUN, interactive: false, state: "STARTING" });
    expect(await screen.findByTestId("run-startup-progress")).toHaveTextContent(RUN_STARTUP.STEP_TASK);
    cleanup();
    auditMocks.taskMode = "exec";
    renderRun({ ...RUN, interactive: false, state: "STARTING" });
    const list = await screen.findByTestId("run-startup-progress");
    expect(list).toHaveTextContent(RUN_STARTUP.STEP_COMMAND);
    expect(list).not.toHaveTextContent(RUN_STARTUP.STEP_TASK);
  });

  it("a finished run replays in place rather than leaving the biggest pane dead", async () => {
    renderRun({ ...RUN, state: "COMPLETED", interactive: true });
    // Match the pane's own chip, not the word "Recording" — that also names the
    // fourth TAB, and a query that matched both would pass even if the hero
    // pane were empty, which is the exact thing this test exists to catch.
    const pane = await screen.findByTestId("run-terminal-pane");
    expect(pane).toHaveTextContent(RUN_COCKPIT.finishedReplay);
  });

  // M7(b): the reason a run ended badly was in the audit trail all along; the
  // page said only what STATE it was in. The block belongs in the hero pane —
  // on a run that ended badly the replay is not the news.
  it("a FAILED run explains itself in the hero pane, above the replay", async () => {
    auditMocks.ending = { kind: "image", action: "run.build" };
    renderRun({ ...RUN, state: "FAILED" });
    const block = await screen.findByTestId("run-failure-block");
    expect(screen.getByTestId("run-terminal-pane")).toContainElement(block);
    expect(block).toHaveTextContent("What happened");
  });

  it("keeps run.task as the page's h1 — for an autonomous run it is the only statement of what it is doing", async () => {
    renderRun({ ...RUN });
    expect(
      await screen.findByRole("heading", { name: "audit the egress proxy", level: 1 }),
    ).toBeInTheDocument();
  });
});

// F1-F1: `attachable` used to fold "can this caller ever attach?" and "has
// the run reached RUNNING yet?" into one gate, so an interactive run still
// STARTING told its own OWNER the operator-only refusal plus a dead "Watch
// the captured session →" link to a recording that cannot exist yet.
describe("RunDetailScreen — a not-yet-running interactive run tells its owner it's starting, not that they lack the role", () => {
  it("the run's own person on a STARTING interactive run sees the starting notice, never a refusal", async () => {
    renderOwn({ ...RUN, state: "STARTING", interactive: true });
    // #1419: the step list replaces the retired "hasn't started yet" sentence;
    // the last row says the terminal is what comes next.
    const list = await screen.findByTestId("run-startup-progress");
    expect(list).toHaveTextContent(RUN_STARTUP.STEP_TERMINAL);
    expect(screen.queryByText(OPERATOR_ONLY_REASON)).not.toBeInTheDocument();
    expect(screen.queryByText(/Watch the captured session/)).not.toBeInTheDocument();
  });

  // Neg: a member who does NOT own this run still gets the real refusal —
  // entry must stay false for them regardless of state. #1476: the line names
  // the person who may open it, not the admin role.
  it("a member who does not own a RUNNING run gets the owner line, not the admin-role one", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "RUNNING", interactive: true, created_by: "someone-else" });
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(await screen.findByText("Only someone-else can open this run's terminal, apps and SSH.")).toBeInTheDocument();
    expect(screen.queryByText(OPERATOR_ONLY_REASON)).not.toBeInTheDocument();
    expect(screen.queryByTestId("run-startup-progress")).not.toBeInTheDocument();
  });

  // #1476: a super admin keeps Kill/Approve/Policy on another person's run and
  // loses the terminal; the pane says so once, and the replay link stays.
  it("a super admin on another person's RUNNING run sees the owner line and Watch link, no terminal", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "RUNNING", interactive: true, created_by: "priya@acme.io" });
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={true} principal="sam@acme.io">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(await screen.findByText("Only priya@acme.io can open this run's terminal, apps and SSH.")).toBeInTheDocument();
    expect(screen.getByText(/Watch the captured session/)).toBeInTheDocument();
    expect(screen.queryByText(OPERATOR_ONLY_REASON)).not.toBeInTheDocument();
    expect(screen.queryByText("Attach from your terminal")).not.toBeInTheDocument();
    // Kill stays.
    expect(screen.getByRole("button", { name: /^End run/ })).toBeEnabled();
  });

  // #1888: the link leads to a recording, so it is offered unless /healthz says
  // recording is off. Unknown (the default {} above) keeps it, as the case
  // above pins; known-off hides it on both panes that carry it.
  describe("with recording known to be off", () => {
    beforeEach(() => {
      vi.mocked(health.health).mockResolvedValue({ components: { recording: { selected: "none" } } } as never);
    });
    afterEach(() => {
      vi.mocked(health.health).mockResolvedValue({} as never);
    });

    function renderForeign(run: Record<string, unknown>) {
      getRunMock.mockResolvedValue({ ...run, interactive: true, created_by: "priya@acme.io" });
      return render(
        <MemoryRouter initialEntries={["/runs/run-1"]}>
          <OperatorProvider operator={true} principal="sam@acme.io">
            <Routes>
              <Route path="/runs/:id" element={<RunDetailScreen />} />
            </Routes>
          </OperatorProvider>
        </MemoryRouter>,
      );
    }

    it("a live run the person cannot drive shows the owner line and no Watch link", async () => {
      renderForeign({ ...RUN, state: "RUNNING" });
      expect(await screen.findByText("Only priya@acme.io can open this run's terminal, apps and SSH.")).toBeInTheDocument();
      await waitFor(() => expect(health.health).toHaveBeenCalled());
      await waitFor(() => expect(screen.queryByText(/Watch the captured session/)).not.toBeInTheDocument());
    });

    it("a STARTING run the person cannot enter shows the refusal line and no Watch link", async () => {
      renderForeign({ ...RUN, state: "STARTING" });
      expect(await screen.findByText("Only priya@acme.io can open this run's terminal, apps and SSH.")).toBeInTheDocument();
      await waitFor(() => expect(health.health).toHaveBeenCalled());
      await waitFor(() => expect(screen.queryByText(/Watch the captured session/)).not.toBeInTheDocument());
    });

    it("the STARTING run keeps the link while recording is unknown", async () => {
      vi.mocked(health.health).mockResolvedValue({} as never);
      renderForeign({ ...RUN, state: "STARTING" });
      expect(await screen.findByText("Only priya@acme.io can open this run's terminal, apps and SSH.")).toBeInTheDocument();
      expect(screen.getByText(/Watch the captured session/)).toBeInTheDocument();
    });
  });

  it("a super admin on an operator-owned run keeps entry: no owner line, no refusal", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "STARTING", interactive: true, created_by: "svc", operator_owned: true });
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={true} principal="sam@acme.io">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const list = await screen.findByTestId("run-startup-progress");
    expect(list).toHaveTextContent(RUN_STARTUP.STEP_TERMINAL);
    expect(screen.queryByText(/can open this run's terminal/)).not.toBeInTheDocument();
  });

  it("a non-admin on an operator-owned run keeps the admin-role line, which is still true there", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "RUNNING", interactive: true, created_by: "svc", operator_owned: true });
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(await screen.findByText(OPERATOR_ONLY_REASON)).toBeInTheDocument();
  });
});

describe("RunDetailScreen — a STARTING interactive run seen by someone who cannot attach", () => {
  // #1419: the list is about the run, so they see it; no "Opening the terminal"
  // row is promised to them, and today's refusal and link stay under it.
  it("shows the step list without the terminal row, then the owner line", async () => {
    getRunMock.mockResolvedValue({ ...RUN, state: "STARTING", interactive: true, created_by: "someone-else" });
    render(
      <MemoryRouter initialEntries={["/runs/run-1"]}>
        <OperatorProvider operator={false} principal="me">
          <Routes>
            <Route path="/runs/:id" element={<RunDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const list = await screen.findByTestId("run-startup-progress");
    expect(list).toHaveTextContent(RUN_STARTUP.STEP_START);
    expect(list).not.toHaveTextContent(RUN_STARTUP.STEP_TERMINAL);
    expect(screen.getByText("Only someone-else can open this run's terminal, apps and SSH.")).toBeInTheDocument();
  });
});

// F1-F2: the recording fetch had no ordering guard — a slow fetch for an
// earlier-selected session could resolve AFTER a later one and overwrite it.
describe("RunDetailScreen — a stale recording fetch never overwrites a later selection", () => {
  it("keeps the SECOND selection's cast when the first session's fetch resolves later", async () => {
    let resolveFirst!: (v: unknown) => void;
    // A's fetch stays pending; B's resolves to "missing" (null) immediately —
    // if A's stale response later wins, its (truthy) Recording renders the
    // player instead of B's session-scoped empty state.
    getRecordingMock
      .mockImplementationOnce(() => new Promise((res) => { resolveFirst = res; }))
      .mockResolvedValueOnce(null);
    listAuditMock.mockResolvedValue([
      {
        id: "e1",
        time: new Date().toISOString(),
        actor_type: "human",
        actor: "alice",
        action: "session.recording.write",
        target: "run-1~session-a",
        outcome: "success",
      },
      {
        id: "e2",
        time: new Date().toISOString(),
        actor_type: "human",
        actor: "bob",
        action: "session.recording.write",
        target: "run-1~session-b",
        outcome: "success",
      },
    ]);
    renderRun({ ...RUN, state: "COMPLETED", interactive: true });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(await screen.findByRole("tab", { name: /recording/i }));

    // Select session A (first fetch starts, stays pending) then session B
    // (second fetch resolves immediately).
    await user.click(screen.getByRole("combobox", { name: "Recorded session" }));
    await user.click(await screen.findByText(/alice/));
    await user.click(screen.getByRole("combobox", { name: "Recorded session" }));
    await user.click(await screen.findByText(/bob/));

    // B's (missing) result should already be showing.
    expect(await screen.findByText(RECORDING_MISSING_SESSION_TITLE)).toBeInTheDocument();

    // The first (stale) fetch resolves now, with a REAL cast — it must not
    // clobber B's already-settled "missing" state.
    resolveFirst({
      run_id: "run-1",
      header: { version: 2, width: 80, height: 24 },
      events: [],
      cast: "",
    });
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.getByText(RECORDING_MISSING_SESSION_TITLE)).toBeInTheDocument();
    expect(getRecordingMock).toHaveBeenLastCalledWith("run-1", "run-1~session-b");
  });
});
