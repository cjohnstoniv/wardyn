/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Corporate network — Getting Started step 3 of 4 (REQUIRED_STEPS in steps.ts), BEFORE Integrations (see
// steps.ts for why the order itself is the fix). Two sub-tabs: Host proxy
// (evidence read from this host, over the config sandboxes actually use, over
// a real Test probe) and Egress redirection (the SiteConfig.egress_redirects
// list — package-registry mirrors and, more generally, any outbound
// URL/host/IP redirect). Mirrors the mock's corpStep/proxyPanel/egressPanel
// (mockup2/wardyn-integrations.js) with two deliberate departures from it,
// both called out where they happen:
//   1. The masked "cred" display is the SAME editable Proxy URL field with its
//      `type` flipped to "password" once it carries a username/password,
//      instead of a second read-only field — the native input-masking
//      primitive, not a hand-rolled partial-mask string.
//   2. A row's own Test button disables + relabels while THAT row is testing
//      (the mock left it always-enabled/"Test" — inconsistent with the proxy
//      Test button one panel over, which already disables while running).
//
// GATED, unlike the mock: Next won't advance to Integrations without proof of
// internet access (a passing test-proxy probe), a look at Egress redirection
// (empty is a fine answer, but it has to be an answered question), and every
// configured redirect testing reached — see steps.ts's corpNetworkGate,
// the single source of truth setup-layout.tsx's Next button, the rail badge,
// and this step's own done-ness all read. no_runner / not_run are the honest bypasses:
// Wardyn is structurally unable to probe on this host, so holding the gate
// open would trap the operator with no way to ever satisfy it. The gate's
// PROOF (the held tests) is lifted to the orchestrator
// (setup-screen.tsx, via the gate/onGateChange props below) because this
// component unmounts on navigation and the proof must survive leaving and
// re-entering the step.
import * as React from "react";
import { toast } from "../../../lib/account-toasts";
import type { EgressRedirect, SetupStatus, SiteConfig } from "../../../lib/types";
import { health as healthApi, type ProxyTestResult } from "../../../lib/api/health";
import { HttpError } from "../../../lib/api/core";
import { getErrorMessage } from "../../../lib/format";
import { T } from "../../../lib/integrations";
import { SITE } from "../../wardyn/copy";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../../ui/tabs";
import { useOperator } from "../../wardyn/operator-context";
import { useSiteConfigStep } from "./step-bodies";
import { EgressTab, probeUiState, useElapsedTimer, type ProbeUiState } from "./corp-network-egress";

// compactEndpoint moved with the egress family; re-exported so its tests and
// any caller keep one import path for this step's helpers.
export { compactEndpoint } from "./corp-network-egress";
import { currentTests, redirectTestKeys, upstreamKey, type CorpHeldGate, type HeldTest } from "./steps";
// HostProxyTab (+ EvidenceBlock/ProxyTestBlock and the evidence-reading pure
// helpers) moved to corp-network-proxy.tsx — the same size-gate split
// corp-network-egress.tsx already got for the Egress tab. Re-exported so every
// existing importer (setup-screen.tsx, this step's own tests) keeps working
// unchanged.
import { HostProxyTab } from "./corp-network-proxy";
export { hasUserinfo, isProxyConfigured, proxyDetected } from "./corp-network-proxy";

// Numbers every test, across mounts: a test can outlive the tab and the step that started it.
let lastRun = 0;

// Top-level step

// The step's imperative fix-it handlers, registered up to the orchestrator
// (setup-screen.tsx) so the footer's gate action — rendered by SetupLayout,
// far outside this tree — can reach in: run the probe, open the egress tab,
// fire the redirect tests. The gate row is the ONE place a probe is launched
// from while the gate is locked (the mock's corpFoot `action`).
export interface CorpStepActions {
  probe: () => void;
  probeCustom: () => void;
  openEgress: () => void;
  testRedirects: () => void;
}

export function CorpNetworkStep({
  status,
  siteConfig,
  siteConfigFailed = false,
  reloadSiteConfig,
  saveSiteConfig,
  gate,
  onGateChange,
  onRecheck = reloadSiteConfig,
  registerActions,
  tab: tabProp,
  onTabChange,
  secretNames,
}: {
  status: SetupStatus;
  siteConfig: SiteConfig | null;
  /** The last site-config read failed (setup-screen.tsx's reloadSiteConfig). */
  siteConfigFailed?: boolean;
  reloadSiteConfig: () => Promise<void>;
  saveSiteConfig: (next: SiteConfig) => Promise<void>;
  /** The tests that gate Next — held by the orchestrator
   *  (setup-screen.tsx), not here, because this component unmounts on
   *  navigation and the proof must survive leaving and re-entering the step. */
  gate: CorpHeldGate;
  onGateChange: (change: (g: CorpHeldGate) => CorpHeldGate) => void;
  /** Run after a save changes the proxy, so the evidence and graded check re-read: the orchestrator's FULL recheck
   *  (status + site-config). The step's one visible Re-check is in the layout's header row (#2847). Falls back to
   *  reloadSiteConfig (site-config only) for standalone/test renders that don't wire the orchestrator up. */
  onRecheck?: () => void;
  registerActions?: (a: CorpStepActions | null) => void;
  /** Controlled sub-tab (the orchestrator owns it so the FOOTER can walk the
   *  tabs — Next on Host proxy goes to Egress redirection, not the exit; see
   *  setup-screen.tsx). Standalone renders (tests) omit both and the step
   *  falls back to its own state. */
  tab?: "proxy" | "egress";
  onTabChange?: (t: "proxy" | "egress") => void;
  /** The store's live secret names — see HostProxyTab's
   *  secretRefDangling and the AddSecretDialog existingNames wiring below.
   *  Optional and UNKNOWN (not "empty") when omitted — a standalone/test
   *  render that doesn't wire the orchestrator's list up must never read a
   *  real secret ref as dangling just because nothing was passed. */
  secretNames?: string[];
}) {
  const operator = useOperator();
  const [innerTab, setInnerTab] = React.useState<"proxy" | "egress">("proxy");
  const tab = tabProp ?? innerTab;
  const setTab = onTabChange ?? setInnerTab;

  const tests = currentTests(gate, siteConfig);
  const hold = (from: string | undefined, change: (t: HeldTest | undefined) => HeldTest | undefined) =>
    onGateChange((g) =>
      from === undefined
        ? { ...g, proxyTest: change(g.proxyTest) }
        : { ...g, redirectTests: { ...g.redirectTests, [from]: change(g.redirectTests[from]) } },
    );
  // One test, of the proxy (from undefined) or of a redirect. The server tests what is stored when it runs, which
  // another tab may have changed, so the saved settings are read again before the answer is held: it then counts only
  // if they are still the ones on screen here. onFail says whether the last answer still stands.
  const runHeld = async (
    from: string | undefined,
    key: string,
    call: () => Promise<ProxyTestResult>,
    onFail: (e: unknown) => boolean,
    custom?: boolean,
  ) => {
    const run = ++lastRun;
    hold(from, (t) => ({ key, run, custom, result: t?.key === key ? t.result : undefined }));
    let result: ProxyTestResult | undefined;
    let keepLast = false;
    try {
      result = await call();
    } catch (e) {
      keepLast = onFail(e);
    }
    await reloadSiteConfig();
    hold(from, (t) => (t?.run === run ? { key, result: result ?? (keepLast ? t.result : undefined) } : t));
  };

  // ---- The probe, run from HERE (not in HostProxyTab): the gate row can fire it
  // from either tab, and its UI state must survive tab switches. ----
  const [customReject, setCustomReject] = React.useState<string | null>(null);
  const runTest = async (customUrl?: string) => {
    setCustomReject(null);
    const onFail = (e: unknown) => {
      // A request that never produced a probe result is NOT a probe verdict. Rendering
      // it as "blocked" would blame the corporate network for a 403, a restarted
      // wardynd, or a bad payload — sending the operator to debug a firewall that is
      // working fine.
      if (customUrl && e instanceof HttpError && e.status === 400) {
        // A rejected custom URL renders INLINE in the block that asked for it,
        // the server's own message verbatim (T.CUSTOM_REJECT_WHY), and the
        // failed result that revealed the block stays on screen — a toast
        // would vanish with the reason while the operator is mid-recovery.
        setCustomReject(`Rejected: “${customUrl}” — ${getErrorMessage(e)}. Nothing was launched.`);
      } else {
        toast.error("Could not run the proxy test", { description: getErrorMessage(e) });
      }
      return true;
    };
    await runHeld(undefined, upstreamKey(siteConfig), () => healthApi.testProxy(customUrl), onFail, !!customUrl);
  };
  const test = probeUiState(tests.proxy);
  const elapsed = useElapsedTimer(test.kind === "running");
  const liveTest: ProbeUiState = test.kind === "running" ? { ...test, elapsedSec: elapsed } : test;

  const runRedirectTest = (r: EgressRedirect) => {
    const onFail = (e: unknown) => {
      // As above, a failed request is not a "blocked" verdict. It is no "reached" either: a refused
      // redirect answers here, so the row and the gate both go back to not tested.
      toast.error(`Could not test the ${r.from} redirect`, { description: getErrorMessage(e) });
      return false;
    };
    return runHeld(r.from, redirectTestKeys(siteConfig).get(r.from) ?? "", () => healthApi.testRedirect(r.from, r.to), onFail);
  };

  // What the builtin probe is about to traverse, named up front (the mock's
  // probeLine) — endpoints mirror internal/api/site_config_probe.go's targets.
  const upstreamLabel =
    siteConfig?.upstream_proxy_url ||
    (siteConfig?.upstream_proxy_secret_ref ? `the upstream in secret ${siteConfig.upstream_proxy_secret_ref}` : "");
  const probeLine = `The probe will try www.msftconnecttest.com and detectportal.firefox.com ${
    upstreamLabel ? `through wardyn-proxy → ${upstreamLabel}` : "directly"
  }, match their published payloads, and report what actually happened.`;

  // Fired by the footer's "Test all redirects" action: switching to the egress
  // tab mounts EgressTab, and the bumped signal fires its testAll once up.
  const [testAllSignal, setTestAllSignal] = React.useState(0);

  const { saving, mutate } = useSiteConfigStep(reloadSiteConfig, saveSiteConfig);

  // Registered once; the handlers read the LATEST runTest/draft through refs,
  // so a keystroke in the custom field never re-registers anything.
  const runTestRef = React.useRef(runTest);
  runTestRef.current = runTest;
  const draftRef = React.useRef(gate.customDraft);
  draftRef.current = gate.customDraft;
  React.useEffect(() => {
    if (!registerActions) return;
    registerActions({
      probe: () => {
        setTab("proxy");
        void runTestRef.current();
      },
      probeCustom: () => {
        setTab("proxy");
        const draft = draftRef.current.trim();
        if (draft) void runTestRef.current(draft);
      },
      openEgress: () => setTab("egress"),
      testRedirects: () => {
        setTab("egress");
        setTestAllSignal((n) => n + 1);
      },
    });
    return () => registerActions(null);
  }, [registerActions, setTab]);

  // The dot means only "configured rows not yet proven" — never "you haven't
  // looked" (no rung demands a visit any more; see steps.ts).
  const redirectRows = siteConfig?.egress_redirects ?? [];
  const egressDot = redirectRows.some((r) => tests.redirects[r.from]?.result?.state !== "reached");

  // The server's graded host_proxy check — the SAME row the Review
  // step lists, surfaced here too (see HostProxyCheckNote) since Review sits
  // behind this step's own mandatory gate.
  const hostProxyCheck = status.checks.find((c) => c.id === "host_proxy");

  return (
    <div className="space-y-5">
      <p className="text-sm leading-relaxed text-muted-foreground">{T.CORP_LEDE}</p>
      {/* F22: WARDYN_TRUSTED_CA_FILE's count — a bare number, never a host
          name or PEM content, so it renders unredacted for every caller. */}
      {!!status.trusted_ca_certs && (
        <p className="text-meta text-muted-foreground">{SITE.TRUSTED_CA_COUNT(status.trusted_ca_certs)}</p>
      )}

      <Tabs value={tab} onValueChange={(v) => setTab(v as typeof tab)}>
        <TabsList>
          <TabsTrigger value="proxy">Host proxy</TabsTrigger>
          <TabsTrigger value="egress">
            Egress redirection
            {egressDot && <span aria-hidden className="ml-1.5 inline-block size-1.5 rounded-full bg-warning" />}
          </TabsTrigger>
        </TabsList>

        <TabsContent value="proxy">
        <HostProxyTab
          siteConfig={siteConfig}
          loadFailed={siteConfigFailed}
          onReload={reloadSiteConfig}
          detection={status.host_proxy}
          hostProxyCheck={hostProxyCheck}
          secretNames={secretNames}
          mutate={mutate}
          saving={saving}
          operator={operator}
          onRecheck={onRecheck}
          // The saved ref may keep its name while its value changes, which no key can show.
          onSecretStored={() => onGateChange((g) => ({ ...g, proxyTest: undefined, redirectTests: {} }))}
          probe={{
            state: liveTest,
            onTest: () => runTest(),
            onTestCustom: () => {
              const draft = gate.customDraft.trim();
              if (draft) void runTest(draft);
            },
            probeLine,
            customReject,
            customDraft: gate.customDraft,
            onCustomDraftChange: (v) => onGateChange((g) => ({ ...g, customDraft: v })),
          }}
        />
        </TabsContent>
        <TabsContent value="egress">
        <EgressTab
          siteConfig={siteConfig}
          loadFailed={siteConfigFailed}
          onReload={reloadSiteConfig}
          mutate={mutate}
          operator={operator}
          tests={tests.redirects}
          onTest={runRedirectTest}
          testAllSignal={testAllSignal}
          onTestAllConsumed={() => setTestAllSignal(0)}
        />
        </TabsContent>
      </Tabs>
    </div>
  );
}
