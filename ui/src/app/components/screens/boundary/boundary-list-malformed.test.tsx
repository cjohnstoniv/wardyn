/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A list-sources reply that is not the shape the server always sends reads as a failed read, not as "nothing is
// kept": the page shows its read error and offers no editable blocked list. This goes through the real API module.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";

import { BOUNDARY } from "../../../lib/boundary-copy";
import { aheadByHours } from "../../../lib/test-clock";
import { OperatorProvider } from "../../wardyn/operator-context";
import { BoundaryScreen } from "./boundary-screen";

const json = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });
const hard = { mode: "hard_limits", spec: { allowed_domains: ["github.com"], denied_domains: ["tracker.example.net"] }, limits: {} };

function renderScreen() {
  return render(
    <MemoryRouter>
      <OperatorProvider operator securityOperator principal="alice">
        <BoundaryScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

function serve(sources: unknown) {
  vi.stubGlobal(
    "fetch",
    vi.fn((url: string) => Promise.resolve(String(url).includes("list-sources") ? json(sources) : json(hard))),
  );
}

beforeEach(() => vi.unstubAllGlobals());
afterEach(() => vi.unstubAllGlobals());

describe("BoundaryScreen with a malformed list-sources reply", () => {
  it.each([
    ["no sources array", {}],
    ["a source with no bindings array", { sources: [{ name: "corp-deny", revision: "r1", fetched_at: aheadByHours(-3) }] }],
  ])("%s: the read error shows and no blocked-list box is offered", async (_name, reply) => {
    serve(reply);
    renderScreen();
    expect(await screen.findByText(BOUNDARY.FETCH_FAILED_TITLE)).toBeInTheDocument();
    expect(screen.queryByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeNull();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("control: an empty sources array is a good read and the blocked list is a box to edit", async () => {
    serve({ sources: [] });
    renderScreen();
    expect(await screen.findByLabelText(BOUNDARY.BLOCKED_LABEL)).toBeEnabled();
  });
});
