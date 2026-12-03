/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The template editor: the same cards and checks, today's template save, the accepted parts laid over the stored
// template, and the revision an update names kept from when the draft began, so a template saved since is not overwritten
// however often the draft sheet is reopened. Timers are fully fake.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, renderHook, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantChecks } from "../../../../lib/api/assistant";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { templatesApi } from "../../templates/templates-api";
import { useChecked } from "./checked-edits";
import { carryKept, type EditorProposal } from "./run-editor";
import { TemplateEditor, type TemplateEditorProps } from "./template-editor";

// The document as the server stores it: its own name, a full coverage (a run mode and an attachment choice, which full
// coverage requires), and the policy the clamp names by its key.
const DOC = { api_version: "wardyn/v1", kind: "RunTemplate", name: "Frontend", coverage: "full", intent: { image: "stored", interactive: true, no_repositories_or_drives: true, inline_policy: { first_use_approval: "wait_for_review" } } };
const NEW_DOC = { api_version: "wardyn/v1", kind: "RunTemplate", name: "Frontend 2", coverage: "full", intent: { interactive: true, no_repositories_or_drives: true } };
const PROPOSAL: EditorProposal = { parts: [{ section: "name", value: "Frontend 2" }, { section: "document", value: NEW_DOC }], dropped: [] };
const VALID: AssistantChecks = { valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] };
const edits = vi.spyOn(assistant, "postEdits");
const checks = vi.spyOn(assistant, "postChecks");
const list = vi.spyOn(templatesApi, "list");
const revision = vi.spyOn(templatesApi, "getRevision");
const fetchMock = vi.fn();
const summary = (rev: number) => ({ templates: [{ id: "t1", revision: rev, scope: "group", group_id: "g1", name: "Frontend", kind: "template" }], publish: {} }) as never;
let next = 0;

beforeEach(() => {
  next++;
  vi.useFakeTimers();
  edits.mockReset().mockResolvedValue({ seq: 1 });
  checks.mockReset().mockResolvedValue(VALID);
  list.mockReset().mockResolvedValue(summary(7));
  revision.mockReset().mockResolvedValue({ document: DOC } as never);
  fetchMock.mockReset().mockImplementation(async () => new Response(JSON.stringify({ id: "t1" }), { status: 200 }));
  vi.stubGlobal("fetch", fetchMock);
  setExpectedPrincipal("alice@example.com");
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  setExpectedPrincipal("");
});

const SESSION = () => `s-template-${next}`;
const tree = (props: Partial<TemplateEditorProps>) => (
  <MemoryRouter>
    <TemplateEditor proposal={PROPOSAL} sessionId={SESSION()} {...props} />
  </MemoryRouter>
);
const settle = async (ms = 0) => {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
};
const editor = async (props: Partial<TemplateEditorProps>) => {
  const view = render(tree(props));
  await settle();
  return view;
};
const accept = (section: string) => fireEvent.click(Array.from(document.querySelector(`[data-section=${section}]`)!.querySelectorAll("button")).find((b) => b.textContent === T.PART_ACCEPT) as HTMLButtonElement);
const save = () => screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE });
const call = (i = 0) => {
  const [url, init] = fetchMock.mock.calls[i] as [string, RequestInit];
  return { url, method: init.method, body: JSON.parse(init.body as string) as Record<string, unknown>, headers: new Headers(init.headers) };
};

describe("an edit of a stored template", () => {
  it("lays the accepted parts over the stored template and names the revision it began on", async () => {
    await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    // A rename is in the document too: the server refuses a body whose two names differ.
    const whole = { scope: "group", group_id: "g1", name: "Frontend 2", kind: "template", document: { ...DOC, name: "Frontend 2" } };
    expect(checks).toHaveBeenCalledWith({ target_kind: "template", target: "t1", draft: whole }, expect.anything());
    fireEvent.click(save());
    await settle();
    expect(call()).toMatchObject({ method: "PUT", body: { ...whole, expected_revision: 7 } });
    expect(call().headers.get("X-Wardyn-Assistant-Session")).toBe(SESSION());
    expect(screen.getByText(T.SAVED)).toBeInTheDocument();
  });

  it("keeps the revision it began on when the draft sheet is closed and opened again", async () => {
    const view = await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    view.unmount();
    // Somebody saved revision 8 meanwhile.
    list.mockResolvedValue(summary(8));
    await editor({ target: { kind: "template", id: "t1" } });
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call().body.expected_revision).toBe(7);
    expect(list).toHaveBeenCalledTimes(1);
  });

  it("marks what Try again carried as checked again once the new session's checks answer, not before", async () => {
    const first = `${SESSION()}-carry-first`;
    const second = `${SESSION()}-carry-second`;
    const view = await editor({ target: { kind: "template", id: "t1" }, sessionId: first });
    accept("name");
    await settle(400);
    view.unmount();
    carryKept(first, second);
    const marks = renderHook(() => useChecked(second));
    expect(marks.result.current.has("name")).toBe(false);
    await editor({ target: { kind: "template", id: "t1" }, sessionId: second });
    await settle(400);
    expect(save()).toBeEnabled();
    expect(marks.result.current.has("name")).toBe(true);
  });

  it("keeps the revision it began on when Try again carries the draft into a new session", async () => {
    const first = `${SESSION()}-first`;
    const second = `${SESSION()}-second`;
    const view = await editor({ target: { kind: "template", id: "t1" }, sessionId: first });
    accept("name");
    await settle(400);
    view.unmount();
    // Somebody saved revision 8 meanwhile; the new session carries what the person accepted on revision 7.
    list.mockResolvedValue(summary(8));
    carryKept(first, second);
    await editor({ target: { kind: "template", id: "t1" }, sessionId: second });
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call().body.expected_revision).toBe(7);
    expect(call().headers.get("X-Wardyn-Assistant-Session")).toBe(second);
  });

  it("holds Save, with the reason, for an accepted audience change on an update", async () => {
    await editor({ target: { kind: "template", id: "t1" }, proposal: { parts: [{ section: "scope", value: "person" }], dropped: [] } });
    accept("scope");
    await settle(400);
    expect(screen.getByRole("alert")).toHaveTextContent(T.TEMPLATE_AUDIENCE);
    expect(save()).toBeDisabled();
    fireEvent.click(save());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does not hold Save for the same group named in another case, which the server takes as the same audience", async () => {
    await editor({ target: { kind: "template", id: "t1" }, proposal: { parts: [{ section: "group_id", value: " G1 " }], dropped: [] } });
    accept("group_id");
    await settle(400);
    expect(screen.queryByText(T.TEMPLATE_AUDIENCE)).toBeNull();
    expect(save()).toBeEnabled();
  });

  it("holds Save, with the reason, for an accepted change of kind on an update, which the server refuses", async () => {
    await editor({ target: { kind: "template", id: "t1" }, proposal: { parts: [{ section: "kind", value: "policy" }], dropped: [] } });
    accept("kind");
    await settle(400);
    expect(screen.getByRole("alert")).toHaveTextContent(T.TEMPLATE_KIND);
    // The draft now says policy, so the button names a policy save.
    const button = screen.getByRole("button", { name: NR_SAVE.CONFIRM_POLICY });
    expect(button).toBeDisabled();
    fireEvent.click(button);
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("sends nothing when the only accepted part is discarded while the save waits for the session's edits", async () => {
    let taken: (v: { seq: number }) => void = () => undefined;
    edits.mockImplementation(() => new Promise((ok) => (taken = ok)));
    await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    fireEvent.click(save());
    await settle();
    // The bar goes with the last accepted part; the save it was waiting to send goes with it.
    fireEvent.click(Array.from(document.querySelector("[data-section=name]")!.querySelectorAll("button")).find((b) => b.textContent === T.PART_DISCARD) as HTMLButtonElement);
    await settle();
    expect(screen.queryByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE })).toBeNull();
    await act(async () => taken({ seq: 1 }));
    await settle(400);
    await act(async () => taken({ seq: 2 }));
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("keeps Save off, with the server's sentence, while the stored template cannot be read", async () => {
    list.mockRejectedValue(new Error("Could not read the templates."));
    await editor({ target: { kind: "template", id: "t1" } });
    expect(screen.getByRole("alert")).toHaveTextContent("Could not read the templates.");
    expect(screen.queryByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE })).toBeNull();
  });

  it("says why Save is off for a template the list does not hold", async () => {
    list.mockResolvedValue({ templates: [], publish: {} } as never);
    await editor({ target: { kind: "template", id: "t1" } });
    expect(screen.getByRole("alert")).toHaveTextContent(T.TEMPLATE_MISSING);
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("a new template and a copy", () => {
  it("starts as the person's own, so the checks see the scope, and posts a new one", async () => {
    await editor({ target: { kind: "template" } });
    accept("name");
    await settle(400);
    expect(checks).toHaveBeenCalledWith({ target_kind: "template", draft: { scope: "person", name: "Frontend 2" } }, expect.anything());
    fireEvent.click(save());
    await settle();
    expect(list).not.toHaveBeenCalled();
    expect(call()).toMatchObject({ method: "POST", body: { scope: "person", name: "Frontend 2" } });
    expect(call().body).not.toHaveProperty("expected_revision");
  });
});

describe("saving again in the same session", () => {
  const answer = (body: Record<string, unknown>, status = 200) => fetchMock.mockImplementationOnce(async () => new Response(JSON.stringify(body), { status }));

  it("names the revision its own save made, so a second edit does not conflict with the first", async () => {
    answer({ id: "t1", revision: 8 });
    await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call(0)).toMatchObject({ method: "PUT", body: { expected_revision: 7 } });
    accept("document");
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call(1).url).toMatch(/\/templates\/t1$/);
    expect(call(1)).toMatchObject({ method: "PUT", body: { expected_revision: 8 } });
    expect(screen.getByText(T.SAVED)).toBeInTheDocument();
  });

  it("updates the template a new draft's first save made instead of making another", async () => {
    answer({ id: "t9", revision: 1 });
    await editor({ target: { kind: "template" } });
    accept("name");
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call(0)).toMatchObject({ method: "POST" });
    accept("document");
    await settle(400);
    // The checks judge the template the first save made, as the server now ties the session to it.
    expect(checks).toHaveBeenLastCalledWith(expect.objectContaining({ target_kind: "template", target: "t9" }), expect.anything());
    fireEvent.click(save());
    await settle();
    expect(call(1).url).toMatch(/\/templates\/t9$/);
    expect(call(1)).toMatchObject({ method: "PUT", body: { scope: "person", name: "Frontend 2", expected_revision: 1 } });
  });

  it("still conflicts when someone else saved after its own save", async () => {
    answer({ id: "t1", revision: 8 });
    answer({ error: "The template was saved since you opened it.", reason: "template_revision_conflict" }, 409);
    await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    fireEvent.click(save());
    await settle();
    accept("document");
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(call(1).body.expected_revision).toBe(8);
    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByText(T.SAVED)).toBeNull();
  });
});

describe("what holds a template's Save back", () => {
  const HELD: [string, Record<string, unknown>][] = [
    ["a host the ceiling refused", { host: "x.example", code: "outside_ceiling", unit: "Payments", admin_change_approvals: 2 }],
    ["a field their grants leave out", { field: "document", code: "not_granted" }],
    ["a field the server refuses", { field: "document", code: "invalid" }],
    ["a section the server does not know", { field: "bogus", code: "unknown_section" }],
    ["a field the draft sets that the server narrowed", { field: "name", code: "clamped" }],
    ["a field left out with a code this list has not heard of", { field: "document", code: "something_new" }],
  ];
  it.each(HELD)("%s", async (_name, entry) => {
    checks.mockResolvedValue({ ...VALID, dropped: [entry as never] });
    await editor({ target: { kind: "template" } });
    accept("name");
    await settle(400);
    expect(save()).toBeDisabled();
    fireEvent.click(save());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("holds for a clamped field the server names by its leaf when the saved document sets it deeper down", async () => {
    // Go says `first_use_approval`; the template carries it at document.intent.inline_policy.first_use_approval.
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "first_use_approval", code: "clamped", unit: "Payments" } as never] });
    await editor({ target: { kind: "template", id: "t1" } });
    accept("name");
    await settle(400);
    expect(save()).toBeDisabled();
    fireEvent.click(save());
    await settle();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does not hold for that leaf when nothing in the saved body sets it", async () => {
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "first_use_approval", code: "clamped", unit: "Payments" } as never] });
    await editor({ target: { kind: "template" } });
    accept("name");
    await settle(400);
    expect(save()).toBeEnabled();
  });

  it("does not hold for a default the server filled in on a field the draft does not set", async () => {
    checks.mockResolvedValue({ ...VALID, dropped: [{ field: "description", code: "clamped" } as never] });
    await editor({ target: { kind: "template" } });
    accept("name");
    await settle(400);
    expect(save()).toBeEnabled();
  });
});
