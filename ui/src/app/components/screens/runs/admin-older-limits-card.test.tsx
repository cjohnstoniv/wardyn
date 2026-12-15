/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// F2 (#580, PR #1317 review) — the admin "Older limits" chip + bulk
// "Restart with current limits", over GET /admin/runs/proxy-window and
// POST /admin/runs/restart (RL-10, #575's own server, already merged).
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import * as RL from "../../wardyn/copy/run-lifetime";
import { setExpectedPrincipal } from "../../../lib/api/core";
import { OperatorProvider } from "../../wardyn/operator-context";
import { AdminOlderLimitsCard } from "./admin-older-limits-card";
import { RESTART_WITH_CURRENT_LIMITS } from "../../wardyn/copy/run-lifetime";

const getAdminProxyWindowMock = vi.fn();
const restartAdminRunsMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: {
    getAdminProxyWindow: (...a: unknown[]) => getAdminProxyWindowMock(...a),
    restartAdminRuns: (...a: unknown[]) => restartAdminRunsMock(...a),
  },
}));
const toastErrorMock = vi.fn();
vi.mock("sonner", () => ({ toast: { error: (...a: unknown[]) => toastErrorMock(...a) } }));

function renderCard(operator = true) {
  return render(
    <OperatorProvider operator={operator}>
      <AdminOlderLimitsCard />
    </OperatorProvider>,
  );
}

beforeEach(() => vi.clearAllMocks());

describe("AdminOlderLimitsCard", () => {
  it("renders nothing for a non-operator", async () => {
    getAdminProxyWindowMock.mockResolvedValue({ release: "0.8.0", window: ["0.8"], outside: [{ run_id: "r1", created_by: "u", state: "RUNNING", proxy_release: "0.6" }] });
    const { container } = renderCard(false);
    await new Promise((r) => setTimeout(r, 0));
    expect(container).toBeEmptyDOMElement();
    expect(getAdminProxyWindowMock).not.toHaveBeenCalled();
  });

  it("renders nothing once nothing is outside the window", async () => {
    getAdminProxyWindowMock.mockResolvedValue({ release: "0.8.0", window: ["0.8"], outside: [] });
    const { container } = renderCard();
    await waitFor(() => expect(getAdminProxyWindowMock).toHaveBeenCalled());
    expect(container).toBeEmptyDOMElement();
  });

  it("shows the Older limits chip with the real count, and the canon hint", async () => {
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8", "0.7"],
      outside: [
        { run_id: "r1", created_by: "u1", state: "RUNNING", proxy_release: "0.6" },
        { run_id: "r2", created_by: "u2", state: "RUNNING", proxy_release: "0.6" },
      ],
    });
    renderCard();
    expect(await screen.findByText("Older limits · 2")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS })).toBeInTheDocument();
    expect(
      screen.getByText("Restarts each run's network proxy with its owner's current limits. Terminals stay open; requests in flight fail once."),
    ).toBeInTheDocument();
  });

  it("Restart posts exactly the outside ids, renders per-run results, and re-lists", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: [{ run_id: "r1", created_by: "u1", state: "RUNNING", proxy_release: "0.6" }],
    });
    restartAdminRunsMock.mockResolvedValue({ results: [{ run_id: "r1", ok: true }] });
    renderCard();
    await screen.findByText("Older limits · 1");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    await waitFor(() => expect(restartAdminRunsMock).toHaveBeenCalledWith(["r1"], 210_000, ""));
    expect(await screen.findByText(/Restarted/)).toBeInTheDocument();
    // Re-lists after a restart (best-effort refresh).
    await waitFor(() => expect(getAdminProxyWindowMock).toHaveBeenCalledTimes(2));
  });

  it("a restarted run that now has hosts blocked says so on its row (#2546)", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: [
        { run_id: "r1", created_by: "u1", state: "RUNNING", proxy_release: "0.6" },
        { run_id: "r2", created_by: "u1", state: "RUNNING", proxy_release: "0.6" },
      ],
    });
    restartAdminRunsMock.mockResolvedValue({
      results: [
        { run_id: "r1", ok: true, denied_added: ["x.example.com", "y.example.com"] },
        { run_id: "r2", ok: true, denied_added: [] },
      ],
    });
    renderCard();
    await screen.findByText("Older limits · 2");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    expect(await screen.findByText(/r1: Restarted/)).toHaveTextContent(
      `r1: Restarted ${RL.revivePolicy(2)}`,
    );
    expect(screen.getByText(/r2: Restarted/)).toHaveTextContent(/^r2: Restarted$/);
  });

  it("FR-0163: shows the restart in flight: the button is disabled, busy and spinning until it settles", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: [{ run_id: "r1", created_by: "u1", state: "RUNNING", proxy_release: "0.6" }],
    });
    let settle: (v: unknown) => void = () => {};
    restartAdminRunsMock.mockReturnValue(new Promise((resolve) => { settle = resolve; }));
    renderCard();
    await screen.findByText("Older limits · 1");
    const button = screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS });
    expect(button).not.toHaveAttribute("aria-busy", "true");
    await user.click(button);
    expect(button).toBeDisabled();
    expect(button).toHaveAttribute("aria-busy", "true");
    expect(button.querySelector("svg.animate-spin")).not.toBeNull();
    settle({ results: [{ run_id: "r1", ok: true }] });
    await waitFor(() => expect(button).not.toHaveAttribute("aria-busy", "true"));
    expect(button.querySelector("svg.animate-spin")).toBeNull();
  });

  it("FR-0163: shows each batch's results as it lands, while the next is still running", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const ids = ["a1", "a2", "a3", "a4", "a5", "b1"];
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: ids.map((run_id) => ({ run_id, created_by: "u1", state: "RUNNING", proxy_release: "0.6" })),
    });
    let settleSecond: (v: unknown) => void = () => {};
    restartAdminRunsMock
      .mockResolvedValueOnce({ results: ids.slice(0, 5).map((run_id) => ({ run_id, ok: true })) })
      .mockReturnValueOnce(new Promise((resolve) => { settleSecond = resolve; }));
    renderCard();
    await screen.findByText("Older limits · 6");
    const button = screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS });
    await user.click(button);
    expect(await screen.findAllByText(/Restarted/)).toHaveLength(5);
    expect(button).toHaveAttribute("aria-busy", "true");
    expect(screen.getByText("5 of 6")).toBeInTheDocument();
    expect(screen.getAllByText(/Restarted/)[0].closest("ul")).toHaveAttribute("aria-live", "polite");
    settleSecond({ results: [{ run_id: "b1", ok: true }] });
    await waitFor(() => expect(screen.getAllByText(/Restarted/)).toHaveLength(6));
    await waitFor(() => expect(screen.queryByText("6 of 6")).toBeNull());
  });

  // R2-4 (PR #1317 round-2 review): a real restart rewrites the run's own
  // proxy_release (store_run_revive.go), so the very NEXT listing this same
  // reload asks for comes back with nothing outside the window — the result
  // must survive that, not vanish the instant the card re-lists.
  it("R2-4: keeps the restart result visible after the refetch comes back with nothing outside", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    getAdminProxyWindowMock
      .mockResolvedValueOnce({
        release: "0.8.0",
        window: ["0.8"],
        outside: [{ run_id: "r1", created_by: "u1", state: "RUNNING", proxy_release: "0.6" }],
      })
      .mockResolvedValueOnce({ release: "0.8.0", window: ["0.8"], outside: [] });
    restartAdminRunsMock.mockResolvedValue({ results: [{ run_id: "r1", ok: true }] });
    renderCard();
    await screen.findByText("Older limits · 1");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    await waitFor(() => expect(getAdminProxyWindowMock).toHaveBeenCalledTimes(2));
    // The chip and button are gone (nothing left outside), but the result of
    // what just happened is still on screen.
    expect(screen.queryByText(/Older limits/)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RESTART_WITH_CURRENT_LIMITS })).not.toBeInTheDocument();
    expect(await screen.findByText(/Restarted/)).toBeInTheDocument();
  });

  // The server restarts a request's runs one after another, so a long request outlives the
  // console's 60s deadline: ids go in small batches, each with a deadline sized to its runs.
  it("batches a restart in fives, each with a deadline sized to its batch", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const ids = Array.from({ length: 150 }, (_, i) => `r${i}`);
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: ids.map((id) => ({ run_id: id, created_by: "u1", state: "RUNNING", proxy_release: "0.6" })),
    });
    restartAdminRunsMock.mockImplementation(async (batch: string[]) => ({
      results: batch.map((run_id) => ({ run_id, ok: true })),
    }));
    renderCard();
    await screen.findByText("Older limits · 150");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    await waitFor(() => expect(restartAdminRunsMock).toHaveBeenCalledTimes(30));
    expect(restartAdminRunsMock.mock.calls.every(([batch]) => batch.length === 5)).toBe(true);
    expect(restartAdminRunsMock.mock.calls.every(([batch, timeoutMs]) => timeoutMs === batch.length * 210_000)).toBe(true);
  });

  it("a batch after another person signed in still names the person who started the restart", async () => {
    // The server then refuses that batch rather than restart those runs as the next person.
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const ids = Array.from({ length: 6 }, (_, i) => `r${i}`);
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: ids.map((id) => ({ run_id: id, created_by: "u1", state: "RUNNING", proxy_release: "0.6" })),
    });
    let first!: (v: { results: { run_id: string; ok: boolean }[] }) => void;
    restartAdminRunsMock
      .mockImplementationOnce(() => new Promise((done) => (first = done)))
      .mockImplementation(async (batch: string[]) => ({ results: batch.map((run_id) => ({ run_id, ok: true })) }));
    renderCard();
    await screen.findByText("Older limits · 6");
    setExpectedPrincipal("a@example.com");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    await waitFor(() => expect(restartAdminRunsMock).toHaveBeenCalledTimes(1));

    setExpectedPrincipal("b@example.com");
    first({ results: ids.slice(0, 5).map((run_id) => ({ run_id, ok: true })) });
    await waitFor(() => expect(restartAdminRunsMock).toHaveBeenCalledTimes(2));
    expect(restartAdminRunsMock.mock.calls.map((c) => c[2])).toEqual(["a@example.com", "a@example.com"]);
    setExpectedPrincipal("");
  });

  it("keeps the first batch's results when a later batch fails, and refreshes the listing", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const ids = Array.from({ length: 8 }, (_, i) => `r${i}`);
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: ids.map((id) => ({ run_id: id, created_by: "u1", state: "RUNNING", proxy_release: "0.6" })),
    });
    restartAdminRunsMock
      .mockResolvedValueOnce({ results: ids.slice(0, 5).map((run_id) => ({ run_id, ok: true })) })
      .mockRejectedValueOnce(new Error("Could not reach the control plane."));
    renderCard();
    await screen.findByText("Older limits · 8");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    await waitFor(() => expect(toastErrorMock).toHaveBeenCalled());
    expect(await screen.findAllByText(/Restarted/)).toHaveLength(5);
    await waitFor(() => expect(getAdminProxyWindowMock).toHaveBeenCalledTimes(2));
  });

  it("a failed result shows the server's OWN refusal text, with no invented 'still lost' gloss on it", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const serverError = "run was lost to a reboot and its agent is stopped; revive it from the run's page";
    getAdminProxyWindowMock.mockResolvedValue({
      release: "0.8.0",
      window: ["0.8"],
      outside: [{ run_id: "r1", created_by: "u1", state: "RUNNING", lost_reason: "reboot", proxy_release: "0.6" }],
    });
    restartAdminRunsMock.mockResolvedValue({
      results: [{ run_id: "r1", ok: false, error: serverError, lost_again: true }],
    });
    renderCard();
    await screen.findByText("Older limits · 1");
    await user.click(screen.getByRole("button", { name: RESTART_WITH_CURRENT_LIMITS }));
    expect(await screen.findByText(new RegExp(serverError))).toBeInTheDocument();
    expect(screen.queryByText(/still lost/)).not.toBeInTheDocument();
  });
});
