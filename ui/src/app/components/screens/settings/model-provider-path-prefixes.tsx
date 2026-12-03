/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { Plus, Trash2 } from "lucide-react";
import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { normPrefix } from "./model-provider-draft";

// The server's cap on path prefixes (types.MaxProviderPathPrefixes); the server's own refusal still stands past it.
const MAX_PREFIXES = 8;

// One path is at or under the other on whole segments.
const overlaps = (a: string, b: string) => a === b || a.startsWith(b + "/") || b.startsWith(a + "/");

// The path of a base URL with one trailing slash trimmed, or null when it does not parse.
function basePath(baseUrl: string): string | null {
  try {
    return new URL(baseUrl.trim()).pathname.replace(/\/$/, "");
  } catch {
    return null;
  }
}

// What is wrong with row i as typed, in the server's order (types.ProviderPathPrefixRefusal), or null. A blank
// row says nothing: Save drops it. "/" is not blank: it is refused, never saved as no restriction. The server's
// answer is still the one that counts.
export function prefixProblem(rows: string[], i: number, baseUrl: string): string | null {
  if (rows[i].trim() === "") return null;
  const p = normPrefix(rows[i]);
  // The server's egress.PathPrefixRefusal byte set: ASCII letters, digits and - . _ ~ $ & + , = : @ / only.
  if (!p.startsWith("/") || /[^A-Za-z0-9._~$&+,=:@/-]/.test(p)) return PROVIDER_EDITOR.PREFIX_NOT_PATH;
  if (p.split("/").slice(1).some((s) => s === "" || s === "." || s === "..")) return PROVIDER_EDITOR.PREFIX_NOT_CLEAN;
  const base = basePath(baseUrl);
  if (base === "") return PROVIDER_EDITOR.PREFIX_BASE_ROOT;
  if (base !== null && overlaps(p, base)) return PROVIDER_EDITOR.PREFIX_IN_BASE;
  if (rows.slice(0, i).some((o) => normPrefix(o) !== "" && overlaps(p, normPrefix(o)))) return PROVIDER_EDITOR.PREFIX_DUPLICATE;
  return null;
}

// The extra paths on base_url's host that get the same person's credential (custom_endpoint). Each row says
// under it what the server would refuse; `invalid` marks the list when the server's own refusal named it.
export function PathPrefixes({
  rows,
  baseUrl,
  onChange,
  invalid,
}: {
  rows: string[];
  baseUrl: string;
  onChange: (rows: string[]) => void;
  invalid?: boolean;
}) {
  const full = rows.length >= MAX_PREFIXES;
  return (
    <div role="group" aria-labelledby="mp-prefixes-label" className="space-y-2">
      <p id="mp-prefixes-label" className="text-sm font-medium">
        {PROVIDER_EDITOR.PREFIXES_LABEL}
      </p>
      {rows.map((row, i) => {
        const problem = prefixProblem(rows, i, baseUrl);
        const msgId = `mp-prefix-${i}-problem`;
        return (
          <div key={i} className="space-y-1">
            <div className="flex items-center gap-2">
              <Input
                className="min-w-0 flex-1 font-mono"
                placeholder={PROVIDER_EDITOR.PREFIX_PLACEHOLDER}
                aria-label={`Path ${i + 1}`}
                aria-invalid={!!problem || invalid || undefined}
                aria-describedby={problem ? msgId : undefined}
                value={row}
                onChange={(e) => onChange(rows.map((r, j) => (j === i ? e.target.value : r)))}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={PROVIDER_EDITOR.PREFIXES_REMOVE}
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
          {PROVIDER_EDITOR.PREFIXES_ADD}
        </Button>
        {full && <span className="text-xs text-muted-foreground">{PROVIDER_EDITOR.PREFIXES_CAP}</span>}
      </div>
      <p className="text-xs leading-snug text-muted-foreground">{PROVIDER_EDITOR.PREFIXES_HINT}</p>
    </div>
  );
}
