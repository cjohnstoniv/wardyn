/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A `user` audience matches a person by their sign-in id (principal) or email, never by a name shown on a page
// (internal/api capabilitySubjects). The adder resolves what an admin typed to the principal of the one person in
// People it names, so the saved row is the one a run compares. Anything else is saved as typed, and the server's
// availability warnings say when it matches no one.
import { people } from "../../lib/api/people";

// types.CanonicalUserSubject: trimmed, and lowercased only when every character is ASCII.
export const canonicalUserSubject = (s: string): string => {
  const t = s.trim();
  return [...t].every((c) => c.charCodeAt(0) < 128) ? t.toLowerCase() : t;
};

/** The principal to store for what was typed: the typed value when it is someone's principal, the owner's
 *  principal when it is exactly one person's email, else the typed value. People unreadable keeps it as typed. */
export async function resolveUserSubject(typed: string): Promise<string> {
  const want = canonicalUserSubject(typed);
  const byEmail = new Set<string>();
  try {
    let cursor: string | undefined;
    do {
      const page = await people.list({ limit: 200, cursor, q: typed.trim() });
      if (page.people.some((p) => canonicalUserSubject(p.principal) === want)) return typed.trim();
      for (const p of page.people) if (p.email && canonicalUserSubject(p.email) === want) byEmail.add(p.principal);
      cursor = page.next_cursor;
    } while (cursor);
  } catch {
    return typed.trim();
  }
  return byEmail.size === 1 ? [...byEmail][0] : typed.trim();
}
