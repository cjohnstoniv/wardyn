/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// corp-network-proxy.tsx — the Host proxy sub-tab of the Corporate network
// step, split from corp-network-step.tsx along the design's own seam (the two
// sub-tabs) when the file crossed the size gate — the same split
// corp-network-egress.tsx already got for Egress redirection. isProxyConfigured,
// proxyDetected and hasUserinfo are re-exported from corp-network-step.tsx (see
// its own import comment) so every existing importer (setup-screen.tsx, this
// step's own tests) keeps working unchanged.
import * as React from "react";
import { ChevronDown, Loader2, RotateCw } from "lucide-react";
import { toast } from "../../../lib/account-toasts";
import type { HostProxyDetection, HostProxySetting, SetupCheck, SiteConfig } from "../../../lib/types";
import { secrets as secretsApi } from "../../../lib/api/secrets";
import { SECRET_EXISTS_REASON } from "../../../lib/secret-refusals";
import { HttpError } from "../../../lib/api/core";
import { getErrorMessage } from "../../../lib/format";
import { T } from "../../../lib/integrations";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { cn } from "../../ui/utils";
import { Field } from "../../wardyn/form-primitives";
import { Mono } from "../../wardyn/code-block";
import { Chip } from "../../wardyn/primitives";
import { SITE } from "../../wardyn/copy";
import { AddSecretDialog, SecretOverwriteWarning } from "../secrets";
import type { ProbeUiState } from "./corp-network-egress";
import { ProxyTestBlock } from "./corp-network-proxy-probe";
import { Notice } from "../../wardyn/notice";

// ------------------------------------------------------------
// Pure helpers — exported so setup-screen.tsx's badge/done derivation reads
// the SAME facts this step renders from (single source of truth, no drift).
// Re-exported from corp-network-step.tsx.
// ------------------------------------------------------------
export function isProxyConfigured(cfg: SiteConfig | null): boolean {
  return !!(cfg?.upstream_proxy_url || cfg?.upstream_proxy_secret_ref);
}

export interface EvidenceRow {
  key: string;
  value: string;
  source: string;
  hasCredentials?: boolean;
  /** The value "Use this" would populate — absent (NO_PROXY) means no button. */
  useValue?: string;
  note?: string;
}

// All rows worth showing, in the mock's own order. NO_PROXY is evidence too
// (T.NOPROXY_NOTE explains why it never gets a "Use this") — everything else
// is a real candidate proxy value.
function evidenceRows(d?: HostProxyDetection): EvidenceRow[] {
  if (!d) return [];
  const rows: EvidenceRow[] = [];
  const push = (key: string, s?: HostProxySetting) => {
    if (s) rows.push({ key, value: s.value, source: s.source, hasCredentials: s.has_credentials, useValue: usableValue(s) });
  };
  push("HTTP_PROXY", d.http_proxy);
  push("HTTPS_PROXY", d.https_proxy);
  push("ALL_PROXY", d.all_proxy);
  if (d.no_proxy) rows.push({ key: "NO_PROXY", value: d.no_proxy.value, source: d.no_proxy.source, note: T.NOPROXY_NOTE });
  push("git http.proxy", d.git_proxy?.http_proxy);
  push("git https.proxy", d.git_proxy?.https_proxy);
  return rows;
}

// The server masks a detected password to "***", so a credentialed value can never be saved
// as shown: it prefills the field minus the mask and the operator types the password. An
// unparseable one is withheld whole and has no usable value (#2572).
function usableValue(s: HostProxySetting): string | undefined {
  if (!s.has_credentials) return s.value;
  if (s.value.startsWith("<redacted")) return undefined;
  const bare = s.value.replace(":***@", "@");
  return bare.includes("://") ? bare : `http://${bare}`;
}

function proxyCandidateValues(d?: HostProxyDetection, oneClickOnly = false): string[] {
  const values = evidenceRows(d)
    .filter((r) => !oneClickOnly || !r.hasCredentials)
    .map((r) => r.useValue)
    .filter((v): v is string => !!v);
  return [...new Set(values)];
}

export function proxyDetected(d?: HostProxyDetection): boolean {
  return proxyCandidateValues(d).length > 0;
}

// A URL "has credentials" (from the FE's own perspective — HostProxySetting's
// detected value is already server-masked, this is about what the operator is
// typing right now) when it parses with a username or a password: the server refuses any embedded userinfo,
// so `http://:token@proxy` (password only) must take the store-as-secret path too.
export function hasUserinfo(url: string): boolean {
  try {
    const u = new URL(url);
    return !!(u.username || u.password);
  } catch {
    return false;
  }
}

// ------------------------------------------------------------
// Small shared bits
// ------------------------------------------------------------
function BlockLabel({ children }: { children: React.ReactNode }) {
  return <div className="label-eyebrow">{children}</div>;
}

function ConfigStatusLine({ tone, children }: { tone: "success" | "neutral" | "warning"; children: React.ReactNode }) {
  return (
    <div className="flex items-center gap-2">
      <span
        className={cn(
          "size-1.5 shrink-0 rounded-full",
          tone === "success" ? "bg-success" : tone === "warning" ? "bg-warning" : "bg-border-strong",
        )}
      />
      <span
        className={cn(
          "text-xs",
          tone === "success" ? "text-success" : tone === "warning" ? "text-warning" : "text-muted-foreground",
        )}
      >
        {children}
      </span>
    </div>
  );
}

// The server's own graded verdict on this host's proxy detection
// (internal/api/setup_checks.go's hostProxyCheck) — same Detail/Fix the
// Review step's checks list would show, including the one line that actually
// explains an unreachable upstream (a loopback-bound detected proxy) and its
// fix (`wardyn setup proxy-relay`). Review sits after this mandatory gate, so
// an operator stuck here on a bad proxy could never reach it — surface the
// same diagnosis right here instead of only downstream of the gate it causes.
function HostProxyCheckNote({ check }: { check: SetupCheck }) {
  const warn = check.status === "warn";
  return (
    warn ? (
      <Notice tone="warning" compact>
        <p className="leading-snug">{check.detail}</p>
        {check.fix && <p className="text-meta leading-snug">{check.fix}</p>}
      </Notice>
    ) : (
      <div className="space-y-1 rounded-md border border-border bg-muted/40 px-2.5 py-2">
        <p className="text-xs leading-snug text-foreground">{check.detail}</p>
        {check.fix && <p className="text-meta leading-snug text-muted-foreground">{check.fix}</p>}
      </div>
    )
  );
}

function EvidenceBlock({
  rows,
  showUse,
  onUse,
  operator,
  hostProxyCheck,
}: {
  rows: EvidenceRow[];
  showUse: boolean;
  onUse: (row: EvidenceRow) => void;
  operator: boolean;
  /** The server's graded host_proxy check (see HostProxyCheckNote above) — absent on a fixture-compat older daemon. */
  hostProxyCheck?: SetupCheck;
}) {
  return (
    <div className="space-y-3 rounded-xl border border-border bg-card p-3.5">
      <div className="flex items-center gap-2">
        <BlockLabel>{T.EVIDENCE_HEAD}</BlockLabel>
      </div>
      <p className="max-w-[560px] text-meta leading-snug text-muted-foreground">{T.EVIDENCE_EXPLAIN}</p>
      {rows.length === 0 ? (
        hostProxyCheck?.detail ? (
          <HostProxyCheckNote check={hostProxyCheck} />
        ) : (
          <p className="text-meta leading-snug text-muted-foreground">{T.EVIDENCE_NONE}</p>
        )
      ) : (
        <>
          <div className="rounded-lg border border-border">
            {rows.map((r, i) => (
              <div
                key={r.key}
                className={cn("flex items-start gap-2.5 p-2.5", i > 0 && "border-t border-border")}
              >
                <Mono className="w-32 shrink-0 pt-0.5 text-meta text-muted-foreground">{r.key}</Mono>
                <div className="min-w-0 flex-1 space-y-0.5">
                  <Mono className="block truncate text-xs text-foreground" title={r.value}>
                    {r.value}
                  </Mono>
                  {r.note && <p className="text-meta leading-snug text-muted-foreground">{r.note}</p>}
                </div>
                {r.hasCredentials && (
                  <Chip tone="warning" className="shrink-0 text-meta" title="A credential was detected in this value (masked above).">
                    creds
                  </Chip>
                )}
                <Chip tone="neutral" mono className="shrink-0 text-meta">
                  {r.source}
                </Chip>
                {showUse && r.useValue && (
                  <Button
                    size="sm"
                    variant="outline"
                    className="shrink-0"
                    disabled={!operator}
                    onClick={() => onUse(r)}
                  >
                    Use this
                  </Button>
                )}
                {/* #459: visible reason, not a title tooltip a disabled
                    control can't surface. */}
                {showUse && r.useValue && !operator && (
                  <span className="shrink-0 text-meta text-muted-foreground">{T.VIEWER_HINT}</span>
                )}
              </div>
            ))}
          </div>
          {/* Beside the rows, not instead of them: a loopback-bound row still
              lists as real evidence, but "Use this" on it produces a proxy a
              sandbox can never reach — the warn-graded check is the one place
              that says so and names the fix. */}
          {hostProxyCheck?.status === "warn" && hostProxyCheck.detail && <HostProxyCheckNote check={hostProxyCheck} />}
        </>
      )}
    </div>
  );
}

// Everything ProxyTestBlock needs, owned by CorpNetworkStep (not this tab):
// the probe can be fired from the step's gate row while either tab is up, and
// its state must survive switching tabs — so the tab only renders it.
export interface ProxyProbeBundle {
  state: ProbeUiState;
  onTest: () => void;
  onTestCustom: () => void;
  probeLine: string;
  customReject: string | null;
  customDraft: string;
  onCustomDraftChange: (v: string) => void;
}

export function HostProxyTab({
  siteConfig,
  loadFailed = false,
  onReload,
  detection,
  hostProxyCheck,
  secretNames,
  mutate,
  saving,
  operator,
  onRecheck,
  probe,
}: {
  siteConfig: SiteConfig | null;
  /** The last site-config read failed; shown, with onReload as Try again, while nothing has loaded. */
  loadFailed?: boolean;
  onReload?: () => Promise<void>;
  detection: HostProxyDetection | undefined;
  /** See EvidenceBlock/HostProxyCheckNote — the server's graded verdict on this detection. */
  hostProxyCheck?: SetupCheck;
  /** The store's actual secret names — lets this tab notice when
   *  a configured upstream_proxy_secret_ref no longer resolves to anything
   *  (deleted/renamed elsewhere), and gates AddSecretDialog's overwrite warning.
   *  Undefined (not `[]`) means unknown, not empty — see CorpNetworkStep's doc. */
  secretNames?: string[];
  mutate: (next: SiteConfig, errorMessage: string) => Promise<boolean>;
  saving: boolean;
  operator: boolean;
  onRecheck: () => void;
  probe: ProxyProbeBundle;
}) {
  const [url, setUrl] = React.useState("");
  const [useSecret, setUseSecret] = React.useState(false);
  const [disclosureOpen, setDisclosureOpen] = React.useState(false);
  const [secretName, setSecretName] = React.useState("upstream-proxy-url");
  const [addSecretOpen, setAddSecretOpen] = React.useState(false);
  // The secret name a save found already stored: the next Save replaces it only once the person has seen the warning.
  const [takenName, setTakenName] = React.useState("");
  // The secret's own PUT, which `saving` (the site-config write) does not cover: a second click while it is in
  // flight would send a second create-only PUT, answered "already exists" for the secret the first one just stored.
  const [storing, setStoring] = React.useState(false);
  const [selected, setSelected] = React.useState(0);

  // Seed from the freshest doc exactly once — a later reload (Re-check) must
  // never stomp an in-progress edit. Seeded during render, so no commit shows
  // an editable field before the seed. Until then the whole editor (URL, the
  // secret switch, the secret name, every save) is disabled: a draft typed
  // before the first load would be overwritten by the seed, and a save needs
  // the loaded document and its ETag. The connectivity test stays available.
  const [seeded, setSeeded] = React.useState(false);
  if (!seeded && siteConfig) {
    setSeeded(true);
    if (siteConfig.upstream_proxy_url) {
      setUrl(siteConfig.upstream_proxy_url);
    } else if (siteConfig.upstream_proxy_secret_ref) {
      setUseSecret(true);
      setDisclosureOpen(true);
      setSecretName(siteConfig.upstream_proxy_secret_ref);
    }
  }
  const canEdit = operator && seeded;
  // Only an operator's view reads site-config, so a viewer's field is disabled for the role, not a load.
  const proxyHint = !operator ? T.VIEWER_HINT : seeded || loadFailed ? T.PROXY_URL_HINT : SITE.PROXY_LOADING;

  const rows = evidenceRows(detection);
  const candidates = proxyCandidateValues(detection, true);
  const configured = isProxyConfigured(siteConfig);
  const showUse = !useSecret && !configured;
  // A referenced secret can vanish out from under this config —
  // deleted or rotated away from the Secrets screen, which has no idea this
  // ref exists to warn about it — leaving "Chaining through the URL in secret
  // X" claiming a proxy that no longer resolves to anything. secretNames is
  // the store's actual list (the orchestrator's own recheck already fetches
  // it), so this reads as a live presence check, not a second store.
  const secretRefDangling =
    !!siteConfig?.upstream_proxy_secret_ref && !!secretNames && !secretNames.includes(siteConfig.upstream_proxy_secret_ref);

  const saveUrl = async (value: string) => {
    if (await mutate({ ...(siteConfig ?? {}), upstream_proxy_url: value || undefined, upstream_proxy_secret_ref: undefined }, "Failed to save the upstream proxy")) {
      setUrl(value);
      setUseSecret(false);
      toast.success(value ? "Upstream proxy saved" : "Upstream proxy removed", { description: SITE.SAVE_NOTE });
    }
  };

  // Create-only until the person has seen the overwrite warning for this name: the name may already hold an
  // unrelated secret, and a plain PUT would replace it without a word. Only an administrator edits this, so the
  // secret goes to the shared namespace by that route, which a role change since refuses rather than moves.
  const saveAsSecret = async (rawUrl: string, name: string) => {
    setStoring(true);
    try {
      await storeAsSecret(rawUrl, name);
    } finally {
      setStoring(false);
    }
  };
  const storeAsSecret = async (rawUrl: string, name: string) => {
    try {
      await secretsApi.setSecret(name, rawUrl, { scope: "shared", createOnly: takenName !== name });
    } catch (e) {
      if (e instanceof HttpError && e.status === 409 && e.reason === SECRET_EXISTS_REASON) {
        setTakenName(name);
        return;
      }
      toast.error("Failed to store the proxy credential", { description: getErrorMessage(e) });
      return;
    }
    setTakenName("");
    if (
      await mutate(
        { ...(siteConfig ?? {}), upstream_proxy_secret_ref: name, upstream_proxy_url: undefined },
        "Stored the secret, but failed to reference it",
      )
    ) {
      setUseSecret(true);
      setDisclosureOpen(true);
      toast.success("Upstream proxy saved as a secret", { description: SITE.SAVE_NOTE });
      // The secret above was just created — the orchestrator's secretNames
      // (last fetched at mount/Re-check) doesn't know about it yet, so
      // secretRefDangling would otherwise misread this freshly-saved ref as
      // "no longer exists in the store" the instant it's set. onRecheck
      // re-fetches secretNames (+ status/siteConfig) so the just-created name
      // resolves immediately instead of only after a manual Re-check.
      onRecheck();
    }
  };

  const saveSecretRef = async (name: string) => {
    const trimmed = name.trim();
    if (!trimmed) return;
    if (await mutate({ ...(siteConfig ?? {}), upstream_proxy_secret_ref: trimmed, upstream_proxy_url: undefined }, "Failed to save the proxy secret reference")) {
      toast.success("Upstream proxy saved", { description: SITE.SAVE_NOTE });
      // Same staleness gap as saveAsSecret above — most commonly hit right
      // after the "Add secret…" dialog just created `name` for real.
      onRecheck();
    }
  };

  const draftHasCreds = !useSecret && hasUserinfo(url);
  const passwordTyped = !draftHasCreds || !!new URL(url).password;

  return (
    <div className="space-y-4">
      <EvidenceBlock
        rows={rows}
        showUse={showUse}
        onUse={(row) => (row.hasCredentials || hasUserinfo(row.useValue!) ? setUrl(row.useValue!) : saveUrl(row.useValue!))}
        operator={canEdit}
        hostProxyCheck={hostProxyCheck}
      />

      <div className="space-y-3 rounded-xl border border-border bg-card p-3.5">
        <BlockLabel>{T.CONFIG_HEAD}</BlockLabel>
        {/* Driven by what's actually saved (siteConfig), never by which input
            mode (useSecret) happens to be open — switching to "Enter a URL
            instead" on a secret-only config must keep naming the secret, not
            claim "Chaining through" a plain URL that was never set. */}
        <ConfigStatusLine tone={secretRefDangling ? "warning" : configured ? "success" : "neutral"}>
          {siteConfig?.upstream_proxy_url ? (
            <>Chaining through <Mono className="text-xs">{siteConfig.upstream_proxy_url}</Mono></>
          ) : siteConfig?.upstream_proxy_secret_ref ? (
            secretRefDangling ? (
              <>
                Secret <Mono className="text-xs">{siteConfig.upstream_proxy_secret_ref}</Mono> no longer exists in the
                store — new runs that would use the proxy do not start while this setting stands. Restore the
                secret or clear the setting.
              </>
            ) : (
              <>
                Chaining through the URL in secret <Mono className="text-xs">{siteConfig.upstream_proxy_secret_ref}</Mono> — write-only, so
                the URL can&apos;t be shown here
              </>
            )
          ) : (
            T.NOT_CONFIGURED
          )}
        </ConfigStatusLine>

        {!useSecret && !configured && candidates.length === 1 && !url && (
          <div className="flex items-center gap-3 rounded-lg border border-primary/40 bg-primary/10 p-2.5">
            <Button size="sm" className="shrink-0" disabled={!canEdit} onClick={() => saveUrl(candidates[0])}>
              Use detected proxy
            </Button>
            <p className="min-w-0 flex-1 text-xs text-foreground">
              Configures <Mono className="text-xs">{candidates[0]}</Mono> — the value Wardyn already read. No retyping.
            </p>
          </div>
        )}

        {!useSecret && !configured && candidates.length > 1 && !url && (
          <div className="space-y-2.5">
            <p className="text-xs text-foreground">Detected values differ — pick which one sandboxes chain through:</p>
            <RadioGroup value={String(selected)} onValueChange={(v) => setSelected(Number(v))} className="space-y-2">
              {candidates.map((c, i) => (
                <div
                  key={c}
                  className={cn(
                    "flex cursor-pointer items-center gap-2.5 rounded-lg border p-2",
                    selected === i ? "border-primary bg-primary/10" : "border-border hover:border-border-strong",
                  )}
                  onClick={() => setSelected(i)}
                >
                  <RadioGroupItem value={String(i)} id={`px-cand-${i}`} />
                  <Mono className="min-w-0 flex-1 truncate text-xs text-foreground">{c}</Mono>
                </div>
              ))}
            </RadioGroup>
            <Button size="sm" disabled={!canEdit} onClick={() => saveUrl(candidates[selected])}>
              Use selected
            </Button>
          </div>
        )}

        {operator && !seeded && loadFailed && (
          <div className="flex flex-wrap items-center gap-2">
            <p role="alert" className="text-sm text-muted-foreground">{SITE.PROXY_LOAD_FAILED}</p>
            {onReload && (
              <Button variant="outline" size="sm" onClick={() => void onReload()}>
                <RotateCw className="size-3.5" />
                {SITE.PROXY_RETRY}
              </Button>
            )}
          </div>
        )}

        {!useSecret && (
          <>
            <Field
              label={candidates.length > 0 && !configured ? "Or enter the proxy URL yourself" : "Proxy URL"}
              htmlFor="corp-proxy-url"
              hint={proxyHint}
            >
              <Input
                id="corp-proxy-url"
                disabled={!seeded}
                type={draftHasCreds ? "password" : "text"}
                value={url}
                onChange={(e) => setUrl(e.target.value)}
                placeholder="http://proxy.corp.example.com:8080"
                className="font-mono"
              />
            </Field>
            {draftHasCreds ? (
              <>
                <Notice tone="warning" compact>
                  <p>{T.CRED_URL_NOTE}</p>
                  {!passwordTyped && <p>{T.CRED_PASSWORD_MASKED}</p>}
                </Notice>
                <div className="flex items-center gap-2">
                  <Chip tone="neutral" mono className="text-meta">
                    {secretName}
                  </Chip>
                  <p className="text-meta text-muted-foreground">{T.WRITE_ONLY}</p>
                </div>
                {takenName === secretName && <SecretOverwriteWarning name={secretName} />}
                <Button
                  size="sm"
                  disabled={!canEdit || saving || storing}
                  variant={takenName === secretName ? "destructive" : "default"}
                  onClick={() => saveAsSecret(url, secretName)}
                >
                  {saving || storing ? <Loader2 className="size-3.5 animate-spin" /> : takenName === secretName ? "Overwrite secret" : "Save"}
                </Button>
              </>
            ) : (
              <div className="flex items-center gap-2">
                <Button
                  size="sm"
                  // An empty URL here would PUT both upstream_proxy_url and
                  // upstream_proxy_secret_ref undefined — fine when nothing was
                  // configured yet, but a silent delete of a configured proxy
                  // (e.g. switching from the secret field via "Enter a URL
                  // instead" without typing one) otherwise. Removing one on
                  // purpose is the explicit "Remove proxy" control beside it.
                  disabled={!canEdit || saving || (!url.trim() && isProxyConfigured(siteConfig))}
                  onClick={() => saveUrl(url)}
                >
                  {saving ? <Loader2 className="size-3.5 animate-spin" /> : "Save"}
                </Button>
                {/* An unreachable saved proxy hard-locks the operator
                    behind the mandatory Corporate network gate — Save alone
                    can't get back to "no proxy" (it refuses an empty URL to
                    guard against an accidental clear, above), so "no proxy" needs
                    its own explicit, un-ambiguous exit right where a proxy was set. */}
                {isProxyConfigured(siteConfig) && (
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={!operator || saving}
                    onClick={() => saveUrl("")}
                  >
                    Remove proxy
                  </Button>
                )}
              </div>
            )}
          </>
        )}

        {useSecret ? (
          <div className="space-y-2.5">
            <button
              type="button"
              disabled={!seeded}
              className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground"
              aria-expanded={disclosureOpen}
              aria-controls="corp-proxy-secret-panel"
              onClick={() => setDisclosureOpen((o) => !o)}
            >
              <ChevronDown
                aria-hidden="true"
                className={cn("size-3.5 transition-transform", !disclosureOpen && "-rotate-90")}
              />
              Use a stored secret instead
            </button>
            {disclosureOpen && (
              <div id="corp-proxy-secret-panel" className="space-y-2.5">
                <div className="flex items-end gap-2">
                  <Field label="Secret name" htmlFor="corp-proxy-secret" className="flex-1">
                    <Input
                      id="corp-proxy-secret"
                      disabled={!seeded}
                      value={secretName}
                      onChange={(e) => setSecretName(e.target.value)}
                      placeholder="upstream-proxy-url"
                      className="font-mono"
                    />
                  </Field>
                  <Button variant="outline" disabled={!canEdit} onClick={() => setAddSecretOpen(true)}>
                    Add secret…
                  </Button>
                </div>
                <p className="text-meta leading-snug text-muted-foreground">{T.SECRET_INSTEAD_HINT}</p>
                <div className="flex items-center gap-2">
                  <Button size="sm" disabled={!canEdit || saving || !secretName.trim()} onClick={() => saveSecretRef(secretName)}>
                    Save
                  </Button>
                  <button
                    type="button"
                    disabled={!seeded}
                    className="text-xs text-muted-foreground hover:text-foreground"
                    onClick={() => {
                      setUseSecret(false);
                      setDisclosureOpen(false);
                    }}
                  >
                    Enter a URL instead
                  </button>
                </div>
              </div>
            )}
          </div>
        ) : (
          <button
            type="button"
            disabled={!seeded}
            className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground"
            aria-expanded={false}
            onClick={() => {
              setUseSecret(true);
              setDisclosureOpen(true);
            }}
          >
            <ChevronDown aria-hidden="true" className="size-3.5 -rotate-90" />
            Use a stored secret instead
          </button>
        )}
      </div>

      <ProxyTestBlock {...probe} operator={operator} />

      <AddSecretDialog
        open={addSecretOpen}
        onOpenChange={setAddSecretOpen}
        lockName
        initialName={secretName}
        // Without this, the dialog's own overwrite-confirm gate
        // (secrets.tsx) never fires — an operator typing an in-use name here
        // silently clobbers whatever that secret already held, no different
        // from every other AddSecretDialog caller that does pass this.
        existingNames={secretNames}
        scope="shared"
        onSaved={(name) => {
          setAddSecretOpen(false);
          void saveSecretRef(name);
        }}
      />
    </div>
  );
}
