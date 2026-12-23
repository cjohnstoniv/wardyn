/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run header's status sentence when every decision it waits on is one to retry later (approval rules that cannot be
// read), so it never tells the viewer an admin must decide or that it is their turn.
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { RUN_HEADER } from "../wardyn/copy/run-header";
import { makeRun } from "../../../test/factories";

const run = makeRun({
  id: "run-1",
  created_at: "now",
  updated_at: "now",
  created_by: "me",
  agent: "codex",
  repo: "acme/widgets",
  task: "audit the egress proxy",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  interactive: true,
});

const header = (props: { viewerBlocked?: boolean; retryOnly?: boolean }) =>
  render(
    <MemoryRouter>
      <OperatorProvider operator securityOperator principal="me">
        <SummaryHeader run={run} terminal={false} pendingApprovalCount={1} onKill={() => {}} {...props} />
      </OperatorProvider>
    </MemoryRouter>,
  );

describe("SummaryHeader — decisions that wait on unreadable approval rules", () => {
  it("says to try again later, not that an admin must decide", () => {
    header({ viewerBlocked: true, retryOnly: true });
    expect(screen.getByText(RUN_HEADER.WAITING_RETRY)).toBeInTheDocument();
    expect(screen.queryByText(RUN_HEADER.WAITING_FOR_ADMIN)).toBeNull();
  });

  it("keeps the admin sentence when the block is not about the rules", () => {
    header({ viewerBlocked: true });
    expect(screen.getByText(RUN_HEADER.WAITING_FOR_ADMIN)).toBeInTheDocument();
  });

  it("keeps the waiting-on-you sentence when the viewer can decide", () => {
    header({});
    expect(screen.getByText(RUN_HEADER.WAITING)).toBeInTheDocument();
  });
});
