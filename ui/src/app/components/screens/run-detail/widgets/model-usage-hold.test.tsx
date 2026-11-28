/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Model usage card keeps today's states through TanStack Query: a refusal that took the reading away is not undone
// by a pending read, another run never shows this run's failure, and the stale cue clears with the new numbers.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import type { ModelUsage } from "../../../../lib/types";

const getModelUsageMock = vi.fn();
vi.mock("../../../../lib/api/runs", () => ({
  runs: { getModelUsage: (...a: unknown[]) => getModelUsageMock(...a) },
}));

import { HttpError } from "../../../../lib/api/core";
import { MODEL_USAGE } from "../../../wardyn/copy";
import { ModelUsageWidget } from "./model-usage";

const totals = (input: number) => ({
  input_tokens: input,
  output_tokens: 1,
  cache_read_tokens: 0,
  cache_write_tokens: 0,
  reasoning_tokens: 0,
  calls: 1,
  uncounted_calls: 0,
  partial_calls: 0,
});
const usage = (input: number): ModelUsage => ({ totals: totals(input), by_model: [], opaque_tunnels: 0 });
const hung = () => {
  let resolve: (v: unknown) => void = () => {};
  const promise = new Promise((r) => (resolve = r));
  return { promise, resolve };
};
// The loading skeleton is four pulsing bars; an empty card has none, so only the real placeholder satisfies this.
const skeleton = (root: HTMLElement) => root.querySelectorAll(".animate-pulse").length;
const settle = () => act(async () => void (await new Promise((resolve) => setTimeout(resolve, 20))));
const tick = async () => {
  await act(async () => {
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await settle();
};

beforeEach(() => getModelUsageMock.mockReset());
afterEach(() => vi.useRealTimers());

describe("ModelUsageWidget failure hold", () => {
  it("unavailable with no reading stays unavailable while a live change's read is pending", async () => {
    getModelUsageMock.mockRejectedValueOnce(new HttpError(403, "refused", "forbidden"));
    const view = render(<ModelUsageWidget runId="r1" live />);
    await settle();
    expect(screen.getByText(MODEL_USAGE.unavailable)).toBeInTheDocument();
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    view.rerender(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    expect(getModelUsageMock).toHaveBeenCalledTimes(2);
    expect(screen.getByText(MODEL_USAGE.unavailable)).toBeInTheDocument();
  });

  it("unsupported, then a transient failure, shows the error card and not a stale reading", async () => {
    getModelUsageMock
      .mockResolvedValueOnce(usage(1200))
      .mockRejectedValueOnce(new HttpError(404, "no route", ""))
      .mockRejectedValueOnce(new HttpError(500, "boom"));
    const view = render(<ModelUsageWidget runId="r1" live />);
    await settle();
    expect(screen.getByText("1,200")).toBeInTheDocument();
    await tick();
    expect(screen.getByText(MODEL_USAGE.unsupported)).toBeInTheDocument();
    expect(screen.queryByText("1,200")).toBeNull();
    view.rerender(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    expect(screen.getByText(MODEL_USAGE.loadError)).toBeInTheDocument();
    expect(screen.queryByText("1,200")).toBeNull();
    expect(screen.queryByText(MODEL_USAGE.stale)).toBeNull();
  });

  it("stale, then a read that answers, clears the cue in the same commit as the new numbers", async () => {
    getModelUsageMock.mockResolvedValueOnce(usage(1200)).mockRejectedValueOnce(new HttpError(500, "boom"));
    const view = render(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    await act(async () => void fireEvent.click(screen.getByRole("button", { name: MODEL_USAGE.refresh })));
    await settle();
    expect(screen.getByText(MODEL_USAGE.stale)).toBeInTheDocument();
    const answer = hung();
    getModelUsageMock.mockReturnValueOnce(answer.promise);
    await act(async () => void fireEvent.click(screen.getByRole("button", { name: MODEL_USAGE.retry })));
    const seen: string[] = [];
    const observer = new MutationObserver(() => seen.push(view.container.textContent ?? ""));
    observer.observe(view.container, { childList: true, subtree: true, characterData: true });
    await act(async () => answer.resolve(usage(2000)));
    await settle();
    observer.disconnect();
    expect(screen.getByText("2,000")).toBeInTheDocument();
    expect(screen.queryByText(MODEL_USAGE.stale)).toBeNull();
    for (const text of seen) {
      expect(text.includes("1,200") && !text.includes(MODEL_USAGE.stale)).toBe(false);
      expect(text.includes("2,000") && text.includes(MODEL_USAGE.stale)).toBe(false);
    }
  });

  it("run A fails, run B never answers, back to A: A shows the skeleton and not A's error", async () => {
    getModelUsageMock.mockRejectedValueOnce(new HttpError(500, "boom"));
    const view = render(<ModelUsageWidget runId="a" live={false} />);
    await settle();
    expect(screen.getByText(MODEL_USAGE.loadError)).toBeInTheDocument();
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    view.rerender(<ModelUsageWidget runId="b" live={false} />);
    await settle();
    expect(skeleton(view.container)).toBe(4);
    expect(screen.queryByText(MODEL_USAGE.loadError)).toBeNull();
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    view.rerender(<ModelUsageWidget runId="a" live={false} />);
    await settle();
    expect(getModelUsageMock).toHaveBeenCalledTimes(3);
    expect(skeleton(view.container)).toBe(4);
    expect(screen.queryByText(MODEL_USAGE.loadError)).toBeNull();
    expect(screen.queryByRole("button", { name: MODEL_USAGE.retry })).toBeNull();
  });

  it("a tick during the error card's Retry keeps loading and adds no read", async () => {
    getModelUsageMock.mockRejectedValueOnce(new HttpError(500, "boom"));
    const view = render(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    const answer = hung();
    getModelUsageMock.mockReturnValueOnce(answer.promise);
    await act(async () => void fireEvent.click(screen.getByRole("button", { name: MODEL_USAGE.retry })));
    await settle();
    expect(getModelUsageMock).toHaveBeenCalledTimes(2);
    expect(skeleton(view.container)).toBe(4);
    expect(screen.queryByText(MODEL_USAGE.loadError)).toBeNull();
    // Retry is drawn only on a card that is not live, where the poll is paused: the tick is a no-op here, and the
    // card stays on its skeleton until the Retry's own read answers.
    await tick();
    expect(getModelUsageMock).toHaveBeenCalledTimes(2);
    expect(skeleton(view.container)).toBe(4);
    expect(screen.queryByText(MODEL_USAGE.loadError)).toBeNull();
    await act(async () => answer.resolve(usage(5)));
    await settle();
    expect(screen.getByText("5")).toBeInTheDocument();
    expect(skeleton(view.container)).toBe(0);
  });

  it("going live while the error card's Retry is out hands the card to the live read: the tick reads once and the card never shows a reading", async () => {
    getModelUsageMock.mockRejectedValueOnce(new HttpError(500, "boom"));
    const view = render(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    await act(async () => void fireEvent.click(screen.getByRole("button", { name: MODEL_USAGE.retry })));
    await settle();
    expect(getModelUsageMock).toHaveBeenCalledTimes(2);
    // The change cancels the Retry's read (no reading to keep) and reads again; the poll is now armed.
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    view.rerender(<ModelUsageWidget runId="r1" live />);
    await settle();
    expect(getModelUsageMock).toHaveBeenCalledTimes(3);
    // With no reading, the cancelled Retry leaves the error card up (no Retry on a live card) until the live read answers.
    expect(screen.getByText(MODEL_USAGE.loadError)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: MODEL_USAGE.retry })).toBeNull();
    // A hung first read never holds the card on loading: the tick that runs now replaces it with exactly one read.
    const answer = hung();
    getModelUsageMock.mockReturnValueOnce(answer.promise);
    await tick();
    expect(getModelUsageMock).toHaveBeenCalledTimes(4);
    expect(screen.queryByText("5")).toBeNull();
    await act(async () => answer.resolve(usage(5)));
    await settle();
    expect(screen.getByText("5")).toBeInTheDocument();
    expect(skeleton(view.container)).toBe(0);
  });

  it("a remount right after an unmount shows the skeleton", async () => {
    getModelUsageMock.mockResolvedValueOnce(usage(1200));
    const first = render(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    expect(screen.getByText("1,200")).toBeInTheDocument();
    first.unmount();
    getModelUsageMock.mockReturnValueOnce(hung().promise);
    const second = render(<ModelUsageWidget runId="r1" live={false} />);
    await settle();
    expect(skeleton(second.container)).toBe(4);
    expect(screen.queryByText("1,200")).toBeNull();
    expect(getModelUsageMock).toHaveBeenCalledTimes(2);
  });
});
