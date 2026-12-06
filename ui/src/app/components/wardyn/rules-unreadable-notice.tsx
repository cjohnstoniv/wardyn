/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The notice for a request whose approval rules cannot be read: what is wrong, that the choice is capped at Once, and
// what to do. `note` adds the line saying what the plain Approve does.
import { RULES_UNREADABLE } from "./copy/approvals";

export function RulesUnreadableNotice({ note, className }: { note?: string; className?: string }) {
  return (
    <div className={className} data-testid="rules-unreadable-notice">
      <div className="text-meta font-medium text-foreground">{RULES_UNREADABLE.NOTICE_TITLE}</div>
      <div className="text-meta text-muted-foreground">{RULES_UNREADABLE.NOTICE_BODY}</div>
      {note && <div className="text-meta text-muted-foreground">{note}</div>}
    </div>
  );
}
