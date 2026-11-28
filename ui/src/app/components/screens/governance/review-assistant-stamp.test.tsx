/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The stamp names the provider the session's own creation answer gave, never the one availability names, and the
// time of the turn_end that ended its answer.
import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { relativeTime } from "../../../lib/format";
import { aheadByHours } from "../../../lib/test-clock";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { answerTime, ReviewAssistantStamp } from "./review-assistant-stamp";

describe("the review assistant's stamp", () => {
  it("shows the session's provider, for you, with the time", () => {
    const at = aheadByHours(-3);
    render(<ReviewAssistantStamp provider="Beta" at={at} />);
    expect(screen.getByTestId("review-assistant-stamp")).toHaveTextContent(T.REVIEW_STAMP("Beta", relativeTime(at)));
  });

  it("takes the time from the turn_end that ends the answer, not another", () => {
    const first = aheadByHours(-5);
    const second = aheadByHours(-1);
    const turnEnds = [
      { seq: 4, created_at: first },
      { seq: 9, created_at: second },
    ];
    expect(answerTime(3, turnEnds)).toBe(first);
    expect(answerTime(6, turnEnds)).toBe(second);
    expect(answerTime(9, turnEnds)).toBeNull();
    render(<ReviewAssistantStamp provider="Beta" at={answerTime(6, turnEnds) as string} />);
    expect(screen.getByTestId("review-assistant-stamp")).toHaveTextContent(relativeTime(second));
    expect(screen.getByTestId("review-assistant-stamp")).not.toHaveTextContent(relativeTime(first));
  });

  it("with no creation answer, shows the time and the fallback line, and names no provider", () => {
    const at = aheadByHours(-2);
    render(<ReviewAssistantStamp at={at} />);
    const stamp = screen.getByTestId("review-assistant-stamp");
    expect(stamp).toHaveTextContent(T.REVIEW_PROVIDER_GONE);
    expect(stamp).toHaveTextContent(relativeTime(at));
    expect(stamp).not.toHaveTextContent("Alpha");
    expect(stamp).not.toHaveTextContent("Beta");
    expect(stamp.textContent).not.toMatch(/^for you/);
  });
});
