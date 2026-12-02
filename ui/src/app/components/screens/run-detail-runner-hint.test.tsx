/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A run an old runner could not place fails after create; the header shows the stored hint as it does for any
// other failure, with no change for this reason.
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import type { AgentRun } from "../../lib/types";

describe("SummaryHeader: a run an old runner could not place", () => {
  it("shows the stored hint on the failed run", () => {
    const hint = "the sandbox could not be created: this runner's wardyn-runnerd is too old for inference_paths; upgrade it.";
    const run = {
      id: "run-1",
      created_at: "now",
      updated_at: "now",
      created_by: "me",
      repo: "acme/widgets",
      task: "",
      confinement_class: "CC2",
      state: "FAILED",
      spiffe_id: "spiffe://x",
      runner_target: "docker",
      placement: "",
      failure_hint: hint,
      status_reason: "runner_proxy_setting_unsupported",
    } as unknown as AgentRun;
    render(
      <MemoryRouter>
        <OperatorProvider operator={true}>
          <SummaryHeader run={run} terminal={true} onKill={() => {}} />
        </OperatorProvider>
      </MemoryRouter>,
    );
    expect(screen.getByText(hint)).toBeInTheDocument();
  });
});
