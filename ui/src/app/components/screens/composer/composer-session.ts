/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A composer chat's session from Start to its end, in one place: whether the chat may still write to it, whether its
// events are still read, why it ended, and whether End still owes the server a stop. Every way a session ends goes
// through `signal`, so no path ends it differently from another.
import { HttpError } from "../../../lib/api/core";

/**
 * live:    the chat writes to the session (Send, the draft's edit posts, a Try again's carry) and reads its events.
 * closing: the session ended. Nothing more is written to it; its events are read until the last one is in.
 * over:    nothing more is written or read.
 */
export type Life = "live" | "closing" | "over";

/**
 * ended:   the session can take nothing more. Its own end event (state ended or idle, notice idle or
 *          provider_error, error tools_unavailable), a poll page that says ended (full or not), End's answer, and a
 *          terminal answer from any of its routes (`isTerminalAnswer`).
 * drained: everything the session holds has been read: the stream read its end event, the poll read a short page
 *          (or one that moved nothing) of an ended session, or a read was answered as for a session that is gone.
 * left:    the screen lets the session go: Try again, Start again, another address, or leaving the screen.
 */
export type Signal = "ended" | "drained" | "left";

// The transition table. A move out of live retires every write at once, in the handler that saw the signal; a move
// to over stops the reads. Nothing moves back: a new session is a new lifecycle.
//
//   life     | ended    | drained | left
//   ---------+----------+---------+------
//   live     | closing  | over    | over
//   closing  | closing  | over    | over
//   over     | over     | over    | over
const TABLE: Readonly<Record<Life, Readonly<Record<Signal, Life>>>> = {
  live: { ended: "closing", drained: "over", left: "over" },
  closing: { ended: "closing", drained: "over", left: "over" },
  over: { ended: "over", drained: "over", left: "over" },
};

export const nextLife = (life: Life, signal: Signal): Life => TABLE[life][signal];

/**
 * Whether an answer from one of the session's routes (a message, an edit, End, the poll) says the session can take
 * nothing more (internal/api/assistant_session.go): 404 assistant_session_not_found, which every route answers for an
 * erased session since erasure replaces its principal; 403 assistant_role_denied; and every 409 but
 * assistant_build_files_pending, which a session still fetching its build files answers while it waits for the person
 * to confirm them. That session is live.
 */
export function isTerminalAnswer(e: unknown): boolean {
  if (!(e instanceof HttpError)) return false;
  if (e.reason === "assistant_session_not_found" || e.reason === "assistant_role_denied") return true;
  return e.status === 409 && e.reason !== "assistant_build_files_pending";
}

/** What a lifecycle does as it moves; each runs at most once. */
export interface LifecycleEffects {
  /** Leaving live: nothing more is written (the edit queue lets go of the session). */
  retire: () => void;
  /** Reaching over: the reads stop. */
  stopReads: () => void;
  /** After any change, so the screen shows it. */
  changed: () => void;
}

/** One session's lifecycle. `Why` is the screen's reading of the server's reason for an end. */
export class SessionLifecycle<Why> {
  life: Life = "live";
  /** The server's reason, kept from the answer that ended the session while it was live; null for any other end. */
  why: Why | null = null;
  /** End's request failed: the server has not said the run stopped, and End asks again, since a repeated End retries the stop. */
  endFailed: string | null = null;

  constructor(
    readonly id: string,
    private readonly effects: LifecycleEffects,
  ) {}

  get writable(): boolean {
    return this.life === "live";
  }

  signal(signal: Signal, why: Why | null = null): void {
    const from = this.life;
    const to = nextLife(from, signal);
    if (to === from) return;
    this.life = to;
    if (from === "live") {
      this.why = why;
      this.effects.retire();
    }
    if (to === "over") this.effects.stopReads();
    this.effects.changed();
  }

  /** End's answer: null once the server took it, else the sentence for its failure. */
  endAnswered(failure: string | null): void {
    if (this.endFailed === failure) return;
    this.endFailed = failure;
    this.effects.changed();
  }
}
