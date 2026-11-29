/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A change drafted in an assistant session says so beside its kind, operation and target. It names who used the
// assistant, never what the assistant concluded, and shows only when the server verified the session
// (drafted_with_session).
import { Sparkles } from "lucide-react";
import type { GovernanceChange } from "../../../lib/types";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { Chip } from "../../wardyn/primitives";

export function DraftedWithAiChip({ change }: { change: GovernanceChange }) {
  if (!change.drafted_with_session) return null;
  return (
    <Chip tone="info" className="gap-1">
      <Sparkles aria-hidden="true" className="size-3" />
      {T.DRAFTED_BY_PROPOSER}
    </Chip>
  );
}
