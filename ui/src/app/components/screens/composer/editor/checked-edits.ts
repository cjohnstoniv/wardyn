/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Which fields the person changed have had the server's checks answer since: the chat says "Checked again" for a
// change only then. The editor writes it, the chat reads it, and it belongs to the session so a closed draft sheet
// does not lose it. A page that was reloaded knows nothing, so it never claims a check it did not see.
import * as React from "react";

const NONE: ReadonlySet<string> = new Set();
const checked = new Map<string, ReadonlySet<string>>();
const listeners = new Set<() => void>();

const same = (a: ReadonlySet<string>, b: ReadonlySet<string>) => a.size === b.size && [...a].every((f) => b.has(f));

/** Sets the fields whose latest change the checks have answered for. */
export function setChecked(session: string, fields: Iterable<string>): void {
  const next = new Set(fields);
  if (same(checked.get(session) ?? NONE, next)) return;
  checked.set(session, next);
  listeners.forEach((l) => l());
}

const subscribe = (l: () => void) => {
  listeners.add(l);
  return () => {
    listeners.delete(l);
  };
};

// Which change each field last had and which change the last answer was for, kept here so a reopened draft sheet does
// not reset them: a field is "checked again" once an answer for a change at or after its latest one has come.
interface Clock {
  tick: number;
  changedAt: Record<string, number>;
  answeredAt: number;
}
const clocks = new Map<string, Clock>();
const clockOf = (session: string): Clock => {
  let c = clocks.get(session);
  if (!c) {
    c = { tick: 0, changedAt: {}, answeredAt: 0 };
    clocks.set(session, c);
  }
  return c;
};
const publish = (session: string, c: Clock) => setChecked(session, Object.keys(c.changedAt).filter((f) => c.changedAt[f] <= c.answeredAt));

/** The person changed the field: it is not checked again until an answer for this change or a later one comes. */
export function noteChange(session: string, field: string): void {
  const c = clockOf(session);
  c.changedAt[field] = c.tick += 1;
  publish(session, c);
}

/** The session's clock now: the change a check asked for at this moment will be answering for. */
export const tickOf = (session: string): number => clocks.get(session)?.tick ?? 0;

/**
 * The checks answered for every change up to `tick`. A session with no clock has no change to answer for, and one
 * released while the check was out is not made again.
 */
export function noteAnswer(session: string, tick: number): void {
  const c = clocks.get(session);
  if (!c) return;
  c.answeredAt = Math.max(c.answeredAt, tick);
  publish(session, c);
}

/** The session is gone (releaseKept): its checked fields and clock go with it. */
export function releaseChecked(session: string): void {
  const had = checked.delete(session);
  clocks.delete(session);
  if (had) listeners.forEach((l) => l());
}

/** For tests: whether anything is kept for the session. */
export const checksKept = (session: string): boolean => checked.has(session) || clocks.has(session);

/** The session's fields whose latest change has been checked again. */
export function useChecked(session?: string): ReadonlySet<string> {
  return React.useSyncExternalStore(subscribe, () => (session ? checked.get(session) ?? NONE : NONE));
}
