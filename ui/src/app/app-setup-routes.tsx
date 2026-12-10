/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { RouteFallback } from "./components/wardyn/route-fallback";
import { Navigate, Outlet, useLocation } from "react-router-dom";
// From setup-gate, NOT setup-screen: the screen re-exports this, but importing it
// from there drags the whole funnel (→ integrations → harness-login → xterm) into
// the entry chunk and defeats the /setup route's code-splitting.
import {
  firstRunLanding,
  gateAlreadyFired,
  markGateFired,
  setupGateActive,
} from "./components/screens/setup/setup-gate";
import {
  useOperatorResolved,
  useRole,
  useRoleResolved,
} from "./components/wardyn/operator-context";
import { useViewAccess, viewLanding } from "./components/wardyn/console-view";
import type { SetupStatus } from "./lib/types";
import { GettingStarted } from "./lazy-routes";

// `/setup` is a member's landing route too (setup-gate.ts's setupGateActive
// redirects a gated install here regardless of role) — reached on a COLD
// document load (bookmark, reload, the SSO callback's return) before the real
// role is known. Held here until roleResolved, the same idiom FirstRunLanding
// above uses to hold `/` open until the real role answers.
//
// Defence in depth, not the only thing standing between a cold load and the
// admin funnel: the shell already paints NO route at all while identity is
// settled-but-unknown (app-shell.tsx's `identityUnknown` arm, pinned by
// app-shell-identity-routes.test.tsx) — a FAILED `/me` never reaches here in
// the first place. This gate is what closes the remaining window: `/me`
// still IN FLIGHT, where `role` reads its fail-open "admin" default and the
// shell has not yet decided to paint nothing.
export function SetupRoute({
  status,
  onDone,
}: {
  status: SetupStatus | null;
  onDone: () => void;
}) {
  const roleResolved = useRoleResolved();
  // Warms the funnel's lazy chunk while the gate above holds, so the /me
  // round trip and the dynamic import overlap instead of serializing — without
  // this the gate would add its wait IN FRONT OF the chunk fetch instead of
  // alongside it (both states paint the same RouteFallback, so nothing here
  // is visible either way).
  React.useEffect(() => {
    void import("./components/screens/onboarding/onboarding-screen");
  }, []);
  // Being IN the funnel satisfies the gate's purpose for this load, so arriving
  // here seals it (setup-gate.ts's gateFiredAt). A load can start directly on
  // /setup (a reload while onboarding, the SSO callback's return), outside the
  // gate's wrapper; unsealed, the funnel's own "Open Permissions" would bounce
  // back to step one. Here, not in the lazy funnel, so sealing never waits on
  // its chunk.
  React.useEffect(() => {
    markGateFired();
  }, []);
  if (!roleResolved) return <RouteFallback />;
  return (
    <React.Suspense fallback={<RouteFallback />}>
      <GettingStarted onDone={onDone} status={status} />
    </React.Suspense>
  );
}

// Where "/" lands. A fresh install opens on the guided tour rather than an
// empty Runs board — a console whose very first screen is "No runs yet" makes
// the operator hunt for where to begin.
//
// This is NOT the old first-run gate: it redirects "/" only. Every other route
// stays directly reachable, the nav never hides, and nothing bounces you back
// into the funnel. `has_runs` is the server's own signal, so it resets with
// `make reset-all` exactly like the install it describes; `setupDismissed()` is
// the per-browser "I've done this" flag one finish-or-skip sets for good.
//
// An unreachable daemon lands on Runs: getSetupStatus resolves the synthetic
// READY_FALLBACK (has_runs:false) rather than rejecting, which would otherwise
// send a broken backend into the tour instead of showing AppShell's banner.
// Waits for the first /setup/status before deciding — redirecting on the null
// initial state would always pick Runs and the tour would never open.
//
// Phase 5: also waits for the REAL role (useRoleResolved, operator-context.tsx)
// — a member landed here before /me answers would otherwise be redirected
// under the role context's fail-open "admin" default, which reads has_runs
// against the wrong rule. Hooks are called unconditionally, before either
// early return, per the rules of hooks.
//
// `admin` is the Admin view's own landing (`/admin`); `/` lands by view
// (console-view.tsx#viewLanding).
export function FirstRunLanding({ status, admin = false }: { status: SetupStatus | null; admin?: boolean }) {
  const role = useRole();
  const access = useViewAccess();
  const roleResolved = useRoleResolved();
  // B1: "settled" is not "answered". roleResolved flips on a FAILED /me too (it
  // is the stop-spinning signal and must stay that), which left this gate
  // picking a landing out of the fail-open "admin" default for a human the
  // server may have refused. useOperatorResolved is the signal that says /me
  // actually answered — when it did not, redirect NOWHERE: the shell's
  // identity-unknown banner (app-shell.tsx) is the page, instead of a guess.
  const identityResolved = useOperatorResolved();
  if (roleResolved && !identityResolved) return null;
  if (status === null || !roleResolved) return <RouteFallback />;
  const base = firstRunLanding(status, role);
  // A user's landing is theirs alone, whatever the view context says.
  const to = admin ? `/admin${base}` : role === "user" ? base : viewLanding(base, access);
  return <Navigate to={to} replace />;
}

// The hard gate: while the daemon marks any setup check `blocking`, every route
// below redirects into the funnel. `/setup` and `/demos` sit
// OUTSIDE this wrapper, so the way to satisfy the gate is always reachable and
// this can never trap anyone (the funnel configures environment, network and
// secrets in place). Waits for the first /setup/status and the real role before
// deciding, exactly as FirstRunLanding does — redirecting on the null initial
// state would bounce every load, and the role context fails open to "admin",
// which would gate a member on checks their console cannot even see.
//
// Not the 0.5 gate this file's header warns about: that one demanded the funnel
// be FINISHED. This asks only that the install can work at all, and since 0.7.8
// the DAEMON names the rows that mean it (a dead runner, an unenforceable
// confinement floor, SSO with no role mapping) — a grade alone never holds it,
// and a row about the caller's own credential never can.
export function RequireSetup({ status }: { status: SetupStatus | null }) {
  const role = useRole();
  const roleResolved = useRoleResolved();
  const { key } = useLocation();
  // B1, same reasoning as FirstRunLanding above: setupGateActive() reads the
  // role, so a /me that never answered would bounce an unknown human into the
  // ADMIN funnel on the fail-open default. Decline to gate instead — the route
  // below still enforces itself server-side, and the shell says why the console
  // looks empty.
  //
  // This <Outlet/> is NOT the hole an earlier fix closed: AppShell renders no route at all
  // while the identity is settled-but-unknown, so nothing downstream of here
  // paints. Declining to gate stays right for the reason above — bouncing an
  // unknown human into the ADMIN funnel would be a worse lie than showing them
  // the banner — and the shell, not this wrapper, is where "every route" is one
  // place.
  const identityResolved = useOperatorResolved();
  if (roleResolved && !identityResolved) return <Outlet />;
  if (status === null || !roleResolved) return <RouteFallback />;
  // Once per load: an access lands a gated install in the funnel; navigation
  // OUT of the funnel afterwards is informed wandering, not a gate escape —
  // the failing checks stay visible on every surface, and the funnel's own
  // affordances (People's "Open Permissions" et al.) must be able to leave.
  // See setup-gate.ts's gateFiredAt for why this is module state, and why it
  // is keyed by location.
  if (!gateAlreadyFired(key) && setupGateActive(status, role)) {
    markGateFired(key);
    // Only an admin is ever gated, and the funnel is the Admin view's.
    return <Navigate to="/admin/setup" replace />;
  }
  return <Outlet />;
}
