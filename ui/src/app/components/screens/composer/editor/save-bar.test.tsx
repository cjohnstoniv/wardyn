/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one save of a unit change or a template: the person's own button, the session header only when there is a
// session, the change note after a held change, and the server's own sentence when it refuses. Requests are read off
// the wire, so the header and the body are what really goes out.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant } from "../../../../lib/api/assistant";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { CHANGES } from "../../../../lib/governance-copy";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { CHANGE_NOTE } from "../../../wardyn/copy/change-note";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { postEdit, releaseEdits } from "./edit-queue";
import { SaveBar, type SaveBarProps } from "./save-bar";
import { aheadByHours } from "../../../../lib/test-clock";

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const fetchMock = vi.fn();
interface Sent {
  url: string;
  method: string;
  body: unknown;
  headers: Headers;
}
const sent = (): Sent[] =>
  (fetchMock.mock.calls as [string, RequestInit][]).map(([url, init]) => ({
    url,
    method: init.method ?? "GET",
    body: init.body ? JSON.parse(init.body as string) : null,
    headers: new Headers(init.headers),
  }));

beforeEach(() => {
  fetchMock.mockReset();
  vi.stubGlobal("fetch", fetchMock);
  setExpectedPrincipal("alice@example.com");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  setExpectedPrincipal("");
});

const UNIT = { name: "Payments", ceiling: { allowed_domains: ["github.com"] }, limits: {} };
const CHANGE = { id: "c1", target_kind: "governance_unit", op: "update", target_key: "u1", state: "pending" };
function bar(over: Partial<SaveBarProps> = {}) {
  const props: SaveBarProps = { kind: "unit", target: { kind: "unit", id: "u1" }, sessionId: "s-1", draft: UNIT, ready: true, ...over };
  const view = render(
    <MemoryRouter>
      <SaveBar {...props} />
    </MemoryRouter>,
  );
  return { ...view, again: (next: Partial<SaveBarProps>) => view.rerender(<MemoryRouter><SaveBar {...props} {...next} /></MemoryRouter>) };
}
const propose = () => fireEvent.click(screen.getByRole("button", { name: T.PROPOSE_CHANGE }));

describe("a unit change", () => {
  it("proposes the accepted draft on today's route, naming the session, with the person marked", async () => {
    fetchMock.mockResolvedValue(json(200, { unit: { id: "u1" }, warnings: [] }));
    bar();
    propose();
    await screen.findByText(T.SAVED);
    const [call] = sent();
    expect(call).toMatchObject({ method: "PUT", body: UNIT });
    expect(call.url).toMatch(/\/governance\/units\/u1$/);
    expect(call.headers.get("X-Wardyn-Assistant-Session")).toBe("s-1");
    expect(call.headers.get("X-Wardyn-Expected-Principal")).toBe(encodeURIComponent("alice@example.com"));
  });

  it("refuses a save with no session, says why, and sends nothing", () => {
    bar({ sessionId: undefined });
    propose();
    expect(screen.getByRole("alert")).toHaveTextContent(T.NO_SESSION);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("offers nothing to press until the checks have judged this draft, and sends nothing", () => {
    bar({ ready: false });
    expect(screen.getByRole("button", { name: T.PROPOSE_CHANGE })).toBeDisabled();
    propose();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("sends once for a double press, and not again until the draft changes", async () => {
    fetchMock.mockResolvedValue(json(200, { unit: { id: "u1" }, warnings: ["A warning the server composed."] }));
    const { again } = bar();
    propose();
    propose();
    await screen.findByText("A warning the server composed.");
    expect(sent()).toHaveLength(1);
    expect(screen.getByRole("button", { name: T.PROPOSE_CHANGE })).toBeDisabled();
    again({ draft: { ...UNIT, name: "Payments 2" } });
    await waitFor(() => expect(screen.getByRole("button", { name: T.PROPOSE_CHANGE })).toBeEnabled());
    expect(screen.queryByText(T.SAVED)).toBeNull();
  });

  it("does not mark a draft that changed while the save was out as saved", async () => {
    let answer: (r: Response) => void = () => undefined;
    fetchMock.mockImplementation(() => new Promise<Response>((ok) => (answer = ok)));
    const { again } = bar();
    propose();
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    again({ draft: { ...UNIT, name: "Payments 2" } });
    await act(async () => answer(json(200, { unit: { id: "u1" }, warnings: ["Warning of the first save."] })));
    expect(screen.queryByText(T.SAVED)).toBeNull();
    expect(screen.queryByText("Warning of the first save.")).toBeNull();
    await waitFor(() => expect(screen.getByRole("button", { name: T.PROPOSE_CHANGE })).toBeEnabled());
  });

  it("sends nothing, and says so, when the draft changes while the session's edits are still posting", async () => {
    let taken: (v: { seq: number }) => void = () => undefined;
    const edits = vi.spyOn(assistant, "postEdits").mockImplementation(() => new Promise((ok) => (taken = ok)));
    postEdit("s-race", { name: "Payments" }, new Map([["name", '"Payments"']]));
    const { again } = bar({ sessionId: "s-race" });
    propose();
    // The person changes the draft while the first edit is still being posted; the save was pressed for the old one.
    again({ draft: { ...UNIT, name: "Payments 2" } });
    await act(async () => taken({ seq: 1 }));
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getByText(T.DRAFT_CHANGED)).toBeInTheDocument();
    expect(screen.queryByText(T.SAVED)).toBeNull();
    edits.mockRestore();
    releaseEdits("s-race");
  });

  it("sends nothing, and says so, when the draft changes while the guard is reading the stored body", async () => {
    let release: (ok: boolean) => void = () => undefined;
    const guard = vi.fn(() => new Promise<boolean>((ok) => (release = ok)));
    const { again } = bar({ guard });
    propose();
    await waitFor(() => expect(guard).toHaveBeenCalledTimes(1));
    // The person changes the draft while the guard is still pending; the checks never judged it.
    again({ draft: { ...UNIT, name: "Unchecked" }, guard });
    await act(async () => release(true));
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getByText(T.DRAFT_CHANGED)).toBeInTheDocument();
    expect(screen.queryByText(T.SAVED)).toBeNull();
  });

  it("sends nothing when a fresh check holds the same draft while the session's edits are still posting", async () => {
    let taken: (v: { seq: number }) => void = () => undefined;
    const edits = vi.spyOn(assistant, "postEdits").mockImplementation(() => new Promise((ok) => (taken = ok)));
    postEdit("s-hold", { name: "Payments" }, new Map([["name", '"Payments"']]));
    const { again } = bar({ sessionId: "s-hold" });
    propose();
    // The body is the same, but the checks no longer offer it (a fresh check clamped a field it sets), and then do again.
    again({ ready: false });
    again({ ready: true });
    await act(async () => taken({ seq: 1 }));
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.getByText(T.DRAFT_CHANGED)).toBeInTheDocument();
    edits.mockRestore();
    releaseEdits("s-hold");
  });

  it("sends nothing once the bar is gone, as when the last accepted part is discarded while the edits post", async () => {
    let taken: (v: { seq: number }) => void = () => undefined;
    const edits = vi.spyOn(assistant, "postEdits").mockImplementation(() => new Promise((ok) => (taken = ok)));
    postEdit("s-gone", { name: "Payments" }, new Map([["name", '"Payments"']]));
    const { unmount } = bar({ sessionId: "s-gone" });
    propose();
    unmount();
    await act(async () => taken({ seq: 1 }));
    expect(fetchMock).not.toHaveBeenCalled();
    edits.mockRestore();
    releaseEdits("s-gone");
  });

  it("names the unit's version as the editor reads it once the guard has run, and nothing when it has none", async () => {
    fetchMock.mockImplementation(async () => json(200, { unit: { id: "u1" }, warnings: [] }));
    const older = aheadByHours(-48);
    const newer = aheadByHours(-24);
    let version = older;
    const guard = vi.fn(async () => {
      version = newer;
      return true;
    });
    const { unmount } = bar({ guard, expectedUpdatedAt: () => version });
    propose();
    await screen.findByText(T.SAVED);
    expect(sent()[0].body).toEqual({ ...UNIT, expected_updated_at: newer });
    unmount();
    bar({ expectedUpdatedAt: () => undefined });
    propose();
    await screen.findByText(T.SAVED);
    expect(sent()[1].body).toEqual(UNIT);
  });

  it("keeps the write back when the editor's guard says the stored body moved", async () => {
    const guard = vi.fn().mockResolvedValue(false);
    bar({ guard });
    propose();
    await waitFor(() => expect(guard).toHaveBeenCalledTimes(1));
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("says a note typed before a direct apply was not attached, rather than dropping it unseen", async () => {
    fetchMock.mockResolvedValue(json(200, { unit: { id: "u1" }, warnings: [] }));
    bar();
    fireEvent.change(screen.getByLabelText(CHANGE_NOTE.WHY_LABEL), { target: { value: "Fix the proxy" } });
    propose();
    await screen.findByText(T.NOTE_NOT_NEEDED);
    expect(sent()).toHaveLength(1);
  });

  it("says the change is held, and writes the Why and Ticket the person typed onto that change", async () => {
    fetchMock.mockResolvedValueOnce(json(202, { pending_change: CHANGE })).mockResolvedValueOnce(json(200, { ...CHANGE, note: { reason: "Fix the proxy", ticket: "ABC-1" } }));
    bar();
    fireEvent.change(screen.getByLabelText(CHANGE_NOTE.WHY_LABEL), { target: { value: " Fix the proxy " } });
    fireEvent.change(screen.getByLabelText(CHANGE_NOTE.TICKET_LABEL), { target: { value: "ABC-1" } });
    propose();
    await screen.findByText(CHANGES.SUBMITTED_TITLE);
    expect(screen.queryByText(T.SAVED)).toBeNull();
    const [, note] = sent();
    expect(note).toMatchObject({ method: "PUT", body: { reason: "Fix the proxy", ticket: "ABC-1" } });
    expect(note.url).toMatch(/\/governance\/changes\/c1\/note$/);
    expect(screen.getByRole("button", { name: CHANGE_NOTE.EDIT })).toBeInTheDocument();
  });

  it("writes no note when the person typed none, and offers Add a note", async () => {
    fetchMock.mockResolvedValue(json(202, { pending_change: CHANGE }));
    bar();
    propose();
    await screen.findByText(CHANGES.SUBMITTED_TITLE);
    expect(sent()).toHaveLength(1);
    expect(screen.getByRole("button", { name: CHANGE_NOTE.ADD })).toBeInTheDocument();
  });

  it("keeps the held change and says why the note was not saved, in the server's words", async () => {
    fetchMock.mockResolvedValueOnce(json(202, { pending_change: CHANGE })).mockResolvedValueOnce(json(400, { error: "The ticket is too long." }));
    bar();
    fireEvent.change(screen.getByLabelText(CHANGE_NOTE.TICKET_LABEL), { target: { value: "ABC-1" } });
    propose();
    await screen.findByText(CHANGES.SUBMITTED_TITLE);
    expect(screen.getByRole("alert")).toHaveTextContent(`${CHANGE_NOTE.REFUSED_TITLE}The ticket is too long.`);
  });

  it("shows the server's refusal as it sent it, and leaves the button for another try", async () => {
    fetchMock.mockResolvedValue(json(400, { error: "invalid ceiling: eligible grant git_pat is not allowed" }));
    bar();
    propose();
    expect(await screen.findByRole("alert")).toHaveTextContent("invalid ceiling: eligible grant git_pat is not allowed");
    expect(screen.queryByText(T.SAVED)).toBeNull();
    expect(screen.getByRole("button", { name: T.PROPOSE_CHANGE })).toBeEnabled();
  });

  it("says the assistant cannot save, and labels the draft", () => {
    bar();
    expect(screen.getByText(T.CANT_SAVE)).toBeInTheDocument();
    expect(screen.getByText(T.DRAFTED_WITH_AI)).toBeInTheDocument();
  });
});

describe("a template", () => {
  const DOC = { api_version: "wardyn/v1", kind: "RunTemplate", intent: {} };
  const TEMPLATE = { scope: "person", name: "Frontend", document: DOC };
  const press = () => fireEvent.click(screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE }));

  it("saves a new one on today's route as the draft says, naming the session", async () => {
    fetchMock.mockResolvedValue(json(201, { id: "t1" }));
    bar({ kind: "template", target: { kind: "template" }, draft: TEMPLATE });
    press();
    await screen.findByText(T.SAVED);
    const [call] = sent();
    expect(call).toMatchObject({ method: "POST", body: TEMPLATE });
    expect(call.url).toMatch(/\/templates$/);
    expect(call.headers.get("X-Wardyn-Assistant-Session")).toBe("s-1");
    expect(screen.queryByLabelText(CHANGE_NOTE.WHY_LABEL)).toBeNull();
  });

  it("updates an edit of the template named, with the revision the draft started from, and waits for it", async () => {
    fetchMock.mockResolvedValue(json(200, { id: "t1" }));
    const { again } = bar({ kind: "template", target: { kind: "template", id: "t1" }, draft: TEMPLATE, revision: null });
    expect(screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE })).toBeDisabled();
    again({ revision: 4 });
    press();
    await screen.findByText(T.SAVED);
    const [call] = sent();
    expect(call).toMatchObject({ method: "PUT", body: { expected_revision: 4, name: "Frontend" } });
    expect(call.url).toMatch(/\/templates\/t1$/);
    expect(call.headers.get("X-Wardyn-Assistant-Session")).toBe("s-1");
  });

  it("names a policy by its own button", () => {
    bar({ kind: "template", target: { kind: "template" }, draft: { ...TEMPLATE, kind: "policy" } });
    expect(screen.getByRole("button", { name: NR_SAVE.CONFIRM_POLICY })).toBeInTheDocument();
  });

  it("lists every diagnostic the save returned", async () => {
    fetchMock.mockResolvedValue(json(400, { error: "name is taken", reason: "template_name_taken", diagnostics: [{ path: "name", reason: "template_name_taken", message: "name is taken" }, { path: "document", reason: "x", message: "document needs a repository" }] }));
    bar({ kind: "template", target: { kind: "template" }, draft: TEMPLATE });
    press();
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("name is taken");
    expect(alert).toHaveTextContent("document needs a repository");
  });
});
