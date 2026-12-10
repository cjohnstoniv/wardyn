/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";

const verifyChain = vi.fn();
vi.mock("../../../lib/api/recordings", () => ({ recordings: { verifyChain: (...a: unknown[]) => verifyChain(...a) } }));

import { aheadByHours } from "../../../lib/test-clock";
import { ReplayChain } from "./desktop-replay-panels";

const FROM = aheadByHours(-48);
const chain = (first: number, last: number) => ({ ok: true, first_seq: first, last_seq: last, checked: last - first + 1, marks: [] });
const view = (recKey: string) => <ReplayChain runId="run-1" recKey={recKey} from={FROM} gaps={[]} audit={[]} />;
const verdict = () => screen.getByTestId("desktop-replay-chain-verdict");

afterEach(() => {
  cleanup();
  verifyChain.mockReset();
});

describe("ReplayChain", () => {
  it("says the chain is being checked, then names the entries it covers", async () => {
    verifyChain.mockResolvedValue(chain(1, 5));
    render(view("rec-a"));
    expect(verdict()).toHaveTextContent("Checking the chain");
    await waitFor(() => expect(verdict()).toHaveTextContent("Entries 1 to 5"));
  });

  it("says the chain could not be checked when the read fails", async () => {
    verifyChain.mockRejectedValue(new Error("boom"));
    render(view("rec-a"));
    await waitFor(() => expect(verdict()).toHaveTextContent("could not be checked"));
  });

  it("checks again for another recording and never takes the late answer of the one it left", async () => {
    let late: (c: ReturnType<typeof chain>) => void = () => undefined;
    verifyChain.mockImplementationOnce(() => new Promise((resolve) => { late = resolve; }));
    const { rerender } = render(view("rec-a"));
    verifyChain.mockResolvedValueOnce(chain(7, 9));
    rerender(view("rec-b"));
    await waitFor(() => expect(verdict()).toHaveTextContent("Entries 7 to 9"));
    late(chain(1, 2));
    await new Promise((r) => setTimeout(r, 20));
    expect(verdict()).toHaveTextContent("Entries 7 to 9");
    expect(verifyChain).toHaveBeenCalledTimes(2);
  });

  it("shows the check under way for another recording, not the answer for the one it left", async () => {
    verifyChain.mockResolvedValueOnce(chain(1, 5));
    const { rerender } = render(view("rec-a"));
    await waitFor(() => expect(verdict()).toHaveTextContent("Entries 1 to 5"));
    verifyChain.mockImplementationOnce(() => new Promise(() => undefined));
    rerender(view("rec-b"));
    await waitFor(() => expect(verifyChain).toHaveBeenCalledTimes(2));
    expect(verdict()).toHaveTextContent("Checking the chain");
  });
});
