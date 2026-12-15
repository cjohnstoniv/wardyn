/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The canvas's contract with the layout API, pinned where it is cheap to pin:
// a saved arrangement beats the situational default, "never saved" is a 200
// and not a failure, a save sends the wire shape the server validates, a
// deployment that cannot persist degrades to this session instead of erroring,
// and the terminal survives every route by which a layout could lose it.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

const getLayout = vi.fn();
const putLayout = vi.fn();
vi.mock("../../../lib/api/run-layout", () => ({
  runLayout: {
    getLayout: (...a: unknown[]) => getLayout(...a),
    putLayout: (...a: unknown[]) => putLayout(...a),
  },
}));
// The two polling evidence widgets fetch on mount; this suite is about the
// canvas, not them (widgets.test.tsx owns those).
vi.mock("../../../lib/api/runs", () => ({
  runs: {
    getPolicy: () => new Promise(() => {}),
    getFiles: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getResources: vi.fn().mockRejectedValue(new Error("no runner in this test")),
    getModelUsage: vi.fn().mockResolvedValue({ totals: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0, reasoning_tokens: 0, calls: 0, uncounted_calls: 0, partial_calls: 0 }, by_model: [], opaque_tunnels: 0 }),
  },
}));

// The ssh tile's card fetches these on mount (the admin-non-owner case below
// is the only test here that reaches it).
vi.mock("../../../lib/api/health", () => ({
  health: { health: vi.fn().mockResolvedValue({ ssh: { enabled: true, advertise_addr: "ssh.example:2222" } }) },
}));
vi.mock("../../../lib/api/ssh-keys", () => ({
  sshKeys: { listKeys: vi.fn().mockResolvedValue([{ id: "k1", name: "laptop", fingerprint: "SHA256:x" }]) },
}));
// The save outcome is SPOKEN, not rendered: two of the three arms only ever
// reach a toast, and nothing mounts a <Toaster/> here. Spy on the three calls
// so "which sentence did the operator get" is assertable at all.
const toasted = vi.hoisted(() => ({
  success: vi.fn(),
  message: vi.fn(),
  error: vi.fn(),
}));
// jsdom lays nothing out, so what a tile's content measures is the test's to say (#3038).
const measured = vi.hoisted(() => ({ px: {} as Record<string, number> }));
vi.mock("./fit-layout", async (orig) => ({
  ...(await orig<typeof import("./fit-layout")>()),
  measureTile: (tile: HTMLElement) => measured.px[tile.dataset.widget ?? ""] ?? 0,
}));

vi.mock("sonner", () => ({
  toast: {
    success: (...a: unknown[]) => toasted.success(...a),
    message: (...a: unknown[]) => toasted.message(...a),
    error: (...a: unknown[]) => toasted.error(...a),
  },
}));

// Focus mode is the shell's state; a test outside <AppShell> drives it directly, then re-renders the canvas.
const focusState = vi.hoisted(() => ({ on: false }));
vi.mock("../app-shell", () => ({ useFocusMode: () => ({ focus: focusState.on, setFocus: () => {} }) }));
const listApprovalsMock = vi.hoisted(() => vi.fn());
vi.mock("../../../lib/api/approvals", () => ({
  approvals: { listApprovals: (...a: unknown[]) => listApprovalsMock(...a), approve: vi.fn(), deny: vi.fn() },
}));

import { HttpError } from "../../../lib/api/core";
import { RUN_COCKPIT } from "../../wardyn/copy";
import { RunCanvas } from "./canvas";
import { GRID_COLS, GRID_ROWS, presetLayout, type WidgetContext } from "./widget-registry";

const RUN = {
  id: "run-1",
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
  created_by: "me",
  agent: "claude-code",
  repo: "acme/widgets",
  task: "audit the egress proxy",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://wardyn.local/agent-run/run-1",
  runner_target: "docker",
  interactive: false,
};

function ctx(overrides: Partial<WidgetContext> = {}): WidgetContext {
  return {
    run: RUN as unknown as WidgetContext["run"],
    finished: false,
    // A non-owner, non-admin viewer keeps the ssh widget unavailable, so this
    // suite never has to stand up the health / ssh-key fetches.
    principal: null,
    operator: false,
    view: "user",
    grants: [],
    egress: [],
    heldCount: 0,
    audit: [],
    onGoAudit: () => {},
    onGoPolicy: () => {},
    terminalPane: <div>the session</div>,
    ...overrides,
  };
}

/** The y of a grid item's CSS transform, for "is this tile above that one". */
function tileY(el: Element | null | undefined): number {
  const item = el?.closest(".react-grid-item") as HTMLElement | null;
  const m = /translate\((-?[\d.]+)px,\s*(-?[\d.]+)px\)/.exec(item?.style.transform ?? "");
  return m ? Number(m[2]) : Number.NaN;
}

const widgetHeading = (name: string) => screen.queryByRole("heading", { name });

beforeEach(() => {
  measured.px = {};
  getLayout.mockReset();
  putLayout.mockReset();
  getLayout.mockResolvedValue({ preset: "live", layout: [] });
  putLayout.mockResolvedValue({ preset: "live", layout: [] });
});

describe("RunCanvas — loading a layout", () => {
  it("renders the saved arrangement, in its saved positions", async () => {
    getLayout.mockResolvedValue({
      preset: "live",
      layout: [
        { widget: "terminal", x: 0, y: 6, w: 12, h: 6 },
        { widget: "identity", x: 0, y: 0, w: 12, h: 6 },
      ],
      updated_at: new Date().toISOString(),
    });

    render(<RunCanvas ctx={ctx()} />);

    // The saved layout WINS: the situational default places Egress, this one
    // does not.
    await waitFor(() => expect(widgetHeading("Egress")).not.toBeInTheDocument());
    expect(widgetHeading("Identity")).toBeInTheDocument();

    // ...and it wins on POSITION too, not just membership: the default puts the
    // terminal at the top, this layout puts Identity above it.
    await waitFor(() =>
      expect(tileY(screen.getByTestId("run-terminal-pane"))).toBeGreaterThan(
        tileY(widgetHeading("Identity")),
      ),
    );
  });

  // #2909 (stopgap): the grid is floored at 480px, so on a phone the pane scrolls sideways instead of slicing the right column.
  it("scrolls the grid pane sideways rather than hiding the overflow", async () => {
    render(<RunCanvas ctx={ctx()} />);
    const tile = await screen.findByTestId("run-terminal-pane");
    const pane = screen.getByTestId("run-canvas-scroll");
    expect(pane).toContainElement(tile);
    expect(pane).toHaveClass("overflow-x-auto");
    expect(pane).not.toHaveClass("overflow-x-hidden");
  });

  it("falls through to the preset default when nothing is saved", async () => {
    render(<RunCanvas ctx={ctx()} />);

    expect(await screen.findByRole("heading", { name: "Egress" })).toBeInTheDocument();
    expect(widgetHeading("Sandbox")).toBeInTheDocument();
    expect(getLayout).toHaveBeenCalledWith("live");
    // The hero is at the top of the canvas — the phase-1 promise the e2e
    // asserts geometrically.
    expect(tileY(screen.getByTestId("run-terminal-pane"))).toBeLessThan(
      tileY(widgetHeading("Egress")) + 1,
    );
  });

  it("uses the finished preset for a stopped run — the situation picks it", async () => {
    render(<RunCanvas ctx={ctx({ finished: true, evidence: { files: 3, sandbox: null } })} />);

    await waitFor(() => expect(getLayout).toHaveBeenCalledWith("finished"));
    // A stopped run has no sandbox to meter, so that preset leaves it out.
    await waitFor(() => expect(widgetHeading("Sandbox")).not.toBeInTheDocument());
    expect(widgetHeading("Files changed")).toBeInTheDocument();
  });

  // #3038: a finished run whose sandbox is gone has no files to list, and the strip's Files tile already says so.
  it("gives a finished run with no files no Files box, and a live run keeps it", async () => {
    const done = render(<RunCanvas ctx={ctx({ finished: true, evidence: { files: null, sandbox: null } })} />);
    await screen.findByRole("heading", { name: "Egress" });
    expect(widgetHeading("Files changed")).not.toBeInTheDocument();
    done.unmount();
    render(<RunCanvas ctx={ctx({ evidence: { files: null, sandbox: null } })} />);
    await screen.findByRole("heading", { name: "Egress" });
    expect(widgetHeading("Files changed")).toBeInTheDocument();
  });

  // #3038: the finished default sizes each tile to what it holds, so Identity is whole rather than four rows.
  it("sizes a finished run's Identity tile to its content", async () => {
    measured.px = { identity: 700 };
    const tile = (name: string) => widgetHeading(name)!.closest(".react-grid-item") as HTMLElement;
    render(<RunCanvas ctx={ctx({ finished: true, evidence: { files: 3, sandbox: null } })} />);
    await screen.findByRole("heading", { name: "Identity" });
    await waitFor(() => expect(parseFloat(tile("Identity").style.height)).toBeGreaterThanOrEqual(700));
  });

  it("shows an arrangement the person made exactly as stored, however tall its content", async () => {
    measured.px = { identity: 700 };
    getLayout.mockResolvedValue({
      preset: "finished",
      layout: [
        { widget: "terminal", x: 0, y: 0, w: 12, h: 6 },
        { widget: "identity", x: 0, y: 6, w: 12, h: 3 },
      ],
    });
    render(<RunCanvas ctx={ctx({ finished: true })} />);
    const item = (await screen.findByRole("heading", { name: "Identity" })).closest(".react-grid-item") as HTMLElement;
    // Three stored rows are 116px at the unmeasured row height; the 700px it would measure changes nothing.
    await waitFor(() => expect(item.style.height).toBe("116px"));
    expect(measured.px.identity).toBe(700);
  });

  it("still renders a cockpit when the layout GET fails outright", async () => {
    getLayout.mockRejectedValue(new HttpError(500, "boom"));
    render(<RunCanvas ctx={ctx()} />);
    expect(await screen.findByRole("heading", { name: "Egress" })).toBeInTheDocument();
    expect(screen.getByTestId("run-terminal-pane")).toBeInTheDocument();
  });
});

describe("RunCanvas — layout presets", () => {
  it("offers the presets as a labelled group whose buttons say which one is pressed", async () => {
    const user = userEvent.setup();
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    const group = screen.getByRole("group", { name: RUN_COCKPIT.layoutPresets });
    const live = within(group).getByRole("button", { name: RUN_COCKPIT.layoutPreset("Live") });
    const finished = within(group).getByRole("button", { name: RUN_COCKPIT.layoutPreset("Finished") });
    expect(live).toHaveAttribute("aria-pressed", "true");
    expect(finished).toHaveAttribute("aria-pressed", "false");
    await user.click(finished);
    expect(finished).toHaveAttribute("aria-pressed", "true");
    expect(live).toHaveAttribute("aria-pressed", "false");
  });
});

describe("RunCanvas — saving", () => {
  it("PUTs the preset and the placed widgets in wire shape", async () => {
    const user = userEvent.setup();
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    await user.click(screen.getByRole("button", { name: "Remove Egress" }));

    // Saving is automatic (debounced): there is no save button to press.
    expect(screen.queryByRole("button", { name: /save as my default/i })).toBeNull();
    await waitFor(() => expect(putLayout).toHaveBeenCalledTimes(1), { timeout: 3000 });
    const [preset, layout] = putLayout.mock.calls[0] as [string, Record<string, number>[]];
    expect(preset).toBe("live");
    expect(layout).toContainEqual({ widget: "terminal", x: 0, y: 0, w: 8, h: 12 });
    expect(layout.some((w) => (w.widget as unknown) === "egress")).toBe(false);
    expect(layout.every((w) => Object.keys(w).sort().join() === "h,w,widget,x,y")).toBe(true);
  });

  it("degrades to this session on a 501, with no error and no retry storm", async () => {
    const user = userEvent.setup();
    putLayout.mockRejectedValue(new HttpError(501, "layout persistence is not implemented"));
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.resetLayout }));

    // Said once, in place — never a toast per drag.
    expect(await screen.findByText(RUN_COCKPIT.layoutNotPersisted)).toBeInTheDocument();

    // The canvas keeps working, and a further edit does NOT try the doomed
    // write again.
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.resetLayout }));
    expect(putLayout).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("run-terminal-pane")).toBeInTheDocument();
  });
});

// When a run finishes DURING canvas editing, `situational` flips — the
// effect must stay guarded rather than setPreset(situational) on every flip,
// or `dirty=false` + commit() would replace the in-progress arrangement on
// screen (the server keeps the edit; only the screen would jump).
describe("RunCanvas — a situational flip mid-edit does not clobber the in-progress arrangement", () => {
  // ticket: F1-F5
  it("freezes the preset while editing, and re-syncs the moment editing ends", async () => {
    const user = userEvent.setup();
    const { rerender } = render(<RunCanvas ctx={ctx({ finished: false })} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));

    // The run finishes mid-edit — situational flips to "finished".
    rerender(<RunCanvas ctx={ctx({ finished: true })} />);
    // R-2: `Egress` is in BOTH presets, so its mere presence proves nothing —
    // the preset itself must not have followed. useRunLayout's own fetch
    // effect is keyed on `preset` and calls `getLayout` SYNCHRONOUSLY within
    // the same effect flush the instant preset changes, so this is
    // timing-safe (unlike asserting on the fetch's still-async RESULT).
    expect(getLayout).not.toHaveBeenCalledWith("finished");
    expect(screen.getByRole("heading", { name: "Egress" })).toBeInTheDocument();

    // Exiting edit still re-syncs to the run's actual situation.
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.doneEditing }));
    await waitFor(() => expect(getLayout).toHaveBeenCalledWith("finished"));
    await waitFor(() =>
      expect(screen.queryByRole("heading", { name: "Sandbox" })).not.toBeInTheDocument(),
    );
  });
});

// A gliding tile moves its controls out from under a press that already
// landed, and the release then misses: the click never fires.
describe("RunCanvas — tiles glide only while being arranged", () => {
  it("holds every tile still outside editing, and gives the glide back while editing", async () => {
    const user = userEvent.setup();
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });
    const tiles = () => [...document.querySelectorAll<HTMLElement>(".react-grid-item")];
    expect(tiles().length).toBeGreaterThan(1);
    for (const tile of tiles()) expect(tile.style.transition).toBe("none");

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    for (const tile of tiles()) expect(tile.style.transition).toBe("");
  });
});

describe("RunCanvas — the catalog", () => {
  it("takes a widget off the canvas and puts it back", async () => {
    const user = userEvent.setup();
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.addWidget }));
    const catalog = await screen.findByRole("dialog");

    await user.click(within(catalog).getByRole("button", { name: "Sandbox" }));
    await waitFor(() => expect(widgetHeading("Sandbox")).not.toBeInTheDocument());

    await user.click(within(catalog).getByRole("button", { name: "Sandbox" }));
    await waitFor(() => expect(widgetHeading("Sandbox")).toBeInTheDocument());
  });
});

describe("RunCanvas — the terminal cannot be arranged away", () => {
  it("refuses to remove it from the catalog, and offers no tile remove", async () => {
    const user = userEvent.setup();
    render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    // Every other tile carries one; the terminal's does not.
    expect(screen.getByRole("button", { name: "Remove Egress" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Remove Terminal" })).not.toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.addWidget }));
    const catalog = await screen.findByRole("dialog");
    expect(within(catalog).getByRole("button", { name: "Terminal" })).toBeDisabled();
  });

  it("names the terminal tile's edit handle with the word its pane uses (#2928)", async () => {
    const user = userEvent.setup();
    const handle = () => screen.getByTestId("run-terminal-pane").querySelector("[data-drag-handle]");
    const { unmount } = render(<RunCanvas ctx={ctx()} />);
    await screen.findByRole("heading", { name: "Egress" });
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    expect(handle()).toHaveTextContent("Output");
    unmount();
    render(<RunCanvas ctx={ctx({ run: { ...RUN, interactive: true } as unknown as WidgetContext["run"] })} />);
    await screen.findByRole("heading", { name: "Egress" });
    await user.click(screen.getByRole("button", { name: RUN_COCKPIT.editLayout }));
    expect(handle()).toHaveTextContent("Terminal");
  });

  it("puts it back when a saved layout arrives without it", async () => {
    getLayout.mockResolvedValue({
      preset: "live",
      layout: [{ widget: "identity", x: 0, y: 0, w: 12, h: 6 }],
      updated_at: new Date().toISOString(),
    });
    render(<RunCanvas ctx={ctx()} />);

    await waitFor(() => expect(widgetHeading("Egress")).not.toBeInTheDocument());
    expect(screen.getByTestId("run-terminal-pane")).toBeInTheDocument();
  });
});

// M3 — terminal-first. Every one of these already HELD when they were
// written; they exist because nothing pinned them, so a preset edit could have
// quietly demoted the session to a tile among tiles and no test would have
// noticed. "Dominant" is the load-bearing word: at the top is not enough.
describe("the live preset is terminal-first", () => {
  const area = (w: { w: number; h: number }) => w.w * w.h;

  it("gives the terminal the whole viewport height and most of its width", () => {
    const term = presetLayout("live").find((w) => w.widget === "terminal")!;
    expect(term).toMatchObject({ x: 0, y: 0 });
    // GRID_ROWS is one viewport (canvas.tsx derives rowHeight from it), so a
    // full-height hero is a hero that never needs scrolling to.
    expect(term.h).toBe(GRID_ROWS);
    expect(term.w).toBeGreaterThan(GRID_COLS / 2);
  });

  it("makes it the biggest tile on the canvas, not merely the first", () => {
    const live = presetLayout("live");
    const term = live.find((w) => w.widget === "terminal")!;
    for (const other of live.filter((w) => w.widget !== "terminal")) {
      expect(area(other)).toBeLessThan(area(term));
    }
  });

  it("an interactive RUNNING run lands on it — the run you drive is the run that needs the pixels", async () => {
    render(<RunCanvas ctx={ctx({ run: { ...RUN, interactive: true } as WidgetContext["run"] })} />);
    await waitFor(() => expect(getLayout).toHaveBeenCalledWith("live"));
    // Interactive vs autonomous is the Terminal WIDGET's own state, never a
    // third preset — so the arrangement is the same live one either way.
    expect(await screen.findByRole("heading", { name: "Egress" })).toBeInTheDocument();
    expect(tileY(screen.getByTestId("run-terminal-pane"))).toBeLessThan(
      tileY(widgetHeading("Egress")) + 1,
    );
  });

  it("still yields to a saved layout — terminal-first is the default, not a rule", async () => {
    getLayout.mockResolvedValue({
      preset: "live",
      layout: [
        { widget: "identity", x: 0, y: 0, w: 12, h: 6 },
        { widget: "terminal", x: 0, y: 6, w: 12, h: 6 },
      ],
      updated_at: new Date().toISOString(),
    });
    render(<RunCanvas ctx={ctx({ run: { ...RUN, interactive: true } as WidgetContext["run"] })} />);
    await waitFor(() =>
      expect(tileY(screen.getByTestId("run-terminal-pane"))).toBeGreaterThan(
        tileY(widgetHeading("Identity")),
      ),
    );
  });
});
