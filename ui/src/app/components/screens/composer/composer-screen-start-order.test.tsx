/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which session a Start may replace. It names the last session this screen made since the URL loaded, or none; a stale
// answer ends nothing and is never asked again on its own; a live session it names is taken over only by the
// person's choice.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useNavigate } from "react-router-dom";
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
// The real client, kept before the spy replaces it, for the cases that read raw answers.
const realCreate = assistant.createSession;
const create = vi.spyOn(assistant, "createSession");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");
const edits = vi.spyOn(assistant, "postEdits");

let go: (to: string) => void = () => undefined;
function Nav() {
  const navigate = useNavigate();
  go = (to) => navigate(to);
  return null;
}

const STALE = "Another of your sessions is open. End it to start this one.";
const stale = (live?: string) => Object.assign(new HttpError(409, STALE, "assistant_session_start_stale"), live ? { liveSessionId: live } : {});
const expectedOf = (call: number) => create.mock.calls[call][0].expected_previous;

function show(path = "/compose?kind=run") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <OperatorProvider operator={false} principal="alice">
        <Nav />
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

describe("the session a Start may replace", () => {
  it("(b) never ends the session started on the next page when the first page's Start answers late", async () => {
    let refuseA: (e: unknown) => void = () => undefined;
    create.mockReturnValueOnce(new Promise<AssistantSessionView>((_, no) => (refuseA = no))).mockResolvedValueOnce(session("s-b"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    act(() => go("/compose?kind=template"));
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(2));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    const box = await screen.findByRole("textbox", { name: T.CHAT_PLACEHOLDER });
    expect(expectedOf(0)).toBe("");
    expect(expectedOf(1)).toBe("");
    await act(async () => refuseA(stale("s-b")));
    expect(create).toHaveBeenCalledTimes(2);
    expect(end).not.toHaveBeenCalled();
    expect(box).toBeEnabled();
    expect(FakeSource.all.at(-1)?.closed).toBe(false);
  });

  it("(b2) after the first page's session is made and ended, the next page's Start ends up a usable session", async () => {
    let madeA: (s: AssistantSessionView) => void = () => undefined;
    create
      .mockReturnValueOnce(new Promise<AssistantSessionView>((r) => (madeA = r)))
      .mockRejectedValueOnce(stale("s-a"))
      .mockResolvedValueOnce(session("s-b"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    act(() => go("/compose?kind=template"));
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(2));
    await act(async () => madeA(session("s-a")));
    expect(end).toHaveBeenCalledWith("s-a");
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    expect(await screen.findByText(STALE)).toBeInTheDocument();
    expect(create).toHaveBeenCalledTimes(2);
    await userEvent.click(screen.getByRole("button", { name: T.TAKE_OVER }));
    await screen.findByTestId("composer-starting");
    expect(expectedOf(1)).toBe("");
    expect(expectedOf(2)).toBe("s-a");
    expect(end).not.toHaveBeenCalledWith("s-b");
  });

  it("(b3) a fresh page asks nothing again on its own, and takes over the live session only when the person chooses", async () => {
    create.mockRejectedValueOnce(stale("s-old")).mockResolvedValueOnce(session("s-new"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    expect(await screen.findByText(STALE)).toBeInTheDocument();
    expect(create).toHaveBeenCalledTimes(1);
    expect(end).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: T.TAKE_OVER }));
    await screen.findByTestId("composer-starting");
    expect(expectedOf(0)).toBe("");
    expect(expectedOf(1)).toBe("s-old");
    expect(end).not.toHaveBeenCalled();
  });

  it("names the session Try again took over from", async () => {
    create.mockResolvedValueOnce(session("s-1")).mockResolvedValueOnce(session("s-2"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    await retry();
    expect(expectedOf(0)).toBe("");
    expect(expectedOf(1)).toBe("s-1");
  });
});

describe("the real Start client against a stale answer", () => {
  // (b4) The answers come from the network as bodies, through the real createSession: one 409 names the live session,
  // one names none; the page's next request carries the expected session each case calls for.
  const answer = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  const bodies = (f: ReturnType<typeof vi.fn>) => f.mock.calls.map((c) => JSON.parse(String((c[1] as RequestInit).body)).expected_previous);

  it("takes over the named session only through the shown action", async () => {
    const f = vi.fn().mockResolvedValueOnce(answer(409, { error: STALE, reason: "assistant_session_start_stale", live_session_id: "s-live" })).mockResolvedValueOnce(answer(201, session("s-mine")));
    vi.stubGlobal("fetch", f);
    create.mockImplementation(realCreate);
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    expect(await screen.findByText(STALE)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: T.TAKE_OVER }));
    await screen.findByTestId("composer-starting");
    expect(bodies(f)).toEqual(["", "s-live"]);
    expect(end).not.toHaveBeenCalled();
  });

  it("offers no takeover when the answer names no session, and Start asks again as before", async () => {
    const f = vi.fn().mockResolvedValueOnce(answer(409, { error: "Another session started first. Try again.", reason: "assistant_session_start_stale" })).mockResolvedValueOnce(answer(201, session("s-mine")));
    vi.stubGlobal("fetch", f);
    create.mockImplementation(realCreate);
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    expect(await screen.findByText("Another session started first. Try again.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: T.TAKE_OVER })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    expect(bodies(f)).toEqual(["", ""]);
  });
});
