/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The stamp under one answer: made for the person reading, by which provider, and when. The provider is the one the
// session's own creation answer named, kept with that session; the available provider can change after a session
// starts, so availability never names it. The time is the end of the turn that gave the answer. After a reload the
// creation answer is gone and no route reads it back, so the stamp says the time and that the provider is not shown.
import { relativeTime } from "../../../lib/format";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";

/** A turn_end event, as much of it as the stamp reads. */
export interface TurnEnd {
  readonly seq: number;
  readonly created_at: string;
}

/** The time the turn ended that gave the answer: the first turn_end after the answer's own seq. */
export function answerTime(answerSeq: number, turnEnds: readonly TurnEnd[]): string | null {
  let best: TurnEnd | null = null;
  for (const t of turnEnds) if (t.seq > answerSeq && (best === null || t.seq < best.seq)) best = t;
  return best ? best.created_at : null;
}

export interface ReviewAssistantStampProps {
  /** The provider named by this session's creation answer; absent once that answer is gone. */
  provider?: string | null;
  /** The matched turn_end's created_at. */
  at: string;
}

export function ReviewAssistantStamp({ provider, at }: ReviewAssistantStampProps) {
  const time = relativeTime(at);
  return (
    <p data-testid="review-assistant-stamp" className="text-meta text-muted-foreground">
      {provider ? (
        T.REVIEW_STAMP(provider, time)
      ) : (
        <>
          <time dateTime={at}>{time}</time> · {T.REVIEW_PROVIDER_GONE}
        </>
      )}
    </p>
  );
}
