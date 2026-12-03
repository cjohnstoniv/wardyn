/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A CANCELLED approval card says which of three things happened: closed while pending, approved then ended, or another cancel.
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { makeApproval } from "../../../test/factories";
import { DecidedRow } from "./approvals-cards";

const show = (over: Record<string, unknown>) =>
  render(
    <MemoryRouter>
      <DecidedRow
        item={makeApproval({ id: "a1", run_id: "r1", kind: "tool_call", state: "CANCELLED", requested_at: "", decided_by: "system", ...over })}
        showRun={false}
      />
    </MemoryRouter>,
  );

describe("DecidedRow: a CANCELLED approval", () => {
  it("keeps the pending-close sentence when no decision was recorded", () => {
    show({ reason: "policy_changed" });
    expect(screen.getByText(/Nobody approved or denied this request/)).toBeInTheDocument();
  });

  it.each(["run", "once"])("says Wardyn ended an earlier approval when the scope is %s", (decision_scope) => {
    const { container } = show({ reason: "policy_changed", decision_scope });
    expect(container).toHaveTextContent("Wardyn ended this earlier approval");
    expect(container).toHaveTextContent("A later attempt needs a new approval.");
    expect(container).not.toHaveTextContent("Nobody approved");
  });

  it("leaves any other cancel on its own sentence", () => {
    const { container } = show({ reason: "run_lost", decision_scope: "run" });
    expect(container).not.toHaveTextContent("Wardyn ended this earlier approval");
    expect(container).not.toHaveTextContent("could not verify");
  });
});
