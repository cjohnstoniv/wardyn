/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The hero's Watch desktop: a refused ticket's error wraps in the bar and is not cut to one line behind a title attribute.
import { beforeEach, describe, it, expect, vi } from "vitest";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { makeMacOSVMRun } from "../../../../test/factories";
import { queryClient } from "../../../lib/query-client";

const GATEWAY_ON = { status: "ok", ui_sandbox: { enabled: true, enter_post_url: "http://ui.local/__wardyn/enter" } };
const healthMock = vi.hoisted(() => vi.fn());
vi.mock("../../../lib/api/health", () => ({ health: { health: healthMock } }));
const { LONG } = vi.hoisted(() => ({ LONG: "the ticket could not be minted because the run is between states and the gateway asked for another try in a moment" }));
const ssh = vi.hoisted(() => ({ openEnterTab: vi.fn(), enterUIApp: vi.fn() }));
vi.mock("../run-detail-ssh", () => ({ DESKTOP_APP: { name: "__desktop" }, ...ssh }));

import { WatchDesktopButton } from "./watch-desktop";
import { DESKTOP } from "../../wardyn/copy/desktop";
import { RUN_SSH } from "../../wardyn/copy";
import { RUN_VM_PAGE } from "../../wardyn/copy/run-cockpit";

const tab = { close: vi.fn() } as unknown as Window;
beforeEach(() => {
  healthMock.mockReset().mockResolvedValue(GATEWAY_ON);
  ssh.openEnterTab.mockReset().mockReturnValue(tab);
  ssh.enterUIApp.mockReset().mockRejectedValue(new Error(LONG));
});

describe("WatchDesktopButton", () => {
  it("opens the tab inside the click and hands it to enterUIApp", async () => {
    ssh.enterUIApp.mockResolvedValue(undefined);
    render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    fireEvent.click(await screen.findByRole("button", { name: DESKTOP.watch }));
    expect(ssh.openEnterTab).toHaveBeenCalledTimes(1);
    expect(ssh.enterUIApp).toHaveBeenCalledTimes(1);
    expect(ssh.enterUIApp.mock.calls[0][3]).toEqual({ tab });
    expect(ssh.openEnterTab.mock.invocationCallOrder[0]).toBeLessThan(ssh.enterUIApp.mock.invocationCallOrder[0]);
  });

  it("says the browser blocked the tab, and enters nothing, when no tab opens", async () => {
    ssh.openEnterTab.mockReturnValue(null);
    render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    fireEvent.click(await screen.findByRole("button", { name: DESKTOP.watch }));
    expect(await screen.findByRole("alert")).toHaveTextContent(RUN_SSH.POPUP_BLOCKED);
    expect(ssh.enterUIApp).not.toHaveBeenCalled();
  });

  it("shows the whole error, wrapped, with no one-line cut and no title-only text", async () => {
    render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    fireEvent.click(await screen.findByRole("button", { name: DESKTOP.watch }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(LONG);
    expect(alert.className).not.toContain("truncate");
    expect(alert.className).toContain("break-words");
    expect(alert.hasAttribute("title")).toBe(false);
  });

  it("a check that fails shows Try again, which reads afresh and then offers the button", async () => {
    healthMock.mockResolvedValueOnce({});
    render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    fireEvent.click(await screen.findByRole("button", { name: RUN_VM_PAGE.tryAgain }));
    expect(await screen.findByRole("button", { name: DESKTOP.watch })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RUN_VM_PAGE.tryAgain })).toBeNull();
    expect(healthMock).toHaveBeenCalledTimes(2);
  });

  it("an answer that lands after the button is gone is held by no query and shows nowhere", async () => {
    let answer!: (v: unknown) => void;
    healthMock.mockReturnValueOnce(new Promise((ok) => (answer = ok)));
    const { unmount } = render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    unmount();
    await act(async () => answer(GATEWAY_ON));
    await act(async () => new Promise((done) => setTimeout(done, 0)));
    expect(queryClient.getQueryCache().findAll()).toHaveLength(0);
    render(<WatchDesktopButton run={makeMacOSVMRun({ state: "RUNNING", interactive: true })} />);
    expect(await screen.findByRole("button", { name: DESKTOP.watch })).toBeInTheDocument();
    expect(healthMock).toHaveBeenCalledTimes(2);
  });
});
