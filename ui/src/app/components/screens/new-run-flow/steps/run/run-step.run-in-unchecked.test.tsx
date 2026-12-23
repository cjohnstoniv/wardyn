/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A "Run in" pick kept while the person's requests could not be read (the units do not list it, and the read that
// would have said why failed) is still the unit the run runs in, so the pool's limits line names it, not the home unit.
import * as React from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SCENARIO_POOLS, TEAM_LAPTOPS } from "../../../../../lib/new-run-fixtures/scenarios/pools";
import type { RunnerPoolList } from "../../../../../lib/types/runner-pools";
import { NR_RUN } from "../../../../wardyn/copy/new-run/run";
import { ModelAccessProvider } from "../../../../wardyn/model-access-context";
import type { RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch } from "../../new-run-route";
import { RunStep } from "./run-step";
import type { LoadRunIn } from "./use-run-in";

vi.mock("../../draft/use-intent-checks", async (orig) => ({
  ...(await orig<typeof import("../../draft/use-intent-checks")>()),
  useDraftIdentity: () => ({ principal: "alice", resolved: true, revision: 1, authGeneration: 0 }),
  useIntentChecks: () => ({ preview: { result: { warnings: [] }, error: null } }),
}));

afterEach(cleanup);

const TEAM_B = { unitId: "u-team-b", name: "Team B" };
const HOME = "Platform team";
// The person's own units list only home; their requests could not be read (null), so a pick outside the list is kept.
const runIn: LoadRunIn = async () => ({ contexts: [{ unit_id: "u-home", unit_name: HOME, home: true }], list: null, now: Date.now() });
const INTENT: RunIntent = { shape: "agent_task", experience: "interactive", run_in: TEAM_B.unitId };

function Seeded({ children }: { children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const [ready, setReady] = React.useState(false);
  React.useEffect(() => {
    dispatch({ type: "edit", apply: () => INTENT });
    dispatch({ type: "guided", patch: { runInPicked: TEAM_B } });
    setReady(true);
  }, [dispatch]);
  return ready ? children : null;
}

// A user pool with room on its runners, chosen by default, so the "biggest run" note has a figure to give.
const tally = { runs: 1, cpu_millis: 4000, memory_mib: 16384, disk_mib: 102400 };
const POOLS: RunnerPoolList = {
  ...SCENARIO_POOLS.governed,
  pools: [{ ...TEAM_LAPTOPS, capacity: { total: tally, in_use: tally, available: tally, largest_per_run: tally, runners: 1, runners_online: 1 } }],
  default: { pool_id: TEAM_LAPTOPS.id, selection: "personal_default" },
};

describe("Run step: a kept, unchecked Run in pick", () => {
  it("says the picked unit's limits are checked at launch, and shows none of the home unit's figures", async () => {
    render(
      <MemoryRouter>
        <ModelAccessProvider status={null} onRefresh={() => {}}>
          <NewRunDraftProvider owner="alice">
            <Seeded>
              <RunStep location={{ screen: "step", step: "run" }} go={vi.fn()} startFromScratch={() => {}} deps={{ load: async () => POOLS, runIn }} />
            </Seeded>
          </NewRunDraftProvider>
        </ModelAccessProvider>
      </MemoryRouter>,
    );
    expect(await screen.findByText(NR_RUN.LIMITS_AT_LAUNCH(TEAM_B.name))).toBeInTheDocument();
    expect(document.querySelector("[data-limit]")).toBeNull();
    // The home unit's cap of 5 runs: the count stands alone, with no maximum and no meter.
    expect(screen.getByText(NR_RUN.RUNNING_ONLY(2))).toBeInTheDocument();
    expect(screen.queryByText(NR_RUN.ALLOWANCE_USED(2, 5))).toBeNull();
    expect(screen.queryByRole("meter", { name: NR_RUN.ALLOWANCE_ARIA })).toBeNull();
    expect(screen.queryByText(NR_RUN.NO_PERSONAL_LIMIT)).toBeNull();
    expect(screen.queryByText(/Biggest run it can take/)).toBeNull();
    expect(screen.queryByText(NR_RUN.LIMITS_NOTE(SCENARIO_POOLS.governed.allowance?.unit_name ?? ""))).toBeNull();
  });
});
