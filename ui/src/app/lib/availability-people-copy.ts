/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// "Available to" lines about a person entry: the People search under the User adder, what Add will save, a
// creation form's draft add, and the server's warnings about an entry no one can match (GET
// /permissions/availability `warnings`). Kept apart from availability-copy.ts, whose strings are frozen by the
// canon. Pure TS.
export const AVAILABILITY_PEOPLE = {
  PEOPLE_LABEL: "People in Wardyn matching what you typed",
  PERSON_OPTION: (email: string, principal: string) => (email ? `${email} · sign-in id ${principal}` : `Sign-in id ${principal}`),
  PICKED: (email: string, principal: string) =>
    `Add gives access to ${email || principal}, sign-in id ${principal}. Runs match people by sign-in id.`,
  TYPED: "Pick a person above, or Add saves exactly what you typed.",
  DRAFT_ADDED: "Added here. Nothing is saved until you save the form.",
  WARN: {
    unknown_person: (subject: string) =>
      `No one in Wardyn has the sign-in id or email ${subject}, so this entry matches no one unless they haven't signed in yet.`,
    unverified_email: (subject: string) =>
      `${subject} is an email address, and this deployment doesn't trust sign-in emails for access, so this entry matches no one.`,
    email_unconfirmed: (subject: string) =>
      `${subject} matches a directory address; no sign-in has confirmed this person uses it.`,
    several_people: (subject: string) => `${subject} matches more than one person in Wardyn, and gives all of them access.`,
  },
  FIND: "Find the person",
} as const;
