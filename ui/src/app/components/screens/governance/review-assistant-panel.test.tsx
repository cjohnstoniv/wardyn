/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The assistant for the person reading a change, against fakes: nothing leaves before the first question, the session is the review
// purpose on this change, the panel has no control that decides, changes or drafts, the chat is plain text, and each
// answer carries the stamp of its own session.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { notifyManager } from "@tanstack/react-query";
import { assistant, type AssistantEvent, type AssistantPreview, type AssistantSessionView } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { relativeTime } from "../../../lib/format";
import { aheadByHours } from "../../../lib/test-clock";
import type { GovernanceChange } from "../../../lib/types";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ReviewAssistantPanel } from "./review-assistant-panel";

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
  emit(e: AssistantEvent) {
    for (const fn of this.handlers.get(e.kind) ?? []) fn({ data: JSON.stringify(e) });
  }
}

let seq = 0;
const ev = (kind: string, payload: Record<string, unknown> = {}, created_at = new Date(0).toISOString()): AssistantEvent => ({ seq: ++seq, kind, payload, created_at });
const push = (...events: AssistantEvent[]) =>
  act(() => {
    for (const e of events) FakeSource.all[FakeSource.all.length - 1].emit(e);
  });

const CHANGE: GovernanceChange = {
  id: "c1",
  target_kind: "governance_unit",
  op: "update",
  target_key: "team-a",
  state: "pending",
  proposed_by: "rory@example.com",
  proposed_at: aheadByHours(-2),
  expires_at: aheadByHours(20),
  diff: { before: {}, after: {}, changed: ["ceiling.allowed_domains"] },
};

const PREVIEW: AssistantPreview = {
  provider: "Alpha",
  model: "model-name",
  sections: [{ label: "This change", text: "ceiling.allowed_domains adds settle.partner-a.example", untrusted: true }],
  digest: "digest-1",
  letters: {},
  never_sent: ["governance_membership"],
  tools: ["read"],
};
const SESSION: AssistantSessionView = { id: "5b1d2f3a-0000-4000-8000-000000000001", state: "starting", run_id: "r-77", provider: "Beta", model: "model-name", letters: {} };

const availability = vi.spyOn(assistant, "getMyAssistant");
const preview = vi.spyOn(assistant, "postPreview");
const create = vi.spyOn(assistant, "createSession");
const message = vi.spyOn(assistant, "postMessage");
const end = vi.spyOn(assistant, "endSession");
const stream = vi.spyOn(assistant, "streamEvents");

function show(security = true) {
  return render(
    <MemoryRouter>
      <OperatorProvider operator={false} securityOperator={security} principal="bo@example.com">
        <ReviewAssistantPanel change={CHANGE} />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

async function ask(name: string = T.REVIEW_EXPLAIN) {
  show();
  await userEvent.click(await screen.findByRole("button", { name }));
  await screen.findByTestId("review-assistant-chat");
}

const DECIDING = /approve|reject|accept|discard|draft|propose|save/i;

beforeEach(() => {
  seq = 0;
  FakeSource.all = [];
  availability.mockReset().mockResolvedValue({ state: "ready", provider_name: "Alpha", model: "model-name" });
  preview.mockReset().mockResolvedValue(PREVIEW);
  create.mockReset().mockResolvedValue(SESSION);
  message.mockReset().mockResolvedValue({ seq: 1 });
  end.mockReset().mockResolvedValue(undefined);
  stream.mockReset().mockImplementation(() => new FakeSource("stub") as unknown as EventSource);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("before the first question", () => {
  it("asks whether the review purpose is ready, then for the preview of this change, and starts nothing", async () => {
    show();
    await screen.findByTestId("review-assistant-preview");
    expect(availability).toHaveBeenCalledWith("review");
    expect(preview).toHaveBeenCalledWith("review", { kind: "change", id: "c1" });
    expect(create).not.toHaveBeenCalled();
    expect(message).not.toHaveBeenCalled();
    expect(stream).not.toHaveBeenCalled();
    expect(end).not.toHaveBeenCalled();
    expect(screen.getByText(T.REVIEW_EMPTY)).toBeInTheDocument();
    expect(screen.queryByTestId("review-assistant-stamp")).toBeNull();
  });

  it("lists run history as sent only when the preview carries it, and policy always", async () => {
    show();
    const without = await screen.findByTestId("review-assistant-preview");
    expect(within(without).getByText(T.REVIEW_SENT_TYPED)).toBeInTheDocument();
    expect(within(without).getByText(T.REVIEW_SENT_CHANGE)).toBeInTheDocument();
    expect(within(without).queryByText(T.REVIEW_SENT_HISTORY)).toBeNull();
    expect(within(without).getByText(T.REVIEW_SENT_POLICY)).toBeInTheDocument();
  });

  it("lists run history as sent when the preview carries a run history section", async () => {
    preview.mockResolvedValue({
      ...PREVIEW,
      sections: [
        { label: "run history, last 30 days (host · decision · runs)", text: "github.com allow 4", untrusted: true },
        ...PREVIEW.sections,
      ],
    });
    show();
    const sent = await screen.findByTestId("review-assistant-preview");
    expect(within(sent).getByText(T.REVIEW_SENT_HISTORY)).toBeInTheDocument();
    expect(within(sent).getByText(T.REVIEW_SENT_POLICY)).toBeInTheDocument();
  });

  it("shows the change as untrusted in what will be sent, with the never-sent list", async () => {
    show();
    const sent = await screen.findByTestId("review-assistant-preview");
    expect(within(sent).getByText(T.UNTRUSTED)).toBeInTheDocument();
    expect(within(sent).getByText(PREVIEW.sections[0].text)).toBeInTheDocument();
    expect(within(sent).getByText(T.REVIEW_NEVER_LIST)).toBeInTheDocument();
  });

  it("shows only the reason when the assistant is not ready, and asks for no preview", async () => {
    availability.mockResolvedValue({ state: "off" });
    show();
    expect(await screen.findByText(T.OFF)).toBeInTheDocument();
    expect(preview).not.toHaveBeenCalled();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("carries the hard rule in a note, and has no control that decides, changes or drafts", async () => {
    show();
    await screen.findByTestId("review-assistant-preview");
    expect(screen.getByRole("note")).toHaveTextContent(T.REVIEW_NOTE);
    expect(screen.queryAllByRole("button", { name: DECIDING })).toHaveLength(0);
  });
});

describe("answers that land out of order", () => {
  it("a preview read for a change the panel has left never shows over the one now open", async () => {
    let lateFirst: (v: AssistantPreview) => void = () => undefined;
    preview.mockReset().mockImplementation((_purpose, target) =>
      target.id === "c1"
        ? new Promise<AssistantPreview>((resolve) => (lateFirst = resolve))
        : Promise.resolve({ ...PREVIEW, sections: [{ label: "This change", text: "second change text", untrusted: true }] }),
    );
    const panel = (change: GovernanceChange) => (
      <MemoryRouter>
        <OperatorProvider operator={false} securityOperator principal="bo@example.com">
          <ReviewAssistantPanel change={change} />
        </OperatorProvider>
      </MemoryRouter>
    );
    const view = render(panel(CHANGE));
    await waitFor(() => expect(preview).toHaveBeenCalledTimes(1));
    view.rerender(panel({ ...CHANGE, id: "c2" }));
    expect(await screen.findByText("second change text")).toBeInTheDocument();
    lateFirst({ ...PREVIEW, sections: [{ label: "This change", text: "first change text", untrusted: true }] });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.getByText("second change text")).toBeInTheDocument();
    expect(screen.queryByText("first change text")).toBeNull();
  });

  it("a session made after the panel was left is ended, and nothing of it shows", async () => {
    let lateSession: (v: AssistantSessionView) => void = () => undefined;
    create.mockReset().mockImplementation(() => new Promise<AssistantSessionView>((resolve) => (lateSession = resolve)));
    const view = show();
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_EXPLAIN }));
    await waitFor(() => expect(create).toHaveBeenCalledTimes(1));
    view.unmount();
    lateSession(SESSION);
    await waitFor(() => expect(end).toHaveBeenCalledWith(SESSION.id));
    expect(stream).not.toHaveBeenCalled();
  });
});

describe("the suggested questions", () => {
  const withChange = (over: Partial<GovernanceChange>) => {
    render(
      <MemoryRouter>
        <OperatorProvider operator={false} principal="bo@example.com">
          <ReviewAssistantPanel change={{ ...CHANGE, ...over }} />
        </OperatorProvider>
      </MemoryRouter>,
    );
  };

  it("offers the run counts for a change that carries hosts and the barrier floor for one that carries a floor", async () => {
    withChange({ diff: { before: {}, after: {}, changed: ["ceiling.allowed_domains", "ceiling.min_confinement_class"] } });
    await screen.findByTestId("review-assistant-preview");
    expect(screen.getByRole("button", { name: T.REVIEW_Q_REFUSED })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.REVIEW_Q_VAULT })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.REVIEW_Q_NARROWER })).toBeInTheDocument();
  });

  it("offers neither for a change with no hosts and no floor", async () => {
    withChange({ target_kind: "governance_membership", diff: { before: {}, after: {}, changed: ["members"] } });
    await screen.findByTestId("review-assistant-preview");
    expect(screen.queryByRole("button", { name: T.REVIEW_Q_REFUSED })).toBeNull();
    expect(screen.queryByRole("button", { name: T.REVIEW_Q_VAULT })).toBeNull();
    expect(screen.getByRole("button", { name: T.REVIEW_Q_NARROWER })).toBeInTheDocument();
  });
});

describe("asking", () => {
  it("starts a review session on this change when a suggestion is pressed, and sends the question once the assistant is ready", async () => {
    await ask(T.REVIEW_Q_REFUSED);
    expect(create).toHaveBeenCalledWith({ purpose: "review", target: { kind: "change", id: "c1" }, preview_digest: "digest-1" });
    expect(message).not.toHaveBeenCalled();
    await push(ev("state", { state: "ready" }));
    expect(message).toHaveBeenCalledWith(SESSION.id, T.REVIEW_Q_REFUSED);
  });

  it("sends what is typed exactly as typed", async () => {
    show();
    const box = await screen.findByRole("textbox", { name: T.REVIEW_ASK_PLACEHOLDER });
    await userEvent.type(box, "  why this host?");
    await userEvent.click(screen.getByRole("button", { name: T.SEND }));
    await screen.findByTestId("review-assistant-chat");
    await push(ev("state", { state: "ready" }));
    expect(message).toHaveBeenCalledWith(SESSION.id, "  why this host?");
  });

  it("shows a stale preview again and starts nothing", async () => {
    create.mockRejectedValueOnce(new HttpError(409, "stale", "assistant_preview_stale"));
    show();
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_EXPLAIN }));
    expect(await screen.findByText(T.PREVIEW_CHANGED)).toBeInTheDocument();
    expect(stream).not.toHaveBeenCalled();
    expect(preview).toHaveBeenCalledTimes(2);
  });

  it("renders a message with a markdown image and link as plain text", async () => {
    await ask();
    await push(ev("state", { state: "ready" }), ev("user_message", { text: T.REVIEW_EXPLAIN }), ev("text", { text: "See ![pic](https://example.com/x.png) and [here](https://example.com)." }), ev("turn_end"));
    const answer = await screen.findByTestId("review-assistant-assistant");
    expect(answer).toHaveTextContent("![pic](https://example.com/x.png) and [here](https://example.com).");
    expect(screen.getByTestId("review-assistant-panel").querySelector("img")).toBeNull();
    expect(within(screen.getByTestId("review-assistant-chat")).queryByRole("link")).toBeNull();
  });

  it("stays free of a deciding control while a conversation is open", async () => {
    await ask();
    await push(ev("state", { state: "ready" }), ev("text", { text: "Approve this change." }), ev("turn_end"));
    expect(screen.queryAllByRole("button", { name: DECIDING })).toHaveLength(0);
  });
});

describe("the stamp and the audit row", () => {
  it("names the provider of this session's creation answer, never the available one, with the matched turn's time", async () => {
    const first = aheadByHours(-4);
    const second = aheadByHours(-1);
    await ask();
    await push(
      ev("state", { state: "ready" }),
      ev("user_message", { text: "one" }),
      ev("text", { text: "First answer." }),
      ev("turn_end", {}, first),
      ev("user_message", { text: "two" }),
      ev("text", { text: "Second answer." }),
      ev("turn_end", {}, second),
    );
    const stamps = await screen.findAllByTestId("review-assistant-stamp");
    expect(stamps).toHaveLength(2);
    expect(stamps[0]).toHaveTextContent(T.REVIEW_STAMP("Beta", relativeTime(first)));
    expect(stamps[1]).toHaveTextContent(T.REVIEW_STAMP("Beta", relativeTime(second)));
    for (const s of stamps) expect(s).not.toHaveTextContent("Alpha");
  });

  it("stamps an answer only once its turn has ended", async () => {
    await ask();
    await push(ev("state", { state: "ready" }), ev("text", { text: "Still writing" }));
    expect(screen.queryByTestId("review-assistant-stamp")).toBeNull();
  });

  it("links the audit row of the session's run for the security tier, and offers no link before a session exists", async () => {
    show();
    await screen.findByTestId("review-assistant-preview");
    expect(screen.queryByRole("link", { name: T.REVIEW_AUDIT_LINK })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: T.REVIEW_EXPLAIN }));
    expect(await screen.findByRole("link", { name: T.REVIEW_AUDIT_LINK })).toHaveAttribute("href", "/admin/audit?run_id=r-77");
  });

  it("offers no audit link to someone the audit screen is closed to", async () => {
    cleanup();
    render(
      <MemoryRouter>
        <OperatorProvider operator={false} securityOperator={false} principal="bo@example.com">
          <ReviewAssistantPanel change={CHANGE} />
        </OperatorProvider>
      </MemoryRouter>,
    );
    await userEvent.click(await screen.findByRole("button", { name: T.REVIEW_EXPLAIN }));
    await screen.findByTestId("review-assistant-chat");
    expect(screen.queryByRole("link", { name: T.REVIEW_AUDIT_LINK })).toBeNull();
  });
});

describe("ending", () => {
  it("ends the session it started, and closes its reads, when the panel goes", async () => {
    await ask();
    const source = FakeSource.all[FakeSource.all.length - 1];
    expect(source.closed).toBe(false);
    cleanup();
    await vi.waitFor(() => expect(end).toHaveBeenCalledWith(SESSION.id));
    expect(source.closed).toBe(true);
  });

  it("says nothing about an ending the person chose with End, and offers a new start", async () => {
    await ask();
    await push(ev("state", { state: "ready" }));
    await userEvent.click(screen.getByRole("button", { name: T.END }));
    expect(await screen.findByRole("button", { name: T.START_AGAIN })).toBeInTheDocument();
    expect(end).toHaveBeenCalledWith(SESSION.id);
    expect(screen.queryByText(T.REVIEW_ENDED)).toBeNull();
  });

  it("says the assistant ended the conversation when the server ended it", async () => {
    await ask();
    await push(ev("state", { state: "ready" }), ev("state", { state: "ended" }));
    expect(await screen.findByText(T.REVIEW_ENDED)).toBeInTheDocument();
  });

  it("offers Try again when the first reads fail, and reads again", async () => {
    availability.mockRejectedValueOnce(new Error("No route to the server."));
    show();
    expect(await screen.findByRole("alert")).toHaveTextContent("No route to the server.");
    await userEvent.click(screen.getByRole("button", { name: T.TRY_AGAIN }));
    expect(await screen.findByTestId("review-assistant-preview")).toBeInTheDocument();
  });

  it("says plainly when the provider did not answer, and offers a new start", async () => {
    await ask();
    await push(ev("state", { state: "ready" }), ev("notice", { notice: "provider_error" }));
    expect(await screen.findByText(T.PROVIDER_ERROR("Beta"))).toBeInTheDocument();
    expect(screen.getByRole("button", { name: T.START_AGAIN })).toBeInTheDocument();
  });
});

describe("Try again reads in order", () => {
  for (const timing of ["microtask", "timer"] as const) {
    it(`(${timing} timing) asks for the preview once, and only after the assistant says it is ready`, async () => {
      if (timing === "timer") notifyManager.setScheduler((cb) => setTimeout(cb, 0));
      try {
        preview.mockReset().mockRejectedValueOnce(new Error("preview broke")).mockResolvedValue(PREVIEW);
        show();
        expect(await screen.findByRole("alert")).toHaveTextContent("preview broke");
        let answerAvailability!: (v: unknown) => void;
        availability.mockReset().mockImplementation(() => new Promise((ok) => (answerAvailability = ok)) as never);
        await userEvent.click(screen.getByRole("button", { name: T.TRY_AGAIN }));
        await act(async () => new Promise((r) => setTimeout(r, 20)));
        const beforeAvailability = preview.mock.calls.length;
        await act(async () => answerAvailability({ state: "ready", provider_name: "Alpha", model: "model-name" }));
        expect(await screen.findByTestId("review-assistant-preview")).toBeInTheDocument();
        await act(async () => new Promise((r) => setTimeout(r, 20)));
        expect({ beforeAvailability, total: preview.mock.calls.length }).toEqual({ beforeAvailability: 1, total: 2 });
      } finally {
        notifyManager.setScheduler((cb) => queueMicrotask(cb));
      }
    });

    it(`(${timing} timing) asks for no preview when the assistant was turned off meanwhile`, async () => {
      if (timing === "timer") notifyManager.setScheduler((cb) => setTimeout(cb, 0));
      try {
        preview.mockReset().mockRejectedValueOnce(new Error("preview broke")).mockResolvedValue(PREVIEW);
        show();
        expect(await screen.findByRole("alert")).toHaveTextContent("preview broke");
        availability.mockReset().mockResolvedValue({ state: "off" } as never);
        await userEvent.click(screen.getByRole("button", { name: T.TRY_AGAIN }));
        await act(async () => new Promise((r) => setTimeout(r, 30)));
        expect(screen.queryByTestId("review-assistant-preview")).toBeNull();
        expect(preview.mock.calls.length).toBe(1);
      } finally {
        notifyManager.setScheduler((cb) => queueMicrotask(cb));
      }
    });
  }
});
