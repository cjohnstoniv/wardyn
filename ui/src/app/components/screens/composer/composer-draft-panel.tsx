/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The draft beside the chat. A run, unit or template draft is the person's own editor: the assistant proposes parts, and
// a part is in the draft once the person accepts it. A change under review still shows the proposal read-only, grouped
// under the run policy Summary's own section names, with what the ceiling refused listed under the parts. Every value
// is text.
import { useLocation } from "react-router-dom";
import { composerTarget } from "../../../lib/composer-url";
import { Chip } from "../../wardyn/primitives";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import type { AssistantTarget } from "../../../lib/api/assistant";
import { DroppedHosts } from "./editor/dropped-hosts";
import { sectionLabel, valueLines } from "./editor/part-card";
import { currentParts, RunEditor } from "./editor/run-editor";
import { TemplateEditor } from "./editor/template-editor";
import { UnitEditor } from "./editor/unit-editor";
import type { Proposal } from "./composer-stream";

export { valueLines };

/** Whether the draft for target is the person's own editor (RunEditor, directly or under a unit or template editor). */
export function draftEditable(target: AssistantTarget): boolean {
  return target.kind === "run" || (target.kind === "unit" && !!target.id) || target.kind === "template";
}

/**
 * How many lines the draft holds: what the phone's bar counts. An editable draft counts what its editor shows for the
 * session now (currentParts), so a part the person discarded, edited or carried over counts as it stands; a read-only
 * draft counts the proposal.
 */
export function draftLines(proposal: Proposal | null, editor?: { sessionId?: string }): number {
  const parts: readonly { value: unknown }[] = editor ? currentParts(editor.sessionId, proposal) : (proposal?.parts ?? []);
  return parts.reduce((n, p) => n + Math.max(1, valueLines(p.value).length), 0);
}

/** `target` is what the draft is for; it is the address's own target when the screen names none. */
export function ComposerDraftPanel({
  proposal,
  sessionId,
  target: named,
  shownElsewhere,
}: {
  proposal: Proposal | null;
  sessionId?: string;
  target?: AssistantTarget;
  /** A sentence the screen already says (the chat's), which the editor does not say a second time. */
  shownElsewhere?: string | null;
}) {
  const { search } = useLocation();
  const target = named ?? composerTarget(search);
  return (
    <section data-testid="composer-draft-panel" className="min-w-0 space-y-3">
      <p className="text-body text-muted-foreground">{T.DRAFT_LEAD}</p>
      {target.kind === "run" ? (
        <RunEditor proposal={proposal} sessionId={sessionId} target={target} shownElsewhere={shownElsewhere} />
      ) : target.kind === "unit" && target.id ? (
        <UnitEditor proposal={proposal} sessionId={sessionId} target={target} shownElsewhere={shownElsewhere} />
      ) : target.kind === "template" ? (
        <TemplateEditor proposal={proposal} sessionId={sessionId} target={target} shownElsewhere={shownElsewhere} />
      ) : (
        <>
          {proposal?.parts.map((part, i) => (
            <div key={`${part.section}-${i}`} className="rounded-lg border border-info/35 bg-info-subtle/40 px-2.5 py-2">
              <div className="flex items-center justify-between gap-2">
                <span className="label-eyebrow">{sectionLabel(part.section)}</span>
                <Chip tone="info">{T.PART_PROPOSED}</Chip>
              </div>
              <ul className="mt-1 flex flex-wrap gap-1.5">
                {valueLines(part.value).map((line, j) => (
                  <li key={j} className="mono min-w-0 break-words rounded-md border border-border px-1.5 py-0.5 text-meta">
                    {line}
                  </li>
                ))}
              </ul>
            </div>
          ))}
          <DroppedHosts items={proposal?.dropped ?? []} />
        </>
      )}
    </section>
  );
}
