/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The template editor: the same cards and checks, today's template save, and the revision an update names read when the
// draft opened, so a template saved since is not overwritten. Timers are fully fake.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { assistant, type AssistantChecks } from "../../../../lib/api/assistant";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { templatesApi } from "../../templates/templates-api";
import type { EditorProposal } from "./run-editor";
import { TemplateEditor } from "./template-editor";

const DOC = { api_version: "wardyn/v1", kind: "RunTemplate", intent: {} };
const PROPOSAL: EditorProposal = { parts: [{ section: "name", value: "Frontend" }, { section: "document", value: DOC }], dropped: [] };
const VALID: AssistantChecks = { valid: true, errors: [], review: { verdict: "not_checked" }, risk: null, approvals_needed: 0, dropped: [] };
const edits = vi.spyOn(assistant, "postEdits");
const checks = vi.spyOn(assistant, "postChecks");
const list = vi.spyOn(templatesApi, "list");
const fetchMock = vi.fn();
let next = 0;

beforeEach(() => {
  next++;
  vi.useFakeTimers();
  edits.mockReset().mockResolvedValue({ seq: 1 });
  checks.mockReset().mockResolvedValue(VALID);
  list.mockReset().mockResolvedValue({ templates: [{ id: "t1", revision: 7 }], publish: {} } as never);
  fetchMock.mockReset().mockResolvedValue(new Response(JSON.stringify({ id: "t1" }), { status: 200 }));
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
const editor = (target: { kind: "template"; id?: string }) =>
  render(
    <MemoryRouter>
      <TemplateEditor proposal={PROPOSAL} sessionId={SESSION()} target={target} />
    </MemoryRouter>,
  );
const accept = (section: string) => fireEvent.click(Array.from(document.querySelector(`[data-section=${section}]`)!.querySelectorAll("button")).find((b) => b.textContent === T.PART_ACCEPT) as HTMLButtonElement);
const settle = async (ms = 0) => {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
};
const save = () => screen.getByRole("button", { name: NR_SAVE.CONFIRM_TEMPLATE });
const body = () => JSON.parse((fetchMock.mock.calls[0][1] as RequestInit).body as string) as Record<string, unknown>;

describe("the template editor", () => {
  it("updates with the revision read when the draft opened, the accepted parts only, and the session", async () => {
    editor({ kind: "template", id: "t1" });
    await settle();
    accept("name");
    await settle(400);
    expect(checks).toHaveBeenCalledWith({ target_kind: "template", target: "t1", draft: { name: "Frontend" } }, expect.anything());
    fireEvent.click(save());
    await settle();
    expect(body()).toEqual({ scope: "person", name: "Frontend", expected_revision: 7 });
    expect(new Headers((fetchMock.mock.calls[0][1] as RequestInit).headers).get("X-Wardyn-Assistant-Session")).toBe(SESSION());
    expect((fetchMock.mock.calls[0][1] as RequestInit).method).toBe("PUT");
    expect(screen.getByText(T.SAVED)).toBeInTheDocument();
  });

  it("keeps Save off while the revision is not read, and says why when the read fails", async () => {
    list.mockRejectedValue(new Error("Could not read the templates."));
    editor({ kind: "template", id: "t1" });
    accept("name");
    await settle(400);
    expect(screen.getByRole("alert")).toHaveTextContent("Could not read the templates.");
    expect(save()).toBeDisabled();
  });

  it("keeps Save off for a template the list does not hold", async () => {
    list.mockResolvedValue({ templates: [], publish: {} } as never);
    editor({ kind: "template", id: "t1" });
    accept("name");
    await settle(400);
    expect(save()).toBeDisabled();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("creates a new template with no read of the list and no revision", async () => {
    editor({ kind: "template" });
    accept("name");
    await settle(400);
    fireEvent.click(save());
    await settle();
    expect(list).not.toHaveBeenCalled();
    expect((fetchMock.mock.calls[0][1] as RequestInit).method).toBe("POST");
    expect(body()).toEqual({ scope: "person", name: "Frontend" });
  });
});
