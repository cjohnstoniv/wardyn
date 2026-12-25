/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from "react-router-dom";
import { runs } from "../../../../lib/api/runs";
import { UnsavedGuardProvider } from "../../../../lib/use-unsaved-guard";
import { UNSAVED } from "../../../../lib/unsaved-copy";
import { unsavedStaysAt } from "../../../../lib/unsaved-registry";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import type { PreflightResult } from "../../../../lib/types/preflight";
import { NR_LAUNCH } from "../../../wardyn/copy/new-run/launch";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { OperatorProvider } from "../../../wardyn/operator-context";
import type { RunIntent } from "../draft/run-intent";
import { NEW_RUN_SCREENS, NewRunRoute, type Seed, type SeedLoaders } from "../new-run-route";
import { LaunchedScreen } from "./launched-screen";
import { ReviewWithLaunch } from "./review-with-launch";

const RUN_ID = "b2222222-2222-4222-8222-222222222222";
const OTHER_ID = "c3333333-3333-4333-8333-333333333333";
const INTENT: RunIntent = { shape: "environment", experience: "interactive", no_repositories_or_drives: true, ends_after_sec: 3600 };
const loaders: SeedLoaders = {
  template: async (): Promise<Seed> => ({ origin: { kind: "scratch" }, intent: INTENT }),
  again: async (): Promise<Seed> => ({ origin: { kind: "again", runId: RUN_ID, title: "before" }, intent: INTENT }),
};
const RunStepStub = () => <p>run step</p>;
function Where() {
  const l = useLocation();
  const navigate = useNavigate();
  return (
    <>
      <p data-testid="where">{l.pathname + l.search}</p>
      <button onClick={() => void navigate(`/runs/new?again=${RUN_ID}&step=run`)}>to run step</button>
      <button onClick={() => void navigate(`/runs/new?again=${RUN_ID}&step=review`)}>to review</button>
      <button onClick={() => void navigate(`/runs/new?template=${OTHER_ID}`)}>to template</button>
    </>
  );
}

beforeEach(() => {
  vi.spyOn(runs, "preflightRunWire").mockResolvedValue(SCENARIO_PREFLIGHT.member as PreflightResult);
  vi.spyOn(runs, "previewRunPolicyWire").mockResolvedValue({ spec: {}, source: { kind: "inline" }, warnings: [], pending: [], repository_access: [] } as never);
  vi.spyOn(runs, "createRunWire").mockResolvedValue({ id: RUN_ID, state: "PENDING", title: "wired" } as never);
  vi.spyOn(runs, "getRun").mockResolvedValue({ id: RUN_ID, state: "PENDING", title: "wired" } as never);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("Review launches through the Name dialog to Launched", { timeout: 20_000 }, () => {
  it("Launch opens the dialog; a create lands on ?launched=", async () => {
    render(
      <MemoryRouter initialEntries={[`/runs/new?again=${RUN_ID}`]}>
        <OperatorProvider operator={false} principal="alice">
          <Routes>
            <Route
              path="/runs/new"
              element={<><NewRunRoute loaders={loaders} screens={{ ...NEW_RUN_SCREENS, review: ReviewWithLaunch, launched: LaunchedScreen }} /><Where /></>}
            />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    const launch = await screen.findByRole("button", { name: NR_REVIEW.LAUNCH_RUN });
    await waitFor(() => expect(launch).toBeEnabled());
    await userEvent.click(launch);
    const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
    await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "wired");
    await within(box).findByText(NR_LAUNCH.CHECKED_JUST_NOW);
    await userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) }));
    expect(await screen.findByText(NR_LAUNCH.BADGE_STARTING)).toBeInTheDocument();
    expect(screen.getByTestId("where")).toHaveTextContent(`/runs/new?launched=${RUN_ID}`);
    expect(runs.createRunWire).toHaveBeenCalledTimes(1);
  });

  describe("Cancel while the create is out (DR-0269)", () => {
    function mount(Guard: React.ComponentType<{ children: React.ReactNode }> = React.Fragment) {
      render(
        <MemoryRouter initialEntries={[`/runs/new?again=${RUN_ID}`]}>
          <Guard><OperatorProvider operator={false} principal="alice">
            <Routes>
              <Route
                path="/runs/new"
                element={<><NewRunRoute loaders={loaders} screens={{ ...NEW_RUN_SCREENS, review: ReviewWithLaunch, launched: LaunchedScreen, run: RunStepStub }} /><Where /></>}
              />
            </Routes>
          </OperatorProvider></Guard>
        </MemoryRouter>,
      );
    }
    const openDialog = async () => {
      const launch = await screen.findByRole("button", { name: NR_REVIEW.LAUNCH_RUN });
      await waitFor(() => expect(launch).toBeEnabled());
      await userEvent.click(launch);
      const box = await screen.findByRole("dialog", { name: NR_LAUNCH.TITLE });
      await within(box).findByText(NR_LAUNCH.CHECKED_JUST_NOW);
      return box;
    };
    const press = (box: HTMLElement) => userEvent.click(within(box).getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) }));

    it("a reopened dialog cannot make a second run while the first create is still out", async () => {
      let finish!: (r: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementation(() => new Promise((resolve) => { finish = resolve; }) as never);
      mount();
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "once");
      await press(box);
      expect(runs.createRunWire).toHaveBeenCalledTimes(1);
      await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      await waitFor(() => expect(screen.queryByRole("dialog", { name: NR_LAUNCH.TITLE })).toBeNull());

      box = await openDialog();
      expect(within(box).getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) })).toBeDisabled();
      await press(box);
      expect(runs.createRunWire).toHaveBeenCalledTimes(1);

      // The one run still lands where it always did.
      finish({ id: RUN_ID, state: "PENDING", title: "once" });
      expect(await screen.findByText(NR_LAUNCH.BADGE_STARTING)).toBeInTheDocument();
      expect(runs.createRunWire).toHaveBeenCalledTimes(1);
    });

    it("leaving Review for a step and coming back does not forget the create that is still out", async () => {
      let finish!: (r: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementation(() => new Promise((resolve) => { finish = resolve; }) as never);
      mount();
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "once");
      await press(box);
      await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      await waitFor(() => expect(screen.queryByRole("dialog", { name: NR_LAUNCH.TITLE })).toBeNull());

      // Another screen is another component: Review unmounts, and mounts again on the way back.
      await userEvent.click(screen.getByRole("button", { name: "to run step" }));
      await waitFor(() => expect(screen.queryByRole("button", { name: NR_REVIEW.LAUNCH_RUN })).toBeNull());
      await userEvent.click(screen.getByRole("button", { name: "to review" }));

      box = await openDialog();
      expect(within(box).getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) })).toBeDisabled();
      await press(box);
      expect(runs.createRunWire).toHaveBeenCalledTimes(1);
      finish({ id: RUN_ID, state: "PENDING", title: "once" });
      expect(await screen.findByText(NR_LAUNCH.BADGE_STARTING)).toBeInTheDocument();
      expect(runs.createRunWire).toHaveBeenCalledTimes(1);
    });

    it.each([
      ["keeps", true],
      ["clears", false],
    ])("an answer that comes after the dialog closed %s the draft (edited: %s)", async (_verb, edit) => {
      let finish!: (r: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementation(() => new Promise((resolve) => { finish = resolve; }) as never);
      mount();
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "once");
      await press(box);
      await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      if (edit) {
        box = await openDialog();
        await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), " more");
        await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      }
      finish({ id: RUN_ID, state: "PENDING", title: "once" });
      expect(await screen.findByText(NR_LAUNCH.BADGE_STARTING)).toBeInTheDocument();
      await userEvent.click(screen.getByRole("button", { name: "to review" }));
      if (edit) {
        box = await openDialog();
        expect(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL)).toHaveValue("once more");
      } else {
        // A cleared draft has no shape, so Review says so.
        expect(await screen.findByRole("button", { name: "Choose a shape for this run." })).toBeInTheDocument();
      }
    });

    it("a kept draft is asked about before View run, and the screen leads back to it", async () => {
      let finish!: (r: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementation(() => new Promise((resolve) => { finish = resolve; }) as never);
      mount(UnsavedGuardProvider);
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "once");
      await press(box);
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), " more");
      finish({ id: RUN_ID, state: "PENDING", title: "once" });
      await screen.findByText(NR_LAUNCH.BADGE_STARTING);
      // Browser Back into the draft's own seed is a move within it.
      expect(unsavedStaysAt(`/runs/new?again=${RUN_ID}&step=review`)).toBe(true);
      await userEvent.click(screen.getByRole("link", { name: NR_LAUNCH.VIEW_RUN }));
      const ask = await screen.findByRole("alertdialog", { name: UNSAVED.TITLE });
      await userEvent.click(within(ask).getByRole("button", { name: UNSAVED.STAY }));
      expect(screen.getByTestId("where")).toHaveTextContent(`/runs/new?launched=${RUN_ID}`);
      await userEvent.click(screen.getByRole("link", { name: NR_SHARED.REVIEW_RUN }));
      box = await openDialog();
      expect(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL)).toHaveValue("once more");
    });

    it("Review run opens the seed the kept draft has now, not the one the create left from", async () => {
      let finish!: (r: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementation(() => new Promise((resolve) => { finish = resolve; }) as never);
      mount();
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "once");
      await press(box);
      await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      await userEvent.click(screen.getByRole("button", { name: "to template" }));
      await screen.findByRole("button", { name: NR_REVIEW.LAUNCH_RUN });
      finish({ id: RUN_ID, state: "PENDING", title: "once" });
      await userEvent.click(await screen.findByRole("link", { name: NR_SHARED.REVIEW_RUN }));
      expect(screen.getByTestId("where")).toHaveTextContent(`/runs/new?template=${OTHER_ID}&step=review`);
      box = await openDialog();
      expect(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL)).toHaveValue("once");
    });

    it("a later deliberate launch works once the first create has answered", async () => {
      let fail!: (e: unknown) => void;
      vi.mocked(runs.createRunWire).mockImplementationOnce(() => new Promise((_ok, no) => { fail = no; }) as never);
      mount();
      let box = await openDialog();
      await userEvent.type(within(box).getByLabelText(NR_LAUNCH.TITLE_LABEL), "twice");
      await press(box);
      await userEvent.click(within(box).getByRole("button", { name: NR_LAUNCH.CANCEL }));
      await waitFor(() => expect(screen.queryByRole("dialog", { name: NR_LAUNCH.TITLE })).toBeNull());
      fail(new Error("refused"));

      box = await openDialog();
      await waitFor(() => expect(within(box).getByRole("button", { name: new RegExp(`^${NR_LAUNCH.LAUNCH}$`) })).toBeEnabled());
      await press(box);
      expect(await screen.findByText(NR_LAUNCH.BADGE_STARTING)).toBeInTheDocument();
      expect(runs.createRunWire).toHaveBeenCalledTimes(2);
    });
  });
});
