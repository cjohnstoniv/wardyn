/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The setup funnel's derived, render-only pieces: step badges, the footer gates and the status-unreadable panel.
import * as React from "react";
import { Link } from "react-router-dom";
import type { SetupStatus } from "../../../lib/types";
import { type CorpStepActions } from "./corp-network-step";
import { T } from "../../../lib/integrations";
import { NO_BARRIER } from "../../wardyn/copy";
import {
  OPTIONAL_STEPS,
  corpNetworkGate,
  stepBadges,
  stepDone,
  type CorpGateActionKind,
  type CorpNetworkState,
  type SetupStepId,
} from "./steps";

  // A manually-opened funnel whose setup status read failed: say THAT,
  // instead of rendering step bodies (no-runner danger card, "Needs setup"
  // badges) built from the synthetic fallback's made-up fields.
export function SetupUnreachable({ rechecking, onRecheck }: { rechecking: boolean; onRecheck: () => void }) {
  return (
      <div className="mx-auto w-full max-w-[1200px] px-6 py-8">
        <h1 className="text-page text-foreground">
          Getting started
        </h1>
        <div className="mt-4 max-w-xl rounded-lg border border-border bg-muted/40 p-4">
          <p className="text-sm text-foreground">Couldn&apos;t load setup status.</p>
          <p className="mt-1 text-sm leading-relaxed text-muted-foreground">
            The setup status request failed, so nothing on this page would be
            accurate. Check that the Wardyn service is running and reachable
            from this browser, then re-check.
          </p>
          <button
            className="mt-3 rounded-md border border-border px-3 py-1.5 text-sm text-foreground hover:bg-muted disabled:opacity-50"
            onClick={onRecheck}
            disabled={rechecking}
          >
            {rechecking ? "Re-checking…" : "Re-check"}
          </button>
        </div>
      </div>
  );
}

export function deriveStepView({
  status, readiness, workspaces, integrationsCount, corpNetwork, corpRedirects, providerCount,
  skippedIntegrations, providersRead, visitedSteps,
}: {
  status: SetupStatus;
  readiness: Parameters<typeof stepBadges>[1];
  workspaces: Parameters<typeof stepBadges>[2];
  integrationsCount: number;
  corpNetwork: CorpNetworkState;
  corpRedirects: Parameters<typeof stepBadges>[5];
  providerCount: number;
  skippedIntegrations: boolean;
  providersRead: "pending" | "failed" | "ok";
  visitedSteps: ReadonlySet<SetupStepId>;
}) {
  const badges = stepBadges(
    status,
    readiness,
    workspaces,
    integrationsCount,
    corpNetwork,
    corpRedirects,
    providerCount,
  );
  const done = stepDone(
    status,
    readiness,
    workspaces,
    integrationsCount,
    corpNetwork,
    corpRedirects,
    providerCount,
  );
  // An explicitly-skipped (optional) Integrations step earns its checkmark — a
  // deliberate "nothing connected" decision reads as done, not as an unfinished
  // "Optional". A real connected integration always wins and shows its own
  // "Ready · N connected" badge (stepBadges/stepDone already handle that case).
  if (integrationsCount === 0 && skippedIntegrations) {
    done.integrations = true;
    badges.integrations = { text: "Skipped", tone: "neutral" };
  }
  // A failed provider read before any good one: the step's state is not known, which is not the same as "Skipped".
  if (providersRead === "failed") badges.providers = { text: "Unavailable · re-check", tone: "warning" };
  // Corporate network has no skip override any more: it's mandatory, and
  // stepDone/stepBadges already read the real gate (corpNetworkGate)
  // above — no_runner / not_run are the only honest bypasses, folded into that ladder.
  // A4: an optional step the operator navigated away from without configuring it
  // reads "Skipped" instead of a perpetual, un-acted-on "Optional" — a neutral
  // "you saw this and moved on" marker. Scoped to the exact still-default badge
  // (neutral "Optional") so anything the two overrides above (or stepBadges/
  // stepDone themselves) already upgraded — Done · demo run, a connected
  // integration's Ready, workspaces' In progress — wins outright and is left
  // alone.
  for (const id of OPTIONAL_STEPS) {
    if (
      visitedSteps.has(id) &&
      !done[id] &&
      badges[id].tone === "neutral" &&
      badges[id].text === "Optional"
    ) {
      badges[id] = { text: "Skipped", tone: "neutral" };
    }
  }
  return { badges, done };
}

export function deriveNextGate({
  stepId, corpTab, corpNetwork, corpRedirects, corpActionsRef, setCorpTab,
}: {
  stepId: SetupStepId;
  corpTab: "proxy" | "egress";
  corpNetwork: CorpNetworkState;
  corpRedirects: Parameters<typeof corpNetworkGate>[1];
  corpActionsRef: React.MutableRefObject<CorpStepActions | null>;
  setCorpTab: (t: "proxy" | "egress") => void;
}) {
  // The Next-button gate — only Corporate network produces one today. Computed
  // fresh from the SAME corpNetwork/corpRedirects stepDone.corp_network above
  // already read, so the badge, the checkmark, and this can never disagree.
  // While the gate is OFF, its ACTION is the footer's button (in place of a
  // disabled Next — one launch point that names what it will do); while it is
  // ON a head/reason can still be present (no_runner / a custom-endpoint
  // pass) and renders as a neutral standing note beside the ENABLED button.
  const corpGateResult =
    stepId === "corp_network"
      ? corpNetworkGate(corpNetwork, corpRedirects, corpTab)
      : null;
  const dispatchCorpAction = (kind: CorpGateActionKind) => {
    const a = corpActionsRef.current;
    if (!a) return;
    if (kind === "probe") a.probe();
    else if (kind === "probe_custom") a.probeCustom();
    else if (kind === "open_egress") a.openEgress();
    else a.testRedirects();
  };
  // The forward walk passes THROUGH Egress redirection rather than over it
  // (navigation, not a gate — the visit rung stays deleted): from Host proxy
  // a rendered Next reads "Next: Egress redirection" and switches the tab —
  // including the disabled one while a probe is in flight, so the footer
  // already names where a pass will go; from Egress redirection it hands off
  // to Integrations as usual. Back mirrors it below.
  const corpOnProxyTab = stepId === "corp_network" && corpTab === "proxy";
  // The probe is launched from the Connectivity tile, which says what it found, so a
  // blocked probe rung keeps only its headline in the footer, as Next's visible
  // reason. An open gate's standing note and the redirect rungs' sentence (it names
  // the rows to fix) stay, with the redirect rungs' action.
  const corpRedirectRung =
    corpGateResult?.head === T.GATE_HEAD_EGRESS_FAILING || corpGateResult?.head === T.GATE_HEAD_EGRESS_UNTESTED;
  const corpFooterAction =
    corpGateResult?.action && corpGateResult.action.kind !== "probe" && corpGateResult.action.kind !== "probe_custom"
      ? corpGateResult.action
      : undefined;
  return corpGateResult
    ? {
        blocked: !corpGateResult.on,
        head: corpGateResult.head,
        reason: corpGateResult.on || corpRedirectRung ? corpGateResult.reason : undefined,
        tone: corpGateResult.tone,
        action: corpFooterAction
          ? {
              label: corpFooterAction.label,
              onClick: () => dispatchCorpAction(corpFooterAction.kind),
            }
          : undefined,
        nextLabel: corpOnProxyTab ? "Next: Egress redirection" : undefined,
        onNext: corpOnProxyTab ? () => setCorpTab("egress") : undefined,
      }
    : undefined;
}

export function deriveFinishGate(readiness: { barrierReady: boolean }) {
  // #214 — Setup cannot finish on a host with no barrier: this is the one
  // decision the maintainer was most warned about, and it is deliberate.
  // `readiness.barrierReady` (lib/readiness.ts's deriveReadiness) is NOT the
  // same fact New Run's own noBarrierOnHost gates Launch on (#1328 review
  // F3): that one folds a nil runner AND a member's redacted empty status to
  // "unknown" and leaves Launch enabled rather than guess, where this is a
  // deployment-wide fact that is always resolved once status has landed —
  // the same one the shell banner, the top bar and environment-step.tsx's
  // own danger card read. This funnel is the one surface that can genuinely
  // trap someone (#214's own acceptance), so it stays the stricter of the
  // two on purpose.
  //
  // The route is RELATIVE (`?step=environment`, #1328 review F2), not
  // NO_BARRIER.ADMIN_ROUTE's absolute `/admin/setup?...`: this gate renders
  // inside the funnel itself, which mounts at EITHER /setup or /admin/setup
  // depending on which view sent an operator here (App.tsx's RequireSetup) —
  // a query-only link resolves against whichever one is already current, so
  // following it can never itself switch the view out from under an admin.
  return !readiness.barrierReady
    ? {
        head: NO_BARRIER.FINISH_GATE_HEAD,
        reason: (
          <>
            {NO_BARRIER.FINISH_GATE_REASON}{" "}
            <Link to={NO_BARRIER.RELATIVE_ROUTE} className="font-medium text-info hover:underline">
              {NO_BARRIER.CTA}
            </Link>
            .
          </>
        ),
      }
    : undefined;
}
