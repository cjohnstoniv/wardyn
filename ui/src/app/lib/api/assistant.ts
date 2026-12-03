/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The assistant routes (internal/api/assistant_settings.go, assistant_availability.go): the organisation's
// settings, which a super admin reads and replaces, and a person's own answer to whether they can use the
// assistant for one purpose. A refusal throws the HttpError of core.ts, so the console shows the server's own
// sentence and can match on `reason`.
import type { ChangeReview, ChangeRiskSide, GovernanceChange } from "../types";
import type { AssistantSettings } from "../types/site";
import { asJson, asNoContent, PendingChangeError, wfetch } from "./core";
import { readEventStream } from "./run-events";

export type AssistantPurpose = "compose" | "review";

// The states of GET /me/assistant (types.Assistant* in internal/types/assistant.go, plus at_run_limit).
export type AssistantState = "ready" | "off" | "no_provider" | "unit_denies" | "not_connected" | "at_run_limit";

// availabilityAnswer in internal/api/assistant_availability.go, the json tags verbatim.
export interface AssistantAvailability {
  readonly state: AssistantState;
  // The wire reason of a state that is not ready.
  readonly reason?: string;
  // The provider that serves the person or, when none is connected, the one to connect.
  readonly provider_id?: string;
  readonly provider_name?: string;
  // Set when ready.
  readonly provider_kind?: string;
  readonly model?: string;
  readonly never_sent_kinds?: readonly string[];
}

// What a session works on (types.AssistantTarget): a new draft names no id.
export interface AssistantTarget {
  readonly kind: "run" | "unit" | "template" | "change";
  readonly id?: string;
}

// One block of the records the first message carries (types.AssistantSection).
export interface AssistantSection {
  readonly label: string;
  readonly text: string;
  readonly untrusted: boolean;
}

// POST /assistant/preview (types.AssistantPreview): the records, byte for byte, with the digest a start must carry.
// `letters` maps each Person letter to the name it stands for; it is for this browser only.
export interface AssistantPreview {
  readonly provider: string;
  readonly model: string;
  readonly sections: readonly AssistantSection[];
  readonly digest: string;
  readonly letters: Readonly<Record<string, string>>;
  readonly never_sent: readonly string[];
  readonly tools: readonly string[];
}

// POST /assistant/sessions (assistantSessionView in internal/api/assistant_session.go).
export interface AssistantSessionView {
  readonly id: string;
  readonly state: string;
  readonly run_id?: string;
  readonly provider: string;
  readonly model: string;
  readonly letters: Readonly<Record<string, string>>;
}

// One row of a session's transcript (assistantEventView); the payload is read by kind.
export interface AssistantEvent {
  readonly seq: number;
  readonly kind: string;
  readonly payload: Record<string, unknown>;
  readonly created_at: string;
}

// The long-poll answer: the events after the cursor, the session's state and its letters.
export interface AssistantEventsPage {
  readonly events: readonly AssistantEvent[];
  readonly state: string;
  /** Null once the session's person letters were erased. */
  readonly letters: Readonly<Record<string, string>> | null;
}

export interface AssistantSessionRequest {
  readonly purpose: AssistantPurpose;
  readonly target: AssistantTarget;
  readonly preview_digest: string;
  /** A repository draft: the workspace the person may use and one of its repository sources. Never a URL. */
  readonly workspace_id?: string;
  readonly repo?: string;
  /** The live session this Start may replace: "" expects none; omitted replaces whichever is live. */
  readonly expected_previous?: string;
}

/** One field the person changed in the draft, with its new value as text (assistant.Edit). */
export interface AssistantEdit {
  readonly field: string;
  readonly value: string;
}

/** One error of a draft the save route's own validator refused (assistantFieldError). */
export interface AssistantFieldError {
  readonly field: string;
  readonly message: string;
}

/** What a proposal leaves out, as the server explains it (assistant.Dropped). */
export interface AssistantDropped {
  readonly host?: string;
  readonly field?: string;
  readonly code: string;
  readonly unit?: string;
  /** How many approvals a change to that unit's limits needs. */
  readonly admin_change_approvals: number;
}

// POST /assistant/checks answer (assistantChecksAnswer): the checks strip, from the server and never a model.
export interface AssistantChecks {
  readonly valid: boolean;
  readonly errors: readonly AssistantFieldError[] | null;
  readonly review: ChangeReview | null;
  readonly risk: { readonly before: ChangeRiskSide | null; readonly after: ChangeRiskSide | null } | null;
  readonly approvals_needed: number;
  readonly dropped: readonly AssistantDropped[] | null;
}

export interface AssistantChecksRequest {
  readonly target_kind: AssistantTarget["kind"];
  readonly target?: string;
  readonly draft?: Record<string, unknown>;
}

/**
 * One host of the replay: the runs that reached it and what the host list decides for it, today and under the draft.
 * The replay's result carries no JSON tags, so the server writes these under their Go names; only `computed` and `basis` are tagged.
 */
export interface AssistantReplayHost {
  readonly Host: string;
  readonly Runs: number;
  /** "allow", "deny" or "mixed". */
  readonly Today: string;
  /** "allow", "deny", "mixed" or "unknown". */
  readonly Under: string;
  readonly RunsChanged: number;
}

/** A run the draft would answer differently at some host; only runs the caller may read are listed. */
export interface AssistantReplayRun {
  readonly RunID: string;
  readonly Owner: string;
  readonly CreatedAt: string;
  readonly Hosts: readonly string[] | null;
}

// POST /assistant/replay answer (assistantReplayAnswer): the last 30 days of runs under the draft's host rules.
export interface AssistantReplay {
  readonly RunsInScope: number;
  readonly RunsCounted: number;
  readonly Truncated: boolean;
  readonly WouldRefuse: number;
  readonly WouldAllow: number;
  readonly NotComparable: number;
  readonly Hosts: readonly AssistantReplayHost[] | null;
  readonly Runs: readonly AssistantReplayRun[] | null;
  /** False when the draft has no host rules to compare. The wrapper's own fields are tagged, so these two are lowercase. */
  readonly computed: boolean;
  readonly basis: string;
}

/** The session's own answer to "Send files": the session, and the digest of the records now sent. */
export type AssistantConfirmedView = AssistantSessionView & { readonly preview_digest: string };

/** The header a save carries when its draft came from an assistant session. */
export const assistantSessionHeader = (id: string): Record<string, string> => ({ "X-Wardyn-Assistant-Session": id });

/** The block with the ETag the response carried, which the next PUT sends back as If-Match. */
export interface AssistantSettingsSnapshot {
  settings: AssistantSettings;
  etag: string | null;
}

/** A 200 applied the block; a 202 held it for approval, and `held` is the change waiting. */
export type AssistantSaveResult = { applied: AssistantSettingsSnapshot } | { held: GovernanceChange };

/** What `assistant.streamEvents` returns: the parts of an EventSource the composer uses. */
export type AssistantEventStream = Pick<EventSource, "onopen" | "onerror" | "addEventListener" | "close">;

/** Longer than the server's 5-minute hold of a quiet stream, so the server, not wfetch's deadline, ends it. */
const ASSISTANT_STREAM_MS = 6 * 60_000;

// An event stream over wfetch. Each event is dispatched as a MessageEvent of its type, so a listener that throws is
// reported by the runtime and the next event still arrives, as with an EventSource. It ends once: `onerror` is told
// when the stream ends or fails, and never after `close`.
class FetchEventStream extends EventTarget {
  onopen: ((ev: Event) => unknown) | null = null;
  onerror: ((ev: Event) => unknown) | null = null;
  private readonly ctrl = new AbortController();

  close(): void {
    this.ctrl.abort();
  }

  async run(path: string): Promise<void> {
    try {
      const res = await wfetch(path, { method: "GET", headers: { Accept: "text/event-stream" }, signal: this.ctrl.signal }, ASSISTANT_STREAM_MS);
      if (!res.ok || !res.body || !(res.headers.get("Content-Type") ?? "").startsWith("text/event-stream")) {
        await res.body?.cancel();
      } else {
        this.call(this.onopen, "open");
        await readEventStream(res.body, (e) => {
          if (this.ctrl.signal.aborted) return true;
          if (e.type) this.dispatchEvent(new MessageEvent(e.type, { data: e.data }));
          return false;
        });
      }
    } catch {
      /* the same end as a stream that closes: onerror below */
    }
    this.call(this.onerror, "error");
  }

  // A handler that throws is reported and does not end the stream.
  private call(h: ((ev: Event) => unknown) | null, type: string): void {
    if (this.ctrl.signal.aborted || !h) return;
    try {
      h.call(this, new Event(type));
    } catch (err) {
      console.error("assistant stream handler", err);
    }
  }
}

export const assistant = {
  // GET /api/v1/assistant/settings (super admin).
  async getAssistantSettings(): Promise<AssistantSettingsSnapshot> {
    const res = await wfetch("/assistant/settings", { method: "GET" });
    return { settings: await asJson<AssistantSettings>(res), etag: res.headers.get("ETag") };
  },

  // PUT /api/v1/assistant/settings (super admin): the whole block, replaced. 200 -> applied, 202 -> held, 400
  // -> HttpError carrying the server's sentence, 412 -> the same, for a stale `etag`, 428 -> no `etag` sent.
  async putAssistantSettings(body: AssistantSettings, etag: string | null): Promise<AssistantSaveResult> {
    try {
      const res = await wfetch("/assistant/settings", {
        method: "PUT",
        asPerson: true,
        headers: etag ? { "If-Match": etag } : {},
        body: JSON.stringify(body),
      });
      return { applied: { settings: await asJson<AssistantSettings>(res), etag: res.headers.get("ETag") } };
    } catch (e) {
      if (e instanceof PendingChangeError) return { held: e.change };
      throw e;
    }
  },

  // GET /api/v1/me/assistant?purpose=: any signed-in person.
  getMyAssistant: (purpose: AssistantPurpose): Promise<AssistantAvailability> =>
    wfetch(`/me/assistant?purpose=${purpose}`, { method: "GET" }).then((r) => asJson<AssistantAvailability>(r)),

  // POST /api/v1/assistant/preview: what the first message will carry. Starts nothing.
  postPreview: (purpose: AssistantPurpose, target: AssistantTarget): Promise<AssistantPreview> =>
    wfetch("/assistant/preview", { method: "POST", asPerson: true, body: JSON.stringify({ purpose, target }) }).then((r) =>
      asJson<AssistantPreview>(r),
    ),

  // POST /api/v1/assistant/sessions: Start. 409 assistant_preview_stale when what is sent changed since the preview;
  // 409 assistant_session_start_stale when expected_previous is not the live session (HttpError.liveSessionId names it).
  createSession: (body: AssistantSessionRequest): Promise<AssistantSessionView> =>
    wfetch("/assistant/sessions", { method: "POST", asPerson: true, body: JSON.stringify(body) }).then((r) => asJson<AssistantSessionView>(r)),

  // POST /api/v1/assistant/sessions/{id}/edits: the person's own change to the draft. The draft is stored and the
  // fields that changed go to the model with the next message. 202 with the event's seq.
  postEdits: (id: string, body: { draft: Record<string, unknown>; changed: readonly AssistantEdit[] }): Promise<{ seq: number }> =>
    wfetch(`/assistant/sessions/${encodeURIComponent(id)}/edits`, { method: "POST", asPerson: true, body: JSON.stringify(body) }).then((r) =>
      asJson<{ seq: number }>(r),
    ),

  // POST /api/v1/assistant/checks: the checks strip. No model runs and nothing is written.
  postChecks: (body: AssistantChecksRequest, signal?: AbortSignal): Promise<AssistantChecks> =>
    wfetch("/assistant/checks", { method: "POST", asPerson: true, body: JSON.stringify(body), signal }).then((r) => asJson<AssistantChecks>(r)),

  // POST /api/v1/assistant/replay: the last 30 days of runs the person can read, judged under the draft's host rules. No
  // model runs and nothing is written; it can take a while on a large history.
  postReplay: (body: AssistantChecksRequest, signal?: AbortSignal): Promise<AssistantReplay> =>
    wfetch("/assistant/replay", { method: "POST", asPerson: true, body: JSON.stringify(body), signal }).then((r) => asJson<AssistantReplay>(r)),

  // POST /api/v1/assistant/sessions/{id}/build-files/confirm: "Send files". 409 assistant_preview_stale when what is
  // sent changed since the preview the digest names.
  confirmBuildFiles: (id: string, previewDigest: string): Promise<AssistantConfirmedView> =>
    wfetch(`/assistant/sessions/${encodeURIComponent(id)}/build-files/confirm`, {
      method: "POST",
      asPerson: true,
      body: JSON.stringify({ preview_digest: previewDigest }),
    }).then((r) => asJson<AssistantConfirmedView>(r)),

  // POST /api/v1/assistant/sessions/{id}/messages: the person's turn. The text is sent exactly as typed.
  postMessage: (id: string, text: string): Promise<{ seq: number }> =>
    wfetch(`/assistant/sessions/${encodeURIComponent(id)}/messages`, { method: "POST", asPerson: true, body: JSON.stringify({ text }) }).then((r) =>
      asJson<{ seq: number }>(r),
    ),

  // DELETE /api/v1/assistant/sessions/{id}: end it.
  endSession: (id: string): Promise<void> =>
    wfetch(`/assistant/sessions/${encodeURIComponent(id)}`, { method: "DELETE", asPerson: true }).then(asNoContent),

  // GET .../events?after=N as a server-sent event stream, read through wfetch so it carries a stored token's
  // Authorization header as well as the session cookie; its URL never carries a token. It is the EventSource's own
  // shape (`onopen`, `onerror`, a listener per event type, `close`) and, as the composer closes it on an error, it
  // does not reopen by itself: the stream ending, any failure and a refusal each give one `onerror`. Replay is the
  // `after` the caller names.
  streamEvents: (id: string, after: number): AssistantEventStream => {
    const es = new FetchEventStream();
    void es.run(`/assistant/sessions/${encodeURIComponent(id)}/events?after=${after}`);
    // An EventTarget's addEventListener takes any Event; an EventSource's, the message it dispatches.
    return es as unknown as AssistantEventStream;
  },

  // GET .../events?after=N as a long-poll: the fallback when a stream cannot be held. It answers within 25 seconds.
  pollEvents: (id: string, after: number): Promise<AssistantEventsPage> =>
    wfetch(`/assistant/sessions/${encodeURIComponent(id)}/events?after=${after}`, { method: "GET" }).then((r) => asJson<AssistantEventsPage>(r)),
};
