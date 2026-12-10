/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// SummaryHeader's exit code and a kept run's elapsed time (run-detail-summary-header.test.tsx holds the rest).
import type { ReactElement } from "react";
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { shortTime } from "../../lib/format";
import type { RunDetail } from "../../lib/types";
import { makeRun } from "../../../test/factories";

function renderHeader(ui: ReactElement) {
  return render(<MemoryRouter>{ui}</MemoryRouter>);
}

const runningInteractive = makeRun({
  id: "run-1",
  created_at: "now",
  updated_at: "now",
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  interactive: true,
});

// The driver's bare "exit code N" hint is the exit chip's own number again, so one chip shows it, not two.
describe("SummaryHeader: the exit code is shown once", () => {
  const failed = { ...runningInteractive, state: "FAILED" as const };
  it("leaves out a bare exit-code hint that the exit chip already shows", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...failed, failure_hint: "exit code 3" }} exitCode={3} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("exit 3")).toBeTruthy();
    expect(screen.queryByText("exit code 3")).toBeNull();
  });
  it("keeps a hint that says more than the exit code", () => {
    renderHeader(
      <OperatorProvider operator={true}>
        <SummaryHeader run={{ ...failed, failure_hint: "exit code 137 (killed by signal 9)" }} exitCode={137} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByText("exit 137")).toBeTruthy();
    expect(screen.getByText("exit code 137 (killed by signal 9)")).toBeTruthy();
  });
});

describe("SummaryHeader: elapsed time of a kept run", () => {
  const t0 = Math.floor(Date.now() / 1000) * 1000 - 3 * 86_400_000;
  const at = (offsetMs: number) => new Date(t0 + offsetMs).toISOString();
  it("stops at lost_at for a run whose lease ended and that stays RUNNING, not at now", () => {
    const run = {
      ...runningInteractive,
      state: "RUNNING",
      created_at: at(0),
      lost_at: at(9 * 60_000),
      lost_reason: "ended",
      updated_at: at(2 * 86_400_000),
    } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText("Total run time 9m 0s")).toHaveTextContent(`Ran 9m 0s · ended ${shortTime(at(9 * 60_000))}`);
  });

  it("reads the same total before and after the cleanup that sets ended_at", () => {
    const kept = { ...runningInteractive, created_at: at(0), lost_at: at(9 * 60_000), lost_reason: "ended", updated_at: at(2 * 86_400_000) };
    const { unmount } = renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={{ ...kept, state: "RUNNING" } as RunDetail} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText("Total run time 9m 0s")).toHaveTextContent(`Ran 9m 0s · ended ${shortTime(at(9 * 60_000))}`);
    unmount();
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={{ ...kept, state: "STOPPED", ended_at: at(2 * 86_400_000) } as RunDetail} terminal={true} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText("Total run time 9m 0s")).toHaveTextContent(`Ran 9m 0s · ended ${shortTime(at(9 * 60_000))}`);
  });

  it("keeps counting for a running run that lost its sandbox for another reason", () => {
    const run = { ...runningInteractive, state: "RUNNING", created_at: at(0), lost_at: at(9 * 60_000), lost_reason: "outage" } as RunDetail;
    renderHeader(
      <OperatorProvider operator={false} principal="me">
        <SummaryHeader run={run} terminal={false} onKill={() => {}} />
      </OperatorProvider>,
    );
    expect(screen.queryByLabelText(/^Total run time/)).toBeNull();
    expect(screen.getByLabelText(/^Running for /)).toBeInTheDocument();
  });
});
