/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import {
  NavLink,
  Outlet,
  useLocation,
  useNavigate,
  useNavigationType,
} from "react-router-dom";
import {
  Activity,
  AlertTriangle,
  Compass,
  Container,
  Contact,
  Fingerprint,
  FolderOpen,
  HardDrive,
  KeyRound,
  Layers,
  Laptop,
  LayoutTemplate,
  Lock,
  Menu,
  Play,
  Scale,
  ScrollText,
  Settings,
  ShieldCheck,
  UserCog,
  Users,
  UsersRound,
} from "lucide-react";
import { NeedsYouNotices } from "../wardyn/needs-you-notices";
import { SHELL } from "../wardyn/copy";
import { lastCheckedLabel } from "../../lib/readiness";
import { UnsavedGuardProvider, useGuardedNavClick } from "../../lib/use-unsaved-guard";
// GOVERNANCE_NAV_TITLE and USER_TYPES_NAV_TITLE are each ONE string for two
// places — this nav label and the screen's own heading (governance-copy.ts's
// GOVERNANCE.TITLE and user-types-copy.ts's USER_TYPES.TITLE each read the
// same constant) — the way every other nav entry already works. There is no
// second "Governance profiles" label (governance-prompt.md §7.2). Imported
// from nav-copy.ts rather than the screen's own copy module so the eager
// sidebar doesn't drag a whole screen-only canon table into the entry chunk
// (#498) for one string.
import {
  CREDENTIALS_NAV_TITLE,
  DRIVES_NAV_TITLE,
  GOVERNANCE_NAV_TITLE,
  RUNNERS_NAV_TITLE,
  USER_TYPES_NAV_TITLE,
  NAV_GROUPS,
  type NavGroup,
} from "../../lib/nav-copy";
import { cn } from "../ui/utils";
import { Button } from "../ui/button";
import { Sheet, SheetContent, SheetTitle, SheetTrigger } from "../ui/sheet";
import { PreviewAvailableProvider, UserPreviewBanner } from "../wardyn/user-preview";
import { resolveConfinementPosture } from "../../lib/confinement-posture";
import { ErrorBoundary } from "../wardyn/error-boundary";
import {
  OperatorProvider,
  RoleProvider,
} from "../wardyn/operator-context";
import { useMeta, type ShellMeta } from "./use-shell-meta";
export type { ShellMeta } from "./use-shell-meta";
import { useReauth } from "../../lib/reauth";
import { TopBar } from "./top-bar";
import { NoBarrierNotice } from "./no-barrier-notice";
import type { SetupStatus } from "../../lib/types";
import { SessionRenewButton, SessionRenewSlot } from "../wardyn/session-renew-button";
import { ViewAccessProvider, type ConsoleView } from "../wardyn/console-view";
import {
  useShellView,
  useViewResync,
  UserViewDroppedNotice,
  UserViewEyebrow,
  ViewSwitch,
} from "../wardyn/view-switch";
import { CONSOLE_VIEW, NAV } from "../wardyn/copy/console-view";
import { PEOPLE_PAGE } from "../wardyn/copy/people";
import { NAV as SETTINGS_NAV } from "../../lib/unsaved-copy";
import { setConsoleTitle } from "../../lib/console-title";
// The run wizard reaches the workspaces + secrets screens and their dialogs, so
// importing it eagerly pulled all of that into the entry chunk even though the
// dialog only ever mounts on a "New run" click. Fetched on that click instead.

// SESSION_WARN_MS — how far ahead of the session's real expiry to start
// warning. The session itself has no refresh; this is advance
// notice, not a renewal, so the human can save/finish before a silent 401
// wipes the console back to the sign-in gate mid-work.
const SESSION_WARN_MS = 5 * 60 * 1000;
const SESSION_CHECK_MS = 15 * 1000;

// F3-F11: the old predicate was one-sided — "expiring soon" fires at T-5min
// and never turns itself off, so a session already past its real expiry (the
// human stepped away, or the check interval landed late) still read
// "expiring soon" forever, with a re-auth link that could no longer save
// anything. Three states name the THIRD one instead of collapsing it into
// the second.
export type SessionExpiryState = "none" | "soon" | "expired";
// F3-F11's two new arms.
// Exported so a suite asserting the banner stack's order reads the shipped
// sentence rather than a second, hand-copied one.
export const SESSION_EXPIRY_COPY = {
  soon: ["Your session is expiring soon.", "to avoid losing your place."],
  expired: ["Your session has expired.", "to get back in."],
} as const;

function useSessionExpiry(expiresAt: Date | null): SessionExpiryState {
  const [state, setState] = React.useState<SessionExpiryState>("none");
  React.useEffect(() => {
    if (!expiresAt) return setState("none");
    const check = () => {
      const ms = expiresAt.getTime() - Date.now();
      setState(ms <= 0 ? "expired" : ms <= SESSION_WARN_MS ? "soon" : "none");
    };
    check();
    const id = setInterval(check, SESSION_CHECK_MS);
    return () => clearInterval(id);
  }, [expiresAt]);
  return state;
}

// Two nav sets, one per view (admin-member-modes-design.md §3, packet M-A).
// The Admin view links its own /admin/* paths so the active item follows the
// URL; the User view links the person's own scope. Hiding is COSMETIC ONLY:
// every route enforces its tier server-side (internal/api/routes.go), and an
// admin in the User view is answered as a user by the session clamp.
//
// Both views group their items: Runs (no heading), Setup, and in the Admin view Access, Limits, Keys. Items
// both views share keep one relative order: Runs, Workloads, Approvals, then Workspaces, Templates, Getting
// started, Settings.
interface NavItem {
  to: string;
  label: string;
  icon: React.ElementType;
  badge?: "approvals" | "attention";
  // Which admin tier the item belongs to, when only one: a security admin's
  // nav shows only what that tier can write or read org-wide (§2.1).
  // Secrets and Recordings are super-only; Getting started and Settings are the super
  // admin's own pages (a security admin has neither).
  tier?: "super" | "security";
  // Other paths that keep this item lit (Settings' cards open their own pages).
  also?: string[];
  // The heading the item sits under.
  group: NavGroup;
}
const ADMIN_NAV: NavItem[] = [
  { to: "/admin/runs", label: "Runs", icon: Activity, badge: "attention", group: "runs" },
  // Workloads: the declared, kept-running things (T3); a member route, so both admin tiers see it.
  { to: "/admin/workloads", label: "Workloads", icon: Layers, group: "runs" },
  { to: "/admin/approvals", label: "Approvals", icon: ShieldCheck, badge: "approvals", group: "runs" },
  { to: "/admin/audit", label: "Audit", icon: ScrollText, group: "runs" },
  { to: "/admin/recordings", label: "Recordings", icon: Play, tier: "super", group: "runs" },
  { to: "/admin/workspaces", label: "Workspaces", icon: FolderOpen, group: "setup" },
  // 0.9: saved starting points; org admins rename, delete and publish here. A member route server-side, so
  // both admin tiers see it. The label is literal like its neighbours: the screen's copy module is lazy-only.
  { to: "/admin/templates", label: "Templates", icon: LayoutTemplate, group: "setup" },
  // 0.9: people's own computers that run their runs. securityOps server-side, so both admin tiers see it;
  // the page explains the off state, so the item is always there (RN-Q4).
  { to: "/admin/runners", label: RUNNERS_NAV_TITLE, icon: Laptop, group: "setup" },
  // User drives: grants and preview (securityOps server-side), so both admin tiers see it.
  { to: "/admin/drives", label: DRIVES_NAV_TITLE, icon: HardDrive, group: "setup" },
  // Images: pre-wrapped images are added and checked there (securityOps server-side, design final §3).
  { to: "/admin/images", label: "Images", icon: Container, group: "setup" },
  // Providers and Components are opened only from Settings' cards and have no entry of their own.
  { to: "/admin/setup", label: "Getting started", icon: Compass, tier: "super", group: "setup" },
  { to: "/admin/settings", label: SETTINGS_NAV.SETTINGS, icon: Settings, tier: "super", group: "setup", also: ["/admin/providers", "/admin/components"] },
  // People (0.8.6 ppl-p2), User types (0.8, UT-7a) and Credentials (CS-8) are securityOps server-side, so
  // both admin tiers see them (a security admin has no Settings and no Secrets, so Credentials can't live
  // in either).
  { to: "/admin/people", label: PEOPLE_PAGE.NAV, icon: Contact, group: "access" },
  { to: "/admin/user-types", label: USER_TYPES_NAV_TITLE, icon: UsersRound, group: "access" },
  { to: "/admin/permissions", label: "Permissions", icon: Users, group: "access" },
  { to: "/admin/policies", label: "Policies", icon: UserCog, group: "limits" },
  // GOVERNANCE_NAV_TITLE is one string for the nav and the screen's heading.
  { to: "/admin/governance", label: GOVERNANCE_NAV_TITLE, icon: Scale, group: "limits" },
  { to: "/admin/credentials", label: CREDENTIALS_NAV_TITLE, icon: KeyRound, group: "keys" },
  { to: "/admin/secrets", label: "Secrets", icon: Lock, tier: "super", group: "keys" },
];
const USER_NAV: NavItem[] = [
  { to: "/runs", label: "Runs", icon: Activity, badge: "attention", group: "runs" },
  { to: "/workloads", label: "Workloads", icon: Layers, group: "runs" },
  { to: "/approvals", label: "Approvals", icon: ShieldCheck, badge: "approvals", group: "runs" },
  { to: "/workspaces", label: "Workspaces", icon: FolderOpen, group: "setup" },
  { to: "/templates", label: "Templates", icon: LayoutTemplate, group: "setup" },
  { to: "/setup", label: "Getting started", icon: Compass, group: "setup" },
  { to: "/account", label: NAV.SETTINGS, icon: Settings, group: "setup" },
];

// What a role `user` with a unit-admin grant gains: the same two screens as ADMIN_NAV's, under one heading.
const UNIT_ADMIN_NAV: NavItem[] = [
  { to: "/admin/governance", label: GOVERNANCE_NAV_TITLE, icon: Scale, group: "limits" },
  { to: "/admin/audit", label: "Audit", icon: ScrollText, group: "limits" },
];

function navItemsForView(view: ConsoleView, superAdmin: boolean, identityResolved: boolean, unitAdmin = false): NavItem[] {
  // B1 — `role` and the tiers are fail-open for an unresolved or failed /me,
  // so "not known yet" renders neither nav, rather than a guess, and the
  // banner says why. The fail-open defaults themselves stay (operator-context.tsx).
  if (!identityResolved) return [];
  if (view === "user") return unitAdmin ? [...USER_NAV, ...UNIT_ADMIN_NAV] : USER_NAV;
  const tier = superAdmin ? "super" : "security";
  return ADMIN_NAV.filter((i) => !i.tier || i.tier === tier);
}

// FOCUS MODE (design board 2c) — one screen, the run cockpit, can ask the shell
// to get out of the way so the terminal owns the pixels. Opt-in and scoped: the
// shell renders exactly as it always did until something below it sets this,
// and the canvas clears it on unmount, so no other screen can inherit a
// chrome-less shell.
//
// A context rather than global state or a DOM query, for the same reason
// OperatorProvider/RoleProvider are: the value flows down the tree the shell
// already owns, a component with no provider above it gets the honest default
// (focus off), and a test can drive it without touching a module singleton.
interface FocusMode {
  focus: boolean;
  setFocus: (on: boolean) => void;
}
const FocusContext = React.createContext<FocusMode>({
  focus: false,
  setFocus: () => {},
});

/** The shell's focus state. Default: off, and setting it is a no-op — a screen
 *  rendered outside <AppShell> (every existing test) can call this safely. */
export function useFocusMode(): FocusMode {
  return React.useContext(FocusContext);
}

// LAZY, like every route in App.tsx and for the same dependency: the strip
// carries the AWS sign-in dialog and the whole AGENTS copy table behind it, and
// this file is in the ENTRY chunk — imported statically it put 17 kB of copy
// into the first paint of every screen (bundle-split.test.ts's entry budget).
// `fallback={null}`: the band is a notification, so a frame without it reads as
// "nothing to say", which is what it renders in the common case anyway.
const ModelAccessBanner = React.lazy(() =>
  import("../wardyn/model-access-banner").then((m) => ({ default: m.ModelAccessBanner })),
);

// #162 — same lazy rationale as ModelAccessBanner above (this file is in the
// entry chunk), and the same "renders nothing when there is nothing to say"
// shape: mounted LAST in the banner stack, after ModelAccessBanner, per the
// mock approval's third ruling.
const ConfinementPostureBanner = React.lazy(() =>
  import("../wardyn/confinement-posture").then((m) => ({ default: m.ConfinementPostureBanner })),
);
// #484 — same lazy rationale; mounted between the two bands above.
const EveryoneAdminBanner = React.lazy(() =>
  import("../wardyn/everyone-admin-banner").then((m) => ({ default: m.EveryoneAdminBanner })),
);
// Constrained-admin mode (mock M10) — same lazy rationale; mounted after the
// everyone-is-an-admin band, ahead of the confinement note.
const GovernedAdminBanner = React.lazy(() =>
  import("../wardyn/governed-admin-banner").then((m) => ({ default: m.GovernedAdminBanner })),
);
// M10 (o-o2b) — same lazy rationale; mounted after GovernedAdminBanner.
const SubstrateHealthBanner = React.lazy(() =>
  import("../wardyn/substrate-health-banner").then((m) => ({ default: m.SubstrateHealthBanner })),
);
// #659 Q2 — same lazy rationale; mounted FIRST in the stack, ahead of every
// deployment-wide band: it answers what the person just did (a redirect they
// are actively watching for), one time, then clears itself from the URL —
// distinct from the others, which restate a standing condition on every
// visit.
const AdoSignInBanner = React.lazy(() =>
  import("../wardyn/ado-signin-banner").then((m) => ({ default: m.AdoSignInBanner })),
);
const AzureSignInBanner = React.lazy(() =>
  import("../wardyn/azure-signin-banner").then((m) => ({ default: m.AzureSignInBanner })),
);
const OidcSignInResult = React.lazy(() =>
  import("../wardyn/oidc-signin-result").then((m) => ({ default: m.OidcSignInResult })),
);

// #483 — the "Sign in to continue" dialog and the signed-out bar. Lazy for the
// same entry-budget reason; the shell warms the chunk on mount, because by the
// time a session ends the daemon may not be answering.
const loadReauthLayer = () => import("../wardyn/reauth-layer");
const ReauthLayer = React.lazy(() => loadReauthLayer().then((m) => ({ default: m.ReauthLayer })));

const navLinkClass = (isActive: boolean) =>
  cn(
    "relative flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-sm transition-colors",
    isActive
      ? "bg-sidebar-accent text-foreground"
      : "text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground",
  );

// Shared nav body — rendered both in the desktop aside and in the mobile Sheet
// (see MobileNav) so the two never drift. Relies on a flex-col parent for the
// mt-auto bottom block, which both the aside and SheetContent provide.
// `onNavigate` lets the mobile drawer close itself when a link is picked.
function SidebarNav({
  pendingApprovals,
  attentionCount,
  meta,
  onNavigate,
}: {
  pendingApprovals: number;
  attentionCount: number;
  meta: ShellMeta;
  onNavigate?: () => void;
}) {
  const { access, view, hasSwitch } = useShellView(meta);
  const items = navItemsForView(view, meta.operator, meta.identityResolved, access === "user-only" && (meta.unitAdminOf?.length ?? 0) > 0);
  const navigate = useNavigate();
  const { pathname } = useLocation();
  // #217 — a sidebar click can navigate away from a dirty form (Settings ➝
  // Providers is the case the mock walks); this asks the shared guard first
  // instead of always navigating straight through (lib/use-unsaved-guard.tsx).
  const guardedClick = useGuardedNavClick(navigate);
  return (
    <>
      {/* Below sm the switch leaves the top bar for the top of this sheet, so
          New run and the avatar stay on screen (F7-F2). */}
      {onNavigate && hasSwitch && (
        <ViewSwitch
          access={access}
          view={view}
          onNavigate={onNavigate}
          className="mb-3 sm:hidden"
          currentUserType={meta.userType}
          preselectType={meta.userViewPreselectType}
          userTypes={meta.userViewTypes}
        />
      )}
      {view === "admin" && items.length > 0 && (
        <div className="label-eyebrow mb-2 px-2.5">{CONSOLE_VIEW.EYEBROW_ADMIN}</div>
      )}
      {view === "user" && <UserViewEyebrow currentUserType={meta.userType} userTypes={meta.userViewTypes} />}
      <nav className="space-y-0.5">
        {items.map((item, i) => {
          // The first group, Runs, carries no heading; every later group does.
          const heading = item.group !== "runs" && item.group !== items[i - 1]?.group ? item.group : null;
          const alsoOn = !!item.also?.some((p) => pathname === p || pathname.startsWith(`${p}/`));
          const count =
            item.badge === "approvals"
              ? pendingApprovals
              : item.badge === "attention"
                ? attentionCount
                : 0;
          return (
            <React.Fragment key={item.to}>
              {heading && (
                <div
                  data-testid={`nav-group-${heading}`}
                  className={cn("px-2.5 pb-1 text-xs font-medium text-muted-foreground", i > 0 && "pt-3")}
                >
                  {NAV_GROUPS[heading]}
                </div>
              )}
              <NavLink
                to={item.to}
                onClick={guardedClick(item.to, onNavigate)}
                className={({ isActive }) => navLinkClass(isActive || alsoOn)}
              >
                {({ isActive }) => (
                  <>
                    {(isActive || alsoOn) && (
                      <span className="absolute -left-3 top-1/2 h-5 w-0.5 -translate-y-1/2 rounded-r bg-sidebar-primary" />
                    )}
                    <item.icon
                      className={cn("size-4", (isActive || alsoOn) && "text-foreground")}
                    />
                    <span className="flex-1 text-left">{item.label}</span>
                    {count > 0 && (
                      <span className="inline-flex min-w-5 items-center justify-center rounded-full bg-warning-subtle px-1.5 text-meta font-semibold text-warning">
                        {count}
                      </span>
                    )}
                  </>
                )}
              </NavLink>
            </React.Fragment>
          );
        })}
      </nav>

      <div className="mt-auto space-y-3">
        {/* Owner call (overruling the earlier keep): the default trust domain
            informs nobody anywhere — same non-default rule as the top-bar
            chips. A custom domain is the only one worth a panel. */}
        {isCustomTrustDomain(meta.trustDomain) && (
          <div className="rounded-lg border border-sidebar-border bg-card/50 p-3">
            <div className="flex items-center gap-2 text-xs text-muted-foreground">
              <Fingerprint className="size-3.5 shrink-0 text-muted-foreground" />
              <span className="min-w-0 break-all font-mono">{meta.trustDomain}</span>
            </div>
            <p className="mt-1.5 text-meta leading-relaxed text-muted-foreground">
              All agent identities anchored to this trust domain.
            </p>
          </div>
        )}
      </div>
    </>
  );
}

// Below the md breakpoint the desktop aside is hidden; this hamburger + Sheet is
// the only nav fallback. Sheet is Radix Dialog underneath, so Escape-to-
// close and focus-return-to-trigger come for free, and the trigger exposes
// aria-expanded/aria-controls automatically. md:hidden pairs it with the aside's
// md:flex so exactly one is present at any width.
export function MobileNav(props: {
  pendingApprovals: number;
  attentionCount: number;
  meta: ShellMeta;
}) {
  const [open, setOpen] = React.useState(false);
  return (
    <Sheet open={open} onOpenChange={setOpen}>
      <SheetTrigger asChild>
        <Button
          variant="ghost"
          size="icon"
          className="md:hidden"
          aria-label="Open navigation menu"
        >
          <Menu className="size-5" />
        </Button>
      </SheetTrigger>
      <SheetContent
        side="left"
        aria-describedby={undefined}
        className="w-[248px] bg-sidebar px-3 py-4"
      >
        <SheetTitle className="sr-only">Navigation</SheetTitle>
        <SidebarNav {...props} onNavigate={() => setOpen(false)} />
      </SheetContent>
    </Sheet>
  );
}

export function AppShell({
  pendingApprovals,
  attentionCount,
  onSignOut,
  unreachable,
  lastOkAt,
  noBarrier,
  onRecheck,
  tier,
}: {
  pendingApprovals: number;
  attentionCount: number;
  // sso: this session came from the identity provider (the sign-out toast says to leave it too).
  onSignOut: (sso: boolean) => void;
  // The daemon didn't answer App.tsx's setup-status poll, and when it last did.
  // Every screen's background refresh keeps its last-good data on failure, so
  // this banner is the ONLY thing that tells a quiet board from a dead one.
  unreachable?: boolean;
  lastOkAt?: Date | null;
  // #214 — App.tsx's own read of deriveReadiness(setupStatus).barrierReady:
  // this deployment's LAST-KNOWN answer to "can any run confine itself at
  // all", the same fact environment-step.tsx's own danger card and the Runs
  // board's readiness row read. NOT the same signal New Run's own
  // noBarrierOnHost gates Launch on: that one folds a nil runner and a
  // member's redacted status to "unknown" and leaves Launch enabled rather
  // than guess, where this is a deployment-wide fact that is always resolved
  // once setupStatus has landed. False/undefined renders nothing. "unknown":
  // the setup status read failed, so the notice says it could not check.
  noBarrier?: boolean | "unknown";
  // Re-reads the setup status for the no-barrier notice's Re-check.
  onRecheck?: () => void;
  // SetupStatus.tier, for the top bar's account menu and local-only chip.
  tier?: SetupStatus["tier"];
}) {
  const [meta, retryIdentity, adoptIdentity] = useMeta();
  const reauth = useReauth();
  React.useEffect(() => {
    // A warm-up only: if it fails, React.lazy asks again when the layer mounts.
    loadReauthLayer().catch(() => {});
  }, []);
  // B1 — SETTLED and still unknown: /me answered nothing, so every tier the
  // shell holds is the fail-open seed. Distinct from "not settled yet", which is
  // an ordinary first paint and says nothing to anybody.
  const identityUnknown = meta.resolved && !meta.identityResolved;
  const sessionExpiry = useSessionExpiry(meta.sessionExpiresAt);
  // #162 — see lib/confinement-posture.ts for the runner+network_policy table.
  const confinementPosture = resolveConfinementPosture(meta.runner, meta.networkPolicy);
  const location = useLocation();
  const navigate = useNavigate();
  // <main> outlives every route, so its scrollTop would otherwise carry into the next screen.
  // Keyed on pathname only: a search-param change on a list must not jump to the top.
  const mainRef = React.useRef<HTMLElement>(null);
  React.useLayoutEffect(() => {
    if (mainRef.current) mainRef.current.scrollTop = 0;
  }, [location.pathname]);
  const { access, view } = useShellView(meta);
  useViewResync(
    access,
    meta.memberMode,
    meta.identityResolved ? { userTypeId: meta.userType?.id ?? "", noCredential: meta.memberModeNoCredential, principal: meta.principal } : null,
    meta.method === "sso",
  );
  // #1328 review round 2, R2-1 — this banner is shell-wide (every screen, both
  // views), so its CTA renders only for a caller who can actually reach the
  // Environment step: an operator (meta.operator resolves NO_BARRIER.ADMIN_ROUTE
  // directly, whichever view they're in — console-view.tsx's viewVerdict
  // `pass`es "url"/"admin-only"/"session-admin" straight through) or a
  // super admin in the User view (access "session-user" AND /me's
  // user_view_super_admin, #1335: ViewGate's own "to-admin" interstitial asks
  // before switching, and its target already carries `?step=environment` — see
  // NO_BARRIER's doc comment). Anyone else gets the banner's text with no
  // link: a member, a security admin in the Admin view, and a security admin
  // in the User view too (session-user, but /admin/setup is super-admin-only
  // and would land them on the member recap) — there is nothing behind that
  // route for them to open.
  const canReachEnvironmentStep =
    meta.operator || (access === "session-user" && meta.userViewSuperAdmin);
  // Each route names itself in the tab title ("<page> - <console>") and, after a navigation, takes focus on its
  // heading, so a screen reader hears the page change and a keyboard user starts at the new content. A screen
  // that already placed focus inside the page (the New Run steps do) keeps it. Most screens draw the heading only
  // once their first read has landed, and some remount it (the cockpit's focus mode), so one observer on <main>
  // re-reads the title for as long as the route is open. Observers only: nothing here schedules a timer.
  // A replace is a redirect (the console landing on its home screen, a guard sending you elsewhere), not a page
  // the person chose, so it is titled but does not take focus. A re-auth that replaces the page announces itself.
  const navigationType = useNavigationType();
  const arrived = React.useRef(location.pathname);
  React.useEffect(() => {
    const base = view === "admin" ? CONSOLE_VIEW.TITLE_ADMIN : CONSOLE_VIEW.TITLE_USER;
    const main = mainRef.current;
    const heading = () => main?.querySelector<HTMLElement>("h1") ?? null;
    const sync = () => {
      const text = heading()?.textContent?.trim();
      const title = text ? `${text} - ${base}` : base;
      setConsoleTitle(title);
    };
    sync();
    if (!main) return;
    if (arrived.current !== location.pathname) {
      arrived.current = location.pathname;
      if (navigationType !== "REPLACE" && !main.contains(document.activeElement)) {
        const target = heading() ?? main;
        if (!target.hasAttribute("tabindex")) {
          target.tabIndex = -1;
          target.classList.add("outline-none");
        }
        target.focus({ preventScroll: true });
      }
    }
    const observer = new MutationObserver(sync);
    observer.observe(main, { childList: true, subtree: true, characterData: true });
    return () => observer.disconnect();
  }, [view, location.pathname, navigationType]);

  // Leaving the shell (a sign-out switches to the gate without a reload) hands the tab back its plain title, so the
  // sign-in page does not keep the last page's name or the Admin cue.
  React.useEffect(() => () => setConsoleTitle(CONSOLE_VIEW.TITLE_USER), []);

  // See FocusContext above. Nothing here decides WHEN focus is on — the run
  // cockpit's canvas does, and it clears this on unmount.
  const [focus, setFocus] = React.useState(false);
  const focusValue = React.useMemo<FocusMode>(
    () => ({ focus, setFocus }),
    [focus],
  );

  // The z-50 banners stay above focus mode's overlay, so the overlay starts below them: their bottom edge, published
  // as --shell-banner-h (focus-mode.tsx and the run page's expanded widget read it).
  // --shell-main-top is where the row under EVERY banner starts, including the second group the stack above does not
  // wrap; a screen that bounds itself to <main>'s visible height (the setup phase rail) reads it.
  const bannerStackRef = React.useRef<HTMLDivElement>(null);
  const rowRef = React.useRef<HTMLDivElement>(null);
  React.useEffect(() => {
    const el = bannerStackRef.current;
    if (!el) return;
    const row = rowRef.current;
    const root = document.documentElement;
    const sync = () => {
      root.style.setProperty("--shell-banner-h", `${Math.round(el.getBoundingClientRect().bottom)}px`);
      if (row) root.style.setProperty("--shell-main-top", `${Math.round(row.getBoundingClientRect().top)}px`);
    };
    sync();
    const ro = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(sync);
    ro?.observe(el);
    if (row) ro?.observe(row);
    window.addEventListener("resize", sync);
    return () => {
      ro?.disconnect();
      window.removeEventListener("resize", sync);
      root.style.removeProperty("--shell-banner-h");
      root.style.removeProperty("--shell-main-top");
    };
  }, [focus]);

  // Wraps EVERYTHING the shell renders (nav, main/Outlet, and the New Run
  // dialog mounted below) — not just the Outlet — so every screen AND every
  // dialog reachable from here (including the wizard's inline Add secret /
  // Add workspace) sees the real role instead of silently falling back to the
  // context default.
  return (
    <OperatorProvider
      operator={meta.operator}
      operatorResolved={meta.identityResolved}
      securityOperator={meta.securityOperator}
      userViewSuperAdmin={meta.userViewSuperAdmin}
      unitAdminOf={meta.unitAdminOf}
      principal={meta.principal}
      identityRevision={meta.identityRevision}
      authGeneration={meta.authGeneration}
      memberLocalDirRoot={meta.memberLocalDirRoot}
      userDrive={meta.userDrive}
      userDriveDeniedByUnit={meta.userDriveDeniedByUnit}
      userDriveUnavailable={meta.userDriveUnavailable}
      userType={meta.userType}
      confinementPosture={confinementPosture}
      confinementCheckedAt={meta.networkPolicyCheckedAt}
      confinementSource={meta.networkPolicySource}
      demoVideoBaseUrl={meta.demoVideoBaseUrl}
    >
      <RoleProvider role={meta.role} roleResolved={meta.resolved}>
        <ViewAccessProvider value={access}>
        <PreviewAvailableProvider value={access === "session-admin" && meta.memberPreviewAvailable}>
        <FocusContext.Provider value={focusValue}>
        {/* #217 — above BOTH the sidebar that can navigate away and every
          screen below it that can register a dirty form (lib/use-unsaved-guard.tsx). */}
        <UnsavedGuardProvider>
          <div className="relative flex h-dvh flex-col overflow-clip bg-background text-foreground">
            {/* Skip-to-content: first focusable element, visually hidden until focused,
          so a keyboard user can jump past the nav to the main region (WCAG 2.4.1). */}
            {/* Hidden in focus mode: its target is inert then, and the focus overlay is what is on screen. */}
            {!focus && (
              <a
                href="#main-content"
                className="sr-only rounded-md focus:not-sr-only focus:absolute focus:left-3 focus:top-3 focus:z-50 focus:bg-primary focus:px-3 focus:py-2 focus:text-sm focus:font-medium focus:text-primary-foreground focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
              >
                Skip to main content
              </a>
            )}
            {/* Measured for focus mode, so it starts above the reauth layer: that layer's z-50 bar
          must grow this box, or the overlay's offset goes stale when the bar comes and goes. */}
            <div ref={bannerStackRef} className="shrink-0">
            {/* The lazy coordinator also reconciles auth changes while no dialog or watch is active. */}
            <React.Suspense fallback={null}>
              <ReauthLayer onResumed={adoptIdentity} />
            </React.Suspense>
            {/* #2963: a takeover request anywhere in the caller's runs raises a toast. */}
            <NeedsYouNotices />
            {/* Hidden — not merely covered — in focus mode: the cockpit's overlay is
          painted over the shell anyway, but leaving the header mounted would
          keep a dozen focusable controls ahead of the terminal in tab order
          (WCAG 2.4.3) and in the accessibility tree. */}
            {!focus && (
              <TopBar
                onSignOut={() => onSignOut(meta.method === "sso")}
                meta={meta}
                pendingApprovals={pendingApprovals}
                attentionCount={attentionCount}
                onNewRun={() => navigate("/runs/new")}
                tier={tier}
              />
            )}
            {/* The banners alone scroll when they pile up; the top bar above stays put. */}
            <div className="scroll-thin max-h-[30dvh] overflow-y-auto overscroll-contain">
            {/* The no-credential preview's band, and its way out. FIRST of the
          banners and not hidden in focus mode: it explains the refusals the
          others might be mistaken for. The plain User view has no band. */}
            <UserPreviewBanner active={meta.memberModeNoCredential} />
            {/* #912 (UT-13): why this admin is back in the Admin view, with a
                real way to pick another type — never hidden in focus mode,
                same reasoning as the preview band above. */}
            <UserViewDroppedNotice access={access} dropped={meta.userViewDropped} userTypes={meta.userViewTypes} />
            {/* NOT hidden in focus mode, and z-50 so the cockpit's overlay (z-40)
          cannot paint over it: this banner is the only thing that separates a
          quiet fleet from a dead daemon, and a full-bleed terminal is exactly
          where you would otherwise never notice. */}
            {unreachable && (
              <div
                role="status"
                className="relative z-50 flex shrink-0 items-center gap-2 border-b border-border bg-warning-subtle px-4 py-2 text-sm text-warning"
              >
                <AlertTriangle className="size-4 shrink-0" />
                <span>
                  Control plane not available — showing the last data received.{" "}
                  {lastCheckedLabel(lastOkAt ?? null)}
                </span>
              </div>
            )}
            {/* #214 — the shell's own route to the fix, on every screen, not
                only the New Run wizard's own Launch reason. Gated on
                !unreachable: a dead control plane's last-known reading is
                "unknown", not "no barrier", and the banner above already
                says so. */}
            {!unreachable && noBarrier && (
              <div
                className={cn(
                  "relative z-50 shrink-0 border-b border-border px-4 py-2",
                  noBarrier === "unknown" ? "bg-warning-subtle" : "bg-danger-subtle",
                )}
              >
                <NoBarrierNotice canFix={canReachEnvironmentStep} onRecheck={onRecheck} unknown={noBarrier === "unknown"} />
              </div>
            )}
            {/* B1 — the settled-but-unknown identity, beside the unreachable
          banner above and in the same treatment: a state the console is IN,
          stated where it cannot be missed. It replaces nothing the human could
          have acted on — with no nav and no landing redirect, this banner and
          its Retry are the page. Kept below the unreachable banner deliberately:
          a dead control plane is the better explanation of the two and should be
          read first. */}
            {identityUnknown && (
              <div
                role="status"
                className="relative z-50 flex shrink-0 items-center gap-2 border-b border-border bg-warning-subtle px-4 py-2 text-sm text-warning"
              >
                <AlertTriangle className="size-4 shrink-0" />
                <span>{SHELL.UNKNOWN_BODY}</span>
                <button
                  type="button"
                  onClick={retryIdentity}
                  className="font-medium underline underline-offset-2"
                >
                  {SHELL.UNKNOWN_ACTION}
                </button>
              </div>
            )}
            {/* The SSO session dies outright at its expiry, with no
          refresh — this is the warning that never existed, so it is not a
          silent 401 that wipes the console mid-work. Re-authenticating now
          (while the current session still works) replaces it before it dies. */}
            {/* F3-F11: three-state, so an already-past-expiry session doesn't
                read "expiring soon" forever. */}
            {!unreachable && sessionExpiry !== "none" && reauth.phase !== "renew" && (
              <div
                role="status"
                className="relative z-50 flex shrink-0 items-center gap-2 border-b border-border bg-warning-subtle px-4 py-2 text-sm text-warning"
              >
                <AlertTriangle className="size-4 shrink-0" />
                <span>{SESSION_EXPIRY_COPY[sessionExpiry][0]}</span>
                <SessionRenewButton meta={meta} />
                <span>{SESSION_EXPIRY_COPY[sessionExpiry][1]}</span>
              </div>
            )}
            {/* While a renewal waits, its strip (the reauth layer's) stands here instead. */}
            <SessionRenewSlot />
            </div>
            </div>
            {/* LAST in the stack, and not hidden in focus mode: a dead control
          plane, an unknown identity and a dying session are each the better
          explanation of what you are looking at and are read first — but this
          one is the only band that carries its own repair, and 0.7.6's mid-run
          re-authentication needs exactly this surface on the cockpit. Renders
          nothing when there is nothing to say. */}
            {/* The live region is EAGER and the strip inside it is not: a
          `role="status"` region announces CHANGES to its content, so a region
          that arrives WITH its first sentence (as a lazy chunk does) announces
          nothing. The wrapper is here from the first paint; the chunk fills it. */}
            <div role="status" className="scroll-thin max-h-[30dvh] shrink-0 overflow-y-auto overscroll-contain">
              {/* #659 Q2 — first in the stack: a one-time answer to a redirect
              the person is actively watching for, not a standing deployment
              condition like the bands below it. */}
              <React.Suspense fallback={null}>
                <AdoSignInBanner />
              </React.Suspense>
              <React.Suspense fallback={null}>
                <AzureSignInBanner />
              </React.Suspense>
              <React.Suspense fallback={null}>
                <OidcSignInResult />
              </React.Suspense>
              {/* §4.2 (M-3): each band is passed the session's resolved view
              (useShellView, not the raw URL) so a clamped admin who types an
              /admin/* path while still in the User view — the interstitial
              case — reads the view they are actually in, not the one in the
              address bar. */}
              <React.Suspense fallback={null}>
                <ModelAccessBanner />
              </React.Suspense>
              {/* #484 — admins only: after the per-person credential block,
              before the cluster-wide confinement note. */}
              <React.Suspense fallback={null}>
                <EveryoneAdminBanner />
              </React.Suspense>
              {/* M10 — Admin view, admins only: the substrate_health row as the
              server graded it. */}
              <React.Suspense fallback={null}>
                <SubstrateHealthBanner view={view} />
              </React.Suspense>
              {/* Constrained-admin mode (mock M10): Admin view only, an info
              band beside the everyone-is-an-admin one. */}
              <React.Suspense fallback={null}>
                <GovernedAdminBanner view={view} />
              </React.Suspense>
              {/* #162 — last in the stack (mock-approval ruling 3): the four
              bands above are each the better explanation of what you are
              looking at, or block the very thing a run needs to start, and
              this one has no per-person urgency. */}
              <React.Suspense fallback={null}>
                <ConfinementPostureBanner view={view} />
              </React.Suspense>
            </div>
            <div ref={rowRef} className="flex min-h-0 flex-1">
              {!focus && (
                <aside className="scroll-thin relative hidden w-[228px] shrink-0 flex-col overflow-y-auto overscroll-contain border-r border-sidebar-border bg-sidebar px-3 py-4 md:flex">
                  <SidebarNav
                    pendingApprovals={pendingApprovals}
                    attentionCount={attentionCount}
                    meta={meta}
                  />
                </aside>
              )}

              <main
                id="main-content"
                tabIndex={-1}
                // Focus mode paints its overlay in a portal over this region; the run header and tabs stay mounted
                // beneath it, so they must leave the tab order and the accessibility tree while it is on. The
                // overlay, the terminal and the banners all live outside this element and stay reachable.
                inert={focus}
                ref={mainRef}
                className="scroll-thin relative min-w-0 flex-1 overflow-y-auto overscroll-contain focus:outline-none"
              >
                {/* Keyed by pathname so navigating away from a screen that threw
              clears the caught error instead of wedging the console. */}
                <ErrorBoundary
                  key={location.pathname}
                  region={location.pathname}
                >
                  {/* B1 was a NAV gate only, which left every route reachable by
                URL: the account menu's Settings link and a bookmark or reload on
                /permissions, /governance, /policies, /secrets, /audit all painted
                the full operator screen off the fail-open identity seed
                (useOperator()/useSecurityOperator() answer true while /me is
                unknown, and RequireSetup answered an unknown identity with
                <Outlet/>). The gate belongs HERE, at the one shell every route
                renders under, rather than in the operator context: that context's
                defaults must keep failing open for the ordinary not-settled-yet
                paint, which is the rationale B1 recorded and this does not
                disturb. The banner above, with its Retry, is the page — as this
                file already said it was when there was no nav to reach. */}
                  {identityUnknown ? null : <Outlet />}
                </ErrorBoundary>
              </main>
            </div>

            {/* The NewRunDialog mounted here. New run is a PAGE now (/runs/new): a
          five-step modal put the consequences of every choice on a Review
          screen you reached last, after making them all blind. The one-page
          screen shows the live policy rail beside the form the whole time. */}
          </div>
        </UnsavedGuardProvider>
        </FocusContext.Provider>
        </PreviewAvailableProvider>
        </ViewAccessProvider>
      </RoleProvider>
    </OperatorProvider>
  );
}

// The defaults every ordinary install reports (internal/identity/embedded's
// DefaultTrustDomain, and the identity registry's default component). A value
// equal to one of these carries no information, so the chrome stays quiet; the
// placeholder and error states ("…", "unknown") are quiet for the same reason —
// a chip that says "unknown" is worse than no chip.
const DEFAULT_TRUST_DOMAIN = "wardyn.local";
const DEFAULT_IDENTITY_PROVIDER = "embedded";

export function isCustomTrustDomain(v: string): boolean {
  return v !== "" && v !== "…" && v !== "unknown" && v !== DEFAULT_TRUST_DOMAIN;
}

export function isCustomIdentityProvider(v: string): boolean {
  return (
    v !== "" && v !== "…" && v !== "unknown" && v !== DEFAULT_IDENTITY_PROVIDER
  );
}

