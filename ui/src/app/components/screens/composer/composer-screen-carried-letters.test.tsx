/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A chat that Try again carries into a new session keeps its own letters: the same letter can name another person in
// the new session.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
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
  sections: [{ label: "Your unit", text: "asked by Person A", untrusted: false }],
  digest: "digest-1",
  letters: { "Person A": "Alice" },
  never_sent: [],
  tools: ["read"],
};
const session = (id: string, letters: Record<string, string> = { "Person A": "Alice" }): AssistantSessionView => ({
  id,
  state: "starting",
  run_id: `run-${id}`,
  provider: "Org provider",
  model: "model-name",
  letters,
});

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");

function show(path = "/compose?kind=run") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <OperatorProvider operator={false} principal="alice">
        <ComposerScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  resetEdits();
  seq = 0;
  FakeSource.all = [];
  vi.stubGlobal("EventSource", FakeSource);
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Org provider", model: "model-name" });
  preview.mockReset().mockResolvedValue(PREVIEW);
  create.mockReset();
  end.mockReset().mockResolvedValue(undefined);
  stream.mockReset().mockImplementation(() => new FakeSource("stub") as unknown as EventSource);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("a chat carried into a new session", () => {
  it("keeps the carried chat's letters as typed: the new session's letters are not its", async () => {
    create.mockResolvedValueOnce(session("s-1", { "Person A": "Alice" })).mockResolvedValueOnce(session("s-2", { "Person A": "Bob" }));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("text", { text: "Person A owns the unit" }));
    expect(await screen.findByText("Alice owns the unit")).toBeInTheDocument();
    await push(ev("notice", { notice: "provider_error" }));
    await userEvent.click(await screen.findByRole("button", { name: T.TRY_AGAIN }));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await waitFor(() => expect(FakeSource.all).toHaveLength(2));
    seq = 0;
    await push(ev("state", { state: "ready" }), ev("text", { text: "Person A replied" }));
    expect(await screen.findByText("Bob replied")).toBeInTheDocument();
    // The earlier session's Person A is not the new session's: it is never shown as Bob.
    expect(screen.getByText("Person A owns the unit")).toBeInTheDocument();
    expect(screen.queryByText("Bob owns the unit")).toBeNull();
    expect(screen.queryByText("Alice owns the unit")).toBeNull();
  });
});
