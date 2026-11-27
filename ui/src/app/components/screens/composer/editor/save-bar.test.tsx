/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one save of a unit change or a template: the person's own button, the session header only when there is a
// session, the change note after a held change, and the server's own sentence when it refuses. Requests are read off
// the wire, so the header and the body are what really goes out.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { CHANGES } from "../../../../lib/governance-copy";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { CHANGE_NOTE } from "../../../wardyn/copy/change-note";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { SaveBar, type SaveBarProps } from "./save-bar";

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

  it("creates a unit that has no id, and sends no session header when there is no session", async () => {
    fetchMock.mockResolvedValue(json(201, { unit: { id: "u2" }, warnings: [] }));
    bar({ target: { kind: "unit" }, sessionId: undefined });
    propose();
    await screen.findByText(T.SAVED);
    const [call] = sent();
    expect(call.method).toBe("POST");
    expect(call.url).toMatch(/\/governance\/units$/);
    expect(call.headers.has("X-Wardyn-Assistant-Session")).toBe(false);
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
  const TEMPLATE = { name: "Frontend", document: DOC };
  const press = () => fireEvent.click(screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE }));

  it("saves a new one on today's route as the person's own, naming the session", async () => {
    fetchMock.mockResolvedValue(json(201, { id: "t1" }));
    bar({ kind: "template", target: { kind: "template" }, draft: TEMPLATE });
    press();
    await screen.findByText(T.SAVED);
    const [call] = sent();
    expect(call).toMatchObject({ method: "POST", body: { scope: "person", ...TEMPLATE } });
    expect(call.url).toMatch(/\/templates$/);
    expect(call.headers.get("X-Wardyn-Assistant-Session")).toBe("s-1");
    expect(screen.queryByLabelText(CHANGE_NOTE.WHY_LABEL)).toBeNull();
  });

  it("keeps the audience the draft names", async () => {
    fetchMock.mockResolvedValue(json(201, { id: "t1" }));
    bar({ kind: "template", target: { kind: "template" }, draft: { ...TEMPLATE, scope: "org" } });
    press();
    await screen.findByText(T.SAVED);
    expect(sent()[0].body).toMatchObject({ scope: "org" });
  });

  it("updates one with the revision that was read, and waits for it", async () => {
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
