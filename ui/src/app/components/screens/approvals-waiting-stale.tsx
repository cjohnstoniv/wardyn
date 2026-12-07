/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { DECIDERS_INBOX } from "../wardyn/copy/deciders-inbox";

// useWaitingReads is the state of the Waiting on you reads: their numbering, whether the server cut the list, and
// whether the list on screen is stale, meaning a read failed after the last one that landed, so the cards are the last
// good ones. Only a read newer than the newest that landed can mark the list stale (a late older failure says nothing
// about a list a newer read just refreshed), and only a read that lands clears it. watch wraps one read's answer,
// which resolves true when it landed.
export function useWaitingReads() {
  const waitingAsked = React.useRef(0);
  const waitingLanded = React.useRef(0);
  const [waitingStale, setStale] = React.useState(false);
  const [waitingTruncated, setWaitingTruncated] = React.useState(false); // the server cut the list at its cap
  const watchWaiting = React.useCallback((read: number, answer: Promise<boolean>) => {
    return answer.then(
      (landed) => {
        if (landed) setStale(false);
        return landed;
      },
      (err: unknown) => {
        if (read > waitingLanded.current) setStale(true);
        throw err;
      },
    );
  }, []);
  return { waitingAsked, waitingLanded, waitingStale, waitingTruncated, setWaitingTruncated, watchWaiting };
}

// Over the Waiting cards while the list is stale.
export function WaitingStaleNote() {
  return (
    <div role="status" className="mb-4 flex items-center gap-2 rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2 text-xs text-warning">
      {DECIDERS_INBOX.UNAVAILABLE}
    </div>
  );
}
