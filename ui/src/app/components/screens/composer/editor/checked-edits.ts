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

/** The session's fields whose latest change has been checked again. */
export function useChecked(session?: string): ReadonlySet<string> {
  return React.useSyncExternalStore(subscribe, () => (session ? checked.get(session) ?? NONE : NONE));
}
