/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Mock packet M8: the Output tab shows every state with the canon strings,
// renders sandbox-controlled bytes as literal text, and stops polling once the
// capture is complete.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, act } from "@testing-library/react";
import { HttpError } from "../../../lib/api/core";
import type { RunOutput } from "../../../lib/types";
import { aheadByHours } from "../../../lib/test-clock";
import { RUN_COCKPIT, RUN_OUTPUT } from "../../wardyn/copy";
import { OutputTab } from "./output-tab";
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
