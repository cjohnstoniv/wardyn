/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Mock packet M8: the Output tab shows every state with the canon strings,
// renders sandbox-controlled bytes as literal text, and stops polling once the
// capture is complete.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, renderHook, screen, act, within } from "@testing-library/react";
import { notifyManager } from "@tanstack/react-query";
import userEvent from "@testing-library/user-event";
import { HttpError } from "../../../lib/api/core";
import type { RunOutput } from "../../../lib/types";
import { aheadByHours } from "../../../lib/test-clock";
import { RUN_AGENTS, RUN_COCKPIT, RUN_OUTPUT } from "../../wardyn/copy";
import { OutputTab } from "./output-tab";
import { useRunOutput } from "./use-run-output";
import { STATES } from "../../wardyn/states";

const getMock = vi.fn();
vi.mock("../../../lib/api/run-output", () => ({
  runOutput: { get: (...a: unknown[]) => getMock(...a) },
}));

// /healthz's recording answer: {} is unknown (the default), "none" is recording off.
const healthMock = vi.fn();
vi.mock("../../../lib/api/health", () => ({
  health: { health: () => healthMock() },
}));

const out = (o: Partial<RunOutput> = {}): RunOutput => ({
  output: "$ go test ./...\nok",
  truncated: false,
  complete: true,
  source: "stdout",
  incomplete: false,
  capture_gap: false,
  mask_scope: "run",
  captured_at: "2026-10-03T14:02:00Z",
  ...o,
});
const refuse = (reason: string, status = 404) =>
  getMock.mockRejectedValue(new HttpError(status, "refused", reason));

async function mount(props: Partial<React.ComponentProps<typeof OutputTab>> = {}) {
  const r = render(<OutputTab runId="run-1" live={false} state="COMPLETED" onGoRecording={() => {}} {...props} />);
  await act(async () => {});
  return r;
}

beforeEach(() => {
  getMock.mockReset();
  healthMock.mockReset();
  healthMock.mockResolvedValue({});
});
afterEach(() => {
  vi.useRealTimers();
});

describe("OutputTab — kept output", () => {
  it("live: source, live chip, no captured time, empty-live text, CLI hint", async () => {
    getMock.mockResolvedValue(out({ complete: false, output: "", captured_at: undefined }));
    await mount({ live: true });
    expect(screen.getByText(RUN_OUTPUT.sourceStdout)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.live)).toBeInTheDocument();
    expect(screen.queryByText(/^Captured /)).toBeNull();
    expect(screen.getByText(RUN_OUTPUT.emptyLive)).toBeInTheDocument();
    expect(screen.getByText(`wardyn run output run-1`)).toBeInTheDocument();
  });

  it("final: final chip, captured time, the bytes, a Copy control", async () => {
    getMock.mockResolvedValue(out());
    await mount();
    expect(screen.getByText(RUN_OUTPUT.final)).toBeInTheDocument();
    expect(screen.getByText(/^Captured /)).toBeInTheDocument();
    expect(screen.getByTestId("run-output-text").textContent).toBe("$ go test ./...\nok");
    expect(screen.getByRole("button", { name: RUN_OUTPUT.copyLabel })).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("final and empty says the run printed nothing", async () => {
    getMock.mockResolvedValue(out({ output: "" }));
    await mount();
    expect(screen.getByText(RUN_OUTPUT.emptyFinal)).toBeInTheDocument();
  });

  it("every notice, in the M8 order: globals_only, gap, incomplete, truncated", async () => {
    getMock.mockResolvedValue(
      out({ mask_scope: "globals_only", capture_gap: true, incomplete: true, truncated: true }),
    );
    const { container } = await mount();
    const text = container.textContent ?? "";
    const at = [RUN_OUTPUT.globalsOnly, RUN_OUTPUT.captureGap, RUN_OUTPUT.incomplete, RUN_OUTPUT.truncated].map((s) =>
      text.indexOf(s),
    );
    expect(at.every((i) => i >= 0)).toBe(true);
    expect([...at].sort((a, b) => a - b)).toEqual(at);
  });

  it("mask_scope run shows no globals_only notice", async () => {
    getMock.mockResolvedValue(out());
    await mount();
    expect(screen.queryByText(RUN_OUTPUT.globalsOnly)).toBeNull();
  });

  it("pane snapshot: Last screen chip and the trust caption", async () => {
    getMock.mockResolvedValue(out({ source: "pane_snapshot" }));
    await mount();
    expect(screen.getByText(RUN_OUTPUT.sourcePane)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.paneCaption)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.sourceStdout)).toBeNull();
  });

  it("renders <script> markup and ANSI escapes as literal text", async () => {
    const hostile = "<script>alert(1)</script>\u001b[31mred\u001b[0m <img src=x onerror=alert(1)>";
    getMock.mockResolvedValue(out({ output: hostile }));
    await mount();
    const pre = screen.getByTestId("run-output-text");
    expect(pre.textContent).toBe(hostile);
    expect(pre.querySelector("script, img")).toBeNull();
    expect(pre.children.length).toBe(0);
  });
});

describe("OutputTab — answers out of order", () => {
  it("a read for the run the tab has left never replaces the run now shown", async () => {
    let answerFirst!: (v: RunOutput) => void;
    getMock.mockImplementation((id: string) =>
      id === "run-1" ? new Promise<RunOutput>((r) => (answerFirst = r)) : Promise.resolve(out({ output: "second run output" })),
    );
    const view = await mount();
    view.rerender(<OutputTab runId="run-2" live={false} state="COMPLETED" onGoRecording={() => {}} />);
    await act(async () => {});
    expect(screen.getByTestId("run-output-text").textContent).toBe("second run output");

    await act(async () => answerFirst(out({ output: "first run output" })));
    expect(screen.getByTestId("run-output-text").textContent).toBe("second run output");
  });

  it("a failed read for the run the tab has left shows no error over the run now shown", async () => {
    let failFirst!: (e: Error) => void;
    getMock.mockImplementation((id: string) =>
      id === "run-1" ? new Promise<RunOutput>((_, rej) => (failFirst = rej)) : Promise.resolve(out({ output: "second run output" })),
    );
    const view = await mount();
    view.rerender(<OutputTab runId="run-2" live={false} state="COMPLETED" onGoRecording={() => {}} />);
    await act(async () => {});

    await act(async () => failFirst(new HttpError(500, "boom", "x")));
    expect(screen.getByTestId("run-output-text").textContent).toBe("second run output");
    expect(screen.queryByTestId("run-output-refusal")).toBeNull();
  });

  it("a read begun while the run was live is dropped when the run ends, so the final read is the one shown", async () => {
    let answerLive!: (v: RunOutput) => void;
    getMock.mockReturnValueOnce(new Promise<RunOutput>((r) => (answerLive = r)));
    getMock.mockResolvedValueOnce(out({ output: "final output" }));
    const view = await mount({ live: true });
    view.rerender(<OutputTab runId="run-1" live={false} state="COMPLETED" onGoRecording={() => {}} />);
    await act(async () => {});
    expect(screen.getByTestId("run-output-text").textContent).toBe("final output");

    await act(async () => answerLive(out({ complete: false, output: "live output" })));
    expect(screen.getByTestId("run-output-text").textContent).toBe("final output");
    expect(getMock).toHaveBeenCalledTimes(2);
  });
});

describe("OutputTab — polling", () => {
  it("polls while incomplete and stops once complete is true", async () => {
    vi.useFakeTimers();
    getMock
      .mockResolvedValueOnce(out({ complete: false, captured_at: undefined }))
      .mockResolvedValueOnce(out({ complete: false, captured_at: undefined }))
      .mockResolvedValue(out());
    await mount({ live: true });
    expect(getMock).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(getMock).toHaveBeenCalledTimes(2);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(getMock).toHaveBeenCalledTimes(3);
    expect(screen.getByText(RUN_OUTPUT.final)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(getMock).toHaveBeenCalledTimes(3);
  });

  // #2535: one 502 or network blip while a live run's output polls must not replace it with the error screen.
  it("a failed poll after a good read keeps the output and reads again; the next good read carries on", async () => {
    vi.useFakeTimers();
    getMock
      .mockResolvedValueOnce(out({ complete: false, output: "line one", captured_at: undefined }))
      .mockRejectedValueOnce(new HttpError(502, "bad gateway"))
      .mockResolvedValue(out({ output: "line two" }));
    await mount({ live: true });
    expect(screen.getByText(/line one/)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(getMock).toHaveBeenCalledTimes(2);
    expect(screen.getByText(/line one/)).toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.loadError)).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(8000);
    });
    expect(getMock).toHaveBeenCalledTimes(3);
    expect(screen.getByText(/line two/)).toBeInTheDocument();
  });

  it("a poll that keeps failing is shown after a few tries, not retried forever", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValueOnce(out({ complete: false, captured_at: undefined })).mockRejectedValue(new HttpError(502, "bad gateway"));
    await mount({ live: true });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });
    expect(screen.getByText(RUN_COCKPIT.loadError)).toBeInTheDocument();
  });
});

describe("OutputTab — refusals", () => {
  it("off: names the env var in mono", async () => {
    refuse("run_output_off", 404);
    await mount();
    expect(screen.getByText(RUN_OUTPUT.offTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.offEnvVar).className).toContain("font-mono");
  });

  it("not kept: a long-ended run says nothing was kept", async () => {
    refuse("run_output_not_kept");
    await mount({ endedAt: aheadByHours(-24 * 30) });
    expect(screen.getByText(RUN_OUTPUT.notKeptTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.notKeptDesc)).toBeInTheDocument();
  });

  it("not kept: a live run says it is saving and keeps polling", async () => {
    vi.useFakeTimers();
    refuse("run_output_not_kept");
    await mount({ live: true });
    expect(screen.getByText(RUN_OUTPUT.savingTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.savingDesc)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(getMock).toHaveBeenCalledTimes(2);
  });

  it("not kept: a run that ended seconds ago says it is saving", async () => {
    refuse("run_output_not_kept");
    await mount({ endedAt: new Date(Date.now() - 5000).toISOString() });
    expect(screen.getByText(RUN_OUTPUT.savingTitle)).toBeInTheDocument();
  });

  it("not kept: the saving text switches to nothing-kept once the window closes, and polling stops", async () => {
    vi.useFakeTimers();
    refuse("run_output_not_kept");
    await mount({ endedAt: new Date(Date.now() - 58_000).toISOString() });
    expect(screen.getByText(RUN_OUTPUT.savingTitle)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(screen.getByText(RUN_OUTPUT.notKeptTitle)).toBeInTheDocument();
    const calls = getMock.mock.calls.length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(getMock).toHaveBeenCalledTimes(calls);
  });

  it("expired", async () => {
    refuse("run_output_expired", 410);
    await mount();
    expect(screen.getByText(RUN_OUTPUT.expiredTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.expiredDesc)).toBeInTheDocument();
  });

  it("erased", async () => {
    refuse("run_output_erased");
    await mount();
    expect(screen.getByText(RUN_OUTPUT.erasedTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.erasedDesc)).toBeInTheDocument();
  });

  it("interactive without a snapshot links to the Recording tab", async () => {
    refuse("run_output_interactive");
    const goRecording = vi.fn();
    await mount({ onGoRecording: goRecording });
    expect(screen.getByText(RUN_OUTPUT.interactiveTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.interactiveDesc)).toBeInTheDocument();
    screen.getByRole("button", { name: RUN_OUTPUT.interactiveLink }).click();
    expect(goRecording).toHaveBeenCalledTimes(1);
  });

  it("not captured with a recording the server says is there: shows its sentence, links to the recording, does not poll", async () => {
    vi.useFakeTimers();
    getMock.mockRejectedValue(new HttpError(409, RUN_OUTPUT.notCapturedRecordingHeld, "run_output_not_captured"));
    const onGoRecording = vi.fn();
    await mount({ live: true, onGoRecording });
    expect(screen.getByText(RUN_OUTPUT.notCapturedTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.notCapturedRecordingHeld)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.emptyFinal)).toBeNull();
    screen.getByRole("button", { name: RUN_OUTPUT.interactiveLink }).click();
    expect(onGoRecording).toHaveBeenCalled();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(getMock).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["a live run whose recording is missing or not yet written", "No command output is available for this run.", true],
    ["a reader who may not be told whether a recording exists", "No command output is available for this run.", false],
    ["an answer with no sentence", "", false],
  ])("not captured for %s: shows the server's sentence and offers no recording link", async (_who, message, live) => {
    getMock.mockRejectedValue(new HttpError(409, message, "run_output_not_captured"));
    await mount({ live });
    expect(screen.getByText(RUN_OUTPUT.notCapturedTitle)).toBeInTheDocument();
    if (message) expect(screen.getByText(message)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeNull();
  });

  it("not captured with an older server's sentence: shows the neutral sentence in its place and offers no recording link", async () => {
    getMock.mockRejectedValue(new HttpError(409, RUN_OUTPUT.notCapturedLegacy, "run_output_not_captured"));
    await mount();
    expect(screen.getByText(RUN_OUTPUT.notCapturedTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.notCapturedNeutral)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.notCapturedLegacy)).toBeNull();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeNull();
  });

  it("503 mask_state_unavailable: its own title, not the transient load error, and the mask line", async () => {
    refuse("mask_state_unavailable", 503);
    await mount();
    expect(screen.getByText(RUN_OUTPUT.maskTitle)).toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.loadError)).not.toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.maskUnavailable)).toBeInTheDocument();
  });

  it("mask_state_unavailable on an unchanged live run is read again and the output comes back", async () => {
    vi.useFakeTimers();
    getMock
      .mockRejectedValueOnce(new HttpError(503, "refused", "mask_state_unavailable"))
      .mockResolvedValue(out({ complete: false, output: "line one", captured_at: undefined }));
    await mount({ live: true, state: "RUNNING" });
    expect(screen.getByText(RUN_OUTPUT.maskTitle)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(screen.getByText(/line one/)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.maskTitle)).not.toBeInTheDocument();
  });

  it("mask_state_unavailable on an ended run whose tail is not sealed is read again too", async () => {
    vi.useFakeTimers();
    getMock
      .mockRejectedValueOnce(new HttpError(503, "refused", "mask_state_unavailable"))
      .mockResolvedValue(out({ complete: false, output: "the tail" }));
    await mount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect(screen.getByText(/the tail/)).toBeInTheDocument();
  });

  it("mask_state_unavailable is read again a few times only, then Retry asks again", async () => {
    vi.useFakeTimers();
    refuse("mask_state_unavailable", 503);
    await mount({ live: true, state: "RUNNING" });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(600_000);
    });
    expect(getMock).toHaveBeenCalledTimes(5);
    await act(async () => {
      screen.getByRole("button", { name: STATES.RETRY }).click();
    });
    expect(getMock).toHaveBeenCalledTimes(6);
  });

  it("data_out_blocked shows the server's sentence and no Retry", async () => {
    const sentence = "This run's data_out rule keeps its content in: only a security admin can read its output.";
    getMock.mockRejectedValue(new HttpError(403, sentence, "data_out_blocked"));
    await mount();
    expect(screen.getByText(sentence)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /retry/i })).not.toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.loadError)).not.toBeInTheDocument();
  });

  it("data_out_unreadable keeps Retry", async () => {
    getMock.mockRejectedValue(new HttpError(503, "This run's data_out rule could not be read. Try again.", "data_out_unreadable"));
    await mount();
    expect(screen.getByText(RUN_COCKPIT.loadError)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
  });

  it("any other failure: the load-error message with a retry", async () => {
    getMock.mockRejectedValue(new Error("boom"));
    await mount();
    expect(screen.getByText(RUN_COCKPIT.loadError)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
  });
});

describe("OutputTab — interactive run, nothing kept", () => {
  const recording = (selected: string) =>
    healthMock.mockResolvedValue({ components: { recording: { selected } } });

  it("recording off, run ended: says nothing was kept, no recording pointer", async () => {
    recording("none");
    refuse("run_output_interactive", 409);
    await mount({ live: false });
    expect(screen.getByText(RUN_OUTPUT.interactiveTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.interactiveNoneDesc)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveDesc)).toBeNull();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeNull();
  });

  it("recording off, run KILLED: the nothing-kept sentence", async () => {
    recording("none");
    refuse("run_output_interactive", 409);
    await mount({ live: false, state: "KILLED" });
    expect(screen.getByText(RUN_OUTPUT.interactiveNoneDesc)).toBeInTheDocument();
  });

  // Wardyn did stop these runs, so neither "it did not end through a Wardyn
  // stop" nor "only when Wardyn stops it for you" is true of them.
  it.each(["STOPPED", "ARCHIVED"])(
    "recording off, run %s: the server's nothing-is-kept sentence, and no Recording link",
    async (state) => {
      recording("none");
      refuse("run_output_interactive", 409);
      await mount({ live: false, state });
      expect(screen.getByText(RUN_OUTPUT.interactiveTitle)).toBeInTheDocument();
      expect(
        screen.getByText("Nothing is kept from this interactive session, and recording is off on this deployment."),
      ).toBeInTheDocument();
      expect(screen.queryByText(RUN_OUTPUT.interactiveDesc)).toBeNull();
      expect(screen.queryByText(RUN_OUTPUT.interactiveNoneDesc)).toBeNull();
      expect(screen.queryByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeNull();
    },
  );

  // The pane snapshot row is written a moment after the run reaches STOPPED:
  // a read in between is refused as interactive, and must not be the verdict.
  it("recording off, run STOPPED seconds ago: says it is saving, re-reads, and renders the snapshot", async () => {
    vi.useFakeTimers();
    recording("none");
    getMock
      .mockRejectedValueOnce(new HttpError(409, "refused", "run_output_interactive"))
      .mockResolvedValue(out({ source: "pane_snapshot", output: "user@sandbox:~$ " }));
    await mount({ live: false, state: "STOPPED", endedAt: new Date(Date.now() - 2000).toISOString() });
    expect(getMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText(RUN_OUTPUT.savingTitle)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveTitle)).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(getMock).toHaveBeenCalledTimes(2);
    expect(screen.getByText(RUN_OUTPUT.sourcePane)).toBeInTheDocument();
    expect(screen.getByTestId("run-output-text").textContent).toBe("user@sandbox:~$ ");
    expect(screen.queryByText(RUN_OUTPUT.savingTitle)).toBeNull();
  });

  it("recording off, run STOPPED long ago: the answer stands and nothing re-reads", async () => {
    vi.useFakeTimers();
    recording("none");
    refuse("run_output_interactive", 409);
    await mount({ live: false, state: "STOPPED", endedAt: aheadByHours(-24) });
    expect(screen.getByText(RUN_OUTPUT.interactiveTitle)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.savingTitle)).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(20_000);
    });
    expect(getMock).toHaveBeenCalledTimes(1);
  });

  it("recording on: today's text and the Recording link", async () => {
    recording("file");
    refuse("run_output_interactive", 409);
    await mount({ live: false });
    expect(screen.getByText(RUN_OUTPUT.interactiveDesc)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveNoneDesc)).toBeNull();
    expect(screen.getByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeInTheDocument();
  });

  it("recording unknown: today's text and link, never the recording-off sentence", async () => {
    refuse("run_output_interactive", 409);
    await mount({ live: false });
    expect(screen.getByText(RUN_OUTPUT.interactiveDesc)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveNoneDesc)).toBeNull();
    expect(screen.getByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeInTheDocument();
  });

  it("recording off, run still open: the still-open line, never the did-not-end sentence", async () => {
    recording("none");
    refuse("run_output_interactive", 409);
    await mount({ live: true });
    expect(screen.getByText(RUN_OUTPUT.interactiveLiveTitle)).toBeInTheDocument();
    expect(screen.getByText(RUN_OUTPUT.interactiveLiveDesc)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveNoneDesc)).toBeNull();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.interactiveLink })).toBeNull();
  });

  it("recording unknown, run still open: D, not E", async () => {
    refuse("run_output_interactive", 409);
    await mount({ live: true });
    expect(screen.getByText(RUN_OUTPUT.interactiveDesc)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.interactiveLiveTitle)).toBeNull();
  });

  it("the Recording link is drawn in the info colour", async () => {
    refuse("run_output_interactive", 409);
    await mount();
    const b = screen.getByRole("button", { name: RUN_OUTPUT.interactiveLink });
    expect(b.className).toContain("text-info");
    expect(b.className).not.toContain("text-primary");
  });
});

describe("OutputTab — pane snapshot block", () => {
  it("is a focusable region named by the source chip, not a live region", async () => {
    getMock.mockResolvedValue(out({ source: "pane_snapshot" }));
    await mount();
    const pre = screen.getByRole("region", { name: RUN_OUTPUT.sourcePane });
    expect(pre.getAttribute("tabindex")).toBe("0");
    expect(pre.getAttribute("aria-live")).toBeNull();
  });
});

describe("OutputTab — loading", () => {
  it("stays empty for 1 s, then shows the loading line in a status region", async () => {
    vi.useFakeTimers();
    getMock.mockReturnValue(new Promise(() => {}));
    const { container } = await mount();
    expect(container.querySelector("[aria-busy='true']")).not.toBeNull();
    expect(screen.queryByRole("status")).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(999);
    });
    expect(screen.queryByRole("status")).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2);
    });
    expect(screen.getByRole("status").textContent).toContain(RUN_OUTPUT.loading);
  });

  it("a fast answer never shows the loading line", async () => {
    getMock.mockResolvedValue(out());
    await mount();
    expect(screen.queryByText(RUN_OUTPUT.loading)).toBeNull();
  });
});

// A stored incomplete stdout row is complete on the wire; a later complete capture replaces it.
describe("OutputTab — a final row that can be replaced", () => {
  it("an open tab on an ended run shows the complete output once it replaces the incomplete row", async () => {
    vi.useFakeTimers();
    getMock
      .mockResolvedValueOnce(out({ output: "partial", incomplete: true }))
      .mockResolvedValue(out({ output: "partial\nthe rest", incomplete: false }));
    await mount();
    expect(screen.getByTestId("run-output-text").textContent).toBe("partial");
    expect(screen.getByText(RUN_OUTPUT.incomplete)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(8000);
    });
    expect(screen.getByTestId("run-output-text").textContent).toBe("partial\nthe rest");
    expect(screen.queryByText(RUN_OUTPUT.incomplete)).toBeNull();
    const reads = getMock.mock.calls.length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(120_000);
    });
    expect(getMock).toHaveBeenCalledTimes(reads);
  });

  it("a row that stays incomplete is read again a few times and then left alone", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValue(out({ output: "partial", incomplete: true }));
    await mount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(6);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(6);
  });

  it("(a2) after the window a Refresh button shows; one press reads once and shows the complete output", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValue(out({ output: "partial", incomplete: true }));
    await mount();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    // 8 + 16 + 30 + 30 s: four rechecks have returned and the fifth is scheduled, so there is no Refresh yet.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(84_000);
    });
    expect(getMock).toHaveBeenCalledTimes(5);
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    // The fifth read is in flight: still no Refresh, so a press cannot start a second read.
    let settle!: (o: RunOutput) => void;
    getMock.mockReturnValueOnce(new Promise<RunOutput>((r) => (settle = r)));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000);
    });
    expect(getMock).toHaveBeenCalledTimes(6);
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    await act(async () => settle(out({ output: "partial", incomplete: true })));
    expect(screen.getByRole("button", { name: RUN_OUTPUT.refresh })).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(6);
    const btn = screen.getByRole("button", { name: RUN_OUTPUT.refresh });
    getMock.mockResolvedValue(out({ output: "partial\nthe rest" }));
    await act(async () => {
      btn.click();
    });
    expect(getMock).toHaveBeenCalledTimes(7);
    expect(screen.getByTestId("run-output-text").textContent).toBe("partial\nthe rest");
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(7);
  });

  it("a Refresh press in flight shows the loading state, is disabled and sends nothing more", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValue(out({ output: "partial", incomplete: true }));
    await mount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    const idle = screen.getByRole("button", { name: RUN_OUTPUT.refresh });
    expect(idle).toBeEnabled();
    expect(idle).toHaveAttribute("aria-busy", "false");
    let finish!: (o: RunOutput) => void;
    getMock.mockReturnValueOnce(new Promise<RunOutput>((r) => (finish = r)));
    await act(async () => {
      idle.click();
    });
    const loading = screen.getByRole("button", { name: RUN_OUTPUT.refresh });
    expect(loading).toBeDisabled();
    expect(loading).toHaveAttribute("aria-busy", "true");
    await act(async () => {
      loading.click();
    });
    expect(getMock).toHaveBeenCalledTimes(7);
    await act(async () => finish(out({ output: "partial\nthe rest" })));
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    expect(screen.getByTestId("run-output-text").textContent).toBe("partial\nthe rest");
  });

  it("a Refresh press that still finds a replaceable row reads once and keeps the button, with no new window", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValue(out({ output: "partial", incomplete: true }));
    await mount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    await act(async () => {
      screen.getByRole("button", { name: RUN_OUTPUT.refresh }).click();
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(7);
    expect(screen.getByRole("button", { name: RUN_OUTPUT.refresh })).toBeEnabled();
  });

  it("(d) live stdout keeps polling at the poll interval, updates when complete, then stops", async () => {
    vi.useFakeTimers();
    getMock
      .mockResolvedValueOnce(out({ complete: false, output: "one", captured_at: undefined }))
      .mockResolvedValueOnce(out({ complete: false, output: "one\ntwo", captured_at: undefined }))
      .mockResolvedValue(out({ output: "one\ntwo\nthree" }));
    await mount({ live: true });
    expect(screen.getByText(RUN_OUTPUT.live)).toBeInTheDocument();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(screen.getByTestId("run-output-text").textContent).toBe("one\ntwo");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(4000);
    });
    expect(screen.getByTestId("run-output-text").textContent).toBe("one\ntwo\nthree");
    expect(screen.getByText(RUN_OUTPUT.final)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RUN_OUTPUT.refresh })).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(3);
  });

  it("a complete clean row is read once", async () => {
    vi.useFakeTimers();
    getMock.mockResolvedValue(out());
    await mount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300_000);
    });
    expect(getMock).toHaveBeenCalledTimes(1);
  });
});

// "This run printed nothing" is for a complete, clean, unfiltered, direct stdout capture only.
describe("OutputTab — empty states", () => {
  it("(c2) a complete clean zero-byte stdout capture says the run printed nothing", async () => {
    getMock.mockResolvedValue(out({ output: "" }));
    await mount();
    expect(screen.getByText(RUN_OUTPUT.emptyFinal)).toBeInTheDocument();
  });

  it("(c) a failed capture (incomplete, no bytes) shows the incomplete notice, not the run-wide sentence", async () => {
    getMock.mockResolvedValue(out({ output: "", incomplete: true }));
    await mount();
    expect(screen.getByText(RUN_OUTPUT.incomplete)).toBeInTheDocument();
    expect(screen.queryByText(RUN_OUTPUT.emptyFinal)).toBeNull();
    expect(screen.queryByText(RUN_OUTPUT.emptyLive)).toBeNull();
  });

  it("(c3) an empty pane snapshot makes no printed-nothing claim", async () => {
    getMock.mockResolvedValue(out({ source: "pane_snapshot", output: "" }));
    await mount();
    expect(screen.queryByText(RUN_OUTPUT.emptyFinal)).toBeNull();
    expect(screen.queryByText(RUN_OUTPUT.emptyLive)).toBeNull();
  });

  it("(b) an agent filter with no lines over non-empty output names the filter, not the run", async () => {
    const user = userEvent.setup();
    getMock.mockResolvedValue(out({ output: "[claude-code] hello" }));
    await mount({ agents: [{ agent: "claude-code" }, { agent: "codex-cli" }] });
    const group = screen.getByRole("group", { name: RUN_AGENTS.filterLabel });
    const buttons = within(group).getAllByRole("button");
    await user.click(buttons[2]);
    expect(screen.getByTestId("run-output-text").textContent).toBe(RUN_AGENTS.agentEmpty(buttons[2].textContent ?? ""));
    expect(screen.queryByText(RUN_OUTPUT.emptyFinal)).toBeNull();
  });

  it("(b2) a filter over a clean, complete, zero-byte capture still says the run printed nothing", async () => {
    const user = userEvent.setup();
    getMock.mockResolvedValue(out({ output: "" }));
    await mount({ agents: [{ agent: "claude-code" }, { agent: "codex-cli" }] });
    const buttons = within(screen.getByRole("group", { name: RUN_AGENTS.filterLabel })).getAllByRole("button");
    await user.click(buttons[2]);
    expect(screen.getByTestId("run-output-text").textContent).toBe(RUN_OUTPUT.emptyFinal);
  });
});

// The test setup delivers the query library's notifications in a microtask; a browser delivers them through a timer,
// so an answer can land before React has rendered the read that asked for it. Every answer must still be taken.
describe("OutputTab — polling under the browser's notification timing", () => {
  const unchanged = () => out({ output: "same bytes", complete: false, captured_at: undefined });
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => notifyManager.setScheduler((cb) => queueMicrotask(cb)));
  async function pollFor(seconds: number) {
    render(<OutputTab runId="run-1" live={true} state="RUNNING" onGoRecording={() => {}} />);
    for (let i = 0; i < seconds * 4; i++) {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(250);
      });
    }
    return getMock.mock.calls.length;
  }

  it("an unchanged answer that lands at once keeps the live poll going", async () => {
    notifyManager.setScheduler((cb) => setTimeout(cb, 0));
    getMock.mockImplementation(() => Promise.resolve(unchanged()));
    expect(await pollFor(30)).toBeGreaterThanOrEqual(6);
  });

  it("an unchanged answer keeps the live poll going when timers are held to once a second, as in a hidden tab", async () => {
    notifyManager.setScheduler((cb) => setTimeout(cb, 1000));
    getMock.mockImplementation(() => new Promise<RunOutput>((r) => setTimeout(() => r(unchanged()), 50)));
    expect(await pollFor(60)).toBeGreaterThanOrEqual(6);
  });

  it("the same failure twice in a row is still read again, then shown", async () => {
    notifyManager.setScheduler((cb) => setTimeout(cb, 0));
    const blip = new HttpError(502, "bad gateway");
    getMock.mockResolvedValueOnce(unchanged()).mockImplementation(() => Promise.reject(blip));
    // One good read, then the four blips it allows and the failure it shows: 4 + 8 + 16 + 30 + 30 s.
    expect(await pollFor(100)).toBe(6);
    expect(screen.getByTestId("run-output-refusal")).toBeInTheDocument();
  });
});

describe("OutputTab — one read per run", () => {
  it("moving the tab to another run reads that run once", async () => {
    getMock.mockImplementation((id: string) => Promise.resolve(out({ output: id + " output" })));
    const view = await mount();
    view.rerender(<OutputTab runId="run-2" live={false} state="COMPLETED" onGoRecording={() => {}} />);
    await act(async () => {});
    expect(screen.getByTestId("run-output-text").textContent).toBe("run-2 output");
    expect(getMock.mock.calls.map((c) => c[0])).toEqual(["run-1", "run-2"]);
  });

  it("an answer is labelled with the live state it was read under, not the one of the render that takes it", async () => {
    let answerLive!: (v: RunOutput) => void;
    getMock.mockReturnValueOnce(new Promise<RunOutput>((r) => (answerLive = r)));
    getMock.mockReturnValueOnce(new Promise<RunOutput>(() => {}));
    const hook = renderHook(({ live }) => useRunOutput("run-1", live, live ? "RUNNING" : "COMPLETED", undefined), {
      initialProps: { live: true },
    });
    await act(async () => {});
    await act(async () => {
      answerLive(out({ complete: false, output: "live output" }));
      await Promise.resolve();
      hook.rerender({ live: false });
    });
    expect(hook.result.current.out?.output).toBe("live output");
    expect(hook.result.current.readLive).toBe(true);
  });
});
