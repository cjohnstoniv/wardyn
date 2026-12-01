/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The User adder's People search: what is typed searches GET /people (principal or email prefix, either case), each
// match is listed by its email and sign-in id, and the one the admin picks is what Add saves, by sign-in id
// (principal), the value a run is matched on (internal/api capabilitySubjects). Two people with one email are both
// listed. Nothing typed is resolved to a person on its own: with nobody picked, Add saves the text as typed.
import * as React from "react";
import { people } from "../../lib/api/people";
import { AVAILABILITY_PEOPLE as P } from "../../lib/availability-people-copy";

export type PickedPerson = { principal: string; email: string };

// A search waits this long after the last keystroke, and needs this many characters.
const SEARCH_DELAY_MS = 200;
const SEARCH_MIN = 2;
const SEARCH_LIMIT = 10;

export function PersonPicker({
  query,
  picked,
  onPick,
  disabled,
}: {
  query: string;
  picked: PickedPerson | null;
  onPick: (p: PickedPerson) => void;
  disabled?: boolean;
}) {
  const [found, setFound] = React.useState<PickedPerson[]>([]);
  const q = query.trim();
  React.useEffect(() => {
    if (q.length < SEARCH_MIN) {
      setFound([]);
      return;
    }
    let live = true;
    const timer = setTimeout(() => {
      people.list({ q, limit: SEARCH_LIMIT }).then(
        (page) => live && setFound(page.people.map((p) => ({ principal: p.principal, email: p.email ?? "" }))),
        // People unreadable: no list, and Add still saves what was typed.
        () => live && setFound([]),
      );
    }, SEARCH_DELAY_MS);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [q]);

  if (picked) {
    return (
      <p role="status" className="text-meta text-foreground" data-testid="availability-picked">
        {P.PICKED(picked.email, picked.principal)}
      </p>
    );
  }
  if (!q) return null;
  return (
    <div className="space-y-1">
      {found.length > 0 && (
        <ul aria-label={P.PEOPLE_LABEL} className="flex flex-col gap-1">
          {found.map((p) => (
            <li key={p.principal}>
              <button
                type="button"
                disabled={disabled}
                onClick={() => onPick(p)}
                className="w-full rounded-md border border-border px-2 py-1 text-left text-xs outline-none hover:enabled:border-border-strong focus-visible:ring-[3px] focus-visible:ring-ring disabled:opacity-50"
              >
                {P.PERSON_OPTION(p.email, p.principal)}
              </button>
            </li>
          ))}
        </ul>
      )}
      <p className="text-meta text-muted-foreground">{P.TYPED}</p>
    </div>
  );
}
