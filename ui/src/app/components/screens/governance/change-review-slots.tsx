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
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from "../../ui/sheet";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { DraftedWithAiChip } from "./drafted-with-ai-chip";
import { ReviewAssistantPanel } from "./review-assistant-panel";
import { ReviewReplayPanel } from "./review-replay-panel";

type SlotProps = { change: GovernanceChange };

// The page's wide grid has a third track, after the approvals panel, for the assistant.
export const REVIEW_ASSISTANT_COLUMN = true;

/** The third column beside the approvals panel. */
export function ReviewAssistantColumn({ change }: SlotProps) {
  return (
    <div data-testid="review-assistant-column" className="min-w-0">
      <ReviewAssistantPanel change={change} />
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

/** The header's button that opens the assistant in a sheet. It shows only where the page has no column. */
export function ReviewAssistantSheetButton({ change }: SlotProps) {
  const marker = React.useRef<HTMLSpanElement>(null);
  const stacked = useStackedPage(marker);
  return (
    <>
      <span ref={marker} hidden />
      {stacked && (
        <Sheet>
          <SheetTrigger asChild>
            <Button type="button" variant="outline" size="sm">
              <Sparkles aria-hidden="true" className="size-4" />
              {T.REVIEW_TITLE}
            </Button>
          </SheetTrigger>
          <SheetContent className="w-full gap-0 overflow-y-auto p-0 sm:max-w-[420px]" aria-describedby={undefined}>
            <SheetHeader>
              <SheetTitle className="sr-only">{T.REVIEW_TITLE}</SheetTitle>
            </SheetHeader>
            <div className="p-3">
              <ReviewAssistantPanel change={change} />
            </div>
          </SheetContent>
        </Sheet>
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
