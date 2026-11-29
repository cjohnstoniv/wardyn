/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The stamp under one answer: made for the person reading, by which provider, and when. The provider is the one the
// session's own creation answer named, kept with that session; the available provider can change after a session
// starts, so availability never names it. The time is the end of the turn that gave the answer.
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
  /** The provider named by this session's creation answer. */
  provider: string;
  /** The matched turn_end's created_at. */
  at: string;
}

export function ReviewAssistantStamp({ provider, at }: ReviewAssistantStampProps) {
  return (
    <p data-testid="review-assistant-stamp" className="text-meta text-muted-foreground">
      {T.REVIEW_STAMP(provider, relativeTime(at))}
    </p>
  );
}
