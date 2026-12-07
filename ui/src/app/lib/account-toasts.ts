/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Notifications that name a person (an email, a principal) belong to the sign-in that posted them. Sonner's store is
// a module singleton that the sign-in gate shares, so signing out must not leave them for the next person, and an
// action that finishes after the sign-out must not post one. An action takes the generation when it starts; sign-out
// ends the generation and dismisses what it showed.
import { toast } from "sonner";

let generation = 0;
const shown = new Set<string | number>();
// True from the start of a sign-out until its logout settles. The old account's screen is still on and still
// interactive in that window, and what it starts must not post.
let signingOut = false;

/** The sign-in generation an account-scoped action starts under. */
export const signInGeneration = (): number => generation;

/** Posts an account-scoped notification, unless the sign-in the action started under has ended. */
export function accountToast(kind: "success" | "error" | "info" | "warning", message: string, startedUnder: number, options?: { description?: string }): void {
  if (signingOut || startedUnder !== generation) return;
  const id = options ? toast[kind](message, options) : toast[kind](message);
  if (id !== undefined) shown.add(id);
}

/** Sign-out starts: dismiss every account-scoped notification and end the generation, so a late completion posts nothing. */
export function clearAccountToasts(): void {
  generation++;
  for (const id of shown) toast.dismiss(id);
  shown.clear();
}

/** A sign-out begins: as clearAccountToasts, and no account-scoped notification posts until endSignOut. */
export function beginSignOut(): void {
  clearAccountToasts();
  signingOut = true;
}

/** The logout has settled and the sign-in gate is next: dismiss every notification, tracked or not, so nothing from
 *  the old account survives onto it. A notice that names no one posts after this, as the sign-out failure one does.
 *  The generation advances again, so a token an action took while the logout was out (after beginSignOut's bump)
 *  no longer matches and its late result posts nothing. */
export function endSignOut(): void {
  signingOut = false;
  generation++;
  toast.dismiss();
}
