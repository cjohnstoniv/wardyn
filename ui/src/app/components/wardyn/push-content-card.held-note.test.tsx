/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The held-push card's notes on an unattended run: the existing held note, then the unattended line, then the approve
// note; once the hold ran out, the ran-out line alone. The line draws only while held, on a run the caller says is not
// interactive, and only inside the !runEnded fragment. The strings are written out, not read from the copy module.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import type { ApprovalRequest } from "../../lib/types";
import type { PushContentScope } from "../../lib/types/approvals";
import { PushContentCard, type PushCardRun } from "./push-content-card";

const HELD_NOTE = "The push is waiting at the proxy for a short time. Approving lets it through now, or the next time the run pushes.";
const HELD_UNATTENDED = "This run is unattended, so the push waits for an approver's answer until the time runs out.";
const APPROVE_NOTE = "Approving lets this push through. The next push asks again.";
const HELD_EXPIRED = "No longer waiting — approving lets the next push of these same commits through.";

function item(heldUntilOffsetMs: number): ApprovalRequest & { requested_scope: PushContentScope } {
  return {
    id: "apr_push_1",
    run_id: "run_1",
    kind: "push_content",
    requested_scope: { repo: "github.com/acme/payments", branch: "refs/heads/feature/x", acts_as: "github_token:1", paths: ["a.txt"], paths_total: 1, commits: ["deadbeef"], paths_digest: "a".repeat(64), acts_as_kind: "github_app", acts_as_label: "dana@acme.example" },
    state: "PENDING",
    requested_at: new Date().toISOString(),
    held: true,
    held_until: new Date(Date.now() + heldUntilOffsetMs).toISOString(),
  } as ApprovalRequest & { requested_scope: PushContentScope };
}

const MINUTE = 60_000;
function card(run: PushCardRun | undefined, over: { held?: boolean; securityOperator?: boolean; listed?: boolean } = {}) {
  render(
    <PushContentCard
      item={item(over.held === false ? -MINUTE : MINUTE)}
      securityOperator={over.securityOperator ?? true}
      listed={over.listed}
      run={run}
      busy={null}
      onApprove={vi.fn()}
      onDeny={vi.fn()}
    />,
  );
  return screen.getByTestId("push-content-card");
}
// The notes of the card, in the order they draw.
const notes = (el: HTMLElement) => [HELD_NOTE, HELD_UNATTENDED, APPROVE_NOTE, HELD_EXPIRED].filter((n) => within(el).queryByText(n)).sort((a, b) => (el.textContent ?? "").indexOf(a) - (el.textContent ?? "").indexOf(b));

afterEach(cleanup);

describe("PushContentCard: the unattended line", () => {
  it("draws the held note, the unattended line, then the approve note", () => {
    expect(notes(card({ state: "RUNNING", interactive: false }))).toEqual([HELD_NOTE, HELD_UNATTENDED, APPROVE_NOTE]);
  });

  it("draws no unattended line on an interactive run", () => {
    expect(notes(card({ state: "RUNNING", interactive: true }))).toEqual([HELD_NOTE, APPROVE_NOTE]);
  });

  it("draws none when the run carries no interactive key (the Azure DevOps card's run)", () => {
    expect(notes(card({ state: "RUNNING" }))).toEqual([HELD_NOTE, APPROVE_NOTE]);
  });

  it("draws none with no run", () => {
    expect(notes(card(undefined))).toEqual([HELD_NOTE, APPROVE_NOTE]);
  });

  it("once the hold ran out, draws the ran-out line alone", () => {
    expect(notes(card({ state: "RUNNING", interactive: false }, { held: false, securityOperator: true, listed: false }))).toEqual([HELD_EXPIRED]);
  });

  it("an ended run draws none of the notes", () => {
    expect(notes(card({ state: "COMPLETED", interactive: false }))).toEqual([]);
  });
});
