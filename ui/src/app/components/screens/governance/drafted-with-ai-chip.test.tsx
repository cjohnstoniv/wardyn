/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The chip on a change's page: shown only for a change the server says was drafted in an assistant session.
import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import type { GovernanceChange } from "../../../lib/types";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { DraftedWithAiChip } from "./drafted-with-ai-chip";

const change = (over: Partial<GovernanceChange> = {}): GovernanceChange => ({
  id: "c1",
  target_kind: "governance_unit",
  op: "update",
  target_key: "team-a",
  state: "pending",
  proposed_by: "rory@example.com",
  proposed_at: new Date(0).toISOString(),
  expires_at: new Date(0).toISOString(),
  diff: { before: {}, after: {}, changed: [] },
  ...over,
});

describe("the drafted-with-AI chip", () => {
  it("shows the proposer's line when the change carries a verified session", () => {
    render(<DraftedWithAiChip change={change({ drafted_with_session: "s-1" })} />);
    expect(screen.getByText(T.DRAFTED_BY_PROPOSER)).toBeInTheDocument();
  });

  it.each([[undefined], [null], [""]])("shows nothing when drafted_with_session is %j", (session) => {
    const { container } = render(<DraftedWithAiChip change={change({ drafted_with_session: session })} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("says nothing of what the assistant concluded", () => {
    const { container } = render(<DraftedWithAiChip change={change({ drafted_with_session: "s-1" })} />);
    expect(container.textContent).toBe(T.DRAFTED_BY_PROPOSER);
  });
});
