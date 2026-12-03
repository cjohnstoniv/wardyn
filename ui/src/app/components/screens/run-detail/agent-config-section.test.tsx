/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's agent config (approved frame 4, option A): each drive that asked, with the state the sandbox reported.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import { AGENT_CONFIG, AGENT_CONFIG_REFUSED_REASON } from "../../wardyn/copy/agent-config";
import type { RunDetail } from "../../../lib/types/runs";
import type { RunAgentConfigLoad } from "../../../lib/types/run-agent-config-load";
import { HttpError } from "../../../lib/api/core";
import { agentConfigWords, AgentConfigSection } from "./agent-config-section";
import { RUN_WIDGETS, type WidgetContext } from "./widget-registry";
import { FilesChangedWidget } from "./widgets/files-changed";

const getFilesMock = vi.fn();
vi.mock("../../../lib/api/runs", async (orig) => ({
  ...(await orig<typeof import("../../../lib/api/runs")>()),
  runs: { getFiles: (...a: unknown[]) => getFilesMock(...a) },
}));
afterEach(() => {
  cleanup();
  getFilesMock.mockReset();
});

const e = (over: Partial<RunAgentConfigLoad>): RunAgentConfigLoad => ({ path: "/home/agent/drive", state: "pending", installed: 0, kept: 0, skipped: 0, failed: 0, ...over });

describe("what each reported state says (every state of one drive, option A)", () => {
  it.each<[RunAgentConfigLoad, string, string]>([
    [e({}), "Waiting", AGENT_CONFIG.RUN_WAITING],
    [e({ state: "loaded", installed: 4, skipped: 1 }), "Loaded", "Agent config: 4 installed, 1 already there."],
    [e({ state: "loaded", installed: 3, kept: 1, skipped: 1 }), "Loaded", "Agent config: 3 installed, 2 already there."],
    [e({ state: "loaded", installed: 2 }), "Loaded", "Agent config: 2 installed."],
    [e({ state: "partial", installed: 2, failed: 1 }), "Partial", "Agent config: 2 installed, 1 could not be installed. What was installed stays."],
    [e({ state: "refused", reason: "link" }), "Not loaded", "Nothing from this drive was installed: it holds a link or special file."],
    [e({ state: "refused" }), "Not loaded", "Nothing from this drive was installed."],
    [e({ state: "none" }), "None", "This drive holds no agent config."],
    [e({ state: "not_reported", reason: "missing" }), "Not reported", "Wardyn got no outcome, so it may or may not have loaded. Older images do not report."],
  ])("%j", (entry, chip, line) => {
    expect(agentConfigWords(entry)).toMatchObject({ chip, line });
  });

  it("shows a state it does not know as neutral and unknown, never as waiting", () => {
    const words = agentConfigWords(e({ state: "queued" as RunAgentConfigLoad["state"] }));
    expect(words).toMatchObject({ chip: "Unknown state", tone: "neutral", line: AGENT_CONFIG.RUN_UNKNOWN });
    expect(words.chip).not.toBe(AGENT_CONFIG.RUN_WAITING_CHIP);
    expect(words.line).not.toBe(AGENT_CONFIG.RUN_WAITING);
  });

  it("has a plain reason for every refusal the installer gives", () => {
    expect(Object.keys(AGENT_CONFIG_REFUSED_REASON).sort()).toEqual(["changed", "deadline", "limit", "link", "path", "stage", "unreadable"]);
  });
});

describe("AgentConfigSection", () => {
  it("lists each drive by name and path, in the report's order, with the note that the counts are the sandbox's own", () => {
    render(<AgentConfigSection load={[e({ state: "loaded", installed: 4, skipped: 1 }), e({ path: "/home/agent/drives/old-notes", state: "refused", reason: "link" })]} />);
    const rows = screen.getAllByTestId("run-agent-config-drive");
    expect(rows.map((r) => r.getAttribute("data-state"))).toEqual(["loaded", "refused"]);
    expect(within(rows[0]).getByText("drive")).toBeInTheDocument();
    expect(within(rows[0]).getByText("/home/agent/drive")).toBeInTheDocument();
    expect(within(rows[1]).getByText("old-notes")).toBeInTheDocument();
    expect(within(rows[1]).getByText("Not loaded")).toBeInTheDocument();
    expect(screen.getByText(AGENT_CONFIG.RUN_COUNT(2))).toBeInTheDocument();
    expect(screen.getByText(AGENT_CONFIG.RUN_NOTE)).toBeInTheDocument();
  });

  it("renders nothing for a run that asked for none", () => {
    render(<AgentConfigSection load={undefined} />);
    render(<AgentConfigSection load={[]} />);
    expect(screen.queryByTestId("run-agent-config")).toBeNull();
  });
});

describe("in the Files tile of the cockpit", () => {
  it("shows under the files changed, and still shows for a run whose sandbox is gone", async () => {
    getFilesMock.mockRejectedValue(new HttpError(409, "no sandbox", "run_no_sandbox"));
    render(<FilesChangedWidget runId="r1" live={false} agentConfig={[e({ state: "none" })]} />);
    expect(await screen.findByText(AGENT_CONFIG.RUN_NONE)).toBeInTheDocument();
  });

  it("keeps a finished run's tile for a run that asked, and drops it when it asked for nothing and changed nothing", () => {
    const ctx = (run: Partial<RunDetail>) => ({ run, finished: true, evidence: { files: 0, sandbox: null } }) as unknown as WidgetContext;
    expect(RUN_WIDGETS.files.available?.(ctx({ agent_config_load: [e({})] }))).toBe(true);
    expect(RUN_WIDGETS.files.available?.(ctx({}))).toBe(false);
  });
});
