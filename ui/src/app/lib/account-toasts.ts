/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Notifications that name a person (an email, a principal) belong to the sign-in that posted them. Sonner's store is
// a module singleton that the sign-in gate shares, so signing out must not leave them for the next person, and an
// action that finishes after the sign-out must not post one. An action takes the generation when it starts; sign-out
// ends the generation and dismisses what it showed.
//
// Every other notification goes through `toast` below, which is sonner's own with one guard: from the start of a
// sign-out until the next sign-in nothing posts, so a late completion of the old account's action cannot land on the
// sign-in gate. Importing sonner's `toast` anywhere else skips that guard (the importer scan in account-toasts.test.ts keeps the importers to
// this file and the Toaster).
import { toast as sonnerToast } from "sonner";

let generation = 0;
const shown = new Set<string | number>();
// True from the start of a sign-out (or once the gate is what shows) until a sign-in is next: the signed-in screens'
// notifications name a person who is no longer signed in.
let gateUp = false;
// True from the start of a sign-out until its logout settles. The old account's screen is still on and still
// interactive in that window, and what it starts must not post.
let signingOut = false;

const GUARDED = new Set<string | symbol>(["success", "error", "info", "warning", "message", "loading", "custom", "promise"]);

/** sonner's `toast`, posting nothing while the sign-in gate is up (see the header). Its dismiss and the rest pass through. */
export const toast: typeof sonnerToast = new Proxy(sonnerToast, {
  apply: (target, thisArg, args: unknown[]) => (gateUp ? undefined : Reflect.apply(target, thisArg, args)),
  get: (target, key, receiver) => {
    const member: unknown = Reflect.get(target, key, receiver);
    if (!GUARDED.has(key) || typeof member !== "function") return member;
    return (...args: unknown[]) => (gateUp ? undefined : Reflect.apply(member, target, args));
  },
});

/** The sign-in gate is (or is not) what the person sees: a signed-out gate takes no notification from a signed-in screen. */
export function setSignInGate(up: boolean): void {
  gateUp = up;
}

/** A notice that names no one and is meant for the gate (the sign-out failure one): posted even while the gate is up. */
export function gateNotice(message: string, options?: { description?: string }): void {
  sonnerToast.error(message, options);
}

/** The sign-in generation an account-scoped action starts under. */
export const signInGeneration = (): number => generation;

/** Posts an account-scoped notification, unless the sign-in the action started under has ended. */
export function accountToast(kind: "success" | "error" | "info" | "warning", message: string, startedUnder: number, options?: { description?: string }): void {
  if (signingOut || startedUnder !== generation) return;
  const id = options ? sonnerToast[kind](message, options) : sonnerToast[kind](message);
  if (id !== undefined) shown.add(id);
}

/** Sign-out starts: dismiss every account-scoped notification and end the generation, so a late completion posts nothing. */
export function clearAccountToasts(): void {
  generation++;
  for (const id of shown) sonnerToast.dismiss(id);
  shown.clear();
}

/** A sign-out begins: as clearAccountToasts, and no account-scoped notification posts until endSignOut. */
export function beginSignOut(): void {
  clearAccountToasts();
  signingOut = true;
  gateUp = true;
}

/** The logout has settled and the sign-in gate is next: dismiss every notification, tracked or not, so nothing from
 *  the old account survives onto it. A notice that names no one posts after this, as the sign-out failure one does.
 *  The generation advances again, so a token an action took while the logout was out (after beginSignOut's bump)
 *  no longer matches and its late result posts nothing. */
export function endSignOut(): void {
  signingOut = false;
  generation++;
  sonnerToast.dismiss();
}
