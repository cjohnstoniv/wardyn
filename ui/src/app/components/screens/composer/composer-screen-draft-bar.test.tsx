/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The phone's draft bar counts the draft the sheet shows, through the screen that picks how it counts: a part the person
// discarded on an editable draft (a run's or a template's) is not counted once the sheet is closed.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantSessionView } from "../../../lib/api/assistant";
import { workspaces } from "../../../lib/api/workspaces";
import { composerHref } from "../../../lib/composer-url";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ComposerScreen } from "./composer-screen";
import { resetEdits } from "./editor/edit-queue";
import { NR_SAVE } from "../../wardyn/copy/new-run/save";
import { templatesApi } from "../templates/templates-api";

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

describe("the phone's draft sheet hidden while a template save is under way", () => {
  it("shows the save still under way when shown again, and the next save updates the template the first one made", async () => {
    vi.spyOn(templatesApi, "list").mockResolvedValue({ templates: [], publish: {} } as never);
    let answer: (r: Response) => void = () => undefined;
    const fetchMock = vi
      .fn()
      .mockImplementationOnce(() => new Promise<Response>((resolve) => (answer = resolve)))
      .mockImplementationOnce(async () => new Response(JSON.stringify({ id: "t9", revision: 2 }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    render(
      <MemoryRouter initialEntries={[composerHref({ kind: "template" })]}>
        <OperatorProvider operator={false} principal="alice">
          <ComposerScreen />
        </OperatorProvider>
      </MemoryRouter>,
    );
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    await push(ev("proposal", { parts: [{ section: "name", value: "Frontend 2" }, { section: "description", value: "For the web team" }], dropped: [] }));
    const sheet = async () => {
      await userEvent.click(screen.getByRole("button", { name: T.SHOW_DRAFT }));
      return screen.getByTestId("composer-draft-sheet");
    };
    const accept = (s: HTMLElement, section: string) =>
      userEvent.click(within(s.querySelector(`[data-section=${section}]`) as HTMLElement).getByRole("button", { name: T.PART_ACCEPT }));
    const saveIn = (s: HTMLElement) => within(s).getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE });

    let open = await sheet();
    await accept(open, "name");
    await waitFor(() => expect(saveIn(open)).toBeEnabled());
    await userEvent.click(saveIn(open));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    await userEvent.click(within(open).getByRole("button", { name: T.HIDE_DRAFT }));

    // Shown again before the POST is answered: the save under way holds Save, so no second template is posted.
    open = await sheet();
    await waitFor(() => expect(saveIn(open)).toBeDisabled());
    answer(new Response(JSON.stringify({ id: "t9", revision: 1 }), { status: 201 }));
    await accept(open, "description");
    await waitFor(() => expect(saveIn(open)).toBeEnabled());
    await userEvent.click(saveIn(open));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toMatch(/\/templates\/t9$/);
    expect(init.method).toBe("PUT");
    expect(JSON.parse(init.body as string)).toMatchObject({ expected_revision: 1 });
  });
});
