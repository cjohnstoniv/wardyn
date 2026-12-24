/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// corp-network-egress.tsx — the Egress redirection sub-tab of the Corporate
// network step, split from corp-network-step.tsx along the design's own seam
// (the two sub-tabs) when the file crossed the size gate. Also home to the
// probe-result UI primitives (ProbeUiState / TestVerdictChip / useElapsedTimer
// / compactEndpoint) BOTH tabs render with: they live in this leaf so imports
// flow one way, step -> egress, and the two files cannot cycle.
import * as React from "react";
import { ChevronsUpDown, Check, Loader2, RotateCw } from "lucide-react";
import { toast } from "../../../lib/account-toasts";
import type { EgressRedirect, SiteConfig } from "../../../lib/types";
import { health as healthApi, type ProxyTestResult } from "../../../lib/api/health";
import { getErrorMessage } from "../../../lib/format";
import { T, EGRESS_SUGGEST, ECOSYSTEM_CONFIG_FILE } from "../../../lib/integrations";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "../../ui/popover";
import { Command, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList } from "../../ui/command";
import { cn } from "../../ui/utils";
import { Field } from "../../wardyn/form-primitives";
import { Mono } from "../../wardyn/code-block";
import { Chip } from "../../wardyn/primitives";
import { SITE } from "../../wardyn/copy";
import { keepCurrentRedirects } from "./steps";

// Display-compaction for a redirect endpoint: drop the scheme, never touch
// the host, elide only the MIDDLE of a long path once the whole thing exceeds
// maxLen. A bare host/IP (no path) is returned as-is regardless of length —
// "host never truncated" has no path to elide in that case anyway.
export function compactEndpoint(raw: string, maxLen = 48): string {
  const noScheme = raw.replace(/^https?:\/\//, "");
  if (noScheme.length <= maxLen) return noScheme;
  const slash = noScheme.indexOf("/");
  if (slash === -1) return noScheme;
  const host = noScheme.slice(0, slash);
  const path = noScheme.slice(slash);
  const budget = Math.max(maxLen - host.length - 1, 6);
  if (path.length <= budget) return host + path;
  const headLen = Math.ceil((budget - 1) / 2);
  const tailLen = Math.floor((budget - 1) / 2);
  return host + path.slice(0, headLen) + "…" + path.slice(path.length - tailLen);
}

function TestVerdictChip({ state }: { state: ProxyTestResult["state"] }) {
  if (state === "reached") return <Chip tone="success" dot>Reached</Chip>;
  if (state === "no_runner") return <Chip tone="neutral">Can&apos;t test here</Chip>;
  // Without this arm, not_run falls through to the plain warning chip below
  // and renders "Blocked" — the probe never ran, so nothing about this
  // redirect was actually observed.
  if (state === "not_run") return <Chip tone="neutral">Never ran</Chip>;
  // Without this arm, timed_out falls through to the plain warning chip below
  // and renders "Blocked" — the sandbox started and ran, it just never
  // reported completion.
  if (state === "timed_out") return <Chip tone="neutral">Probe never reported back</Chip>;
  return <Chip tone="warning" dot>{state === "bypass" ? "Redirect not enforced" : "Blocked"}</Chip>;
}

// Host proxy tab
export type ProbeUiState =
  | { kind: "idle" }
  // custom marks a custom-URL retry: the running view skips the builtin
  // probeLine (it names endpoints this run will not try).
  | { kind: "running"; elapsedSec: number; custom?: boolean }
  | { kind: "done"; result: ProxyTestResult };

export function useElapsedTimer(running: boolean): number {
  const [sec, setSec] = React.useState(0);
  React.useEffect(() => {
    if (!running) {
      setSec(0);
      return;
    }
    const start = Date.now();
    const id = setInterval(() => setSec(Math.round((Date.now() - start) / 1000)), 1000);
    return () => clearInterval(id);
  }, [running]);
  return sec;
}

// Egress redirection tab
function TokenChip({ tokenRef }: { tokenRef: string }) {
  return (
    <Chip tone="neutral" mono className="shrink-0 text-meta" title={`token: ${tokenRef} — injected proxy-side at fetch time; the sandbox never holds it`}>
      token
    </Chip>
  );
}

// WIRE-3: a distinct chip for a redirect wired to an Integration's credential
// (token_integration_ref) rather than a bare secret ref — without this the
// row looked identical to an untokened one, and typing a secret name into the
// empty Token field on save produced a both-token-sources body the server
// hard-rejects.
function IntegrationTokenChip({ integrationRef }: { integrationRef: string }) {
  return (
    <Chip tone="info" mono className="shrink-0 text-meta" title={`token via integration: ${integrationRef} — injected proxy-side at fetch time; the sandbox never holds it`}>
      integration
    </Chip>
  );
}

function NetworkOnlyChip() {
  return (
    <Chip tone="neutral" className="shrink-0 text-meta opacity-70" title={T.NET_ONLY_TIP}>
      network only
    </Chip>
  );
}

function RedirectRow({
  r,
  testState,
  onExpand,
  onTest,
  onRemove,
  operator,
}: {
  r: EgressRedirect;
  testState: ProbeUiState;
  onExpand: () => void;
  onTest: () => void;
  onRemove: () => void;
  operator: boolean;
}) {
  const testing = testState.kind === "running";
  return (
    <div
      className="flex cursor-pointer items-center gap-2.5 p-2.5 hover:bg-muted/40"
      title={`${r.from} → ${r.to}${r.token_secret_ref ? ` · token: ${r.token_secret_ref}` : r.token_integration_ref ? ` · token via integration: ${r.token_integration_ref}` : ""}`}
      role="button"
      tabIndex={0}
      onClick={onExpand}
      onKeyDown={(e) => {
        // Test and Remove live inside this row: a key pressed on them is theirs, not the row's.
        if (e.target !== e.currentTarget) return;
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onExpand();
        }
      }}
    >
      <Mono className="shrink-0 text-xs text-foreground">{compactEndpoint(r.from)}</Mono>
      <span className="shrink-0 text-meta text-muted-foreground">&rarr;</span>
      <Mono className="min-w-0 flex-1 truncate text-xs text-foreground">{compactEndpoint(r.to)}</Mono>
      {!r.ecosystem && <NetworkOnlyChip />}
      {r.token_secret_ref && <TokenChip tokenRef={r.token_secret_ref} />}
      {!r.token_secret_ref && r.token_integration_ref && <IntegrationTokenChip integrationRef={r.token_integration_ref} />}
      {testState.kind === "idle" && <span className="shrink-0 text-meta text-muted-foreground">Not tested</span>}
      {testState.kind === "running" && (
        <span className="inline-flex shrink-0 items-center gap-1.5 text-meta text-info">
          <Loader2 className="size-3 animate-spin" /> testing &middot; {testState.elapsedSec}s
        </span>
      )}
      {testState.kind === "done" && <TestVerdictChip state={testState.result.state} />}
      {testState.kind === "done" && testState.result.state === "reached" && testState.result.warning && (
        <span className="text-meta text-warning" title={testState.result.warning}>recording never reached the control plane</span>
      )}
      <Button
        size="sm"
        variant="outline"
        className="shrink-0"
        disabled={!operator || testing}
        onClick={(e) => {
          e.stopPropagation();
          onTest();
        }}
      >
        {testing ? "Testing…" : "Test"}
      </Button>
      <button
        type="button"
        aria-label={`Remove ${r.from} redirect`}
        title="Remove"
        disabled={!operator}
        className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground disabled:pointer-events-none disabled:opacity-40"
        onClick={(e) => {
          e.stopPropagation();
          onRemove();
        }}
      >
        &times;
      </button>
      {/* #459: one visible reason for both dead controls in this row, not a
          title tooltip a disabled/keyboard-unreachable control can't surface. */}
      {!operator && <span className="shrink-0 text-meta text-muted-foreground">{T.VIEWER_HINT}</span>}
    </div>
  );
}

function RedirectRowExpanded({
  r,
  onSave,
  onCancel,
  onRemove,
  operator,
}: {
  r: EgressRedirect;
  onSave: (next: EgressRedirect) => void;
  onCancel: () => void;
  onRemove: () => void;
  operator: boolean;
}) {
  const [from, setFrom] = React.useState(r.from);
  const [to, setTo] = React.useState(r.to);
  const [token, setToken] = React.useState(r.token_secret_ref ?? "");
  return (
    <div className="space-y-2.5 bg-primary/5 p-3">
      <div className="flex items-center gap-2">
        <span className="label-eyebrow">Editing — full values</span>
        <span className="flex-1" />
        <button type="button" className="text-xs text-muted-foreground hover:text-foreground" onClick={onCancel}>
          collapse
        </button>
      </div>
      <div className="grid grid-cols-2 gap-2.5">
        <Field label="From" htmlFor="eg-edit-from">
          <Input id="eg-edit-from" value={from} onChange={(e) => setFrom(e.target.value)} className="font-mono" />
        </Field>
        <Field label="To" htmlFor="eg-edit-to">
          <Input id="eg-edit-to" value={to} onChange={(e) => setTo(e.target.value)} className="font-mono" />
        </Field>
      </div>
      <Field label="Token secret name (optional)" htmlFor="eg-edit-token" hint="Injected proxy-side at fetch time — the sandbox never holds it.">
        <Input id="eg-edit-token" value={token} onChange={(e) => setToken(e.target.value)} placeholder="artifactory-token" className="font-mono" />
      </Field>
      {/* What this row actually DOES at run start — the ecosystem tier also
          writes a tool config file; everything else is network-only, and
          needs nothing more (the mock's expanded-row mechanism line). */}
      <p className="text-meta leading-snug text-muted-foreground">
        {r.ecosystem && ECOSYSTEM_CONFIG_FILE[r.ecosystem]
          ? `Runs also get a generated ${ECOSYSTEM_CONFIG_FILE[r.ecosystem]} pointing at the mirror — the network substitution covers anything that ignores it.`
          : T.NET_ONLY_TIP}
      </p>
      <div className="flex items-center gap-2">
        <Button
          size="sm"
          disabled={!operator}
          onClick={() => {
            // WIRE-3: typing a bare secret name here is the operator switching
            // AWAY from the integration-sourced token — clear it, or a
            // token_integration_ref surviving the spread alongside a freshly
            // non-empty token_secret_ref is the both-set body the server 400s.
            const bareToken = token.trim();
            onSave({
              ...r,
              from: from.trim(),
              to: to.trim(),
              token_secret_ref: bareToken || undefined,
              token_integration_ref: bareToken ? undefined : r.token_integration_ref,
            });
          }}
        >
          Save
        </Button>
        <Button size="sm" variant="ghost" onClick={onCancel}>
          Cancel
        </Button>
        {!operator && <span className="text-meta text-muted-foreground">{T.VIEWER_HINT}</span>}
        <span className="flex-1" />
        <Button size="sm" variant="ghost" className="text-danger hover:text-danger" disabled={!operator} onClick={onRemove}>
          Remove
        </Button>
      </div>
    </div>
  );
}

function FromCombobox({ id, value, onChange }: { id?: string; value: string; onChange: (v: string) => void }) {
  const [open, setOpen] = React.useState(false);
  // The suggestions are a shortcut, not the menu: redirecting a private host or
  // a bare IP is the whole reason this stopped being "artifact registries".
  // Without a CommandInput the list is select-only, CommandEmpty can never
  // render (nothing filters it), and the copy promising "type anything" is a
  // lie the UI can't keep.
  const [query, setQuery] = React.useState("");
  const typed = query.trim();
  const isNovel = typed !== "" && !EGRESS_SUGGEST.some(([url]) => url === typed);
  const pick = (v: string) => {
    onChange(v);
    setQuery("");
    setOpen(false);
  };
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button id={id} type="button" variant="outline" role="combobox" aria-expanded={open} className="w-full justify-between font-mono">
          <span className={cn("truncate", !value && "font-sans text-muted-foreground")}>{value || "https://…, host, or IP"}</span>
          <ChevronsUpDown className="size-4 shrink-0 opacity-50" />
        </Button>
      </PopoverTrigger>
      <PopoverContent className="w-[420px] p-0" align="start">
        <Command>
          <CommandInput value={query} onValueChange={setQuery} placeholder="https://…, host, or IP" className="font-mono" />
          <CommandList>
            <CommandEmpty>Or type anything — a full URL, a bare host, or an IP. It&apos;s redirected exactly as entered.</CommandEmpty>
            {isNovel && (
              // forceMount on the GROUP too, not just the item: cmdk counts only
              // items its filter SCORES, and a forced item scores nothing — so a
              // group left to the filter collapses to display:none and takes the
              // forced item down with it. Without this the typed host is in the
              // DOM but unclickable, and the CommandEmpty copy right above
              // ("type anything … redirected exactly as entered") is a promise
              // the UI cannot keep. The `isNovel &&` guard means the group only
              // exists when there IS a typed value, so nothing empty is forced.
              <CommandGroup forceMount>
                {/* forceMount + a value cmdk's filter always keeps: the typed
                    string must stay selectable even when it matches nothing. */}
                <CommandItem key="__custom" value={typed} forceMount onSelect={() => pick(typed)} className="font-mono">
                  <Check className="size-3.5 opacity-0" />
                  {typed}
                  <span className="ml-auto font-sans text-meta text-muted-foreground">use as typed</span>
                </CommandItem>
              </CommandGroup>
            )}
            <CommandGroup>
              {EGRESS_SUGGEST.map(([url, eco]) => (
                <CommandItem
                  key={url}
                  value={url}
                  // pick(url), not pick(v) — cmdk lowercases the value it hands
                  // back, and a redirect target is dialed verbatim.
                  onSelect={() => pick(url)}
                  className="justify-between font-mono"
                >
                  <span className="inline-flex items-center gap-2">
                    <Check className={cn("size-3.5", value === url ? "opacity-100" : "opacity-0")} />
                    {url}
                  </span>
                  <span className="font-sans text-meta text-muted-foreground">{eco}</span>
                </CommandItem>
              ))}
            </CommandGroup>
          </CommandList>
        </Command>
      </PopoverContent>
    </Popover>
  );
}

// The mock's ecosystem behavior: a redirect emits a per-tool config file only
// when `from` is exactly one of the well-known ecosystem registries; anything
// else (free text, a bare host/IP, a container registry) is network-only.
function ecosystemFor(from: string): string | undefined {
  return EGRESS_SUGGEST.find(([url]) => url === from)?.[1];
}

// The server's duplicate-From key (internal/api/site_config.go: lowercased, trimmed, the whole string, path
// included, matching findEgressRedirect's EqualFold compare). A comparison KEY only, never applied to what gets
// stored: the server normalises on save.
const duplicateKey = (raw: string): string => raw.trim().toLowerCase();

// F3-F5: a duplicate `from` is producible today (no
// client/server guard existed), and the rail keys redirects BY `from` — a
// collision would silently shadow one row's probe result with the other's.
// The plan's own correction rejects index-keying (`:409-415` shifts every
// later row's verdict); disabling Add on the collision is the smaller fix.
// Whether r's From still points at the To r names in saved: a test result counts only for the redirect it tested,
// so a test still running when its To is saved anew is dropped, not recorded as the new target's verdict (#3517).
export const isSavedRedirect = (saved: readonly EgressRedirect[], r: EgressRedirect): boolean =>
  saved.some((s) => s.from === r.from && s.to === r.to);

// The number of each redirect's newest test, by `from`. A test can outlive the tab and the step that started it, so the
// count does too: an answer counts only while its test is still the newest.
const newestTest = new Map<string, number>();
/** Starts a new count for `from` and returns it: any answer still out for it is ignored from here on. */
export function supersedeTest(from: string): number {
  const n = (newestTest.get(from) ?? 0) + 1;
  newestTest.set(from, n);
  return n;
}

const ADD_REDIRECT_COLLISION = "A redirect already exists for this From — edit that row instead of adding a duplicate.";

function AddRedirectForm({
  onAdd,
  operator,
  existingFroms,
}: {
  /** Resolves true once the save landed — only then is the form cleared (#492). */
  onAdd: (r: EgressRedirect) => Promise<boolean>;
  operator: boolean;
  /** The `from` of every redirect already configured — Add is refused on a
   *  match: a duplicate `from` is otherwise producible with no
   *  client/server guard, and the rest of this file keys a redirect BY its
   *  `from` (there is no server id), so a collision silently shadows one
   *  row's probe result with the other's. */
  existingFroms: string[];
}) {
  const [from, setFrom] = React.useState("");
  const [to, setTo] = React.useState("");
  const [token, setToken] = React.useState("");
  const trimmedFrom = from.trim();
  const collision =
    trimmedFrom !== "" &&
    existingFroms.some((f) => duplicateKey(f) === duplicateKey(trimmedFrom));

  const add = async () => {
    const f = trimmedFrom;
    const t = to.trim();
    if (!f || !t || collision) return;
    const eco = ecosystemFor(f);
    // #492: a refused save (a 412 from another tab's write, or any failure)
    // keeps what the operator typed — mutate() already toasted why.
    if (!(await onAdd({ from: f, to: t, token_secret_ref: token.trim() || undefined, ecosystem: eco && eco !== "container images" ? eco : undefined }))) return;
    setFrom("");
    setTo("");
    setToken("");
  };

  return (
    <div className="space-y-3 rounded-xl border border-border p-4">
      <div className="grid grid-cols-2 gap-2.5">
        <Field label="From" htmlFor="eg-add-from" hint="The public endpoint a run would reach — pick a common source or type any URL, host, or IP.">
          <FromCombobox id="eg-add-from" value={from} onChange={setFrom} />
        </Field>
        <Field label="To" htmlFor="eg-add-to">
          <Input id="eg-add-to" value={to} onChange={(e) => setTo(e.target.value)} placeholder="https://artifactory.corp.internal/… — or a host/IP" className="font-mono" />
        </Field>
      </div>
      <Field label="Token secret name (optional)" htmlFor="eg-add-token" hint="Injected proxy-side at fetch time — the sandbox never holds it.">
        <Input id="eg-add-token" value={token} onChange={(e) => setToken(e.target.value)} placeholder="artifactory-token" className="font-mono" />
      </Field>
      {collision && <p className="text-xs text-danger">{ADD_REDIRECT_COLLISION}</p>}
      <Button variant="outline" size="sm" disabled={!operator || !trimmedFrom || !to.trim() || collision} onClick={add}>
        + Add redirect
      </Button>
    </div>
  );
}

/** The notice both Corporate network tabs show while no document has loaded and the last read failed. */
export function SiteConfigLoadFailed({ onReload }: { onReload?: () => unknown }) {
  return (
    <div className="flex flex-wrap items-center gap-2">
      <p role="alert" className="text-sm text-muted-foreground">{SITE.PROXY_LOAD_FAILED}</p>
      {onReload && (
        <Button variant="outline" size="sm" onClick={() => void onReload()}>
          <RotateCw className="size-3.5" />
          {SITE.PROXY_RETRY}
        </Button>
      )}
    </div>
  );
}

export function EgressTab({
  siteConfig,
  loadFailed = false,
  onReload,
  mutate,
  operator,
  initialProbes,
  onProbeResult,
  testAllSignal = 0,
  onTestAllConsumed,
}: {
  siteConfig: SiteConfig | null;
  loadFailed?: boolean;
  onReload?: () => unknown;
  mutate: (next: SiteConfig, errorMessage: string) => Promise<boolean>;
  operator: boolean;
  /** Each redirect's last result from a PRIOR visit to this step, keyed by `from` (see setup-screen.tsx's corpGate) — seeds each row back to what it last observed. */
  initialProbes: Record<string, ProxyTestResult>;
  /** Reports a redirect's terminal probe result upward, with the redirect it tested (stored by `from`), so it survives leaving/re-entering the step and can gate Next (see steps.ts's corpNetworkGate). undefined: the test was refused or failed, so no earlier result stands. */
  onProbeResult: (r: EgressRedirect, result: ProxyTestResult | undefined) => void;
  /** Bumped by the footer's "Test all redirects" gate action (corp-network-step.tsx) — each increment fires testAll once this tab is mounted. */
  testAllSignal?: number;
  /** Fired the moment a bumped testAllSignal is consumed, so the OWNER (which
   *  survives this tab unmounting on a tab switch) can zero it back down —
   *  without that, a remount (leaving Egress and coming back) sees the SAME
   *  stale non-zero signal as "new" and re-fires the whole sweep, each row a
   *  real throwaway sandbox launch the operator never asked for again. */
  onTestAllConsumed?: () => void;
}) {
  const redirects = siteConfig?.egress_redirects ?? [];
  // A save replaces the whole document, so it needs the loaded one and its ETag (the Host proxy tab's guard).
  const seeded = siteConfig !== null;
  const canEdit = operator && seeded;
  const [expandedFrom, setExpandedFrom] = React.useState<string | null>(null);
  // Seeded once at mount only (the lazy-initializer form runs exactly once) —
  // same rationale as HostProxyTab's `test` state and the file's existing
  // seededRef pattern: a later reload must never stomp in-progress state.
  // Keyed by `from` — the same identity redirectProbes/initialProbes already
  // use — not array index: an index is positional, so removing a redirect
  // shifts every LATER row into the slot the deleted row's verdict still
  // occupies, showing the wrong row as tested.
  const [testStates, setTestStates] = React.useState<Record<string, ProbeUiState>>(() => {
    const seeded: Record<string, ProbeUiState> = {};
    redirects.forEach((r) => {
      const prior = initialProbes[r.from];
      if (prior) seeded[r.from] = { kind: "done", result: prior };
    });
    return seeded;
  });
  // The redirects as last saved: a save that landed sets it at once, ahead of the reload that brings new props.
  const savedRef = React.useRef(redirects);
  React.useEffect(() => {
    savedRef.current = siteConfig?.egress_redirects ?? [];
  }, [siteConfig]);

  // B2: `egress_redirects` is compiled into the sidecar at dispatch, so every
  // save here (add / edit / remove) says when it applies — the same note the
  // upstream-proxy saves carry. One site, because every row action routes here.
  // Resolves whether the save landed, so the add form / edit row keep the
  // operator's draft on a refusal instead of clearing it (#492).
  const setRedirects = async (next: EgressRedirect[]) => {
    const ok = await mutate({ ...(siteConfig ?? {}), egress_redirects: next }, "Failed to save the egress redirect");
    if (ok) {
      savedRef.current = next;
      toast.success("Egress redirects saved", { description: SITE.SAVE_NOTE });
      setTestStates((s) => keepCurrentRedirects(siteConfig, { egress_redirects: next }, s) ?? s);
    }
    return ok;
  };

  const runTest = async (r: EgressRedirect) => {
    const test = supersedeTest(r.from);
    const superseded = () => newestTest.get(r.from) !== test;
    setTestStates((s) => ({ ...s, [r.from]: { kind: "running", elapsedSec: 0 } }));
    try {
      const result = await healthApi.testRedirect(r.from, r.to);
      if (superseded() || !isSavedRedirect(savedRef.current, r)) return;
      setTestStates((s) => ({ ...s, [r.from]: { kind: "done", result } }));
      onProbeResult(r, result);
    } catch (e) {
      if (superseded()) return;
      // See the proxy tab's runTest: a failed request is not a "blocked" verdict. It is no "reached" either: a refused
      // redirect answers here, so the row and the gate both go back to not tested.
      toast.error(`Could not test the ${r.from} redirect`, { description: getErrorMessage(e) });
      if (!isSavedRedirect(savedRef.current, r)) return;
      setTestStates((s) => ({ ...s, [r.from]: { kind: "idle" } }));
      onProbeResult(r, undefined);
    }
  };
  const testAll = () => redirects.forEach((r) => runTest(r));
  // The footer's gate action lands as a bumped counter: the step switches to
  // this tab and increments, and the freshly-mounted tab fires the sweep. A
  // ref here would NOT do — this component unmounts whenever the step's tab
  // ternary switches to Host proxy, and remounts fresh (firedSignal reset to
  // 0) on the way back, re-reading the SAME already-handled testAllSignal as
  // new. Reporting consumption up to the owner (which survives the unmount)
  // and having it zero the prop back down is what actually makes this a
  // ONE-SHOT trigger.
  React.useEffect(() => {
    if (testAllSignal > 0) {
      onTestAllConsumed?.();
      testAll();
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- testAll/onTestAllConsumed re-created per render; the signal is the trigger
  }, [testAllSignal]);

  return (
    <div className="space-y-3.5">
      <p className="text-sm leading-relaxed text-muted-foreground">{T.EGRESS_DESC}</p>
      {redirects.length > 0 && (
        <>
          <div className="rounded-lg border border-border">
            {redirects.map((r, i) =>
              r.from === expandedFrom ? (
                <div key={r.from} className={i > 0 ? "border-t border-border" : undefined}>
                  <RedirectRowExpanded
                    r={r}
                    operator={operator}
                    onCancel={() => setExpandedFrom(null)}
                    onSave={async (next) => {
                      if (await setRedirects(redirects.map((row) => (row.from === r.from ? next : row)))) setExpandedFrom(null);
                    }}
                    onRemove={async () => {
                      if (await setRedirects(redirects.filter((row) => row.from !== r.from))) setExpandedFrom(null);
                    }}
                  />
                </div>
              ) : (
                <div key={r.from} className={i > 0 ? "border-t border-border" : undefined}>
                  <TickingRow
                    r={r}
                    testState={testStates[r.from] ?? { kind: "idle" }}
                    onExpand={() => setExpandedFrom(r.from)}
                    onTest={() => runTest(r)}
                    onRemove={() => setRedirects(redirects.filter((row) => row.from !== r.from))}
                    operator={operator}
                  />
                </div>
              ),
            )}
          </div>
          <div className="flex items-center gap-2">
            <p className="text-meta text-muted-foreground">Full values on hover — click a row to edit.</p>
            <span className="flex-1" />
            <Button size="sm" variant="outline" disabled={!operator} onClick={testAll}>
              Test all
            </Button>
          </div>
        </>
      )}
      {/* No forced visit any more (steps.ts), so no check icon dressed as an
          answer the operator never gave — just the quiet fact. */}
      {operator && !seeded && (loadFailed ? <SiteConfigLoadFailed onReload={onReload} /> : <p className="text-sm text-muted-foreground">{SITE.PROXY_LOADING}</p>)}
      {redirects.length === 0 && (!operator || seeded) && (
        <p className="max-w-[560px] text-body leading-snug text-muted-foreground">{T.EGRESS_SEEN_EMPTY}</p>
      )}
      <AddRedirectForm
        operator={canEdit}
        existingFroms={redirects.map((r) => r.from)}
        onAdd={(r) => setRedirects([...redirects, r])}
      />
    </div>
  );
}

// RedirectRow's elapsed-seconds ticker needs its own interval while THAT row
// is running — lifted into a tiny wrapper so EgressTab's testStates map stays
// a plain record of terminal results; each row ticks its OWN clock locally
// (useElapsedTimer only resets when `running` flips, so a sibling row's Test
// All click re-rendering this one doesn't touch it) — no need to write the
// live count back into the shared map for that to work.
function TickingRow(props: {
  r: EgressRedirect;
  testState: ProbeUiState;
  onExpand: () => void;
  onTest: () => void;
  onRemove: () => void;
  operator: boolean;
}) {
  const { testState, ...rest } = props;
  const elapsed = useElapsedTimer(testState.kind === "running");
  const live: ProbeUiState = testState.kind === "running" ? { kind: "running", elapsedSec: elapsed } : testState;
  return <RedirectRow {...rest} testState={live} />;
}

