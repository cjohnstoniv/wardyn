/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What a template draft started from: the revision it read and the body it is laid over. Kept per session and template,
// so a reopened draft sheet sends the revision the draft began on (or last saved), and carried into the session that takes over (Try
// again), so a template saved since still answers with today's conflict instead of being overwritten.
export interface Started {
  readonly revision: number;
  readonly base: Record<string, unknown>;
  /** A new template's draft once saved: the id the save gave it, so the next save updates that one. */
  readonly id?: string;
}

/** The key a new template's draft is kept under until a save gives it an id. */
export const UNSAVED_TEMPLATE = "new";

const started = new Map<string, Started>();
const keyOf = (session: string, id: string) => `${session}:${id}`;

export const startedFor = (session: string, id: string): Started | undefined => started.get(keyOf(session, id));
export const keepStarted = (session: string, id: string, value: Started): void => void started.set(keyOf(session, id), value);

const saving = new Map<string, Promise<void>>();

/** A template save of the session's draft is under way until `work` settles, its answer kept (keepStarted) by then. */
export function savingTemplate(session: string, work: Promise<void>): void {
  const done: Promise<void> = work.finally(() => {
    if (saving.get(session) === done) saving.delete(session);
  });
  saving.set(session, done);
}

/** The template save under way in the session, settled or not, or null when none is: a session that takes over waits for it. */
export const templateSaveSettled = (session: string): Promise<void> | null => saving.get(session) ?? null;

/** A session takes over from another: it starts from what the first one read, not from what is stored now. */
export function carryStarted(from: string, to: string): void {
  const prefix = `${from}:`;
  for (const [key, value] of [...started]) {
    if (!key.startsWith(prefix)) continue;
    started.delete(key);
    // A new template's draft that a save gave an id goes on under that id: the session that takes over is opened on it.
    const id = key.slice(prefix.length);
    started.set(keyOf(to, id === UNSAVED_TEMPLATE && value.id ? value.id : id), value);
  }
}

/** The session's drafts are no longer needed: what they started from is dropped. */
export function releaseStarted(session: string): void {
  const prefix = `${session}:`;
  for (const key of [...started.keys()]) if (key.startsWith(prefix)) started.delete(key);
}
