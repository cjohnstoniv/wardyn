/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// "Available to" lines about a person entry: what the adder saved when it resolved an email to a sign-in id, and
// the server's warnings about an entry no one can match (GET /permissions/availability `warnings`). Kept apart from
// availability-copy.ts, whose strings are frozen by the canon. Pure TS.
export const AVAILABILITY_PEOPLE = {
  SAVED_AS: (principal: string, typed: string) => `Saved as ${principal}, the sign-in id of ${typed}. Runs match people by sign-in id.`,
  WARN_UNKNOWN: (subject: string) =>
    `No one in People has the sign-in id or email ${subject}, so this entry matches no one. Remove it and add the person by email or sign-in id, unless they haven't signed in yet.`,
  WARN_UNVERIFIED_EMAIL: (subject: string) =>
    `${subject} is an email address, and this deployment doesn't trust sign-in emails for access, so this entry matches no one.`,
  FIX: (principal: string) => `Use sign-in id ${principal} instead`,
} as const;
