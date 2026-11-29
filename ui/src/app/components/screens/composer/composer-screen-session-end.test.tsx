/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */


// The session's end, wherever it is seen: split from composer-screen.test.tsx to stay under the file-size cap.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantEventsPage, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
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
  vi.stubGlobal("EventSource", FakeSource);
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

// The long-poll in place of a stream: each poll waits until the test answers it.
function longPoll() {
  vi.stubGlobal("EventSource", undefined);
  const waiting: ((page: AssistantEventsPage) => void)[] = [];
  const poll = vi
    .spyOn(assistant, "pollEvents")
    .mockReset()
    .mockImplementation(() => new Promise<AssistantEventsPage>((ok) => waiting.push(ok)));
  const answer = async (n: number, events: AssistantEvent[], state = "ready") => {
    await waitFor(() => expect(poll).toHaveBeenCalledTimes(n));
    await act(async () => waiting[n - 1]({ events, state, letters: {} }));
  };
  return answer;
}

const PROPOSAL = () =>
  ev("proposal", {
    parts: [
      { section: "allowed_domains", value: ["github.com"] },
      { section: "image", value: "node-20-dev" },
    ],
    dropped: [],
  });
const box = () => screen.getByRole("textbox", { name: T.CHAT_PLACEHOLDER });
const accept = async () => userEvent.click(within(screen.getByTestId("composer-draft-panel")).getAllByRole("button", { name: T.PART_ACCEPT })[0]);

describe("a session's end, wherever it is seen", () => {
  it("sends nothing more once a poll page says ended, even a full one whose next page is still on its way", async () => {
    const answer = longPoll();
    let taken: () => void = () => undefined;
    edits.mockReset().mockImplementation(() => new Promise((ok) => (taken = () => ok({ seq: 1 }))));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a1" });
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await answer(1, [ev("state", { state: "ready" }), PROPOSAL()]);
    await screen.findByTestId("composer-draft-panel");
    await accept();
    await userEvent.type(box(), "now allow it");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    // The server answers at most 48 events a page: this one is full and says ended, and the last reply is behind it.
    await answer(
      2,
      Array.from({ length: 48 }, (_, i) => ev("tool_record", { name: `t${i}` })),
      "ended",
    );
    await act(async () => taken());
    expect(message).not.toHaveBeenCalled();
    const before = edits.mock.calls.length;
    await accept();
    expect(edits.mock.calls.length).toBe(before);
    expect(box()).toBeDisabled();
  });

  it("shows a message the session took between its end notice and its end, which is stored after the notice", async () => {
    const answer = longPoll();
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001c1" });
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await answer(1, [ev("state", { state: "ready" })]);
    await screen.findByTestId("composer-chat");
    await userEvent.type(box(), "one more thing");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    await waitFor(() => expect(box()).toHaveValue(""));
    // The server stored its idle notice and has not ended the session yet.
    await answer(2, [ev("notice", { notice: "idle" })]);
    expect(box()).toBeDisabled();
    expect(screen.queryByText("one more thing")).toBeNull();
    await answer(3, [ev("user_message", { text: "one more thing" })], "ended");
    expect(await screen.findByText("one more thing")).toBeInTheDocument();
  });

  it("shows the final reply a poll brings in after an edit was answered as for an ended session", async () => {
    const answer = longPoll();
    edits.mockReset().mockRejectedValue(new HttpError(409, "This session has ended.", "assistant_session_not_found"));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a2" });
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await answer(1, [ev("state", { state: "ready" }), PROPOSAL()]);
    await screen.findByTestId("composer-draft-panel");
    await accept();
    expect(await screen.findByText(T.ENDED)).toBeInTheDocument();
    await answer(2, [ev("text", { text: "the final reply" })], "ended");
    expect(await screen.findByText("the final reply")).toBeInTheDocument();
    expect(edits).toHaveBeenCalledTimes(1);
  });

  it("ends the chat when a message is answered as for an erased session, and takes nothing more", async () => {
    await ready();
    message.mockRejectedValueOnce(new HttpError(404, "Session not found.", "assistant_session_not_found"));
    await userEvent.type(box(), "more");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    expect(await screen.findByText(T.ENDED)).toBeInTheDocument();
    expect(box()).toBeDisabled();
    expect(screen.queryByRole("button", { name: T.END })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("ends the chat when End is answered as for an erased session, with no End left to repeat", async () => {
    await ready();
    end.mockRejectedValueOnce(new HttpError(404, "Session not found.", "assistant_session_not_found"));
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    expect(await screen.findByText(T.ENDED)).toBeInTheDocument();
    expect(box()).toBeDisabled();
    expect(screen.queryByRole("button", { name: T.END })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("keeps End after End failed on a session the stream found ended first, and a repeated End that is taken clears the failure", async () => {
    let fail: (e: Error) => void = () => undefined;
    end.mockImplementationOnce(() => new Promise<void>((_ok, no) => (fail = no)));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a3" });
    await ready();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await push(ev("state", { state: "ended" }));
    await act(async () => fail(new HttpError(500, "The run could not be stopped. Try again.")));
    expect(await screen.findByRole("alert")).toHaveTextContent("The run could not be stopped. Try again.");
    expect(screen.getByText(T.ENDED)).toBeInTheDocument();
    // A repeated End is how the server retries the stop.
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await waitFor(() => expect(end).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    expect(screen.queryByRole("button", { name: T.END })).toBeNull();
  });

  it("says End's failure while the assistant is still starting, and keeps End", async () => {
    await start();
    end.mockRejectedValueOnce(new HttpError(500, "The run could not be stopped. Try again."));
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The run could not be stopped. Try again.");
    expect(screen.getByTestId("composer-starting")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.END })).toBeInTheDocument();
  });

  it("asks the server to stop the run again when the person leaves after End failed on an ended session", async () => {
    let fail: (e: Error) => void = () => undefined;
    end.mockImplementationOnce(() => new Promise<void>((_ok, no) => (fail = no)));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a4" });
    await ready();
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    await push(ev("state", { state: "ended" }));
    await act(async () => fail(new HttpError(500, "The run could not be stopped. Try again.")));
    await screen.findByRole("alert");
    cleanup();
    expect(end).toHaveBeenCalledTimes(2);
  });

  // An old session's message, taken after a Try again replaced its chat.
  async function lateTake() {
    create
      .mockReset()
      .mockResolvedValueOnce({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001b1" })
      .mockResolvedValueOnce({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001b2" })
      .mockResolvedValueOnce({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001b3" });
    let taken: () => void = () => undefined;
    message.mockImplementationOnce(() => new Promise((ok) => (taken = () => ok({ seq: 1 }))));
    await ready();
    await userEvent.type(box(), "first words");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    await waitFor(() => expect(message).toHaveBeenCalledTimes(1));
    await push(ev("notice", { notice: "provider_error" }));
    await tryAgain();
    expect(box()).toHaveValue("first words");
    return () => act(async () => taken());
  }
  async function tryAgain() {
    await userEvent.click(await screen.findByRole("button", { name: T.TRY_AGAIN }));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await push(ev("state", { state: "ready" }));
    await screen.findByTestId("composer-chat");
  }

  it("never clears what the person typed in a replacement chat when an old session's message is taken late", async () => {
    const take = await lateTake();
    await userEvent.type(box(), " and more");
    await take();
    expect(box()).toHaveValue("first words and more");
    await push(ev("notice", { notice: "provider_error" }));
    await tryAgain();
    expect(box()).toHaveValue("first words and more");
  });

  it("never clears the same words typed again in the replacement chat when the old session's message is taken late", async () => {
    const take = await lateTake();
    await userEvent.clear(box());
    await userEvent.type(box(), "first words");
    await take();
    expect(box()).toHaveValue("first words");
  });

  it("clears a carried message that the old session's Send did deliver, while the box still holds just that", async () => {
    const take = await lateTake();
    await take();
    expect(box()).toHaveValue("");
  });

  it("clears a carried message once the new chat's own Send of it is taken", async () => {
    await lateTake();
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    await waitFor(() => expect(message).toHaveBeenLastCalledWith("5b1d2f3a-0000-4000-8000-0000000001b2", "first words"));
    await waitFor(() => expect(box()).toHaveValue(""));
  });

  it("says the updates stopped when the poll gives up before the first event, and Reconnect reads on from there", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      vi.stubGlobal("EventSource", undefined);
      const poll = vi.spyOn(assistant, "pollEvents").mockReset().mockRejectedValue(new Error("The server could not be reached."));
      create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a6" });
      show();
      await userEvent.click(await screen.findByRole("button", { name: T.START }));
      await screen.findByTestId("composer-starting");
      // The poll waits longer after each failure and gives up after its fifth.
      await act(async () => vi.advanceTimersByTimeAsync(30_000));
      expect(poll).toHaveBeenCalledTimes(5);
      expect(await screen.findByRole("alert")).toHaveTextContent(T.UPDATES_STOPPED("The server could not be reached."));
      expect(screen.getByTestId("composer-starting")).toBeInTheDocument();
      poll
        .mockReset()
        .mockResolvedValueOnce({ events: [ev("state", { state: "ready" })], state: "starting", letters: {} })
        .mockImplementation(() => new Promise<AssistantEventsPage>(() => undefined));
      await userEvent.click(screen.getByRole("button", { name: T.RECONNECT }));
      await screen.findByTestId("composer-chat");
      expect(poll).toHaveBeenNthCalledWith(1, "5b1d2f3a-0000-4000-8000-0000000001a6", 0);
      expect(screen.queryByRole("alert")).toBeNull();
      expect(box()).toBeEnabled();
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps the chat live when a message is refused while the session waits for its build files to be confirmed", async () => {
    await ready();
    message.mockRejectedValueOnce(new HttpError(409, "Send the files or start again before you write to the assistant.", "assistant_build_files_pending"));
    await userEvent.type(box(), "more");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Send the files or start again before you write to the assistant.");
    expect(box()).toBeEnabled();
    expect(box()).toHaveValue("more");
    expect(screen.getByRole("button", { name: T.END })).toBeInTheDocument();
    expect(screen.queryByText(T.ENDED)).toBeNull();
    expect(screen.queryByRole("button", { name: T.START_AGAIN })).toBeNull();
  });

  it("ends the chat with the assistant's own reason when an edit is refused with one", async () => {
    edits.mockReset().mockRejectedValue(new HttpError(409, "The assistant is off for your organisation.", "assistant_off"));
    create.mockResolvedValue({ ...SESSION, id: "5b1d2f3a-0000-4000-8000-0000000001a5" });
    await ready();
    await push(PROPOSAL());
    await screen.findByTestId("composer-draft-panel");
    await accept();
    expect(await screen.findByText(T.OFF)).toBeInTheDocument();
    expect(screen.queryByText(T.ENDED)).toBeNull();
    expect(box()).toBeDisabled();
  });
});
