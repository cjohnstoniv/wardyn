/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The allowlist of a unit or of the Wardyn boundary, each entry with its written reason (governance mock States 22
// and 23). The server decides which entries need one: a wildcard, or a host on its shared-host list, which a
// deployment extends. This section gives a reason box to every wildcard, every host on the built-in list, every
// entry with a reason already and every entry a refusal named; any other entry is a single host that needs none.
// An entry saved before reasons were required keeps working without one. The maps are read by own key only, so an
// entry named like an Object.prototype member is an ordinary entry.
import * as React from "react";
import { HttpError } from "../../../lib/api/core";
import { Input } from "../../ui/input";
import { DOMAIN_REASONS as C } from "../../wardyn/copy/domain-reasons";
import { Chip } from "../../wardyn/primitives";
import { Note } from "./display";

/** The built-in shared hosts (internal/egressreason BuiltinPatterns): exactly these hosts need a reason. */
const SHARED_HOSTS = ["s3.amazonaws.com", "storage.googleapis.com", "raw.githubusercontent.com", "gist.githubusercontent.com"];

/** Whether m has its own key k. */
export const hasReason = (m: Record<string, string>, k: string): boolean => Object.prototype.hasOwnProperty.call(m, k);

/** m's own value for k, or "". */
const reasonOf = (m: Record<string, string>, k: string): string => (hasReason(m, k) ? m[k] : "");

/** The entry as the proxy reads it (domainmatch.Classify): trimmed, lower-cased, every trailing dot dropped, then a
 *  valid :port (1 to 65535, an optional sign as strconv.Atoi reads it) dropped, with the brackets of a "[host]:port"
 *  (net.SplitHostPort), and the host's trailing dots dropped again. Any other suffix stays attached. Two Unicode
 *  spellings (U+0130 lower-casing, U+0085 trimming) read differently here; the server's refusal
 *  (domain_reason_required) names such an entry, and this section then shows its box. */
const hostOf = (entry: string) => {
  const d = entry.trim().toLowerCase().replace(/\.+$/, "");
  const m = /^\[([^[\]]*)\]:([+-]?\d+)$/.exec(d) ?? /^([^:[\]]*):([+-]?\d+)$/.exec(d);
  return m && Number(m[2]) >= 1 && Number(m[2]) <= 65535 ? m[1].replace(/\.+$/, "") : d;
};

/** Whether entry needs a reason by the built-in rule alone (internal/egressreason NeedsReason): a wildcard, or a
 *  built-in shared host exactly. A deployment's own patterns are known only from a refusal. */
export function looksBroad(entry: string): boolean {
  const h = hostOf(entry);
  return h.startsWith("*.") || SHARED_HOSTS.includes(h);
}

/** The entries a domain_reason_required refusal names, or none for any other error. */
export function refusedEntries(e: unknown): string[] {
  if (!(e instanceof HttpError) || e.reason !== "domain_reason_required") return [];
  const i = e.message.lastIndexOf(": ");
  return i < 0 ? [] : e.message.slice(i + 2).split(", ").map((s) => s.trim()).filter(Boolean);
}

/** The map to send: the reasons of entries still listed, trimmed, empty ones left out. */
export function reasonsToSend(entries: readonly string[], reasons: Record<string, string>): Record<string, string> {
  const out: Record<string, string> = Object.create(null);
  for (const e of entries) {
    const r = reasonOf(reasons, e).trim();
    if (r) out[e] = r;
  }
  return out;
}

/** Whether a save should carry the map: there are reasons to keep, or stored ones to clear. Absent keeps them. */
export const sendsReasons = (toSend: Record<string, string>, stored: Record<string, string> | undefined): boolean =>
  Object.keys(toSend).length > 0 || Object.keys(stored ?? {}).length > 0;

export function DomainReasons({
  owner,
  placeholder,
  entries,
  stored,
  storedReasons,
  reasons,
  refused,
  disabled,
  onChange,
}: {
  /** Whose allowlist: the unit's name, or the Wardyn boundary. */
  owner: string;
  placeholder: string;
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
  // A legacy entry opens its reason box on a click; until then it reads "No reason recorded".
  const [opened, setOpened] = React.useState<readonly string[]>([]);
  const shown = entries.filter((e, i) => entries.indexOf(e) === i);
  if (shown.length === 0) return null;
  const set = (e: string, v: string) => {
    const next: Record<string, string> = Object.assign(Object.create(null), reasons);
    next[e] = v;
    onChange(next);
  };
  return (
    <section className="mt-6" data-testid="governance-domain-reasons">
      <h4 className="text-sm font-medium text-foreground">{C.TITLE(owner)}</h4>
      <p className="mt-1 max-w-[70ch] text-body text-muted-foreground">{C.LEAD}</p>
      <div className="mt-3 space-y-3">
        {shown.map((e) => {
          const id = `domain-reason-${e}`;
          const value = reasonOf(reasons, e);
          const boxed = looksBroad(e) || hasReason(reasons, e) || refused.includes(e);
          const legacy = boxed && stored.includes(e) && !hasReason(storedReasons, e) && !refused.includes(e) && !value && !opened.includes(e);
          const missing = refused.includes(e) && !value.trim();
          return (
            <div key={e} className="space-y-1" data-testid="domain-reason-row">
              <label htmlFor={boxed ? id : undefined} className="block font-mono text-body text-foreground">
                {e}
              </label>
              {!boxed ? (
                <p className="text-meta text-muted-foreground">{C.SINGLE_HOST}</p>
              ) : legacy ? (
                <>
                  <button
                    id={id}
                    type="button"
                    disabled={disabled}
                    onClick={() => setOpened([...opened, e])}
                    className="flex w-full rounded-md border border-border px-3 py-2 text-left"
                  >
                    <Chip tone="neutral">{C.NO_REASON}</Chip>
                  </button>
                  <p className="text-meta text-muted-foreground">{C.LEGACY_HINT}</p>
                </>
              ) : (
                <>
                  <Input
                    id={id}
                    value={value}
                    placeholder={placeholder}
                    maxLength={300}
                    disabled={disabled}
                    aria-invalid={missing || undefined}
                    autoFocus={opened.includes(e) && !value}
                    onChange={(ev) => set(e, ev.target.value)}
                  />
                  <p className="text-meta text-muted-foreground">{C.REASON_HINT}</p>
                </>
              )}
              {missing && (
                <Note tone="red" role="alert">
                  <b>{C.REQUIRED_TITLE}</b>
                  <span>{C.REQUIRED_LINE(e)}</span>
                </Note>
              )}
            </div>
          );
        })}
      </div>
    </section>
  );
}
