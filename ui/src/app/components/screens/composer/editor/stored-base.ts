/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What a template draft started from: the revision it read and the body it is laid over. Kept per session and template,
// so a reopened draft sheet sends the revision the draft began on (or last saved), and carried into the session that takes over (Try
// again), so a template saved since still answers with today's conflict instead of being overwritten.
import * as React from "react";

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

const saving = new Map<string, Promise<void>>();

// What changed is said to the editors and save bars on screen: one shown again (the phone's draft sheet) reads a save's
// answer and the save still under way, both of which outlive the one that was hidden.
const listeners = new Set<() => void>();
const changed = () => {
  for (const l of listeners) l();
};
const subscribe = (l: () => void) => {
  listeners.add(l);
  return () => {
    listeners.delete(l);
  };
};

export function keepStarted(session: string, id: string, value: Started): void {
  started.set(keyOf(session, id), value);
  changed();
}

/** What the session's draft of a template started from, kept up to date while it is on screen. */
export const useStarted = (session: string | undefined, id: string): Started | undefined =>
  React.useSyncExternalStore(subscribe, () => (session ? started.get(keyOf(session, id)) : undefined));

/** Whether a template save of the session's draft is under way: another waits for it, from any editor shown. */
export const useTemplateSaving = (session: string | undefined): boolean => React.useSyncExternalStore(subscribe, () => !!session && saving.has(session));

/**
 * A template save of the session's draft is under way until `work` settles, its answer kept (keepStarted) by then. One
 * save at a time: false, with nothing marked, when one is under way already.
 */
export function savingTemplate(session: string, work: Promise<void>): boolean {
  if (saving.has(session)) return false;
  const done: Promise<void> = work.finally(() => {
    if (saving.get(session) === done) saving.delete(session);
    changed();
  });
  saving.set(session, done);
  changed();
  return true;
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
  changed();
}

/** The session's drafts are no longer needed: what they started from is dropped. */
export function releaseStarted(session: string): void {
  const prefix = `${session}:`;
  for (const key of [...started.keys()]) if (key.startsWith(prefix)) started.delete(key);
  changed();
}
