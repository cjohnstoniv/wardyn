/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";

const getDesktopRecording = vi.hoisted(() => vi.fn());
vi.mock("../../../lib/api/recordings", () => ({ recordings: { getDesktopRecording: (...a: unknown[]) => getDesktopRecording(...a), verifyChain: vi.fn(async () => ({ ok: true, first_seq: 1, last_seq: 1, checked: 1, marks: [] })) } }));
vi.mock("../../../lib/api/audit", () => ({ audit: { listAudit: vi.fn(async () => []) } }));
vi.mock("@novnc/novnc", () => ({
  default: class {
    viewOnly = false;
    constructor(target: HTMLElement) {
      target.appendChild(document.createElement("canvas"));
    }
    disconnect() {}
  },
}));

import { aheadByHours } from "../../../lib/test-clock";
import { RECORDING_REPLAY } from "../../wardyn/copy/recording-level";
import { DesktopReplay } from "./desktop-replay";

const doc = { raw: "{}", playback: { version: 1, format: "novnc-playback", encoding: "base64", started_at: aheadByHours(-48), frames: ["{0{AQ=="], gaps: [] } };
const view = (recKey: string) => (
  <MemoryRouter>
    <DesktopReplay runId="run-1" recKey={recKey} audit={[]} />
  </MemoryRouter>
);

afterEach(() => {
  cleanup();
  getDesktopRecording.mockReset();
});

describe("DesktopReplay load", () => {
  it("shows the load under way for another recording, and drops the late answer for the one it left", async () => {
    let late: (v: unknown) => void = () => undefined;
    getDesktopRecording.mockImplementationOnce(() => new Promise((r) => { late = r; }));
    const { rerender } = render(view("rec-a"));
    await waitFor(() => expect(getDesktopRecording).toHaveBeenCalledTimes(1));
    getDesktopRecording.mockImplementationOnce(() => new Promise(() => undefined));
    rerender(view("rec-b"));
    await waitFor(() => expect(getDesktopRecording).toHaveBeenCalledTimes(2));
    late(doc);
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByText(RECORDING_REPLAY.LOADING)).toBeInTheDocument();
    expect(screen.queryByTestId("desktop-replay-screen")).toBeNull();
  });

  it("a failed load offers Try again, which reads again", async () => {
    getDesktopRecording.mockRejectedValueOnce(new Error("HTTP 500"));
    render(view("rec-a"));
    const retry = await screen.findByRole("button", { name: "Try again" });
    getDesktopRecording.mockResolvedValueOnce(doc);
    fireEvent.click(retry);
    expect(await screen.findByTestId("desktop-replay-screen")).toBeInTheDocument();
    expect(getDesktopRecording).toHaveBeenCalledTimes(2);
  });

  it("shows the load under way, not the recording it left, once that one had loaded", async () => {
    getDesktopRecording.mockResolvedValueOnce(doc);
    const { rerender } = render(view("rec-a"));
    expect(await screen.findByTestId("desktop-replay-screen")).toBeInTheDocument();
    getDesktopRecording.mockImplementationOnce(() => new Promise(() => undefined));
    rerender(view("rec-b"));
    await waitFor(() => expect(getDesktopRecording).toHaveBeenCalledTimes(2));
    expect(screen.getByText(RECORDING_REPLAY.LOADING)).toBeInTheDocument();
    expect(screen.queryByTestId("desktop-replay-screen")).toBeNull();
  });
});
