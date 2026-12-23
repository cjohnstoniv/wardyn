/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run header names the model the person picked from the provider's list, and nothing for a run
// that took the harness's default.
import { describe, it, expect } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SummaryHeader } from "./run-detail-summary-header";
import { OperatorProvider } from "../wardyn/operator-context";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { PROVIDER_MODELS } from "../../lib/provider-models-copy";
import { MODEL_PROVIDERS, providerStatus } from "../../lib/test-fixtures";
import type { RunDetail } from "../../lib/types";
import { makeRun } from "../../../test/factories";

const run = makeRun({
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

describe("SummaryHeader — the run's model pick", () => {
  const { gateway } = MODEL_PROVIDERS;
  function withRun(r: RunDetail) {
    render(
      <MemoryRouter>
        <ModelAccessProvider status={providerStatus([{ provider: gateway }])} onRefresh={() => {}}>
          <OperatorProvider operator={false}>
            <SummaryHeader run={r} terminal={false} onKill={() => {}} />
          </OperatorProvider>
        </ModelAccessProvider>
      </MemoryRouter>,
    );
  }

  it("names the model the person picked, and shows none for a run that took the default", () => {
    withRun({ ...run, model_provider_id: gateway.id, model: "small-x" });
    expect(screen.getByText(PROVIDER_MODELS.RUN_MODEL("small-x"))).toBeInTheDocument();
    cleanup();
    withRun({ ...run, model_provider_id: gateway.id });
    expect(screen.queryByText(/^Model · /)).toBeNull();
  });
});
