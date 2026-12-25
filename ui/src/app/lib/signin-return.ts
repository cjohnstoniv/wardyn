/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What a sign-in callback left on the address it returned to ("/?ado_signin=connected" and its like). The landing route
// replaces that address as soon as it knows where to go, and the strip that shows the result is a lazy chunk that may
// load later, so the shell holds the query first and the strip takes its part once.

let held = new URLSearchParams();

/** Keeps the address's query. The shell calls it on its first render, ahead of the landing route's redirect. */
export function holdSignInReturn(): void {
  held = new URLSearchParams(window.location.search);
}

export interface SignInReturn {
  /** The refusal's code; absent when the sign-in connected. */
  reason?: string;
  /** The provider row's uid, "" when the callback names none. */
  uid: string;
}

/** The result under these parameter names, once: it is taken off the address, so a refresh never replays it, and out of
 *  what is held. null when there is none. */
export function takeSignInReturn(params: { done: string; error: string; uid?: string }): SignInReturn | null {
  const url = new URL(window.location.href);
  const query = [url.searchParams, held].find((q) => q.get(params.error) || q.get(params.done) === "connected");
  if (!query) return null;
  const reason = query.get(params.error) || undefined;
  const uid = (params.uid && query.get(params.uid)) || "";
  for (const p of [params.done, params.error, params.uid]) {
    if (!p) continue;
    url.searchParams.delete(p);
    held.delete(p);
  }
  window.history.replaceState(null, "", `${url.pathname}${url.search}${url.hash}`);
  return { reason, uid };
}
