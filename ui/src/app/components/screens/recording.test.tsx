/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { AgentRun, Recording } from "../../lib/types";
import { makeRun } from "../../../test/factories";

// R4-F077: the screen used to have no "list all recordings" endpoint to call
// — it listed every run, then probed api.probeRecording(run.id) PER RUN and
// kept only the ones that resolved with a cast (downloading the WHOLE
// document just to answer "does one exist, how big, how long" — 39.8 MB
// measured for 200 runs). has_recording / recording_bytes /
// recording_duration_sec are now DERIVED fields on every run listRuns()
// already returns (internal/types.AgentRun, projected server-side from
// RecordingStore.StatAndTail), so the library is built from ONE call and a
// cast is fetched (api.getRecording) only once a viewer presses play.
// #159: the screen now calls listRuns({..., limit, offset}), which returns
// the PAGED shape ({ runs, truncated }) rather than a bare array (see
// runs.ts's listRuns overload). listRunsMock is asserted against directly in
// a couple of tests below, so it stays a plain vi.fn() rather than a
// resolved-value default — every test sets its own resolution.
const listRunsMock = vi.fn();
const getRecordingMock = vi.fn();
const healthMock = vi.fn();
vi.mock("../../lib/api/recordings", () => ({
  recordings: {
    getRecording: (...a: unknown[]) => getRecordingMock(...a),
  },
}));
vi.mock("../../lib/api/runs", () => ({
  runs: {
    listRuns: (...a: unknown[]) => listRunsMock(...a),
  },
}));
// components.recording is read once (health()) to tell "this
// deployment never records" apart from "no run has one yet". Default to an
// older/unconfigured daemon's shape ({}) so every other test below is
// unaffected.
vi.mock("../../lib/api/health", () => ({
  health: { health: (...a: unknown[]) => healthMock(...a) },
}));

// asciinema-player is heavy / DOM-driven; stub the player so we can assert
// which recording it received via a data attribute.
vi.mock("../wardyn/terminal-player", () => ({
  TerminalPlayer: ({ recording }: { recording: Recording }) => (
    <div data-testid="player" data-run={recording.run_id} />
  ),
}));

import { RecordingScreen } from "./recording";
import { RUNNER } from "../wardyn/copy/runners";

function run(id: string, overrides: Partial<AgentRun> = {}): AgentRun {
  return makeRun({
    id,
    created_by: "op",
    agent: "claude-code",
    repo: "acme/widgets",
    task: `task-${id}`,
    confinement_class: "CC1",
    state: "COMPLETED",
    spiffe_id: `spiffe://wardyn/${id}`,
    runner_target: "docker",
    ...overrides,
  });
}

// A run whose server-side projection found a recording — has_recording=true
// is the ONLY signal the screen filters on; recording_duration_sec: 0 would
// still be a real, header-only cast, never "no recording" (see recording.tsx's
// top-of-file comment).
function recorded(id: string, overrides: Partial<AgentRun> = {}): AgentRun {
  return run(id, { has_recording: true, recording_bytes: 4096, recording_duration_sec: 12, ...overrides });
}

function recording(runId: string): Recording {
  return { run_id: runId, header: { version: 2, width: 80, height: 24 }, events: [], cast: "x" };
}

// #159: wraps a plain run array into the paged shape listRuns({limit,offset})
// now resolves — truncated defaults to false (nothing more past this page),
// same as a real deployment with fewer than PAGE_SIZE runs.
function page(runs: AgentRun[], truncated = false): { runs: AgentRun[]; truncated: boolean } {
  return { runs, truncated };
}

function renderScreen() {
  return render(
    <MemoryRouter>
      <RecordingScreen />
    </MemoryRouter>,
  );
}

describe("RecordingScreen", () => {
  beforeEach(() => {
    listRunsMock.mockReset();
    getRecordingMock.mockReset();
    healthMock.mockReset().mockResolvedValue({});
  });

  it("renders a distinct, retryable error when listRuns() fails, and never fetches a cast", async () => {
    listRunsMock.mockRejectedValue(new Error("boom"));
    renderScreen();

    await waitFor(() =>
      expect(screen.getByText(/couldn't load the list of runs/i)).toBeInTheDocument(),
    );
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
    expect(screen.queryByText(/no run has a recording yet/i)).not.toBeInTheDocument();
    expect(getRecordingMock).not.toHaveBeenCalled();
  });

  it("shows the true-empty state (no runs at all) with a 'Go to Runs' CTA", async () => {
    listRunsMock.mockResolvedValue(page([]));
    renderScreen();

    await screen.findByRole("heading", { name: "No recordings yet" });
    expect(screen.getByText("Recordings appear once a run's terminal session is captured.")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /go to runs/i })).toBeInTheDocument();
    expect(getRecordingMock).not.toHaveBeenCalled();
  });

  // #2858: "Go to Runs" leads somewhere, so it carries an arrow, not the create glyph; the copy has no internals.
  it("both empty states point on with an arrow, not a plus, and name no recorder internals", async () => {
    for (const runs of [[], [run("run_2", { task: "no cast", has_recording: false })]]) {
      listRunsMock.mockResolvedValue(page(runs));
      const { container, unmount } = renderScreen();
      const link = await screen.findByRole("link", { name: /go to runs/i });
      expect(link.querySelector("svg.lucide-arrow-right")).not.toBeNull();
      expect(link.querySelector("svg.lucide-plus")).toBeNull();
      expect(container.textContent).not.toMatch(/PTY|wardyn-rec|\bcast\b/);
      unmount();
    }
  });

  // The core F077 pin: rendering the library must issue ZERO cast fetches —
  // has_recording alone decides which runs get a card, straight off the one
  // listRuns() response.
  it("builds the library from listRuns()'s fields alone — rendering it fetches no cast", async () => {
    listRunsMock.mockResolvedValue(
      page([
        recorded("run_1", { task: "fix the leak" }),
        run("run_2", { task: "add retries", has_recording: false }),
        run("run_3", { task: "bump deps" }), // has_recording absent entirely
      ]),
    );
    renderScreen();

    await screen.findByText("fix the leak");
    expect(screen.queryByText("add retries")).not.toBeInTheDocument();
    expect(screen.queryByText("bump deps")).not.toBeInTheDocument();
    expect(listRunsMock).toHaveBeenCalledTimes(1);
    expect(getRecordingMock).not.toHaveBeenCalled();
  });

  it("shows the 'none recorded' empty state when every run's has_recording is false", async () => {
    listRunsMock.mockResolvedValue(page([run("run_1"), run("run_2")]));
    renderScreen();

    await screen.findByText(/no run has a recording yet/i);
    // What the user gets, not how it is captured or fetched.
    expect(screen.getByText("A run is recorded when its agent runs in a terminal.")).toBeInTheDocument();
    expect(screen.getByText("Replays of the terminal sessions recorded during runs.")).toBeInTheDocument();
    expect(screen.queryByText(/PTY|wardyn-rec|byte-for-byte|cast is fetched/i)).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /go to runs/i })).toBeInTheDocument();
    expect(getRecordingMock).not.toHaveBeenCalled();
  });

  // Regression: a stock Helm install (persistence off) never
  // constructs a recording store, so /healthz's components.recording reports
  // "none". Both empty states must say so honestly instead of implying more
  // runs would eventually produce one.
  it("both empty states name the disabled deployment, not 'not yet', when components.recording is 'none'", async () => {
    healthMock.mockResolvedValue({ components: { recording: { selected: "none", source: "disabled" } } });
    listRunsMock.mockResolvedValue(page([]));
    renderScreen();

    await screen.findByText(/session recording is disabled on this deployment/i);
    expect(screen.queryByText(/recordings appear once/i)).not.toBeInTheDocument();
    expect(screen.queryByRole("link", { name: /go to runs/i })).not.toBeInTheDocument();
  });

  it("the 'none recorded' state also names the disabled deployment when components.recording is 'none'", async () => {
    healthMock.mockResolvedValue({ components: { recording: { selected: "none", source: "disabled" } } });
    listRunsMock.mockResolvedValue(page([run("run_1"), run("run_2")]));
    renderScreen();

    await screen.findByText(/session recording is disabled on this deployment/i);
    expect(screen.queryByText(/none of your runs have a recording yet/i)).not.toBeInTheDocument();
  });

  // #2523: a deployment that has turned recording off still lists its
  // (historical) library, and the search field filters it like the facets do.
  it("keeps search enabled over the historical library when recording is disabled on this deployment", async () => {
    healthMock.mockResolvedValue({ components: { recording: { selected: "none", source: "disabled" } } });
    const runs = Array.from({ length: 5 }, (_, i) => recorded(`run_${i}`, { task: `task number ${i}` }));
    listRunsMock.mockResolvedValue(page(runs));
    renderScreen();

    await screen.findByText("task number 0");
    const search = screen.getByPlaceholderText(/search tasks, repos, run ids/i);
    expect(search).toBeEnabled();
    expect(screen.queryByText(/nothing to search/i)).not.toBeInTheDocument();
    fireEvent.change(search, { target: { value: "task number 3" } });
    await waitFor(() => expect(screen.queryByText("task number 0")).not.toBeInTheDocument());
    expect(screen.getByText("task number 3")).toBeInTheDocument();
  });

  it("names the search box and each filter by what it filters, not by its current value", async () => {
    const runs = Array.from({ length: 5 }, (_, i) =>
      recorded(`run_${i}`, {
        task: `task number ${i}`,
        agent: i % 2 ? "codex" : "claude-code",
        state: i % 2 ? "FAILED" : "COMPLETED",
      }),
    );
    listRunsMock.mockResolvedValue(page(runs));
    renderScreen();
    await screen.findByText("task number 0");
    expect(screen.getByRole("textbox", { name: "Search recordings" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Filter by agent" })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Filter by outcome" })).toBeInTheDocument();
  });

  it("filters down to a 'no recordings match' empty state, and Clear filters restores the library", async () => {
    const runs = Array.from({ length: 5 }, (_, i) => recorded(`run_${i}`, { task: `task number ${i}` }));
    listRunsMock.mockResolvedValue(page(runs));
    renderScreen();

    await screen.findByText("task number 0");
    const search = screen.getByPlaceholderText(/search tasks, repos, run ids/i);
    fireEvent.change(search, { target: { value: "zzz-no-match" } });

    await screen.findByText(/no recordings match these filters/i);
    expect(screen.queryByText("task number 0")).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /clear filters/i }));
    await screen.findByText("task number 0");
  });

  it("opens the replay dialog with that run's recording when its card is clicked", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    getRecordingMock.mockResolvedValue(recording("run_1"));
    renderScreen();

    fireEvent.click(await screen.findByText("ship the fix"));

    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_1"));
  });

  it("says a runner-reported recording was reported by the runner, and says nothing on one the organisation made", async () => {
    listRunsMock.mockResolvedValue(
      page([recorded("run_1", { task: "from a runner", evidence_source: "runner_asserted" }), recorded("run_2", { task: "from the substrate", evidence_source: "substrate" })]),
    );
    getRecordingMock.mockImplementation(async (id: string) => recording(id));
    renderScreen();

    fireEvent.click(await screen.findByText("from a runner"));
    expect(await within(await screen.findByRole("dialog")).findByText(RUNNER.REPORTED)).toBeInTheDocument();
    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    fireEvent.click(screen.getByText("from the substrate"));
    await screen.findByRole("dialog");
    expect(screen.queryByText(RUNNER.REPORTED)).not.toBeInTheDocument();
  });

  // The other half of the F077 pin: a cast is fetched exactly once, exactly
  // when a card is played — never for a card that stays unclicked.
  it("fetches a cast only when its card is played, and only that one run's", async () => {
    listRunsMock.mockResolvedValue(
      page([recorded("run_1", { task: "ship the fix" }), recorded("run_2", { task: "second one" })]),
    );
    getRecordingMock.mockImplementation((id: string) => Promise.resolve(recording(id)));
    renderScreen();

    await screen.findByText("ship the fix");
    await screen.findByText("second one");
    expect(getRecordingMock).not.toHaveBeenCalled();

    fireEvent.click(screen.getByText("ship the fix"));
    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_1"));
    expect(getRecordingMock).toHaveBeenCalledTimes(1);
    expect(getRecordingMock).toHaveBeenCalledWith("run_1");
  });

  it("shows a retryable error inside the dialog when the cast fetch fails", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    getRecordingMock.mockRejectedValue(new Error("HTTP 500"));
    renderScreen();

    fireEvent.click(await screen.findByText("ship the fix"));

    await screen.findByText(/recording could not be loaded/i);
    expect(screen.queryByTestId("player")).not.toBeInTheDocument();
  });

  it("a cast that answers after the viewer moved to another run never shows over that run's cast", async () => {
    let answerFirst!: (v: Recording) => void;
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" }), recorded("run_2", { task: "plug the leak" })]));
    getRecordingMock.mockReturnValueOnce(new Promise<Recording>((r) => (answerFirst = r)));
    getRecordingMock.mockResolvedValueOnce(recording("run_2"));
    renderScreen();

    fireEvent.click(await screen.findByText("ship the fix"));
    await waitFor(() => expect(getRecordingMock).toHaveBeenCalledWith("run_1"));
    fireEvent.click(screen.getByRole("button", { name: /close/i }));
    fireEvent.click(await screen.findByText("plug the leak"));
    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_2"));

    await act(async () => answerFirst(recording("run_1")));
    expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_2");
  });

  it("a cast that fails after the viewer moved to another run puts no error over that run's cast", async () => {
    let failFirst!: (e: Error) => void;
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" }), recorded("run_2", { task: "plug the leak" })]));
    getRecordingMock.mockReturnValueOnce(new Promise<Recording>((_, rej) => (failFirst = rej)));
    getRecordingMock.mockResolvedValueOnce(recording("run_2"));
    renderScreen();

    fireEvent.click(await screen.findByText("ship the fix"));
    await waitFor(() => expect(getRecordingMock).toHaveBeenCalledWith("run_1"));
    fireEvent.click(screen.getByRole("button", { name: /close/i }));
    fireEvent.click(await screen.findByText("plug the leak"));
    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_2"));

    await act(async () => failFirst(new Error("HTTP 500")));
    expect(screen.queryByText(/recording could not be loaded/i)).not.toBeInTheDocument();
    expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_2");
  });

  it("Retry on a failed cast reads it again and shows loading until that read answers", async () => {
    let answerRetry!: (v: Recording) => void;
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    getRecordingMock.mockRejectedValueOnce(new Error("HTTP 500"));
    getRecordingMock.mockReturnValueOnce(new Promise<Recording>((r) => (answerRetry = r)));
    renderScreen();

    fireEvent.click(await screen.findByText("ship the fix"));
    await screen.findByText(/recording could not be loaded/i);
    fireEvent.click(screen.getByRole("button", { name: /try again|retry/i }));

    await waitFor(() => expect(screen.queryByText(/recording could not be loaded/i)).not.toBeInTheDocument());
    expect(getRecordingMock).toHaveBeenCalledTimes(2);
    await act(async () => answerRetry(recording("run_1")));
    expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_1");
  });

  it("gives a KILLED run the same enforcement badge (RunStateBadge) runs.tsx/run-detail.tsx use", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "escape attempt", state: "KILLED" })]));
    renderScreen();

    await screen.findByText("escape attempt");
    // RunStateBadge reserves solid bg-danger EXCLUSIVELY for Killed; this card
    // used to render Killed as an ordinary bg-danger-subtle dot chip (no
    // bg-danger token at all).
    expect(screen.getByText("Killed")).toHaveClass("bg-danger");
  });

  // A11y: the card is a plain <div onClick>, invisible to keyboard/screen-reader
  // users without role="button" + tabIndex + a key handler. getByRole("button")
  // only resolves the card at all once role="button" is present.
  it("is keyboard-reachable: getByRole('button') resolves the card, and Enter fires onPlay", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    getRecordingMock.mockResolvedValue(recording("run_1"));
    renderScreen();

    await screen.findByText("ship the fix");
    // The header's "Refresh" button is also role="button" — name the card by
    // its task text to resolve it specifically.
    const card = screen.getByRole("button", { name: /ship the fix/i });
    fireEvent.keyDown(card, { key: "Enter" });

    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_1"));
  });

  it("is keyboard-reachable: Space also fires onPlay", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    getRecordingMock.mockResolvedValue(recording("run_1"));
    renderScreen();

    await screen.findByText("ship the fix");
    const card = screen.getByRole("button", { name: /ship the fix/i });
    fireEvent.keyDown(card, { key: " " });

    await waitFor(() => expect(screen.getByTestId("player")).toHaveAttribute("data-run", "run_1"));
  });

  // "Open run →" and the card do DIFFERENT things — the link goes to /runs/{id},
  // the card replays. The card's onKeyDown preventDefaults Enter, which cancels
  // the anchor's own activation, so without a keydown guard on the link the
  // keyboard path silently yields the wrong screen (replay dialog, not the run).
  it("Enter on 'Open run →' is left to the link — it does not open the replay dialog", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    renderScreen();

    await screen.findByText("ship the fix");
    const link = screen.getByRole("link", { name: /open run/i });
    expect(link).toHaveAttribute("href", "/runs/run_1");
    // fireEvent returns false when a handler preventDefaulted the event; the
    // browser performs an anchor's Enter-activation only on an unprevented one.
    expect(fireEvent.keyDown(link, { key: "Enter" })).toBe(true);
    expect(screen.queryByTestId("player")).not.toBeInTheDocument();
  });

  // #876 — a run opened FROM /admin/recordings stays in the Admin view: the
  // card's "Open run" link used to be hard-coded to the User-view path, so
  // clicking it left the Admin view (and refused an admin-only SSO token
  // outright). Mounted at /admin/recordings it must go through runPath to
  // /admin/runs/:id; the /runs/{id} case above (a User-view mount) is the
  // negative control.
  it("/admin/recordings: 'Open run' goes to /admin/runs/:id (#876)", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    render(
      <MemoryRouter initialEntries={["/admin/recordings"]}>
        <RecordingScreen />
      </MemoryRouter>,
    );

    await screen.findByText("ship the fix");
    const link = screen.getByRole("link", { name: /open run/i });
    expect(link).toHaveAttribute("href", "/admin/runs/run_1");
  });

  // ui-auditRec-4: the card used to be a single role="button" div with the
  // "Open run" <Link> nested INSIDE it (an ARIA nested-interactive
  // anti-pattern — a real, separately-focusable anchor inside another
  // focusable/clickable element). "Open run" must now be its own row,
  // outside the button's subtree, not merely reachable despite the nesting.
  it("'Open run' is NOT nested inside the role=button card (no nested-interactive anti-pattern)", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "ship the fix" })]));
    renderScreen();

    await screen.findByText("ship the fix");
    const card = screen.getByRole("button", { name: /ship the fix/i });
    const link = screen.getByRole("link", { name: /open run/i });

    expect(card.contains(link)).toBe(false);
    // A single focusable target per subtree: exactly one <a> in the whole
    // card's OUTER container (the button div's parent), and it isn't inside
    // the button div itself.
    expect(card.querySelector("a")).toBeNull();
  });
});

// #159: server-side paging (PAGE_SIZE=100) replaces the client-side cap —
// listRuns() is now called with explicit limit/offset and the screen reads
// X-Wardyn-Truncated (surfaced here as `truncated`) off the response.
describe("RecordingScreen — paging (#159)", () => {
  beforeEach(() => {
    listRunsMock.mockReset();
    getRecordingMock.mockReset();
    healthMock.mockReset().mockResolvedValue({});
  });

  it("asks for the first page at limit=100, offset=0", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "fix the leak" })]));
    renderScreen();

    await screen.findByText("fix the leak");
    expect(listRunsMock).toHaveBeenCalledWith({ includeRecordingMeta: true, limit: 100, offset: 0 });
  });

  it("truncated:true shows the more-available note and a text-link Load more control, never a total", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "fix the leak" })], true));
    renderScreen();

    await screen.findByText("fix the leak");
    expect(screen.getByText("1 recording loaded so far — there are more on the server.")).toBeInTheDocument();
    const loadMore = screen.getByRole("button", { name: "Search 100 more runs" });
    expect(loadMore).toHaveClass("text-info");
    expect(screen.queryByText(/of 1,000|100 of/i)).not.toBeInTheDocument();
  });

  it("truncated:false shows 'All N recordings are loaded' and no Load more control", async () => {
    listRunsMock.mockResolvedValue(page([recorded("run_1", { task: "fix the leak" })], false));
    renderScreen();

    await screen.findByText("fix the leak");
    expect(screen.getByText("All 1 recording is loaded.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /load .* more/i })).not.toBeInTheDocument();
  });

  it("#2519: a truncated first page with no recording still offers the next page, counted in runs", async () => {
    const bare = Array.from({ length: 100 }, (_, i) => run(`bare_${i}`));
    listRunsMock.mockResolvedValueOnce(page(bare, true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_101", { task: "found it" })], false));
    renderScreen();

    await screen.findByText("No recordings in your newest 100 runs");
    expect(screen.queryByText("None of your runs have a recording yet")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Search 100 more runs" }));

    await screen.findByText("found it");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 100 });
  });

  it("#2519: a failed page from an empty library offers Retry, with no '0 already loaded'", async () => {
    listRunsMock.mockResolvedValueOnce(page([run("bare_1")], true));
    listRunsMock.mockRejectedValueOnce(new Error("boom"));
    renderScreen();

    await screen.findByText("No recordings in your newest run");
    fireEvent.click(screen.getByRole("button", { name: "Search 100 more runs" }));
    await screen.findByText("Couldn't load more recordings");
    expect(screen.queryByText(/The 0 already loaded/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
  });

  it("Load more asks for the next page at offset=runs.length and appends the result", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_2", { task: "bump deps" })], false));
    renderScreen();

    await screen.findByText("fix the leak");
    fireEvent.click(screen.getByRole("button", { name: "Search 100 more runs" }));

    await screen.findByText("bump deps");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 1 });
    expect(screen.getByText("fix the leak")).toBeInTheDocument();
    expect(screen.getByText("All 2 recordings are loaded.")).toBeInTheDocument();
  });

  it("#2522: a run that moved the window between pages is shown once, and counted once", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" }), recorded("run_2", { task: "bump deps" })], false));
    renderScreen();

    await screen.findByText("fix the leak");
    fireEvent.click(screen.getByRole("button", { name: "Search 100 more runs" }));

    await screen.findByText("bump deps");
    expect(screen.getAllByText("fix the leak")).toHaveLength(1);
    expect(screen.getByText("All 2 recordings are loaded.")).toBeInTheDocument();
  });

  const more = () => screen.getByRole("button", { name: "Search 100 more runs" });

  it("a later page's fresh row replaces the held one, so a recording that became available is shown once", async () => {
    listRunsMock.mockResolvedValueOnce(page([run("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], false));
    renderScreen();

    await screen.findByText("No recordings in your newest run");
    fireEvent.click(more());

    await screen.findByText("fix the leak");
    expect(screen.getAllByText("fix the leak")).toHaveLength(1);
  });

  it("#2522: a page made only of rows already shown still advances, so the next click reaches the older rows", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_0", { task: "older work" })], false));
    renderScreen();

    await screen.findByText("fix the leak");
    fireEvent.click(more());
    await waitFor(() => expect(listRunsMock).toHaveBeenCalledTimes(2));
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 1 });
    await waitFor(() => expect(more()).not.toBeDisabled());
    fireEvent.click(more());

    await screen.findByText("older work");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 2 });
  });

  it("#2522: a partly overlapping page advances by every row the server returned", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_2"), recorded("run_3", { task: "third" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_4", { task: "fourth" })], false));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    await screen.findByText("third");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 2 });
    fireEvent.click(more());

    await screen.findByText("fourth");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 4 });
  });

  it("#2522: a failed page leaves the offset where it was, after a page that overlapped", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1")], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockRejectedValueOnce(new Error("boom"));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_3", { task: "third" })], false));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    await waitFor(() => expect(listRunsMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(more()).not.toBeDisabled());
    fireEvent.click(more());
    await screen.findByText("Couldn't load more recordings");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 3 });

    fireEvent.click(screen.getByRole("button", { name: /retry/i }));
    await screen.findByText("third");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 3 });
  });

  it("#2522: Refresh starts the offset over from the first page", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_3", { task: "third" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_9", { task: "ninth" })], false));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    await screen.findByText("third");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 2 });

    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    await screen.findByText("fix the leak");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 0 });
    fireEvent.click(more());

    await screen.findByText("ninth");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 1 });
  });

  it("a failed Load more keeps what already loaded, names the count, and Retry resumes from the same offset", async () => {
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockRejectedValueOnce(new Error("boom"));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_2", { task: "bump deps" })], false));
    renderScreen();

    await screen.findByText("fix the leak");
    fireEvent.click(screen.getByRole("button", { name: "Search 100 more runs" }));

    await screen.findByText("Couldn't load more recordings");
    expect(
      screen.getByText(
        "Wardyn stopped answering partway through. The 1 already loaded are still here — retry to continue from where it stopped.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText("fix the leak")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /retry/i }));
    await screen.findByText("bump deps");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 1 });
    expect(screen.queryByText("Couldn't load more recordings")).not.toBeInTheDocument();
  });

  it("filters note the load-more caveat only once there is genuinely more past the loaded pages", async () => {
    const runs = Array.from({ length: 5 }, (_, i) => recorded(`run_${i}`, { task: `task number ${i}` }));
    listRunsMock.mockResolvedValue(page(runs, true));
    renderScreen();

    await screen.findByText("task number 0");
    fireEvent.change(screen.getByPlaceholderText(/search tasks, repos, run ids/i), {
      target: { value: "task number 1" },
    });

    await screen.findByText(
      "Showing 1 of 5 recordings · Filters cover the 5 recordings loaded so far. Load more to search further back.",
    );
  });

  it("a page that answers after Refresh is dropped: it adds no rows and the next click asks for the offset after the first page", async () => {
    let answerLate!: (v: unknown) => void;
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockReturnValueOnce(new Promise((r) => (answerLate = r)));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_9", { task: "ninth" })], false));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    await screen.findByText("fix the leak");
    expect(more()).toBeEnabled();

    await act(async () => answerLate(page([recorded("run_3", { task: "third" })], false)));
    expect(screen.queryByText("third")).not.toBeInTheDocument();
    fireEvent.click(more());

    await screen.findByText("ninth");
    expect(listRunsMock).toHaveBeenLastCalledWith({ includeRecordingMeta: true, limit: 100, offset: 1 });
  });

  it("a page that answers after Refresh does not enable Load more while the refreshed list's page is still out", async () => {
    let answerOld!: (v: unknown) => void;
    let answerNew!: (v: unknown) => void;
    const loading = () => screen.getByRole("button", { name: "Loading…" });
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockReturnValueOnce(new Promise((r) => (answerOld = r)));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    listRunsMock.mockReturnValueOnce(new Promise((r) => (answerNew = r)));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    await screen.findByText("fix the leak");
    fireEvent.click(more());
    await waitFor(() => expect(loading()).toBeDisabled());

    await act(async () => answerOld(page([recorded("run_3", { task: "third" })], false)));
    expect(loading()).toBeDisabled();
    expect(screen.queryByText("third")).not.toBeInTheDocument();

    await act(async () => answerNew(page([recorded("run_9", { task: "ninth" })], false)));
    await screen.findByText("ninth");
  });

  it("a page that fails after Refresh does not put the page error over the refreshed list", async () => {
    let failLate!: (e: Error) => void;
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1"), recorded("run_2")], true));
    listRunsMock.mockReturnValueOnce(new Promise((_, rej) => (failLate = rej)));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_1", { task: "fix the leak" })], true));
    renderScreen();

    await waitFor(() => expect(more()).toBeInTheDocument());
    fireEvent.click(more());
    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    await screen.findByText("fix the leak");

    await act(async () => failLate(new Error("boom")));
    expect(screen.queryByText("Couldn't load more recordings")).not.toBeInTheDocument();
    expect(more()).toBeEnabled();
  });

  it("Refresh while the first page is still out shows the newer answer, not the older one that lands last", async () => {
    let answerFirst!: (v: unknown) => void;
    listRunsMock.mockReturnValueOnce(new Promise((r) => (answerFirst = r)));
    listRunsMock.mockResolvedValueOnce(page([recorded("run_9", { task: "ninth" })]));
    renderScreen();

    fireEvent.click(screen.getByRole("button", { name: /refresh/i }));
    await screen.findByText("ninth");

    await act(async () => answerFirst(page([recorded("run_1", { task: "fix the leak" })])));
    expect(screen.getByText("ninth")).toBeInTheDocument();
    expect(screen.queryByText("fix the leak")).not.toBeInTheDocument();
  });
});
