/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Governance › profile, the written reason for each broad allowlist entry. The server decides which entries need
// one (a wildcard, or a host on its shared-host list, which a deployment extends); this section shows a box for
// every wildcard, every host on the built-in list, every entry with a reason already and every entry a refusal
// named. An entry saved before reasons were required keeps working without one.
import { HttpError } from "../../../lib/api/core";
import { Input } from "../../ui/input";
import { DOMAIN_REASONS as C } from "../../wardyn/copy/domain-reasons";
import { Chip } from "../../wardyn/primitives";
import { Note } from "./display";

/** The built-in shared hosts (internal/egressreason BuiltinPatterns): an entry on or under one needs a reason. */
const SHARED_HOSTS = ["s3.amazonaws.com", "storage.googleapis.com", "raw.githubusercontent.com", "gist.githubusercontent.com"];

const hostOf = (entry: string) => entry.toLowerCase().replace(/:\d+$/, "");

/** Whether the console can tell on its own that entry needs a reason. The server may name more. */
export function looksBroad(entry: string): boolean {
  const h = hostOf(entry);
  return h.startsWith("*.") || SHARED_HOSTS.some((s) => h === s || h.endsWith(`.${s}`));
}

/** The entries a domain_reason_required refusal names, or none for any other error. */
export function refusedEntries(e: unknown): string[] {
  if (!(e instanceof HttpError) || e.reason !== "domain_reason_required") return [];
  const i = e.message.lastIndexOf(": ");
  return i < 0 ? [] : e.message.slice(i + 2).split(", ").map((s) => s.trim()).filter(Boolean);
}

/** The map to send: the reasons of entries still listed, trimmed, empty ones left out. */
export function reasonsToSend(entries: readonly string[], reasons: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = {};
  for (const e of entries) {
    const r = (reasons[e] ?? "").trim();
    if (r) out[e] = r;
  }
  return out;
}

export function DomainReasons({
  entries,
  stored,
  storedReasons,
  reasons,
  refused,
  disabled,
  onChange,
}: {
  /** The allowlist as the editor holds it now. */
  entries: readonly string[];
  /** The allowlist as saved, for telling an entry saved before reasons were required. */
  stored: readonly string[];
  storedReasons: Record<string, string>;
  reasons: Record<string, string>;
  /** Entries the last refusal named. */
  refused: readonly string[];
  disabled?: boolean;
  onChange(next: Record<string, string>): void;
}) {
  const shown = entries.filter((e, i) => entries.indexOf(e) === i && (looksBroad(e) || e in reasons || refused.includes(e)));
  if (shown.length === 0) return null;
  const missing = refused.filter((e) => entries.includes(e) && !(reasons[e] ?? "").trim());
  return (
    <section className="mt-6" data-testid="governance-domain-reasons">
      <h4 className="text-sm font-medium text-foreground">{C.TITLE}</h4>
      <p className="mt-1 max-w-prose text-body text-muted-foreground">{C.LEAD}</p>
      <div className="mt-3 space-y-3">
        {shown.map((e) => {
          const legacy = stored.includes(e) && !(e in storedReasons) && !(reasons[e] ?? "").trim();
          const id = `domain-reason-${e}`;
          return (
            <div key={e} className="space-y-1">
              <label htmlFor={id} className="font-mono text-body text-foreground">
                {e}
              </label>
              {legacy && (
                <div>
                  <Chip tone="neutral">{C.NO_REASON}</Chip>
                </div>
              )}
              <Input
                id={id}
                value={reasons[e] ?? ""}
                placeholder={C.PLACEHOLDER}
                maxLength={300}
                disabled={disabled}
                aria-invalid={missing.includes(e) || undefined}
                onChange={(ev) => onChange({ ...reasons, [e]: ev.target.value })}
              />
              <p className="text-meta text-muted-foreground">{legacy ? C.LEGACY_HINT : C.REASON_HINT}</p>
            </div>
          );
        })}
      </div>
      {missing.length > 0 && (
        <div className="mt-3">
          <Note tone="red" role="alert">
            <b>{C.REQUIRED_TITLE}</b>
            <span className="font-mono">{missing.join(", ")}</span>
          </Note>
        </div>
      )}
    </section>
  );
}
