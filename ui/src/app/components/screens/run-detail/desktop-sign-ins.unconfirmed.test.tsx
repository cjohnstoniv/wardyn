/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A resume whose outcome is not recorded (pause_unconfirmed): the page does not say paused, offers the resume again,
// and says the resume did not complete.

import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, renderHook, screen, waitFor } from "@testing-library/react";
import { desktopSignIns, type DesktopSignInsView } from "../../../lib/api/desktop-sign-ins";
import { DESKTOP } from "../../wardyn/copy/desktop";
import { DesktopPausedNote, DesktopSignInButton, useDesktopSignIns, type DesktopSignIns } from "./desktop-sign-ins";

vi.mock("../../../lib/api/desktop-sign-ins", () => ({ desktopSignIns: { get: vi.fn(), pause: vi.fn(), resume: vi.fn() } }));

afterEach(cleanup);

const unconfirmed = (canPause: boolean): DesktopSignIns => ({
  view: { store: "memory", paused: false, pause_unconfirmed: true, can_pause: canPause, agent: "Claude Code" },
  busy: false,
  error: null,
  toggle: vi.fn(),
});

describe("Desktop sign-ins after a resume that did not complete", () => {
  it("offers Retry the resume, and its click is the resume", () => {
    const s = unconfirmed(true);
    render(<DesktopSignInButton s={s} />);
    expect(screen.queryByText(DESKTOP.pauseToSignIn)).toBeNull();
    screen.getByRole("button", { name: DESKTOP.retryResume }).click();
    expect(s.toggle).toHaveBeenCalledTimes(1);
  });
  it("offers it even when the admin has since set Not allowed", () => {
    render(<DesktopSignInButton s={unconfirmed(false)} />);
    expect(screen.getByRole("button", { name: DESKTOP.retryResume })).toBeInTheDocument();
  });
  it("says the resume did not complete, not that the agent is paused", () => {
    render(<DesktopPausedNote s={unconfirmed(true)} />);
    expect(screen.getByText(DESKTOP.resumeUnconfirmedNote)).toBeInTheDocument();
    expect(screen.queryByText(DESKTOP.pausedNote)).toBeNull();
  });
  it("sends the resume, never a pause, when its button is used", async () => {
    const view: DesktopSignInsView = { store: "memory", paused: false, pause_unconfirmed: true, can_pause: true, agent: "Claude Code" };
    vi.mocked(desktopSignIns.get).mockResolvedValue(view);
    vi.mocked(desktopSignIns.resume).mockResolvedValue({ ...view, pause_unconfirmed: false });
    const { result } = renderHook(() => useDesktopSignIns("run-1", true));
    await waitFor(() => expect(result.current.view?.pause_unconfirmed).toBe(true));
    act(() => result.current.toggle());
    await waitFor(() => expect(result.current.view?.pause_unconfirmed).toBe(false));
    expect(desktopSignIns.resume).toHaveBeenCalledWith("run-1");
    expect(desktopSignIns.pause).not.toHaveBeenCalled();
  });
});
