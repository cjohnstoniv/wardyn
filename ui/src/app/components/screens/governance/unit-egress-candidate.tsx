/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Governance › profile, the candidate egress list: an allowlist the unit's runs are checked against without it
// being enforced. It saves through its own routes (PUT and DELETE /governance/units/{id}/egress-candidate), which
// apply at once. A security admin edits any unit; a unit admin edits the units in their scope, their own included.
import * as React from "react";
import { HttpError } from "../../../lib/api/core";
import { deleteUnitEgressCandidate, putUnitEgressCandidate, shortRevision } from "../../../lib/api/egress-candidate";
import type { GovernanceUnit } from "../../../lib/api/governance";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import { useUnitAdminOf } from "../../wardyn/operator-context";
import { Button } from "../../ui/button";
import { Textarea } from "../../ui/textarea";
import { EGRESS_CANDIDATE as C } from "../../wardyn/copy/egress-candidate";
import { Note } from "./display";

/** The list as the editor holds it: one entry per non-empty line, trimmed. An emptied box is `[]`. */
export function candidateLines(text: string): string[] {
  return text
    .split("\n")
    .map((l) => l.trim())
    .filter((l) => l !== "");
}

/** Whether unit is one of grants' units or below one, walking parent links through profiles. */
function inScope(unit: GovernanceUnit, profiles: GovernanceUnit[], grants: readonly { unit_id: string }[]): boolean {
  const byId = new Map(profiles.map((p) => [p.id, p]));
  const seen = new Set<string>();
  for (let cur: GovernanceUnit | undefined = unit; cur && !seen.has(cur.id); cur = cur.parent_id ? byId.get(cur.parent_id) : undefined) {
    seen.add(cur.id);
    if (grants.some((g) => g.unit_id === cur!.id)) return true;
  }
  return false;
}

export function UnitEgressCandidate({
  profile,
  profiles = [],
  disabled,
  onChanged = () => {},
}: {
  /** The profile being edited, or null for one not saved yet (the section is then not shown). */
  profile: GovernanceUnit | null;
  profiles?: GovernanceUnit[];
  /** The profile is read only for this caller; a unit admin of it or of a unit above it may still edit its list. */
  disabled: boolean;
  /** A save or clear landed: the screen reloads its snapshot. */
  onChanged?: () => void | Promise<unknown>;
}) {
  const stored = profile?.egress_candidate;
  const storedText = (stored?.allowed_domains ?? []).join("\n");
  const [text, setText] = React.useState(storedText);
  const [refusal, setRefusal] = React.useState<string | null>(null);
  const [saving, setSaving] = React.useState(false);
  React.useEffect(() => {
    setText(storedText);
    setRefusal(null);
  }, [storedText, profile?.id]);
  const grants = useUnitAdminOf();
  const dirty = text !== storedText;
  useUnsavedGuard("unit-egress-candidate", dirty, () => text);
  if (!profile) return null;
  const canEdit = !disabled || inScope(profile, profiles, grants);

  const run = async (write: () => Promise<unknown>) => {
    setSaving(true);
    setRefusal(null);
    try {
      await write();
      await onChanged();
    } catch (e) {
      setRefusal(e instanceof HttpError || e instanceof Error ? e.message : String(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <section id="governance-section-egress-candidate" className="mt-6 scroll-mt-4" data-testid="governance-profile-egress-candidate">
      <h4 className="text-body font-medium text-foreground">{C.TITLE}</h4>
      <p className="mt-0.5 max-w-[70ch] text-xs text-muted-foreground">{C.LEAD}</p>
      <fieldset disabled={saving || !canEdit} className="m-0 mt-3 min-w-0 space-y-3 border-0 p-0">
        <div className="space-y-1">
          <label htmlFor="egress-candidate-hosts" className="text-xs font-medium text-foreground">
            {C.HOSTS_LABEL}
          </label>
          <Textarea id="egress-candidate-hosts" rows={6} value={text} aria-describedby="egress-candidate-hosts-hint" onChange={(e) => setText(e.target.value)} />
          <p id="egress-candidate-hosts-hint" className="max-w-[70ch] text-xs text-muted-foreground">
            {C.HOSTS_HINT_BEFORE}
            <span className="font-mono">{C.HOSTS_HINT_SUFFIX}</span>
            {C.HOSTS_HINT_AFTER}
          </p>
        </div>
        {stored && (
          <div className="space-y-1">
            <p className="text-xs font-medium text-foreground">{C.REVISION_LABEL}</p>
            <p className="font-mono text-xs text-foreground" data-testid="egress-candidate-revision">
              {shortRevision(stored.revision)}
            </p>
            <p className="text-xs text-muted-foreground">{C.REVISION_HINT}</p>
          </div>
        )}
        {refusal && (
          <Note tone="red" role="alert">
            <span className="break-words font-mono">{refusal}</span>
          </Note>
        )}
        {canEdit && (
          <div className="flex justify-end gap-2">
            <Button type="button" variant="ghost" size="sm" disabled={!stored} onClick={() => void run(() => deleteUnitEgressCandidate(profile.id))}>
              {C.CLEAR}
            </Button>
            <Button type="button" variant="outline" size="sm" disabled={stored !== undefined && !dirty} onClick={() => void run(() => putUnitEgressCandidate(profile.id, candidateLines(text)))}>
              {C.SAVE}
            </Button>
          </div>
        )}
      </fieldset>
    </section>
  );
}
