/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { Plus, Trash2 } from "lucide-react";
import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { aliasHostsAddress } from "./model-provider-draft";

// The server's cap on alias hosts (types.MaxProviderAliasHosts); the server's own refusal still stands past it.
const MAX_ALIAS_HOSTS = 8;

// Where a refusal at alias_hosts goes: the row the server's sentence names (alias_hosts[N], counted over the rows
// sent, so blank rows are skipped), or the whole group when it names none. The sentence is the server's, without
// the provider it opens with.
export function aliasRefusal(rows: string[], refused: string | null): { row: number | null; sentence: string } | null {
  if (!refused) return null;
  const sentence = refused.replace(/^.*?model_providers: "[a-z0-9._-]*": /s, "");
  const n = sentence.match(/^alias_hosts\[(\d+)\]/)?.[1];
  if (n === undefined) return { row: null, sentence };
  let sent = -1;
  const row = rows.findIndex((r) => r.trim() !== "" && ++sent === Number(n));
  return { row: row < 0 ? null : row, sentence };
}

// The other host names of base_url's gateway that get the same credential (custom_endpoint). A refusal at
// alias_hosts sits under the row it names, or under the group, beside the save banner; an edit of a saved
// provider's list says it removes every stored credential, as the address-change dialog does on save.
export function AliasHosts({
  rows,
  onChange,
  refused,
  saved,
  editing,
}: {
  rows: string[];
  onChange: (rows: string[]) => void;
  // The last refused save's sentence when the server's field was alias_hosts, else null.
  refused: string | null;
  // The stored provider's alias_hosts, when editing one.
  saved?: string[];
  editing: boolean;
}) {
  const full = rows.length >= MAX_ALIAS_HOSTS;
  const refusal = aliasRefusal(rows, refused);
  const changed = editing && aliasHostsAddress(saved) !== aliasHostsAddress(rows);
  return (
    <div
      role="group"
      aria-labelledby="mp-alias-label"
      aria-invalid={(refusal && refusal.row === null) || undefined}
      className={`space-y-2 ${refusal && refusal.row === null ? "rounded-md border border-danger p-2" : ""}`}
    >
      <p id="mp-alias-label" className="text-sm font-medium">
        {PROVIDER_EDITOR.ALIAS_LABEL}
      </p>
      {rows.map((row, i) => {
        const problem = refusal?.row === i ? refusal.sentence : null;
        const msgId = `mp-alias-${i}-problem`;
        return (
          <div key={i} className="space-y-1">
            <div className="flex items-center gap-2">
              <Input
                className="min-w-0 flex-1 font-mono"
                placeholder={PROVIDER_EDITOR.ALIAS_PLACEHOLDER}
                aria-label={`Host name ${i + 1}`}
                aria-invalid={!!problem || undefined}
                aria-describedby={problem ? msgId : undefined}
                value={row}
                onChange={(e) => onChange(rows.map((r, j) => (j === i ? e.target.value : r)))}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={PROVIDER_EDITOR.ALIAS_REMOVE}
                onClick={() => onChange(rows.filter((_, j) => j !== i))}
              >
                <Trash2 className="size-4" aria-hidden="true" />
              </Button>
            </div>
            {problem && (
              <p id={msgId} className="text-xs leading-snug text-danger">
                {problem}
              </p>
            )}
          </div>
        );
      })}
      <div className="flex items-center gap-2">
        <Button type="button" variant="outline" size="sm" disabled={full} onClick={() => onChange([...rows, ""])}>
          <Plus className="size-4" aria-hidden="true" />
          {PROVIDER_EDITOR.ALIAS_ADD}
        </Button>
        {full && <span className="text-xs text-muted-foreground">{PROVIDER_EDITOR.ALIAS_CAP}</span>}
      </div>
      {refusal && refusal.row === null && <p className="text-xs leading-snug text-danger">{refusal.sentence}</p>}
      <p className="text-xs leading-snug text-muted-foreground">{PROVIDER_EDITOR.ALIAS_HINT}</p>
      {changed && (
        <p role="note" className="text-xs leading-snug text-warning">
          {PROVIDER_EDITOR.ALIAS_PURGE_NOTICE}
        </p>
      )}
    </div>
  );
}
