/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Navigate, Outlet, useLocation, useNavigate } from "react-router-dom";
import { MoreHorizontal } from "lucide-react";
import { Button } from "../ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../ui/dropdown-menu";
import { health } from "../../lib/api/health";
import { notifyAuthChange } from "../../lib/api/core";
import { useRoleResolved, useUnitAdminOf } from "./operator-context";
import { Refusal } from "./refusal";
import { REFUSAL } from "./copy/refusal";
import { releaseUnloadGuard, useRequestLeave } from "../../lib/use-unsaved-guard";
import { appURL } from "../../lib/base-path";
import {
  CONSOLE_VIEW,
  OPEN_IN_USER_VIEW,
  VIEW_ADMIN_TOKEN,
  VIEW_REFUSAL,
  VIEW_TO_ADMIN,
  VIEW_TO_USER,
} from "./copy/console-view";

// Two consoles in one shell (admin-member-modes-design.md §2): the Admin view
// is /admin/*, the User view is every other path. The URL says which view a
// page is in; who may be in which, and which one an SSO session is in, comes
// from /me.
export type ConsoleView = "admin" | "user";

export function viewOfPath(path: string): ConsoleView {
  return path === "/admin" || path.startsWith("/admin/") ? "admin" : "user";
}

export function useConsoleMode(): ConsoleView {
  return viewOfPath(useLocation().pathname);
}

// Who may be in which view (§2.1):
// - "url": both, and the URL decides. Local mode and the admin token with no
//   SSO: one person, no boundary, so the User view is presentation only (D1).
// - "user-only": a user.
// - "admin-only": the admin token on an SSO install. It is not a person.
// - "session-admin" / "session-user": an SSO admin tier; the session cookie
//   holds the view, and in the User view the server answers them as a user.
export type ViewAccess = "url" | "user-only" | "admin-only" | "session-admin" | "session-user";

export function viewAccess(me: { method: string; role: string; memberMode: boolean; sso: boolean }): ViewAccess {
  if (me.method === "local") return "url";
  if (me.method === "sso") {
    if (me.memberMode) return "session-user";
    return me.role === "user" ? "user-only" : "session-admin";
  }
  if (me.role === "user") return "user-only";
  return me.sso ? "admin-only" : "url";
}

// Default "url": the permissive answer, for the same reason every tier in
// operator-context.tsx fails open — a screen mounted with no provider above it
// (every existing test) must behave exactly as it did before the split.
const ViewAccessContext = React.createContext<ViewAccess>("url");
export const ViewAccessProvider = ViewAccessContext.Provider;

export function useViewAccess(): ViewAccess {
  return React.useContext(ViewAccessContext);
}

// The User-view pages the rules act on (§2.3). Every other user-side path was
// a pre-split route; M-1b deleted them, so it now falls to the ordinary
// catch-all like any other unmatched path.
const TWIN = /^\/(runs(\/(?!new$)[^/]+)?|approvals|workspaces(\/[^/]+)?|secrets|templates|workloads)$/;
const USER_ONLY = /^\/(runs\/new|account(\/.*)?|setup)$/;

export type ViewVerdict =
  | { kind: "pass" }
  | { kind: "twin"; to: string }
  | { kind: "refuse" }
  | { kind: "to-admin" }
  | { kind: "to-user" }
  | { kind: "admin-token" };

// The only admin paths a role `user` with a unit-admin grant may open, matched exactly (query strings are not
// part of the pathname). Every other /admin/* path still refuses them. UX only: the server's authz is the gate.
export const UNIT_ADMIN_SCREENS: readonly string[] = ["/admin/governance", "/admin/audit", "/admin/walls"];

// A change's own page, the one path under /admin/governance a unit admin may also open: they decide the changes the
// Changes tab lists, and the tab opens each on this page. Never widened to the rest of /admin/governance.
const UNIT_ADMIN_CHANGE_PAGE = /^\/admin\/governance\/changes\/[^/]+$/;
// One run's walls, the one path under /admin/walls a unit admin may also open: the Walls list opens each of their
// units' runs on it, and the screen shows them traffic only. Never widened to the rest of /admin/walls.
const UNIT_ADMIN_WALLS_RUN = /^\/admin\/walls\/runs\/[^/]+$/;

export function viewVerdict(path: string, access: ViewAccess, unitAdmin = false): ViewVerdict {
  const p = path.length > 1 ? path.replace(/\/+$/, "") : path;
  if (viewOfPath(p) === "admin") {
    if (access === "user-only") return unitAdmin && (UNIT_ADMIN_SCREENS.includes(p) || UNIT_ADMIN_CHANGE_PAGE.test(p) || UNIT_ADMIN_WALLS_RUN.test(p)) ? { kind: "pass" } : { kind: "refuse" };
    // Entering admin authority is always a click: there is no user→admin twin.
    if (access === "session-user") return { kind: "to-admin" };
    return { kind: "pass" };
  }
  const twin = TWIN.test(p);
  if (!twin && !USER_ONLY.test(p)) return { kind: "pass" };
  if (access === "admin-only") return { kind: "admin-token" };
  if (access !== "session-admin") return { kind: "pass" };
  // The same object at the same authority, so no click is asked for.
  return twin ? { kind: "twin", to: `/admin${p}` } : { kind: "to-user" };
}

// Where "/" lands, given the setup-gate's answer for the caller's role (§1).
export function viewLanding(base: "/setup" | "/runs", access: ViewAccess): string {
  if (access === "session-admin" || access === "admin-only") return `/admin${base}`;
  // D1: a single-operator install is in the Admin view until setup is done.
  if (access === "url" && base === "/setup") return "/admin/setup";
  return base;
}

// The view a page is in for this principal: an SSO session's clamp decides it,
// a single-operator install's URL does (D1), and a one-view principal has one.
export function currentView(access: ViewAccess, pathView: ConsoleView): ConsoleView {
  if (access === "url") return pathView;
  return access === "session-admin" || access === "admin-only" ? "admin" : "user";
}

export function viewHome(view: ConsoleView): string {
  return view === "admin" ? "/admin" : "/runs";
}

// A run's own detail path in the given view — the Admin monitor's link
// target everywhere a run is opened FROM the Admin view (board card, table
// row, the approvals queue's run link), so that link never doubles as an
// unannounced view switch (ViewGate's TWIN rule sends the plain /runs/:id
// path to the User view for a "url"-access install, and refuses it for an
// admin-only token — see viewVerdict). OpenInUserView is the one deliberate
// exception, since crossing views is its whole job: with a `runId` it targets
// that run in the User view; without one (since c52adb584) it targets this
// page's own User-view twin instead.
export function runPath(view: ConsoleView, id: string): string {
  return view === "admin" ? `/admin/runs/${encodeURIComponent(id)}` : `/runs/${encodeURIComponent(id)}`;
}

// Where a tab lands once its session is found in the other view (§2.4): the
// same object in that view when it has a twin, else that view's home. `rest`
// is the search and hash, kept on a twin as ViewGate's own redirect keeps them.
export function viewTarget(to: ConsoleView, path: string, rest = ""): string {
  const p = screenPath(path);
  if (!TWIN.test(p)) return viewHome(to);
  return `${to === "admin" ? `/admin${p}` : p}${rest}`;
}

// The fast path for other tabs (§2.4). One instance per page, used for both
// sending and listening: a channel never delivers to the instance that posted,
// so the switching tab does not also answer its own message.
export const VIEW_CHANNEL = "wardyn-console-view";
let channel: BroadcastChannel | null = null;
export function viewChannel(): BroadcastChannel | null {
  if (!channel && typeof BroadcastChannel !== "undefined") channel = new BroadcastChannel(VIEW_CHANNEL);
  return channel;
}

// The one way a view changes on SSO: flip the session's clamp, tell the other
// tabs, then reload the whole console, because every screen on it was fetched
// under the other role. The switch, the interstitials and the preview call it;
// the unsaved guard has already been asked by then, so the reload must not ask
// again (a "Stay" there would leave the session and the page in two views).
let switching = false;
/** True while this tab is switching itself, so its own re-sync stays out of the
 *  way of the reload it is about to make. */
export function isSwitching(): boolean {
  return switching;
}

/** Loads `target` anew. assign() to this page's own path and query with a #fragment only scrolls, so that one reloads. */
export function loadPage(target: string): void {
  const { pathname, search } = window.location;
  const url = appURL(target);
  const to = new URL(url, window.location.origin);
  window.location.assign(url);
  if (to.hash && to.pathname === pathname && to.search === search) window.location.reload();
}

export async function switchView(to: ConsoleView, target: string, noCredential = false, userType?: string, person?: string): Promise<void> {
  releaseUnloadGuard(true);
  switching = true;
  try {
    await health.setMemberMode(to === "user", noCredential, userType, person);
  } catch (e) {
    releaseUnloadGuard(false);
    switching = false;
    // Headers can invalidate auth before the body settles; deferred confirmations may now resume.
    notifyAuthChange();
    throw e;
  }
  viewChannel()?.postMessage(to);
  loadPage(target);
}

/** M-7 (§4.6, QM-7): what the Admin view gives in place of a personal door on
 *  the admin's own run — with `runId`, that run in the User view; without it
 *  (#543's failed-run block and approvals card), this same page there, where
 *  the door opens. ViewSwitch's rule: a single-operator install only
 *  navigates; an SSO session flips its clamp first, and says so when that
 *  fails. The admin token is not a person and has no User view, so it gets
 *  nothing. Stops the click, since the rows it sits in open the run in this
 *  view. */
function useOpenInUserView(runId?: string) {
  const access = useViewAccess();
  const navigate = useNavigate();
  const { pathname, search, hash } = useLocation();
  const [busy, setBusy] = React.useState(false);
  const [failed, setFailed] = React.useState(false);
  const target = runId ? `/runs/${encodeURIComponent(runId)}` : viewTarget("user", pathname, `${search}${hash}`);
  const requestLeave = useRequestLeave();
  const go = (e: { stopPropagation: () => void }) => {
    e.stopPropagation();
    requestLeave(() => {
      if (access === "url") {
        void navigate(target);
        return;
      }
      setBusy(true);
      setFailed(false);
      switchView("user", target).catch(() => {
        setBusy(false);
        setFailed(true);
      });
    });
  };
  return { available: access !== "admin-only", go, busy, failed };
}

export function OpenInUserView({ runId, className }: { runId?: string; className?: string } = {}) {
  const { available, go, busy, failed } = useOpenInUserView(runId);
  if (!available) return null;
  return (
    <>
      <Button size="sm" variant="outline" className={className} disabled={busy} onClick={go}>
        {OPEN_IN_USER_VIEW}
      </Button>
      {failed && (
        <span role="alert" className="text-xs text-danger">
          {CONSOLE_VIEW.SWITCH_FAILED}
        </span>
      )}
    </>
  );
}

/** #3039: the Runs list's one place for the same door, in a row's ⋯ menu so the row keeps a single action. */
export function OpenInUserViewMenu({ runId }: { runId: string }) {
  const { available, go, busy, failed } = useOpenInUserView(runId);
  if (!available) return null;
  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button size="icon" variant="ghost" className="size-7 shrink-0" aria-label={CONSOLE_VIEW.ROW_MENU} onClick={(e) => e.stopPropagation()}>
            <MoreHorizontal className="size-4" />
          </Button>
        </DropdownMenuTrigger>
        {/* The menu is portalled, but React still bubbles its clicks to the row, which would open the run in this view. */}
        <DropdownMenuContent align="end" onClick={(e) => e.stopPropagation()}>
          <DropdownMenuItem disabled={busy} onSelect={(e) => go(e)} className="flex-col items-start gap-0.5">
            <span>{OPEN_IN_USER_VIEW}</span>
            <span className="text-meta text-muted-foreground">{CONSOLE_VIEW.OPEN_IN_USER_HINT}</span>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      {failed && (
        <span role="alert" className="text-xs text-danger">
          {CONSOLE_VIEW.SWITCH_FAILED}
        </span>
      )}
    </>
  );
}

type RefusalCopy = {
  TITLE: string;
  CHIP: string;
  BODY: string;
  WALL: string;
  SET_BY: string;
  ENFORCED: string;
  CAN_CHANGE: string;
  CTA: string;
};

// #3047: every role refusal is the Why can't I? card with its one canon button, whichever page refused.
export function RoleRefusal({ copy, cta }: { copy: RefusalCopy; cta: () => void }) {
  return (
    <div className="flex min-h-[60vh] items-center justify-center px-6 py-16">
      <Refusal
        title={copy.TITLE}
        chip={copy.CHIP}
        body={copy.BODY}
        rows={[
          { label: REFUSAL.WALL, value: copy.WALL },
          { label: REFUSAL.SET_BY, value: copy.SET_BY },
          { label: REFUSAL.ENFORCED, value: copy.ENFORCED },
          { label: REFUSAL.CAN_CHANGE, value: copy.CAN_CHANGE },
        ]}
      >
        <Button size="sm" onClick={cta}>
          {copy.CTA}
        </Button>
      </Refusal>
    </div>
  );
}

// The view-switch interstitial's card: two buttons, so it is not a refusal (those are RoleRefusal, with one).
function ViewNotice({ title, body, children }: { title?: string; body: string; children: React.ReactNode }) {
  return (
    <div className="flex min-h-[60vh] items-center justify-center px-6 py-16">
      <section className="w-full max-w-md space-y-2 rounded-xl border border-border bg-card p-6">
        {title && <h1 className="text-foreground">{title}</h1>}
        <p className="text-sm text-muted-foreground">{body}</p>
        <div className="flex flex-wrap items-center justify-end gap-2 pt-3">{children}</div>
      </section>
    </div>
  );
}

function ViewInterstitial({ to, target }: { to: ConsoleView; target: string }) {
  const navigate = useNavigate();
  const [busy, setBusy] = React.useState(false);
  const [failed, setFailed] = React.useState(false);
  const copy = to === "admin" ? VIEW_TO_ADMIN : VIEW_TO_USER;
  const go = () => {
    setBusy(true);
    setFailed(false);
    switchView(to, target).catch(() => {
      setBusy(false);
      setFailed(true);
    });
  };
  return (
    <ViewNotice title={copy.TITLE} body={copy.BODY}>
      {failed && (
        <p role="alert" className="mr-auto text-xs text-danger">
          {CONSOLE_VIEW.SWITCH_FAILED}
        </p>
      )}
      <Button variant="ghost" onClick={() => navigate(to === "admin" ? "/runs" : "/admin/runs")}>
        {copy.STAY}
      </Button>
      <Button onClick={go} disabled={busy}>
        {copy.GO}
      </Button>
    </ViewNotice>
  );
}

// The layout route every console page renders under. It waits for the real
// role, as RequireSetup does, so no rule runs on the fail-open seed; a /me that
// never answered is already handled by the shell, which paints no route.
export function ViewGate({ fallback }: { fallback: React.ReactNode }) {
  const { pathname, search, hash } = useLocation();
  const access = useViewAccess();
  const navigate = useNavigate();
  const roleResolved = useRoleResolved();
  const unitAdmin = useUnitAdminOf().length > 0;
  if (!roleResolved) return <>{fallback}</>;
  const verdict = viewVerdict(pathname, access, unitAdmin);
  switch (verdict.kind) {
    case "pass":
      return <Outlet />;
    case "twin":
      return <Navigate to={`${verdict.to}${search}${hash}`} replace />;
    case "refuse":
      return <RoleRefusal copy={VIEW_REFUSAL} cta={() => navigate("/runs")} />;
    case "admin-token":
      return <RoleRefusal copy={VIEW_ADMIN_TOKEN} cta={() => navigate("/admin")} />;
    default:
      return (
        <ViewInterstitial
          key={pathname}
          to={verdict.kind === "to-admin" ? "admin" : "user"}
          target={`${pathname}${search}${hash}`}
        />
      );
  }
}

// A path with its view prefix removed, for code that asks "which screen is
// this" and must answer the same in both trees.
export function screenPath(path: string): string {
  return viewOfPath(path) === "admin" ? path.slice("/admin".length) || "/" : path;
}
