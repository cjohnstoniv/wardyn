/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composer's view of a session's events: one stream (server-sent events, resumed from the last seq after a drop) that
// falls back to the long-poll when a stream cannot be held, and the pure fold of those events into what the screen
// shows. Event text is carried as text and never interpreted.
import { HttpError } from "../../../lib/api/core";
import { assistant, type AssistantEvent, type AssistantEventStream } from "../../../lib/api/assistant";
import { buildFilesOf, type BuildFilesEvent } from "./editor/repo-confirm";

// The kinds the server stores, which the stream names as the event type of each message.
const EVENT_KINDS = [
  "state",
  "text",
  "tool_call",
  "tool_result",
  "notice",
  "turn_end",
  "error",
  "user_message",
  "person_edit",
  "proposal",
  "tool_record",
  "build_files",
  "suggestion",
] as const;

// A stream that opens and gives nothing this many times in a row hands over to the long-poll.
const STREAM_FAILURES = 2;
// A stream that stayed open this long before it dropped was held by the server, not refused: its drop is not a failure.
// The server holds a quiet stream for five minutes; a session that has ended answers and closes at once.
const HELD_OPEN_MS = 60_000;
// A long-poll that fails this many times in a row stops, and the screen says so.
const POLL_FAILURES = 5;
// The server answers at most this many events a page (internal/api/assistant_session_events.go): a full page may have more behind it.
const POLL_PAGE = 48;

/**
 * Whether the event is the session's own end: the relay's idle and provider_error notices, on which the server ends
 * the session as it stores them (internal/api/assistant_internal.go), its tools_unavailable error, after which the
 * relay exits (internal/assistrelay/loop.go), and a state of idle or ended. Nothing is sent after one, but it is not
 * the last event: the server stores the notice before it ends the session, and a message it takes in between is
 * stored after the notice. The reads go on until the server answers the session ended.
 */
export function endsSession(ev: AssistantEvent): boolean {
  const p = ev.payload ?? {};
  if (ev.kind === "state") return p.state === "idle" || p.state === "ended";
  if (ev.kind === "notice") return p.notice === "idle" || p.notice === "provider_error";
  return ev.kind === "error" && p.code === "tools_unavailable";
}

export interface ComposerStreamOptions {
  sessionId: string;
  /** The last seq already held; the stream starts after it. */
  after?: number;
  /** New events, in seq order, none twice. */
  onEvents: (events: readonly AssistantEvent[]) => void;
  /**
   * The session ended: an end event was read, or the long-poll answered ended, full page or not. Nothing more may be
   * sent to it, though its last events may still be on their way. Said once, before `onEnded`.
   */
  onEnding?: () => void;
  /**
   * The server answered the session ended, and everything it holds has been read: an ended session takes nothing more,
   * and a page read once it is ended holds every event stored before the end (internal/api/assistant_session_events.go).
   * The reads have stopped.
   */
  onEnded?: () => void;
  /** The letters the server holds for the session, as the long-poll last answered. */
  onLetters?: (letters: Readonly<Record<string, string>>) => void;
  /** Neither a stream nor a long-poll can reach the session; `after` is the last seq delivered, where a new read picks up. */
  onFailed?: (error: unknown, after: number) => void;
  /** How long to wait after the nth failure in a row; tests pass 0. */
  delayMs?: (failures: number) => number;
}

/** Opens the session's events and returns the function that closes them. */
export function openComposerStream(opts: ComposerStreamOptions): () => void {
  let after = opts.after ?? 0;
  let closed = false;
  let source: AssistantEventStream | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const delay = opts.delayMs ?? ((n: number) => Math.min(1000 * n, 5000));

  const deliver = (events: readonly AssistantEvent[]): readonly AssistantEvent[] => {
    const fresh = events.filter((e) => e.seq > after);
    if (fresh.length === 0) return fresh;
    after = fresh[fresh.length - 1].seq;
    opts.onEvents(fresh);
    return fresh;
  };
  let ending = false;
  const ended = () => {
    if (ending) return;
    ending = true;
    opts.onEnding?.();
  };
  const drained = () => {
    stop();
    opts.onEnded?.();
  };
  const wait = (ms: number) =>
    new Promise<void>((resolve) => {
      timer = setTimeout(resolve, ms);
    });

  async function poll() {
    let failures = 0;
    while (!closed) {
      try {
        const page = await assistant.pollEvents(opts.sessionId, after);
        if (closed) return;
        failures = 0;
        const fresh = deliver(page.events);
        opts.onLetters?.(page.letters ?? {});
        // An ended page, or an end event, stops what is sent at once. The last events may be behind it: until the
        // server answers ended the session may still store one, and a full ended page that moved on is followed by the
        // next. The reads stop at a short ended page or one that moved nothing.
        if (page.state === "ended" || fresh.some(endsSession)) ended();
        if (closed) return;
        if (page.state === "ended" && (page.events.length < POLL_PAGE || fresh.length === 0)) {
          drained();
          return;
        }
      } catch (e) {
        if (closed) return;
        failures++;
        if ((e instanceof HttpError && e.status === 404) || failures >= POLL_FAILURES) {
          opts.onFailed?.(e, after);
          return;
        }
        await wait(delay(failures));
      }
    }
  }

  function stream(failures: number) {
    if (closed) return;
    if (typeof ReadableStream === "undefined") {
      void poll();
      return;
    }
    let got = false;
    const es = assistant.streamEvents(opts.sessionId, after);
    source = es;
    let openedAt: number | null = null;
    es.onopen = () => {
      openedAt = Date.now();
    };
    for (const kind of EVENT_KINDS) {
      es.addEventListener(kind, (m) => {
        let fresh: readonly AssistantEvent[];
        try {
          const ev = JSON.parse((m as MessageEvent<string>).data) as AssistantEvent;
          got = true;
          fresh = deliver([ev]);
        } catch {
          // A message that is not an event is skipped; the next beat or reconnect reads from the cursor again.
          return;
        }
        // An end event stops what is sent at once. The stream goes on to what the session stored after it, and the
        // server closes it once the session is ended with nothing left; a poll then reads that state.
        if (!closed && fresh.some(endsSession)) ended();
      });
    }
    es.onerror = () => {
      es.close();
      source = null;
      if (closed) return;
      if (ending) {
        void poll();
        return;
      }
      const held = openedAt !== null && Date.now() - openedAt >= HELD_OPEN_MS;
      const next = got || held ? 1 : failures + 1;
      if (next >= STREAM_FAILURES) {
        void poll();
        return;
      }
      timer = setTimeout(() => stream(next), delay(next));
    };
  }

  function stop() {
    closed = true;
    source?.close();
    source = null;
    if (timer !== undefined) clearTimeout(timer);
  }

  stream(0);
  return stop;
}

/** Puts each Person letter's name back, for display only: what is posted back is never changed. */
export function restoreLetters(text: string, letters: Readonly<Record<string, string>> | null | undefined): string {
  let out = text;
  const names = letters ?? {};
  for (const label of Object.keys(names).sort((a, b) => b.length - a.length)) {
    if (!names[label]) continue;
    const re = new RegExp(`${label.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(?![A-Za-z0-9])`, "g");
    out = out.replace(re, () => names[label]);
  }
  return out;
}

// ---- the fold ----

export interface ToolItem {
  readonly kind: "tool";
  /** Which session the item came from: a new session's seqs restart at 1, so a seq is only unique within its gen. */
  readonly gen: number;
  readonly seq: number;
  readonly name: string;
  readonly args: string;
  readonly result: string;
  readonly ok: boolean | null;
  readonly dryRun: boolean | null;
}
export interface TextItem {
  readonly kind: "user" | "assistant";
  readonly gen: number;
  readonly seq: number;
  readonly text: string;
}
/** A line the screen writes about what the person did: the fields they changed in the draft, named by the server. */
export interface SystemItem {
  readonly kind: "system";
  readonly gen: number;
  readonly seq: number;
  readonly fields: readonly string[];
}
export type ChatItem = ToolItem | TextItem | SystemItem;

export interface ProposalPart {
  readonly section: string;
  readonly value: unknown;
  /** The server's mark that every value of the part is in a confirmed build file; set only when true, never from the assistant's text. */
  readonly from_build_file?: boolean;
}
export interface DroppedEntry {
  readonly host?: string;
  readonly field?: string;
  readonly unit?: string;
  /** How many approvals a change to that unit's limits waits for, as the server counted. */
  readonly admin_change_approvals?: number;
}
export interface Proposal {
  readonly parts: readonly ProposalPart[];
  readonly dropped: readonly DroppedEntry[];
}

export interface TurnUsage {
  readonly gen: number;
  readonly seq: number;
  readonly usage: Readonly<Record<string, number>>;
}
export interface Suggestion {
  readonly promptDigest: string;
  readonly outputDigest: string;
  readonly tools: readonly string[];
}

export interface ComposerState {
  /** The session this state is folding events of; a chat carried into a new session keeps the old items' gen. */
  readonly gen: number;
  readonly items: readonly ChatItem[];
  readonly lastSeq: number;
  /** A state event said the assistant is ready for a message. */
  readonly ready: boolean;
  /** A state event or a notice said the session is over. */
  readonly ended: boolean;
  /** The provider did not answer: the chat and the draft are kept. */
  readonly providerError: boolean;
  /** The relay could not offer the model its tools. */
  readonly toolsUnavailable: boolean;
  readonly proposal: Proposal | null;
  /** The files a repository draft would send, until the session moves on; names and sizes only. */
  readonly buildFiles: BuildFilesEvent | null;
  readonly turns: readonly TurnUsage[];
  readonly suggestion: Suggestion | null;
}

export const EMPTY_COMPOSER: ComposerState = {
  gen: 0,
  items: [],
  lastSeq: 0,
  ready: false,
  ended: false,
  providerError: false,
  toolsUnavailable: false,
  proposal: null,
  buildFiles: null,
  turns: [],
  suggestion: null,
};

const str = (p: Record<string, unknown>, ...keys: string[]): string => {
  for (const k of keys) {
    const v = p[k];
    if (typeof v === "string") return v;
    if (v != null && typeof v === "object") return JSON.stringify(v);
    if (typeof v === "number" || typeof v === "boolean") return String(v);
  }
  return "";
};

function numbers(v: unknown): Record<string, number> {
  const out: Record<string, number> = {};
  if (v && typeof v === "object") for (const [k, n] of Object.entries(v)) if (typeof n === "number") out[k] = n;
  return out;
}

// The token counts a turn end published by name in its older flat form. Other members, its turn_seq among them, are
// never counts.
const FLAT_USAGE = ["input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"] as const;

// A turn end's usage: its nested `usage`, else the flat form's published counts; neither leaves it empty.
function usageOf(p: Record<string, unknown>): Record<string, number> {
  if (p.usage != null) return numbers(p.usage);
  const out: Record<string, number> = {};
  for (const k of FLAT_USAGE) {
    const n = p[k];
    if (typeof n === "number") out[k] = n;
  }
  return out;
}

// The field names of a person_edit's `changed` list, each once. Their values are never read.
function fieldsOf(changed: unknown): string[] {
  const named = (Array.isArray(changed) ? changed : []).map((c) => (c && typeof c === "object" ? str(c as { field?: unknown }, "field") : ""));
  return named.filter((f, i) => f !== "" && named.indexOf(f) === i);
}

function proposalOf(p: Record<string, unknown>): Proposal {
  const parts = Array.isArray(p.parts) ? p.parts : [];
  const dropped = Array.isArray(p.dropped) ? p.dropped : [];
  return {
    parts: parts
      .filter((x): x is Record<string, unknown> => !!x && typeof x === "object")
      .map((x) => ({ section: str(x, "section"), value: x.value, ...(x.from_build_file === true ? { from_build_file: true } : {}) })),
    dropped: dropped
      .filter((x): x is Record<string, unknown> => !!x && typeof x === "object")
      .map((x) => ({
        host: str(x, "host") || undefined,
        field: str(x, "field") || undefined,
        unit: str(x, "unit") || undefined,
        ...(typeof x.admin_change_approvals === "number" ? { admin_change_approvals: x.admin_change_approvals } : {}),
      })),
  };
}

function withLastTool(items: readonly ChatItem[], gen: number, pick: (t: ToolItem) => boolean, change: (t: ToolItem) => ToolItem): ChatItem[] | null {
  for (let i = items.length - 1; i >= 0; i--) {
    const it = items[i];
    // A call of an earlier session is never paired with this session's result.
    if (it.kind === "tool" && it.gen === gen && pick(it)) {
      const next = items.slice();
      next[i] = change(it);
      return next;
    }
  }
  return null;
}

/** Folds events, in seq order, into what the screen shows. A pure function: the same events give the same state. */
export function foldEvents(state: ComposerState, events: readonly AssistantEvent[]): ComposerState {
  let s = state;
  for (const ev of events) {
    if (ev.seq <= s.lastSeq) continue;
    const p = ev.payload ?? {};
    s = { ...s, lastSeq: ev.seq };
    switch (ev.kind) {
      case "user_message":
        s = { ...s, items: [...s.items, { kind: "user", gen: s.gen, seq: ev.seq, text: str(p, "text") }] };
        break;
      case "text": {
        const last = s.items[s.items.length - 1];
        // The relay posts a turn's text in pieces: consecutive pieces are one message.
        s =
          last && last.kind === "assistant" && last.gen === s.gen
            ? { ...s, items: [...s.items.slice(0, -1), { ...last, text: last.text + str(p, "text") }] }
            : { ...s, items: [...s.items, { kind: "assistant", gen: s.gen, seq: ev.seq, text: str(p, "text") }] };
        break;
      }
      case "tool_call":
        s = {
          ...s,
          items: [...s.items, { kind: "tool", gen: s.gen, seq: ev.seq, name: str(p, "name"), args: str(p, "input", "args", "arguments", "summary"), result: "", ok: null, dryRun: null }],
        };
        break;
      case "tool_result": {
        const name = str(p, "name");
        const ok = typeof p.ok === "boolean" ? p.ok : null;
        const result = str(p, "summary", "result", "output");
        const next = withLastTool(s.items, s.gen, (t) => t.name === name && t.result === "" && t.ok === null, (t) => ({ ...t, result, ok }));
        s = { ...s, items: next ?? [...s.items, { kind: "tool", gen: s.gen, seq: ev.seq, name, args: "", result, ok, dryRun: null }] };
        break;
      }
      case "tool_record": {
        const name = str(p, "name");
        const dryRun = typeof p.dry_run === "boolean" ? p.dry_run : null;
        const next = withLastTool(s.items, s.gen, (t) => t.name === name && t.dryRun === null, (t) => ({ ...t, dryRun }));
        if (next) s = { ...s, items: next };
        break;
      }
      case "state": {
        const st = str(p, "state");
        // The files wait while the session is fetching; any other state is the session moving on from them.
        if (st !== "fetching" && s.buildFiles) s = { ...s, buildFiles: null };
        if (st === "ready") s = { ...s, ready: true, providerError: false };
        else if (st === "idle" || st === "ended") s = { ...s, ended: true };
        break;
      }
      case "notice": {
        const n = str(p, "notice");
        if (n === "provider_error") s = { ...s, providerError: true };
        else if (n === "idle") s = { ...s, ended: true };
        break;
      }
      case "error":
        if (str(p, "code") === "tools_unavailable") s = { ...s, toolsUnavailable: true };
        break;
      case "proposal":
        s = { ...s, proposal: proposalOf(p) };
        break;
      case "build_files":
        s = { ...s, buildFiles: buildFilesOf(p) };
        break;
      case "person_edit": {
        const fields = fieldsOf(p.changed);
        if (fields.length > 0) s = { ...s, items: [...s.items, { kind: "system", gen: s.gen, seq: ev.seq, fields }] };
        break;
      }
      case "turn_end":
        s = { ...s, turns: [...s.turns, { gen: s.gen, seq: ev.seq, usage: usageOf(p) }] };
        break;
      case "suggestion":
        s = {
          ...s,
          suggestion: {
            promptDigest: str(p, "prompt_digest"),
            outputDigest: str(p, "output_digest"),
            tools: Array.isArray(p.tools) ? p.tools.filter((t): t is string => typeof t === "string") : [],
          },
        };
        break;
    }
  }
  return s;
}
