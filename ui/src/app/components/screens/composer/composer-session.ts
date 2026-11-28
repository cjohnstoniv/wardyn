/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A composer chat's session from Start to its end, in one place: whether the chat may still write to it, whether its
// events are still read, why it ended, and whether End still owes the server a stop. Every way a session ends goes
// through `signal`, so no path ends it differently from another.
import { HttpError } from "../../../lib/api/core";
import { getErrorMessage } from "../../../lib/format";

// How long a session the screen let go waits after its nth End failure in a row before End is asked again.
const END_AGAIN_MS = (n: number) => Math.min(2000 * 2 ** (n - 1), 60_000);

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
 * drained: everything the session holds has been read: the poll read a short page (or one that moved nothing) the
 *          server answered as an ended session's, or a read was answered as for a session that is gone.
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

/** What a lifecycle does as it moves (retire and stopReads run at most once), and how it asks the server to end. */
export interface LifecycleEffects {
  /** Leaving live: nothing more is written (the edit queue lets go of the session). */
  retire: () => void;
  /** Reaching over: the reads stop. */
  stopReads: () => void;
  /** After any change, so the screen shows it. */
  changed: () => void;
  /** Asks the server to end the session and stop its run (DELETE); asked again, it tries the stop again. */
  askEnd: () => Promise<void>;
}

/** One session's lifecycle. `Why` is the screen's reading of the server's reason for an end. */
export class SessionLifecycle<Why> {
  life: Life = "live";
  /** The server's reason, kept from the answer that ended the session while it was live; null for any other end. */
  why: Why | null = null;
  /** End's request failed: the server has not said the run stopped, and End asks again, since a repeated End retries the stop. */
  endFailed: string | null = null;
  /** End is owed: it was asked for (End, or a live session let go) and no DELETE has been taken yet. */
  endOwed = false;
  private left = false;
  private asking: Promise<unknown> | null = null;
  private failures = 0;

  constructor(
    readonly id: string,
    private readonly effects: LifecycleEffects,
  ) {}

  get writable(): boolean {
    return this.life === "live";
  }

  signal(signal: Signal, why: Why | null = null): void {
    if (signal === "left") this.left = true;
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

  /**
   * Asks the server to end the session, one DELETE at a time: a call while one is out waits for that one's answer.
   * Resolves to null once a DELETE is taken, else to its failure. End stays owed until a DELETE is taken or answered as
   * for a session that is gone, which nothing can end now. Any other failure is said in `endFailed`, where End asks
   * again; once the screen has let the session go, nobody is left to press End, so it is asked again after a wait.
   */
  end(): Promise<unknown> {
    this.endOwed = true;
    this.asking ??= this.effects.askEnd().then(
      () => this.endAnswer(null),
      (e: unknown) => this.endAnswer(e),
    );
    return this.asking;
  }

  private endAnswer(failure: unknown): unknown {
    this.asking = null;
    if (failure === null || isTerminalAnswer(failure)) {
      this.endOwed = false;
      this.failures = 0;
      this.endAnswered(null);
    } else {
      this.endAnswered(getErrorMessage(failure));
      if (this.left) setTimeout(() => this.endOwed && void this.end(), END_AGAIN_MS(++this.failures));
    }
    return failure;
  }

  /** End's answer: null once the server took it, else the sentence for its failure. */
  endAnswered(failure: string | null): void {
    if (this.endFailed === failure) return;
    this.endFailed = failure;
    this.effects.changed();
  }
}
