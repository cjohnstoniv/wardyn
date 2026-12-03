/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The claim dialog marks the fingerprint field only for the server's fingerprint refusal; every other
// runner_claim_mismatch answer (expired, revoked, already claimed, another organisation) is shown as worded.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { RunnerView } from "../../../lib/types/runners";

const claimMock = vi.fn();
vi.mock("../../../lib/api/runners", () => ({
  runners: { claim: (...a: unknown[]) => claimMock(...a) },
}));
vi.mock("../../../lib/api/runner-pools", () => ({
  runnerPools: { listMine: () => Promise.resolve({ pools: [], defaults: {} }) },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { HttpError } from "../../../lib/api/core";
import { MY_RUNNER } from "../../wardyn/copy/runners";
import { setField } from "../../../../test/set-field";
import { ClaimRunnerDialog, FINGERPRINT_MISMATCH_PREFIX } from "./claim-runner-dialog";

const RUNNER = { id: "r-mbp", name: "mbp-ben", state: "unclaimed" } as RunnerView;
const EXPIRED = "this claim has expired: ask for a new registration";

async function submitClaim() {
  const user = userEvent.setup({ pointerEventsCheck: 0 });
  render(<ClaimRunnerDialog runner={RUNNER} onOpenChange={() => {}} onClaimed={() => {}} />);
  setField(await screen.findByRole("textbox", { name: /Fingerprint from your computer/ }), "SHA256:abc");
  await user.click(screen.getByRole("button", { name: "Claim runner" }));
  await waitFor(() => expect(claimMock).toHaveBeenCalledTimes(1));
}

describe("ClaimRunnerDialog: why a claim was refused", () => {
  beforeEach(() => claimMock.mockReset());

  it("shows the server's own sentence for a refusal that is not about the fingerprint", async () => {
    claimMock.mockRejectedValueOnce(new HttpError(403, EXPIRED, "runner_claim_mismatch"));
    await submitClaim();
    expect(await screen.findByText(EXPIRED)).toBeInTheDocument();
    expect(screen.queryByText(MY_RUNNER.CLAIM_MISMATCH(RUNNER.name))).not.toBeInTheDocument();
  });

  it("shows the fingerprint wording for the fingerprint refusal", async () => {
    claimMock.mockRejectedValueOnce(
      new HttpError(
        403,
        `${FINGERPRINT_MISMATCH_PREFIX} the one this runner registered with; compare it with what the runner printed`,
        "runner_claim_mismatch",
      ),
    );
    await submitClaim();
    expect(await screen.findByText(MY_RUNNER.CLAIM_MISMATCH(RUNNER.name))).toBeInTheDocument();
  });

  it("the prefix is the start of the server's own fingerprint sentence", () => {
    const go = readFileSync(resolve(process.cwd(), "../internal/api/runner_registration_claim.go"), "utf8");
    expect(go).toContain(`"${FINGERPRINT_MISMATCH_PREFIX}`);
  });
});
