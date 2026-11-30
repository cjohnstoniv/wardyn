/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Wardyn boundary's knobs a list source keeps (governance mock State 25): a kept allowlist reads read-only with
// its source, revision and the reasons from the list; a kept blocked list replaces its box; an unkept one is edited
// as before.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";

const getMock = vi.fn();
const listBindingsMock = vi.fn();
vi.mock("../../../lib/api/boundary", () => ({
  boundary: { get: () => getMock(), put: vi.fn(), dryRun: vi.fn(), listBindings: () => listBindingsMock() },
}));

import { BOUNDARY } from "../../../lib/boundary-copy";
import { mediumDate, shortTime } from "../../../lib/format";
import type { ListBinding } from "../../../lib/api/governance";
import { LIST_SOURCE as C } from "../../wardyn/copy/list-sources";
import { OperatorProvider } from "../../wardyn/operator-context";
import { BoundaryScreen } from "./boundary-screen";

// Today at local noon plus `hours`: a clock-relative instant that keeps the fetch and the failure on one local day
// (and a later one on another), whatever time the test runs.
const noonPlus = (hours: number) => {
  const d = new Date();
  d.setHours(12, 0, 0, 0);
  return new Date(d.getTime() + hours * 3_600_000).toISOString();
};
const FETCHED = noonPlus(-2);
const FAILING_SINCE = noonPlus(0);
const hard = {
  mode: "hard_limits",
  spec: { allowed_domains: ["*.corp.example.com", "github.com"], denied_domains: ["tracker.example.net"] },
  domain_reasons: { "*.corp.example.com": "Every internal service runs under the company domain." },
  limits: {},
  etag: '"b1"',
};
const allowed: ListBinding = { knob: "allowed_domains", source: "corp-boundary", revision: "sha256:4be07d91a6c3ffeefedcba9876543210fedcba9876543210fedcba9876543210", fetched_at: FETCHED };

function renderScreen() {
  return render(
    <MemoryRouter>
      <OperatorProvider operator securityOperator principal="alice">
        <BoundaryScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  getMock.mockReset().mockResolvedValue(hard);
  listBindingsMock.mockReset().mockResolvedValue([allowed]);
});

describe("BoundaryScreen with a list source", () => {
  it("shows a kept allowlist read-only, with its source, revision and each reason from the list", async () => {
    renderScreen();
    const kept = await screen.findByTestId("boundary-allowed-kept");
    expect(kept).toHaveTextContent(C.KEPT("corp-boundary"));
    expect(kept).toHaveTextContent("(revision 4be07d91a6c3)");
    expect(kept).not.toHaveTextContent("sha256");
    expect(kept).toHaveTextContent("Every internal service runs under the company domain.");
    expect(kept).toHaveTextContent(C.REASON_HINT);
    expect(kept.querySelector("input, textarea")).toBeNull();
    expect(screen.queryByTestId("boundary-domain-reasons")).toBeNull();
  });

  it("control: an unkept blocked list is still a box to edit", async () => {
    renderScreen();
    await screen.findByTestId("boundary-allowed-kept");
    expect(screen.getByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeEnabled();
    expect(screen.queryByTestId("boundary-blocked-kept")).toBeNull();
  });

  it("a kept blocked list replaces its box, and a failing source says the last list is still in force", async () => {
    listBindingsMock.mockResolvedValue([{ knob: "denied_domains", source: "corp-deny", revision: `sha256:77aa${"0".repeat(60)}`, fetched_at: FETCHED, failing_since: FAILING_SINCE }]);
    renderScreen();
    const kept = await screen.findByTestId("boundary-blocked-kept");
    expect(kept).toHaveTextContent("tracker.example.net");
    expect(screen.queryByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeNull();
    expect(kept).toHaveTextContent(C.FAILED("corp-deny", shortTime(FAILING_SINCE), C.AT(shortTime(FETCHED), mediumDate(FETCHED))));
    expect(screen.getByTestId("boundary-domain-reasons")).toBeInTheDocument();
  });

  it("fails closed when the sources cannot be read: the read error shows and no blocked-list box is offered", async () => {
    listBindingsMock.mockRejectedValue(new Error("down"));
    renderScreen();
    expect(await screen.findByText(BOUNDARY.FETCH_FAILED_TITLE)).toBeInTheDocument();
    expect(screen.queryByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeNull();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("fails closed while the sources are still being read: no blocked-list box is offered", async () => {
    listBindingsMock.mockReturnValue(new Promise(() => {}));
    renderScreen();
    await waitFor(() => expect(getMock).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 30));
    expect(screen.queryByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeNull();
    expect(screen.queryByRole("textbox")).toBeNull();
  });
});
