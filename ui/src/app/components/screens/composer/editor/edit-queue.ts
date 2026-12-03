/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The person's edits to a session's draft, posted one at a time. Each post carries the whole draft, so an older one
// stored after a newer one would bring back what was discarded: while one is in flight the latest draft waits, with
// every field that changed since the last one sent. The queue belongs to the session, never to the editor on screen,
// so closing and opening the draft sheet cannot start a second line, and a caller (the chat) can wait for it to drain.
import { assistant } from "../../../../lib/api/assistant";
import { getErrorMessage } from "../../../../lib/format";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { isTerminalAnswer } from "../composer-session";

interface Pending {
  draft: Record<string, unknown>;
  changed: Map<string, string>;
}
interface Line {
  busy: boolean;
  next: Pending | null;
  /** The sentence for the last post that failed, until a later one is taken; whichever editor is open for the session shows it. */
  failure: string | null;
  /** The draft of the post that failed, sent again when a caller waits for the session's edits. */
  retry: Pending | null;
  listeners: Set<(failure: string | null) => void>;
  /** The failed draft's send again, while it runs: a caller that comes meanwhile waits for its answer and starts none. */
  retrying: Promise<string | null> | null;
  /** Settles when nothing is in flight and nothing waits. */
  drained: Promise<void>;
  drain: () => void;
}

const lines = new Map<string, Line>();
// Sessions that are over. An edit or a wait for one of them never makes its line again: a post still in flight when the
// session ended may fail afterwards, and nothing here may bring the queue back to retry against a session that is gone.
// The mark lasts as long as the session: until the screen lets it go (forgetEdits) and the last callback still out for
// it (holds) settles, so finished sessions leave nothing behind.
const released = new Map<string, { forgotten: boolean }>();
const holds = new Map<string, number>();

function hold(id: string): void {
  holds.set(id, (holds.get(id) ?? 0) + 1);
}

function unhold(id: string): void {
  const n = (holds.get(id) ?? 1) - 1;
  if (n > 0) {
    holds.set(id, n);
    return;
  }
  holds.delete(id);
  if (released.get(id)?.forgotten) released.delete(id);
}

// Told, with the server's answer, when a post is answered as one for a session that can take none
// (composer-session.ts, isTerminalAnswer), so the screen ends the chat as it does for any other end, with its reason.
// Sending again cannot succeed, so that answer is not a failure to retry.
const endings = new Set<(id: string, answer: unknown) => void>();
export function onEditsEnded(listener: (id: string, answer: unknown) => void): () => void {
  endings.add(listener);
  return () => endings.delete(listener);
}

/**
 * The session is over: its queue, with any failure it holds, goes with it, an editor still showing that failure
 * clears it (the chat says the session ended), and a caller already waiting is answered at once.
 */
export function releaseEdits(id: string): void {
  const line = lines.get(id);
  if (!released.has(id)) released.set(id, { forgotten: false });
  lines.delete(id);
  if (line) {
    settle(line, null);
    line.drain();
  }
}

/**
 * The screen has let the session go for good: it is released, and its mark goes once no callback is still out for it,
 * which until then still finds it over.
 */
export function forgetEdits(id: string): void {
  releaseEdits(id);
  const mark = released.get(id);
  if (mark) mark.forgotten = true;
  if (!holds.has(id)) released.delete(id);
}

/** For tests: every line and every released mark gone, as in a new page. */
export function resetEdits(): void {
  lines.clear();
  released.clear();
  holds.clear();
  endings.clear();
}

/** For tests: how many sessions the queue still keeps anything for. */
export const editsKept = (): number => new Set([...lines.keys(), ...released.keys(), ...holds.keys()]).size;

/** Whether the session is over (releaseEdits): a save that was waiting for it sends nothing. */
export const editsReleased = (id: string): boolean => released.has(id);

/** Whether the session has a line: one that is posting, waiting, holding a failure or watched. */
export const hasLine = (id: string): boolean => lines.has(id);

function forgetIfIdle(id: string, line: Line): void {
  if (!line.busy && !line.failure && line.listeners.size === 0 && lines.get(id) === line) lines.delete(id);
}

function settle(line: Line, failure: string | null): void {
  line.failure = failure;
  line.listeners.forEach((l) => l(failure));
}

function lineOf(id: string): Line {
  let line = lines.get(id);
  if (!line) {
    line = { busy: false, next: null, failure: null, retry: null, retrying: null, listeners: new Set(), drained: Promise.resolve(), drain: () => undefined };
    lines.set(id, line);
  }
  return line;
}

function send(id: string, line: Line, queued: Pending): void {
  // A field whose post failed is named again by the next post, until a post that names it is taken: the server builds
  // the assistant's next turn from the fields a taken post names.
  const p: Pending = { draft: queued.draft, changed: new Map([...(line.retry?.changed ?? []), ...queued.changed]) };
  line.busy = true;
  hold(id);
  assistant
    .postEdits(id, { draft: p.draft, changed: [...p.changed].map(([field, value]) => ({ field, value })) })
    .then(() => {
      if (released.has(id)) return;
      line.retry = null;
      settle(line, null);
    })
    .catch((e: unknown) => {
      if (released.has(id)) return;
      if (isTerminalAnswer(e)) {
        releaseEdits(id);
        endings.forEach((l) => l(id, e));
        return;
      }
      line.retry = p;
      settle(line, getErrorMessage(e));
    })
    .finally(() => {
      const next = line.next;
      line.next = null;
      if (next && !released.has(id)) send(id, line, next);
      else {
        line.busy = false;
        line.drain();
        forgetIfIdle(id, line);
      }
      unhold(id);
    });
}

/** Posts the draft and the fields that changed. A failure is kept on the session's line, see `onEditFailure`. */
export function postEdit(id: string, draft: Record<string, unknown>, changed: Map<string, string>): void {
  if (released.has(id)) return;
  const line = lineOf(id);
  if (line.busy) {
    line.next = { draft, changed: new Map([...(line.next?.changed ?? []), ...changed]) };
    return;
  }
  line.drained = new Promise<void>((done) => (line.drain = done));
  send(id, line, { draft, changed });
}

/** Tells `listener` the session's last edit failure now and whenever it changes, whichever editor posted it. Returns the way to stop. */
export function onEditFailure(id: string, listener: (failure: string | null) => void): () => void {
  if (released.has(id)) {
    listener(null);
    return () => undefined;
  }
  const line = lineOf(id);
  line.listeners.add(listener);
  listener(line.failure);
  return () => {
    line.listeners.delete(listener);
    forgetIfIdle(id, line);
  };
}

/**
 * Resolves once every edit the session has been given is posted, with the sentence for the last post's failure, or
 * null when it was taken (or none was made). A post that had failed is sent again, once, and the answer is that
 * attempt's: a refusal that has passed does not stop the caller, and one that has not is said.
 */
export async function flushEdits(id: string): Promise<string | null> {
  hold(id);
  try {
    return await flushHeld(id);
  } finally {
    unhold(id);
  }
}

async function flushHeld(id: string): Promise<string | null> {
  if (released.has(id)) return T.ENDED;
  const line = lines.get(id);
  if (!line) return null;
  for (;;) {
    // Callers that wait together (Save and Send) share the one send again: one that comes while it runs takes its answer.
    if (line.retrying) return line.retrying;
    await line.drained;
    if (released.has(id)) return T.ENDED;
    // An edit made while this waited is newer than the one that failed, and carries the whole draft and the failed
    // fields itself: the old draft is never sent after it.
    if (line.busy) continue;
    if (line.retrying) return line.retrying;
    if (!line.failure || !line.retry) return line.failure;
    line.retrying = sendAgain(id, line, line.retry);
    return line.retrying;
  }
}

// The failed draft, sent again once, answered when the line next settles.
async function sendAgain(id: string, line: Line, failed: Pending): Promise<string | null> {
  try {
    postEdit(id, failed.draft, failed.changed);
    for (;;) {
      await line.drained;
      if (released.has(id)) return T.ENDED;
      if (!line.busy) return line.failure;
    }
  } finally {
    line.retrying = null;
  }
}

/**
 * Runs `job` (the chat's post) once the session's edits are settled, and in the same turn as the check that the line
 * is idle, so no edit can slip in between: one made meanwhile is waited for first. Resolves with the failure, and
 * runs nothing, when the draft could not be saved.
 */
export async function afterEdits<T>(id: string, job: () => Promise<T>): Promise<{ failure: string } | { value: T }> {
  // Held to the end: the job (a save) checks editsReleased after it awaits.
  hold(id);
  try {
    for (;;) {
      const failure = await flushEdits(id);
      if (failure) return { failure };
      if (!lines.get(id)?.busy) return { value: await job() };
    }
  } finally {
    unhold(id);
  }
}
