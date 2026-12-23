/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A RUNNING run with a pause on record reads paused in the header's sentence too, for every pause reason, so the
// state pill and the sentence beside it never disagree (the pill's own test is run-detail-summary-header.test.tsx).
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { aheadByHours } from "../../lib/test-clock";
import { makeRun } from "../../../test/factories";

const running = makeRun({
  id: "run-1",
  created_at: "now",
  updated_at: "now",
  created_by: "me",
  agent: "codex-cli",
  repo: "acme/widgets",
  task: "",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://x",
  runner_target: "docker",
  placement: "",
  interactive: true,
});

describe("SummaryHeader: a paused run never says it is working or claims what is executing", () => {
  it.each(["waiting", "idle", "manual", "stopped", "resuming"] as const)("paused_reason %s: the sentence states the record only", (paused_reason) => {
    render(
      <MemoryRouter>
        <OperatorProvider operator={true} principal="me">
          <SummaryHeader run={{ ...running, paused_at: aheadByHours(-1), paused_reason }} terminal={false} onKill={() => {}} />
        </OperatorProvider>
      </MemoryRouter>,
    );
    const sentence = screen.getByTestId("run-status-sentence");
    // State only: a resume that was interrupted before it cleared the pause keeps "resuming" and reads as a requested resume.
    expect(sentence).toHaveTextContent(paused_reason === "resuming" ? "A resume was requested." : "A pause is recorded for this run.");
    expect(sentence).not.toHaveTextContent(/working|nothing is running|frozen|stopped/i);
  });
});
