/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The phone's draft bar counts the draft the sheet shows, through the screen that picks how it counts: a part the person
// discarded on an editable draft (a run's or a template's) is not counted once the sheet is closed.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantSessionView } from "../../../lib/api/assistant";
import { workspaces } from "../../../lib/api/workspaces";
import { composerHref } from "../../../lib/composer-url";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ComposerScreen } from "./composer-screen";
import { resetEdits } from "./editor/edit-queue";

class FakeSource {
  static all: FakeSource[] = [];
  onerror: (() => void) | null = null;
  private handlers = new Map<string, ((m: { data: string }) => void)[]>();
  constructor(public url: string) {
    FakeSource.all.push(this);
  }
  addEventListener(kind: string, fn: (m: { data: string }) => void) {
    this.handlers.set(kind, [...(this.handlers.get(kind) ?? []), fn]);
  }
  close() {}
  emit(ev: AssistantEvent) {
    for (const fn of this.handlers.get(ev.kind) ?? []) fn({ data: JSON.stringify(ev) });
  }
}

let seq = 0;
const ev = (kind: string, payload: Record<string, unknown> = {}): AssistantEvent => ({ seq: ++seq, kind, payload, created_at: new Date(0).toISOString() });
const push = (...events: AssistantEvent[]) =>
  act(() => {
    for (const e of events) FakeSource.all[FakeSource.all.length - 1].emit(e);
  });

let next = 0;
const session = (): AssistantSessionView => ({ id: `5b1d2f3a-0000-4000-8000-0000000001${String(++next).padStart(2, "0")}`, state: "starting", run_id: "r-77", provider: "Org provider", model: "model-name", letters: {} });

beforeEach(() => {
  resetEdits();
  seq = 0;
  FakeSource.all = [];
  vi.stubGlobal("EventSource", FakeSource);
  vi.spyOn(workspaces, "listWorkspaces").mockResolvedValue([]);
  Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: 390 });
  vi.stubGlobal("matchMedia", (q: string) => ({ matches: q.includes("max-width"), addEventListener() {}, removeEventListener() {} }));
  vi.spyOn(assistant, "getMyAssistant").mockResolvedValue({ state: "ready", provider_name: "Org provider", model: "model-name" });
  vi.spyOn(assistant, "postPreview").mockResolvedValue({ provider: "Org provider", model: "model-name", sections: [], digest: "digest-1", letters: {}, never_sent: [], tools: ["read"] });
  vi.spyOn(assistant, "createSession").mockResolvedValue(session());
  vi.spyOn(assistant, "endSession").mockResolvedValue(undefined);
  vi.spyOn(assistant, "postEdits").mockResolvedValue({ seq: 1 });
  vi.spyOn(assistant, "postChecks").mockResolvedValue({ valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] });
  vi.spyOn(assistant, "streamEvents").mockImplementation(() => new FakeSource("stub") as unknown as EventSource);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("the phone's draft bar", () => {
  it.each([
    ["run", composerHref({ kind: "run" })],
    ["template", composerHref({ kind: "template" })],
  ])("does not count a %s draft's part the person discarded", async (_kind, path) => {
    render(
      <MemoryRouter initialEntries={[path]}>
        <OperatorProvider operator={false} principal="alice">
          <ComposerScreen />
        </OperatorProvider>
      </MemoryRouter>,
    );
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    await push(ev("proposal", { parts: [{ section: "allowed_domains", value: ["github.com", "api.github.com"] }], dropped: [] }));
    expect(await screen.findByTestId("composer-draft-bar")).toHaveTextContent(T.DRAFT_BAR(2, 0));
    await userEvent.click(screen.getByRole("button", { name: T.SHOW_DRAFT }));
    const sheet = screen.getByTestId("composer-draft-sheet");
    await userEvent.click(within(sheet).getByRole("button", { name: T.PART_DISCARD }));
    await userEvent.click(within(sheet).getByRole("button", { name: T.HIDE_DRAFT }));
    expect(screen.getByTestId("composer-draft-bar")).toHaveTextContent(T.DRAFT_BAR(0, 0));
  });
});
