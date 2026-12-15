/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #1322: the Change dialog's capped toast says the admin loosened the limit
// when the server says so, and the plain capped sentence otherwise.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { makeRun } from "../../../../test/factories";
import type { RunDetail } from "../../../lib/types";
import { ChangeEndDialog } from "./change-end-dialog";
import { ENDS_CAPPED_LOOSENED } from "../../wardyn/copy/run-lifetime";

const setRunEndAndWaitMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: { setRunEndAndWait: (...a: unknown[]) => setRunEndAndWaitMock(...a) },
}));
const toastWarningMock = vi.fn();
vi.mock("sonner", () => ({
  toast: { error: vi.fn(), success: vi.fn(), warning: (...a: unknown[]) => toastWarningMock(...a) },
}));

const LOOSENED = ENDS_CAPPED_LOOSENED;

async function saveCapped(extra: Record<string, unknown>) {
  const user = userEvent.setup({ pointerEventsCheck: 0 });
  const latestEnd = new Date(Date.now() + 2 * 24 * 3600_000).toISOString();
  setRunEndAndWaitMock.mockResolvedValue({
    id: "run-1",
    ends_at: latestEnd,
    wait_budget_sec: 0,
    capped: ["ends_at"],
    latest_end: latestEnd,
    ...extra,
  });
  render(
    <ChangeEndDialog open onOpenChange={() => {}} run={makeRun() as RunDetail} onChanged={() => {}} allowNoEnd={false} />,
  );
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(toastWarningMock).toHaveBeenCalledTimes(1));
}

beforeEach(() => vi.clearAllMocks());

describe("ChangeEndDialog — a capped save", () => {
  it("the admin loosened the limit: says so, not the capped sentence", async () => {
    await saveCapped({ ends_cap_loosened: true });
    expect(toastWarningMock).toHaveBeenCalledWith(LOOSENED);
  });

  it("no flag: the capped sentence", async () => {
    await saveCapped({});
    expect(toastWarningMock).toHaveBeenCalledWith(expect.stringMatching(/as far as your admin allows/));
    expect(toastWarningMock).not.toHaveBeenCalledWith(LOOSENED);
  });
});

// #2524: a cleared date threw "Invalid time value" at Save, and the no-cap description offered a No end control
// the dialog did not render.
describe("ChangeEndDialog — an empty date, and the description", () => {
  const mount = (allowNoEnd: boolean, maxDays?: number) =>
    render(
      <ChangeEndDialog open onOpenChange={() => {}} run={makeRun() as RunDetail} onChanged={() => {}} allowNoEnd={allowNoEnd} maxDays={maxDays} />,
    );

  it("Save waits for a date once the field is cleared, and sends nothing", async () => {
    mount(false);
    const field = screen.getByLabelText("Ends at");
    await userEvent.clear(field);
    const save = screen.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    await userEvent.click(save);
    expect(setRunEndAndWaitMock).not.toHaveBeenCalled();
  });

  it("only offers 'turn this run's end off' where the No end control exists", () => {
    const { unmount } = mount(false);
    expect(screen.getByText("Pick a date.")).toBeInTheDocument();
    expect(screen.queryByRole("checkbox")).toBeNull();
    unmount();
    mount(true);
    expect(screen.getByText("Pick a date, or turn this run's end off.")).toBeInTheDocument();
    expect(screen.getByRole("checkbox")).toBeInTheDocument();
  });
});

// A failed save used to show only a toast and leave nothing on screen; it now stays in the dialog with Save to retry.
describe("ChangeEndDialog — a failed save", () => {
  it("keeps the dialog open with the error inline, and a retry that works clears it", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const onOpenChange = vi.fn();
    setRunEndAndWaitMock.mockRejectedValueOnce(new Error("the runner did not answer"));
    render(<ChangeEndDialog open onOpenChange={onOpenChange} run={makeRun() as RunDetail} onChanged={() => {}} allowNoEnd={false} />);
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Couldn't change this run's end: the runner did not answer");
    expect(onOpenChange).not.toHaveBeenCalled();

    setRunEndAndWaitMock.mockResolvedValueOnce({ id: "run-1", ends_at: null, wait_budget_sec: 0, capped: [] });
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
