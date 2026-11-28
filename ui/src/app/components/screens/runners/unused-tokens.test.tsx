/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The notice after revoking an unused registration token names the token's owner, so it belongs to the sign-in
// that posted it: sign-out clears it, and a revoke that finishes after sign-out posts nothing.
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { clearAccountToasts } from "../../../lib/account-toasts";
import { runners } from "../../../lib/api/runners";
import { aheadByHours } from "../../../lib/test-clock";
import type { RunnerRegistrationToken } from "../../../lib/types/runners";
import { RUNNERS } from "../../wardyn/copy/runners";
import { UnusedTokens } from "./unused-tokens";

vi.mock("sonner", () => ({ toast: { success: vi.fn(() => "toast-1"), error: vi.fn(() => "toast-2"), dismiss: vi.fn() } }));

const token: RunnerRegistrationToken = {
  id: "rt1",
  owner: "dana@example.test",
  minted_by: "admin",
  created_at: aheadByHours(-2),
  expires_at: aheadByHours(22),
  owner_kind: "person",
  minted_by_kind: "human",
  break_glass: false,
};

afterEach(() => {
  vi.restoreAllMocks();
  vi.mocked(toast.success).mockClear();
  vi.mocked(toast.dismiss).mockClear();
});

async function confirmRevoke() {
  const user = userEvent.setup({ pointerEventsCheck: 0 });
  await user.click(screen.getByRole("button", { name: RUNNERS.REVOKE_TOKEN }));
  await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: RUNNERS.REVOKE_TOKEN }));
}

describe("UnusedTokens revoke notice", () => {
  it("a revoke notice naming the owner is cleared at sign-out", async () => {
    vi.spyOn(runners, "revokeToken").mockResolvedValue(undefined as never);
    const onChanged = vi.fn();
    render(<UnusedTokens tokens={[token]} onChanged={onChanged} />);
    await confirmRevoke();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith(`${RUNNERS.REVOKE_TOKEN}: ${token.owner}`));
    act(() => clearAccountToasts());
    expect(toast.dismiss).toHaveBeenCalledWith("toast-1");
  });

  it("a revoke that finishes after sign-out posts nothing", async () => {
    let finish: () => void = () => {};
    vi.spyOn(runners, "revokeToken").mockReturnValue(new Promise<never>((resolve) => (finish = () => resolve(undefined as never))));
    const onChanged = vi.fn();
    render(<UnusedTokens tokens={[token]} onChanged={onChanged} />);
    await confirmRevoke();
    act(() => clearAccountToasts());
    await act(async () => finish());
    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(toast.success).not.toHaveBeenCalled();
  });
});
