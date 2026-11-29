/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What Try again carries of the tools: the audit card lists only the session on screen's calls beside its run, and a
// carried call keeps the token use of its own turn.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantPreview, type AssistantSessionView, type AssistantTarget } from "../../../lib/api/assistant";
import { workspaces } from "../../../lib/api/workspaces";
import { composerHref } from "../../../lib/composer-url";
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
const session = (id: string, letters: Record<string, string> = { "Person A": "Alice" }, provider = "Org provider"): AssistantSessionView => ({
  id,
  state: "starting",
  run_id: `run-${id}`,
  provider,
  model: "model-name",
  letters,
});

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");
const edits = vi.spyOn(assistant, "postEdits");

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
  vi.spyOn(workspaces, "listWorkspaces").mockResolvedValue([]);
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Org provider", model: "model-name" });
  preview.mockReset().mockResolvedValue(PREVIEW);
  create.mockReset();
  end.mockReset().mockResolvedValue(undefined);
  edits.mockReset().mockResolvedValue({ seq: 1 });
  stream.mockReset().mockImplementation(() => new FakeSource("stub") as unknown as EventSource);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// The provider fails, the person presses Try again, then Start: the next session's stream is open.
async function retry() {
  const streams = FakeSource.all.length;
  await push(ev("notice", { notice: "provider_error" }));
  await userEvent.click(await screen.findByRole("button", { name: T.TRY_AGAIN }));
  await userEvent.click(await screen.findByRole("button", { name: T.START }));
  await waitFor(() => expect(FakeSource.all).toHaveLength(streams + 1));
  seq = 0;
}

describe("the tools a chat carried into a new session", () => {
  it("lists only this session's calls in the audit card, beside this session's run", async () => {
    create.mockResolvedValueOnce(session("s-h1", {}, "Provider one")).mockResolvedValueOnce(session("s-h2", {}, "Provider two"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_first" }), ev("tool_result", { name: "read_first", ok: true, summary: "first done" }));
    await retry();
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_second" }), ev("tool_result", { name: "read_second", ok: true, summary: "second done" }));
    const trail = await screen.findByTestId("composer-trail");
    await waitFor(() => expect(within(trail).getByText("read_second")).toBeInTheDocument());
    expect(within(trail).queryByText("read_first")).toBeNull();
    expect(within(trail).getByText("Provider two")).toBeInTheDocument();
    expect(within(trail).getByRole("link", { name: T.OPEN_RUN })).toHaveAttribute("href", "/runs/run-s-h2");
    // The earlier call stays in the carried chat.
    expect(within(screen.getByTestId("composer-chat")).getByText("read_first")).toBeInTheDocument();
  });

  it("keeps each carried call's token use on its own turn when the new session's seqs start again", async () => {
    create.mockResolvedValueOnce(session("s-u1")).mockResolvedValueOnce(session("s-u2"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_old" }), ev("turn_end", { usage: { input: 12 } }));
    await retry();
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_new" }), ev("turn_end", { usage: { input: 7 } }));
    const chat = await screen.findByTestId("composer-chat");
    await waitFor(() => expect(within(chat).getByText("read_new")).toBeInTheDocument());
    const usageOf = async (name: string) => {
      const line = within(chat).getByText(name).closest("div") as HTMLElement;
      await userEvent.click(within(line).getByRole("button"));
      return line.textContent ?? "";
    };
    expect(await usageOf("read_old")).toContain(`${T.TOKENS_USED} input 12`);
    expect(await usageOf("read_new")).toContain(`${T.TOKENS_USED} input 7`);
  });

  it("shows no token use for a turn end that names only its turn, before and after Try again", async () => {
    create.mockResolvedValueOnce(session("s-q1")).mockResolvedValueOnce(session("s-q2"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_bare" }), ev("turn_end", { turn_seq: 17 }));
    await retry();
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_counted" }), ev("turn_end", { turn_seq: 2, usage: { input_tokens: 5 } }));
    const chat = await screen.findByTestId("composer-chat");
    await waitFor(() => expect(within(chat).getByText("read_counted")).toBeInTheDocument());
    const open = async (name: string) => {
      const line = within(chat).getByText(name).closest("div") as HTMLElement;
      await userEvent.click(within(line).getByRole("button"));
      return line.textContent ?? "";
    };
    const bare = await open("read_bare");
    expect(bare).not.toContain(T.TOKENS_USED);
    expect(bare).not.toContain("turn_seq");
    expect(await open("read_counted")).toContain(`${T.TOKENS_USED} input_tokens 5`);
  });

  it("starts with no tools and no token use after Start again", async () => {
    create.mockResolvedValueOnce(session("s-e1")).mockResolvedValueOnce(session("s-e2"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("tool_call", { name: "read_gone" }), ev("turn_end", { usage: { input: 3 } }), ev("state", { state: "ended" }));
    await userEvent.click(await screen.findByRole("button", { name: T.START_AGAIN }));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await waitFor(() => expect(FakeSource.all).toHaveLength(2));
    seq = 0;
    await push(ev("state", { state: "ready" }));
    await screen.findByTestId("composer-chat");
    expect(screen.queryByText("read_gone")).toBeNull();
  });
});

describe("the audit card's linked change", () => {
  const audited = async (target: AssistantTarget) => {
    create.mockResolvedValueOnce(session("s-l"));
    show(composerHref(target));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    return screen.findByTestId("composer-trail");
  };

  it("names no linked change for a unit the person drafts with the assistant", async () => {
    const trail = await audited({ kind: "unit", id: "u-7" });
    expect(within(trail).queryByText(T.AUDIT_LINKED)).toBeNull();
    expect(within(trail).queryByText("u-7")).toBeNull();
  });

  it("names the change a review session works on", async () => {
    const trail = await audited({ kind: "change", id: "c-9" });
    expect(within(trail).getByText(T.AUDIT_LINKED)).toBeInTheDocument();
    expect(within(trail).getByText("c-9")).toBeInTheDocument();
  });
});
