/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A chat that Try again carries into a new session keeps its own letters, since the same letter can name another person
// in the new session, and its own check status; the session taken over keeps nothing once what it held has moved.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantEvent, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
import { workspaces } from "../../../lib/api/workspaces";
import { HttpError } from "../../../lib/api/core";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ComposerScreen } from "./composer-screen";
import { checksKept, noteChange, setChecked } from "./editor/checked-edits";
import { editsKept, editsReleased, hasLine, postEdit, resetEdits } from "./editor/edit-queue";
import { sectionLabel } from "./editor/part-card";
import { NR_SAVE } from "../../wardyn/copy/new-run/save";
import { keepStarted, startedFor, UNSAVED_TEMPLATE } from "./editor/stored-base";
import { templatesApi } from "../templates/templates-api";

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

  it("never says a carried change was checked again because the new session checked the same field", async () => {
    create.mockResolvedValueOnce(session("s-c1")).mockResolvedValueOnce(session("s-c2"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("person_edit", { changed: [{ field: "name" }] }));
    await retry();
    await push(ev("state", { state: "ready" }), ev("person_edit", { changed: [{ field: "name" }] }));
    act(() => setChecked("s-c2", ["name"]));
    const name = sectionLabel("name");
    await waitFor(() => expect(screen.getAllByTestId("composer-message-system").map((n) => n.textContent)).toEqual([T.YOU_CHANGED_PENDING(name), T.YOU_CHANGED(name)]));
  });

  it("keeps nothing for the sessions a chain of Try agains took over, while a post still out for one stays refused", async () => {
    for (const id of ["s-nt1", "s-nt2", "s-t3", "s-t4"]) create.mockResolvedValueOnce(session(id));
    let refuse: (e: unknown) => void = () => undefined;
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    act(() => noteChange("s-nt1", "name"));
    await retry();
    await push(ev("state", { state: "ready" }));
    act(() => noteChange("s-nt2", "name"));
    edits.mockImplementationOnce(() => new Promise((_, no) => (refuse = no)));
    postEdit("s-nt2", { name: "x" }, new Map([["name", '"x"']]));
    await retry();
    await push(ev("state", { state: "ready" }));
    act(() => noteChange("s-t3", "name"));
    await retry();
    await push(ev("state", { state: "ready" }));
    const box = await screen.findByRole("textbox", { name: T.CHAT_PLACEHOLDER });

    // Before leaving the screen: only the post still out for s-t2 keeps a mark, and it still reads as over.
    for (const id of ["s-nt1", "s-nt2", "s-t3"]) expect(checksKept(id)).toBe(false);
    expect(editsReleased("s-nt1")).toBe(false);
    expect(editsReleased("s-t3")).toBe(false);
    expect(editsReleased("s-nt2")).toBe(true);
    for (const id of ["s-nt1", "s-nt2", "s-t3"]) expect(hasLine(id)).toBe(false);
    // Beside s-t2's mark, only the session on screen may keep a line (its editor watches it).
    const current = hasLine("s-t4") ? 1 : 0;
    expect(editsKept()).toBe(1 + current);

    await act(async () => {
      refuse(new HttpError(409, "gone", "assistant_session_not_found"));
      await new Promise((done) => setTimeout(done, 0));
    });
    expect(editsReleased("s-nt2")).toBe(false);
    expect(editsKept()).toBe(current);
    expect(edits).toHaveBeenCalledTimes(1);
    expect(box).toBeEnabled();
    expect(end).not.toHaveBeenCalledWith("s-t4");
    expect(screen.queryByText(T.ENDED)).toBeNull();
  });
});

describe("a new template's draft carried into a new session", () => {
  it.each([
    ["once saved, opens the next session on the template its save made", "t9", { kind: "template", id: "t9" }],
    ["before any save, opens the next session on a new template", null, { kind: "template" }],
  ] as const)("%s", async (_name, saved, want) => {
    vi.spyOn(templatesApi, "list").mockResolvedValue({ templates: [], publish: {} } as never);
    create.mockResolvedValueOnce(session("s-nt1")).mockResolvedValueOnce(session("s-nt2"));
    show("/compose?kind=template");
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }));
    // What the draft's save keeps once the server answered: the id it made and its revision.
    if (saved) keepStarted("s-nt1", UNSAVED_TEMPLATE, { revision: 1, base: { scope: "person" }, id: saved });
    await retry();
    expect(preview).toHaveBeenLastCalledWith("compose", want);
    expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ target: want, expected_previous: "s-nt1" }));
    // The next session starts from the revision the save made, under the template's id.
    if (saved) expect(startedFor("s-nt2", saved)?.revision).toBe(1);
  });

  it("waits for a save still under way, then opens the next session on what it made, whose next save updates it", async () => {
    vi.spyOn(templatesApi, "list").mockResolvedValue({ templates: [], publish: {} } as never);
    vi.spyOn(assistant, "postChecks").mockResolvedValue({ valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] });
    let answer: (r: Response) => void = () => undefined;
    const fetchMock = vi
      .fn()
      .mockImplementationOnce(() => new Promise<Response>((resolve) => (answer = resolve)))
      .mockImplementationOnce(async () => new Response(JSON.stringify({ id: "t9", revision: 2 }), { status: 200 }));
    vi.stubGlobal("fetch", fetchMock);
    create.mockResolvedValueOnce(session("s-d1")).mockResolvedValueOnce(session("s-d2"));
    show("/compose?kind=template");
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await screen.findByTestId("composer-starting");
    await push(ev("state", { state: "ready" }), ev("proposal", { parts: [{ section: "name", value: "Frontend 2" }, { section: "description", value: "For the web team" }], dropped: [] }));
    const accept = async (section: string) =>
      userEvent.click(within(document.querySelector(`[data-section=${section}]`) as HTMLElement).getByRole("button", { name: T.PART_ACCEPT }));
    const saveButton = () => screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE });
    await accept("name");
    await waitFor(() => expect(saveButton()).toBeEnabled());
    await userEvent.click(saveButton());
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));

    // Try again while the new template's POST has no answer yet: nothing is previewed until the save settles.
    const previews = preview.mock.calls.length;
    await push(ev("notice", { notice: "provider_error" }));
    await userEvent.click(await screen.findByRole("button", { name: T.TRY_AGAIN }));
    expect(preview).toHaveBeenCalledTimes(previews);
    answer(new Response(JSON.stringify({ id: "t9", revision: 1 }), { status: 201 }));
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await waitFor(() => expect(FakeSource.all).toHaveLength(2));
    expect(preview).toHaveBeenLastCalledWith("compose", { kind: "template", id: "t9" });
    expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ target: { kind: "template", id: "t9" }, expected_previous: "s-d1" }));
    expect(startedFor("s-d2", "t9")?.revision).toBe(1);

    // The next session's save updates the template the first save made, from the revision it made.
    seq = 0;
    await push(ev("state", { state: "ready" }));
    await accept("description");
    await waitFor(() => expect(saveButton()).toBeEnabled());
    await userEvent.click(saveButton());
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit];
    expect(url).toMatch(/\/templates\/t9$/);
    expect(init.method).toBe("PUT");
    expect(JSON.parse(init.body as string)).toMatchObject({ expected_revision: 1 });
  });
});
