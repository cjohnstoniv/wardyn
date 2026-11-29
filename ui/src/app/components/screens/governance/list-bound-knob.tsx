/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A knob a list source keeps (egress_list_bound.go): its entries read-only, the source and revision it holds, and,
// while the source's updates fail, that the last good list stays in force. The failure's class is never shown.
import type { ListBinding } from "../../../lib/api/governance";
import { mediumDate as day, shortTime as clock } from "../../../lib/format";
import { LIST_SOURCE as C } from "../../wardyn/copy/list-sources";
import { Note, noteClass } from "./display";
import { hasReason, looksBroad } from "./domain-reasons";

/** The revision as the mock shows it: its first 12 characters. */
export const shortRevision = (r: string) => r.slice(0, 12);

/** The binding's note lines: kept, last updated, and the failure line while the source fails. */
export function listBindingLines(b: ListBinding): { kept: string; updated: string; failed?: string } {
  const fetched = b.fetched_at;
  const out: { kept: string; updated: string; failed?: string } = {
    kept: C.KEPT(b.source),
    updated: C.UPDATED(C.WHEN(day(fetched), clock(fetched)), shortRevision(b.revision)),
  };
  if (b.failing_since) {
    const since = b.failing_since;
    // The failure's clock alone when it fell on the list's own day; its day too otherwise.
    const at = day(since) === day(fetched) ? clock(since) : C.AT(clock(since), day(since));
    out.failed = C.FAILED(b.source, at, C.AT(clock(fetched), day(fetched)));
  }
  return out;
}

/** The binding for knob, if a source keeps it. */
export const bindingFor = (bindings: readonly ListBinding[] | undefined, knob: string): ListBinding | undefined =>
  (bindings ?? []).find((b) => b.knob === knob);

export function ListBoundKnob({ label, entries, binding, testId }: { label: string; entries: readonly string[]; binding: ListBinding; testId: string }) {
  const lines = listBindingLines(binding);
  return (
    <div className="mt-3 space-y-1.5" data-testid={testId}>
      <p className="font-mono text-body font-medium text-foreground">{label}</p>
      <pre className="max-w-[82ch] whitespace-pre-wrap rounded-lg bg-muted p-3 font-mono text-xs text-foreground">
        {entries.join("\n")}
      </pre>
      <div className={noteClass("plain")} data-testid="list-bound-note">
        <b className="font-medium text-foreground">{lines.kept}</b>
        <span>{lines.updated}</span>
      </div>
      {lines.failed && (
        <Note tone="amber" role="status">
          <b className="font-medium" data-testid="list-bound-failed">
            {lines.failed}
          </b>
        </Note>
      )}
    </div>
  );
}

/** The reasons of the kept allowlist's broad entries, read-only: a kept allowlist takes its reasons from the list. */
export function ListReasons({ entries, reasons }: { entries: readonly string[]; reasons: Record<string, string> }) {
  const shown = entries.filter((e, i) => entries.indexOf(e) === i && (looksBroad(e) || hasReason(reasons, e)));
  if (shown.length === 0) return null;
  return (
    <div className="mt-3 space-y-3" data-testid="list-bound-reasons">
      {shown.map((e) => (
        <div key={e} className="space-y-1">
          <p className="font-mono text-body text-foreground">{e}</p>
          <p className="rounded-md border border-border px-3 py-2 text-body text-foreground">{hasReason(reasons, e) ? reasons[e] : ""}</p>
          <p className="text-meta text-muted-foreground">{C.REASON_HINT}</p>
        </div>
      ))}
    </div>
  );
}
