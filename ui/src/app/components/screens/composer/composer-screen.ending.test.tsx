/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composer screen end to end against fakes: nothing leaves before Start, a stale preview is shown again before
// anything starts, the chat is plain text, letters come back to names on screen only, and every way the assistant
// stops (provider error, turned off, no tools, ended) says so while the draft stays.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
import { workspaces } from "../../../lib/api/workspaces";
import { HttpError } from "../../../lib/api/core";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ComposerScreen } from "./composer-screen";
import { resetEdits } from "./editor/edit-queue";

class FakeSource {
  static all: FakeSource[] = [];
  onerror: (() => void) | null = null;
  closed = false;
  private handlers = new Map<string, ((m: { data: string }) => void)[]>();
  constructor(public url: string) {
    FakeSource.all.push(this);
  }
  addEventListener(kind: string, fn: (m: { data: string }) => void) {
    this.handlers.set(kind, [...(this.handlers.get(kind) ?? []), fn]);
  }
  close() {
    this.closed = true;
  }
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

const PREVIEW: AssistantPreview = {
  provider: "Org provider",
  model: "model-name",
  sections: [
    { label: "Your unit", text: "ceiling: github.com\nasked by Person A", untrusted: false },
    { label: "Template summary", text: "from a template", untrusted: true },
  ],
  digest: "digest-1",
  letters: { "Person A": "Alice" },
  never_sent: ["governance_membership"],
  tools: ["read"],
};
const SESSION: AssistantSessionView = { id: "5b1d2f3a-0000-4000-8000-000000000001", state: "starting", run_id: "r-77", provider: "Org provider", model: "model-name", letters: { "Person A": "Alice" } };

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const message = vi.spyOn(assistant, "postMessage");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");
const edits = vi.spyOn(assistant, "postEdits");
const checks = vi.spyOn(assistant, "postChecks");

function show(path = "/compose?kind=run") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <OperatorProvider operator={false} principal="alice">
        <ComposerScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

async function start() {
  show();
  await userEvent.click(await screen.findByRole("button", { name: T.START }));
  await screen.findByTestId("composer-starting");
}
async function ready() {
  await start();
  await push(ev("state", { state: "ready" }));
  await screen.findByTestId("composer-chat");
}

function phone(on: boolean) {
  Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: on ? 390 : 1280 });
  vi.stubGlobal("matchMedia", (q: string) => ({ matches: on && q.includes("max-width"), addEventListener() {}, removeEventListener() {} }));
}

beforeEach(() => {
  resetEdits();
  seq = 0;
  FakeSource.all = [];
  vi.spyOn(workspaces, "listWorkspaces").mockResolvedValue([]);
  phone(false);
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Org provider", model: "model-name" });
  preview.mockReset().mockResolvedValue(PREVIEW);
  create.mockReset().mockResolvedValue(SESSION);
  message.mockReset().mockResolvedValue({ seq: 1 });
  end.mockReset().mockResolvedValue(undefined);
  edits.mockReset().mockResolvedValue({ seq: 1 });
  checks.mockReset().mockResolvedValue({ valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] });
  stream.mockReset().mockImplementation((_id, _after) => new FakeSource("stub") as unknown as EventSource);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("ending", () => {
  it("calls endSession from End and again never for a session it already ended", async () => {
    await ready();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await waitFor(() => expect(end).toHaveBeenCalledTimes(1));
    expect(end).toHaveBeenCalledWith(SESSION.id);
    expect(await screen.findByText(T.ENDED)).toBeInTheDocument();
    cleanup();
    expect(end).toHaveBeenCalledTimes(1);
  });

  it("says End's failure when the poll found the session ended first, since the same chat is still on screen", async () => {
    let fail: (e: Error) => void = () => undefined;
    end.mockImplementationOnce(() => new Promise<void>((_ok, no) => (fail = no)));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000000f1" });
    await ready();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await push(ev("state", { state: "ended" }));
    await act(async () => fail(new HttpError(500, "The run could not be stopped. Try again.")));
    expect(await screen.findByRole("alert")).toHaveTextContent("The run could not be stopped. Try again.");
  });

  it("stays silent about a late End failure for a session that is no longer on screen, and asks again after a wait until it is taken", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      let fail: (e: Error) => void = () => undefined;
      end.mockImplementationOnce(() => new Promise<void>((_ok, no) => (fail = no)));
      create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000000f2" });
      await ready();
      await userEvent.click(screen.getByRole("button", { name: T.END }));
      await push(ev("state", { state: "ended" }));
      create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000000f3" });
      await userEvent.click(await screen.findByRole("button", { name: T.START_AGAIN }));
      await userEvent.click(await screen.findByRole("button", { name: T.START }));
      await screen.findByTestId("composer-starting");
      await act(async () => fail(new HttpError(500, "The run could not be stopped. Try again.")));
      expect(screen.queryByRole("alert")).toBeNull();
      // Start again let the session go while its End was out, and nobody is left to press End.
      expect(end).toHaveBeenCalledTimes(1);
      await act(async () => vi.advanceTimersByTimeAsync(2000));
      expect(end).toHaveBeenCalledTimes(2);
      expect(end).toHaveBeenLastCalledWith("5b1d2f3a-0000-4000-8000-0000000000f2");
      await act(async () => vi.advanceTimersByTimeAsync(120_000));
      expect(end).toHaveBeenCalledTimes(2);
      expect(screen.queryByRole("alert")).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("leaves a replacement chat alone when the old session's End answers late", async () => {
    let endAnswers: () => void = () => undefined;
    end.mockImplementationOnce(() => new Promise<void>((ok) => (endAnswers = () => ok())));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000000e1" });
    await ready();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await push(ev("state", { state: "ended" }));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000000e2" });
    await userEvent.click(await screen.findByRole("button", { name: T.START_AGAIN }));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    await userEvent.type(await screen.findByRole("textbox", { name: T.CHAT_PLACEHOLDER }), "still here");
    await act(async () => endAnswers());
    expect(FakeSource.all[FakeSource.all.length - 1].closed).toBe(false);
    expect(screen.queryByText(T.ENDED)).toBeNull();
    expect(screen.getByRole("textbox", { name: T.CHAT_PLACEHOLDER })).toBeEnabled();
    expect(screen.getByRole("textbox", { name: T.CHAT_PLACEHOLDER })).toHaveValue("still here");
  });

  it("ends a live session when the person leaves the screen", async () => {
    await ready();
    cleanup();
    expect(end).toHaveBeenCalledWith(SESSION.id);
    expect(FakeSource.all[0].closed).toBe(true);
  });

  it("asks again after a wait, until it is taken, when the End sent on leaving fails", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a7" });
      await ready();
      const down = new HttpError(500, "The run could not be stopped. Try again.");
      end.mockRejectedValueOnce(down).mockRejectedValueOnce(down);
      cleanup();
      await act(async () => vi.advanceTimersByTimeAsync(0));
      expect(end).toHaveBeenCalledTimes(1);
      await act(async () => vi.advanceTimersByTimeAsync(2000));
      expect(end).toHaveBeenCalledTimes(2);
      await act(async () => vi.advanceTimersByTimeAsync(4000));
      expect(end).toHaveBeenCalledTimes(3);
      await act(async () => vi.advanceTimersByTimeAsync(600_000));
      expect(end).toHaveBeenCalledTimes(3);
      expect(new Set(end.mock.calls.map(([id]) => id))).toEqual(new Set(["5b1d2f3a-0000-4000-8000-0000000001a7"]));
    } finally {
      vi.useRealTimers();
    }
  });

  it("says what the server said when the stop failed, keeps End, and a second End that works closes the chat", async () => {
    await ready();
    end.mockRejectedValueOnce(new HttpError(500, "The run could not be stopped. Try again."));
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The run could not be stopped. Try again.");
    expect(screen.queryByText(T.ENDED)).toBeNull();
    expect(screen.getByRole("textbox", { name: T.CHAT_PLACEHOLDER })).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    expect(await screen.findByText(T.ENDED)).toBeInTheDocument();
    expect(end).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("ends a session that was made after the person left, and opens no stream for it", async () => {
    let made!: (s: AssistantSessionView) => void;
    create.mockReturnValueOnce(new Promise<AssistantSessionView>((r) => (made = r)));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    cleanup();
    await act(async () => made(SESSION));
    expect(end).toHaveBeenCalledWith(SESSION.id);
    expect(stream).not.toHaveBeenCalled();
    expect(FakeSource.all).toHaveLength(0);
  });

  it("shows nothing from a preview that arrives after the person left", async () => {
    let shown!: (p: AssistantPreview) => void;
    preview.mockReturnValueOnce(new Promise<AssistantPreview>((r) => (shown = r)));
    const { unmount } = show();
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(1));
    unmount();
    const errors = vi.spyOn(console, "error").mockImplementation(() => undefined);
    await act(async () => shown(PREVIEW));
    expect(screen.queryByTestId("composer-preview")).toBeNull();
    expect(errors).not.toHaveBeenCalled();
    errors.mockRestore();
  });

  it("makes no end call on leaving before Start", async () => {
    show();
    await screen.findByTestId("composer-preview");
    cleanup();
    expect(end).not.toHaveBeenCalled();
  });
});
