/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The mount points on a change's own page, filled with the assistant for the person reading the change, the replay against past runs and
// the chip for a change drafted with AI. The page imports these and lays them out; none of its own layout lives here.
// This file holds no copy: every string is in the components it renders.
import * as React from "react";
import { Sparkles } from "lucide-react";
import type { GovernanceChange } from "../../../lib/types";
import { Button } from "../../ui/button";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { DraftedWithAiChip } from "./drafted-with-ai-chip";
import { ReviewAssistantPanel } from "./review-assistant-panel";
import { ReviewReplayPanel } from "./review-replay-panel";

type SlotProps = { change: GovernanceChange };

// The page's wide grid has a third track, after the approvals panel, for the assistant.
export const REVIEW_ASSISTANT_COLUMN = true;

/**
 * The third column beside the approvals panel. It holds one closed card until the person presses its button, and asks
 * nothing of the server before that.
 */
export function ReviewAssistantColumn({ change }: SlotProps) {
  const [opened, setOpened] = React.useState(false);
  return (
    <div data-testid="review-assistant-column" className="min-w-0">
      {opened ? (
        <ReviewAssistantPanel change={change} />
      ) : (
        <div className="flex flex-col gap-3 rounded-xl border border-border bg-card p-3.5">
          <h3 className="flex items-center gap-2 text-base font-medium text-foreground">
            <Sparkles aria-hidden="true" className="size-4 text-primary" />
            {T.REVIEW_TITLE}
          </h3>
          <Button type="button" variant="outline" size="sm" className="self-start" onClick={() => setOpened(true)}>
            {T.REVIEW_OPEN}
          </Button>
        </div>
      )}
    </div>
  );
}

// The page says which layout it is in on its own root (data-layout, "tabs" or "stacked"), measured from the page's own
// width. The button follows that, not the window: a wide window can hold a narrow page, which has no column.
function useStackedPage(marker: React.RefObject<HTMLElement | null>): boolean {
  const [stacked, setStacked] = React.useState(true);
  React.useLayoutEffect(() => {
    const page = marker.current?.closest("[data-layout]") ?? null;
    if (!page) return;
    const read = () => setStacked(page.getAttribute("data-layout") !== "tabs");
    read();
    const watch = new MutationObserver(read);
    watch.observe(page, { attributes: true, attributeFilter: ["data-layout"] });
    return () => watch.disconnect();
  }, [marker]);
  return stacked;
}

/**
 * The header's button that opens the assistant over the page. It shows only where the page has no column. The panel
 * is made when the button is first pressed and stays mounted, hidden, once it is closed, so closing the sheet does not
 * end the conversation.
 */
export function ReviewAssistantSheetButton({ change }: SlotProps) {
  const marker = React.useRef<HTMLSpanElement>(null);
  const stacked = useStackedPage(marker);
  const [opened, setOpened] = React.useState(false);
  const [open, setOpen] = React.useState(false);
  return (
    <>
      <span ref={marker} hidden />
      {stacked && (
        <Button
          type="button"
          variant="outline"
          size="sm"
          onClick={() => {
            setOpened(true);
            setOpen(true);
          }}
        >
          <Sparkles aria-hidden="true" className="size-4" />
          {T.REVIEW_TITLE}
        </Button>
      )}
      {stacked && opened && (
        <div
          role="dialog"
          aria-modal="true"
          aria-label={T.REVIEW_TITLE}
          hidden={!open}
          data-testid="review-assistant-sheet"
          className={open ? "fixed inset-0 z-50 flex flex-col gap-3 overflow-y-auto bg-background p-4" : "hidden"}
        >
          <div>
            <Button type="button" variant="outline" size="sm" onClick={() => setOpen(false)}>
              {T.REVIEW_CLOSE}
            </Button>
          </div>
          <ReviewAssistantPanel change={change} />
        </div>
      )}
    </>
  );
}

/** Directly under the impact section, in the Impact tab and in the stacked order. */
export function ReviewReplaySlot({ change }: SlotProps) {
  return <ReviewReplayPanel change={change} />;
}

/** In the header beside the kind, operation and target. */
export function ReviewHeaderChip({ change }: SlotProps) {
  return <DraftedWithAiChip change={change} />;
}
