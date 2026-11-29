/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A repository draft on the composer screen. A new draft's entry offers the repository picker, and an explanation of a
// change does not. Fetch build files starts the session with the workspace and its repository. While the session
// fetches, its files wait on screen and nothing is sent until Send files. The confirm's answer moves the screen on: the
// same session, now starting, or a new one read from its start. A refusal returns to the entry with the server's sentence.
// Each way keeps what the person accepted and the chat, as a Try again does, and never shows one session's files for another.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useNavigate } from "react-router-dom";
import { assistant, type AssistantConfirmedView, type AssistantEvent, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { workspaces } from "../../../lib/api/workspaces";
import type { Workspace } from "../../../lib/types";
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

const REPO = "github.com/example-org/payments-ledger";
const WORKSPACES = [{ id: "w-1", name: "Payments", available_to_you: true, sources: [{ type: "repo", source: REPO, admitted: true }] }] as unknown as Workspace[];
const PREVIEW: AssistantPreview = {
  provider: "Org provider",
  model: "model-name",
  sections: [{ label: "Your unit", text: "ceiling: github.com", untrusted: false }],
  digest: "digest-1",
  letters: {},
  never_sent: [],
  tools: ["read"],
};
const FETCHING: AssistantSessionView = { id: "s-1", state: "fetching", provider: "Org provider", model: "model-name", letters: {} };
const confirmed = (id: string): AssistantConfirmedView => ({ id, state: "starting", run_id: `run-${id}`, provider: "Org provider", model: "model-name", letters: {}, preview_digest: "digest-2" });
const FILES = { files: [{ name: "Dockerfile", bytes: 812 }, { name: "package.json", bytes: 1500 }], skipped: [], held_back: [".npmrc"] };
const NOT_PENDING = "These files are not waiting to be sent. Start again.";
const FILES_PENDING = "Send the files or start again before you write to the assistant.";
const STALE = "Another of your sessions is open. End it to start this one.";

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const confirm = vi.spyOn(assistant, "confirmBuildFiles");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");
const list = vi.spyOn(workspaces, "listWorkspaces");
const edits = vi.spyOn(assistant, "postEdits");
const checks = vi.spyOn(assistant, "postChecks");

let go: (to: string) => void = () => undefined;
function Nav() {
  const navigate = useNavigate();
  go = (to) => navigate(to);
  return null;
}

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

// On the entry on screen, the person picks the workspace and its repository and presses Fetch build files.
async function pickRepo() {
  await screen.findByRole("option", { name: "Payments" });
  await userEvent.selectOptions(screen.getByLabelText(T.REPO_WORKSPACE), "w-1");
  await userEvent.selectOptions(screen.getByLabelText(T.REPO_SOURCE), REPO);
  await userEvent.click(screen.getByRole("button", { name: T.FETCH_BUILD_FILES }));
}

async function pickAndFetch() {
  show();
  await pickRepo();
}

// After a plain Start's provider fails, the person presses Try again: the chat and the draft are carried to the entry.
async function tryAgain() {
  await push(ev("notice", { notice: "provider_error" }));
  await userEvent.click(await screen.findByRole("button", { name: T.TRY_AGAIN }));
  seq = 0;
}

// Then the session fetches, and the server's files arrive on its events.
async function fetchFiles() {
  await pickAndFetch();
  await screen.findByTestId("composer-starting");
  await push(ev("state", { state: "fetching" }), ev("build_files", FILES));
  return screen.findByTestId("composer-repo-confirm");
}

beforeEach(() => {
  resetEdits();
  seq = 0;
  FakeSource.all = [];
  vi.stubGlobal("EventSource", FakeSource);
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Org provider", model: "model-name" });
  preview.mockReset().mockResolvedValue(PREVIEW);
  create.mockReset().mockResolvedValue(FETCHING);
  confirm.mockReset().mockResolvedValue(confirmed("s-1"));
  end.mockReset().mockResolvedValue(undefined);
  stream.mockReset().mockImplementation(() => new FakeSource("stub") as unknown as EventSource);
  list.mockReset().mockResolvedValue(WORKSPACES);
  edits.mockReset().mockResolvedValue({ seq: 1 });
  checks.mockReset().mockResolvedValue({ valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("a repository draft on the composer screen", () => {
  it("offers the repository picker on a new draft's entry, and Fetch build files starts the session with the workspace and its repository", async () => {
    await pickAndFetch();
    await screen.findByTestId("composer-starting");
    expect(create).toHaveBeenCalledTimes(1);
    expect(create).toHaveBeenCalledWith({ purpose: "compose", target: { kind: "run" }, preview_digest: "digest-1", expected_previous: "", workspace_id: "w-1", repo: REPO });
  });

  it("offers no picker when the composer explains a change, and reads no workspaces", async () => {
    show("/compose?kind=change&id=c-1");
    await screen.findByTestId("composer-preview");
    expect(screen.queryByTestId("composer-repo-picker")).toBeNull();
    expect(list).not.toHaveBeenCalled();
  });

  it("lists the files while the session fetches and sends nothing before Send files, then sends the Start preview's digest and moves on with the same session", async () => {
    const box = await fetchFiles();
    expect(within(box).getByText(T.SEND_FILES_TITLE(2, "Org provider · model-name"))).toBeInTheDocument();
    expect(within(box).getByText("Dockerfile")).toBeInTheDocument();
    expect(confirm).not.toHaveBeenCalled();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    expect(confirm).toHaveBeenCalledWith("s-1", "digest-1");
    await waitFor(() => expect(screen.queryByTestId("composer-repo-confirm")).toBeNull());
    expect(screen.queryByText(T.FETCHING)).toBeNull();
    expect(within(screen.getByTestId("composer-starting")).getByRole("link", { name: T.OPEN_RUN })).toHaveAttribute("href", "/runs/run-s-1");
    expect(stream).toHaveBeenCalledTimes(1);
    expect(FakeSource.all[0].closed).toBe(false);
    expect(end).not.toHaveBeenCalled();
  });

  it("reads the new session from its start when the confirm answers with one that replaced the fetching session", async () => {
    confirm.mockResolvedValue(confirmed("s-2"));
    const box = await fetchFiles();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    await waitFor(() => expect(stream).toHaveBeenCalledTimes(2));
    expect(stream).toHaveBeenLastCalledWith("s-2", 0);
    expect(FakeSource.all[0].closed).toBe(true);
    expect(end).not.toHaveBeenCalled();
    await push(ev("state", { state: "ready" }));
    expect(await screen.findByRole("textbox", { name: T.CHAT_PLACEHOLDER })).toBeEnabled();
  });

  it("ends a new session the confirm names when the screen let the fetching one go first", async () => {
    let answer: (v: AssistantConfirmedView) => void = () => undefined;
    confirm.mockReturnValue(new Promise<AssistantConfirmedView>((ok) => (answer = ok)));
    const box = await fetchFiles();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    act(() => go("/compose?kind=template"));
    await waitFor(() => expect(end).toHaveBeenCalledWith("s-1"));
    await act(async () => answer(confirmed("s-2")));
    expect(end).toHaveBeenCalledWith("s-2");
    expect(stream).toHaveBeenCalledTimes(1);
  });

  it("returns to the entry with the server's sentence when Send files is refused, and ends the fetching session", async () => {
    confirm.mockRejectedValue(new HttpError(409, NOT_PENDING, "assistant_build_files_not_pending"));
    const box = await fetchFiles();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    const entry = await screen.findByTestId("composer-preview");
    expect(within(entry).getByRole("alert")).toHaveTextContent(NOT_PENDING);
    expect(screen.getByTestId("composer-repo-picker")).toBeInTheDocument();
    expect(end).toHaveBeenCalledWith("s-1");
    expect(FakeSource.all[0].closed).toBe(true);
    expect(preview).toHaveBeenCalledTimes(2);
  });

  it("asks for the same repository when the person takes over the session a stale Fetch named", async () => {
    create.mockRejectedValueOnce(Object.assign(new HttpError(409, STALE, "assistant_session_start_stale"), { liveSessionId: "s-live" }));
    await pickAndFetch();
    await userEvent.click(await screen.findByRole("button", { name: T.TAKE_OVER }));
    await screen.findByTestId("composer-starting");
    expect(create).toHaveBeenCalledTimes(2);
    expect(create).toHaveBeenLastCalledWith({ purpose: "compose", target: { kind: "run" }, preview_digest: "digest-1", expected_previous: "s-live", workspace_id: "w-1", repo: REPO });
  });

  it("shows the next session's own files after a refused Send files, not the refused session's", async () => {
    confirm.mockRejectedValueOnce(new HttpError(409, NOT_PENDING, "assistant_build_files_not_pending"));
    const box = await fetchFiles();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    await screen.findByTestId("composer-preview");
    create.mockResolvedValue({ ...FETCHING, id: "s-3" });
    seq = 0;
    await screen.findByRole("option", { name: "Payments" });
    await userEvent.selectOptions(screen.getByLabelText(T.REPO_WORKSPACE), "w-1");
    await userEvent.selectOptions(screen.getByLabelText(T.REPO_SOURCE), REPO);
    await userEvent.click(screen.getByRole("button", { name: T.FETCH_BUILD_FILES }));
    await screen.findByTestId("composer-starting");
    expect(screen.queryByTestId("composer-repo-confirm")).toBeNull();
    await push(ev("state", { state: "fetching" }), ev("build_files", { files: [{ name: "go.mod", bytes: 90 }], skipped: [], held_back: [] }));
    const next = await screen.findByTestId("composer-repo-confirm");
    expect(within(next).getByText("go.mod")).toBeInTheDocument();
    expect(within(next).queryByText("Dockerfile")).toBeNull();
  });

  it("shows the files of a repository draft started after Try again carried the chat", async () => {
    create.mockResolvedValueOnce({ ...FETCHING, id: "s-a", state: "starting", run_id: "run-s-a" }).mockResolvedValue({ ...FETCHING, id: "s-b" });
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await push(ev("state", { state: "ready" }), ev("user_message", { text: "need a sandbox" }));
    await screen.findByText("need a sandbox");
    await tryAgain();
    await pickRepo();
    await waitFor(() => expect(stream).toHaveBeenLastCalledWith("s-b", 0));
    await push(ev("state", { state: "fetching" }), ev("build_files", FILES));
    expect(await screen.findByTestId("composer-repo-confirm")).toBeInTheDocument();
    expect(create).toHaveBeenLastCalledWith(expect.objectContaining({ workspace_id: "w-1", repo: REPO, expected_previous: "s-a" }));
  });

  it("keeps what the person accepted when Send files is answered by a session that replaced the fetching one", async () => {
    create.mockResolvedValueOnce({ ...FETCHING, id: "s-c", state: "starting", run_id: "run-s-c" }).mockResolvedValue({ ...FETCHING, id: "s-d" });
    confirm.mockResolvedValue(confirmed("s-e"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await push(ev("state", { state: "ready" }), ev("user_message", { text: "need a sandbox" }), ev("proposal", { parts: [{ section: "image", value: "node-20-dev" }], dropped: [] }));
    await userEvent.click(within(await screen.findByTestId("composer-draft-panel")).getByRole("button", { name: T.PART_ACCEPT }));
    await tryAgain();
    await pickRepo();
    await waitFor(() => expect(stream).toHaveBeenLastCalledWith("s-d", 0));
    await push(ev("state", { state: "fetching" }), ev("build_files", FILES));
    await userEvent.click(within(await screen.findByTestId("composer-repo-confirm")).getByRole("button", { name: T.SEND_FILES }));
    await waitFor(() => expect(stream).toHaveBeenLastCalledWith("s-e", 0));
    seq = 0;
    await push(ev("state", { state: "ready" }));
    expect(await screen.findByTestId("composer-part")).toHaveAttribute("data-status", "accepted");
    expect(screen.getByText("need a sandbox")).toBeInTheDocument();
  });

  it("sends again a carried draft the fetching session refused while its files waited, once Send files is taken", async () => {
    create.mockResolvedValueOnce({ ...FETCHING, id: "s-f", state: "starting", run_id: "run-s-f" }).mockResolvedValue({ ...FETCHING, id: "s-g" });
    confirm.mockResolvedValue(confirmed("s-g"));
    let refused = false;
    edits.mockImplementation((id) => {
      if (id !== "s-g" || refused) return Promise.resolve({ seq: 1 });
      refused = true;
      return Promise.reject(new HttpError(409, FILES_PENDING, "assistant_build_files_pending"));
    });
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.START }));
    await push(ev("state", { state: "ready" }), ev("proposal", { parts: [{ section: "image", value: "node-20-dev" }], dropped: [] }));
    await userEvent.click(within(await screen.findByTestId("composer-draft-panel")).getByRole("button", { name: T.PART_ACCEPT }));
    await tryAgain();
    await pickRepo();
    // The carried draft is told to the fetching session once, and refused while its files wait.
    await waitFor(() => expect(edits.mock.calls.filter((c) => c[0] === "s-g")).toHaveLength(1));
    await push(ev("state", { state: "fetching" }), ev("build_files", FILES));
    await userEvent.click(within(await screen.findByTestId("composer-repo-confirm")).getByRole("button", { name: T.SEND_FILES }));
    await waitFor(() => expect(edits.mock.calls.filter((c) => c[0] === "s-g")).toHaveLength(2));
    await push(ev("state", { state: "ready" }));
    await screen.findByTestId("composer-draft-panel");
    expect(screen.queryByText(FILES_PENDING)).toBeNull();
  });

  it("never names the fetching session's people in the session that replaced it, when the confirm's answer carries no letters", async () => {
    preview.mockResolvedValue({ ...PREVIEW, letters: { "Person A": "Alice" } });
    create.mockResolvedValue({ ...FETCHING, letters: { "Person A": "Alice" } });
    // A nil map on the server is null on the wire.
    confirm.mockResolvedValue({ ...confirmed("s-2"), letters: null as unknown as AssistantConfirmedView["letters"] });
    const box = await fetchFiles();
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    await waitFor(() => expect(stream).toHaveBeenLastCalledWith("s-2", 0));
    seq = 0;
    await push(ev("state", { state: "ready" }), ev("text", { text: "Person A replied" }));
    expect(await screen.findByText("Person A replied")).toBeInTheDocument();
    expect(screen.queryByText("Alice replied")).toBeNull();
  });

  it("waits, without the fetching wording, while the entry is read again after a refused Send files", async () => {
    confirm.mockRejectedValue(new HttpError(409, NOT_PENDING, "assistant_build_files_not_pending"));
    const box = await fetchFiles();
    let answer: (v: AssistantPreview) => void = () => undefined;
    preview.mockReturnValueOnce(new Promise<AssistantPreview>((ok) => (answer = ok)));
    await userEvent.click(within(box).getByRole("button", { name: T.SEND_FILES }));
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByTestId("composer-starting")).toBeNull());
    expect(screen.queryByText(T.FETCHING)).toBeNull();
    await act(async () => answer(PREVIEW));
    expect(within(await screen.findByTestId("composer-preview")).getByRole("alert")).toHaveTextContent(NOT_PENDING);
  });
});
