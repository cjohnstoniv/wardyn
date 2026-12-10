/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { NavLink, useLocation, useNavigate } from "react-router-dom";
import {
  Activity,
  Compass,
  Contact,
  Container,
  Fingerprint,
  FolderOpen,
  HardDrive,
  KeyRound,
  Laptop,
  Layers,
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
import { useGuardedNavClick } from "../../lib/use-unsaved-guard";
// GOVERNANCE_NAV_TITLE and USER_TYPES_NAV_TITLE are each ONE string for two
// places — this nav label and the screen's own heading (governance-copy.ts's
// GOVERNANCE.TITLE and user-types-copy.ts's USER_TYPES.TITLE each read the
// same constant) — the way every other nav entry already works. There is no
// second "Governance profiles" label (governance-prompt.md section 7.2). Imported
// from nav-copy.ts rather than the screen's own copy module so the eager
// sidebar doesn't drag a whole screen-only canon table into the entry chunk
// (#498) for one string.
import {
  CREDENTIALS_NAV_TITLE,
  DRIVES_NAV_TITLE,
  GOVERNANCE_NAV_TITLE,
  NAV_GROUPS,
  type NavGroup,
  RUNNERS_NAV_TITLE,
  USER_TYPES_NAV_TITLE,
} from "../../lib/nav-copy";
import { cn } from "../ui/utils";
import { Button } from "../ui/button";
import { Sheet, SheetContent, SheetTitle, SheetTrigger } from "../ui/sheet";
import type { ShellMeta } from "./use-shell-meta";
import type { ConsoleView } from "../wardyn/console-view";
import { UserViewEyebrow, useShellView, ViewSwitch } from "../wardyn/view-switch";
import { CONSOLE_VIEW, NAV } from "../wardyn/copy/console-view";
import { PEOPLE_PAGE } from "../wardyn/copy/people";
import { NAV as SETTINGS_NAV } from "../../lib/unsaved-copy";
import { isCustomTrustDomain } from "./app-shell";

// Two nav sets, one per view (admin-member-modes-design.md section 3, packet M-A).
// The Admin view links its own /admin/* paths so the active item follows the
// URL; the User view links the person's own scope. Hiding is COSMETIC ONLY:
// every route enforces its tier server-side (internal/api/routes.go), and an
// admin in the User view is answered as a user by the session clamp.
//
// Both views group their items: Runs (no heading), Setup, and in the Admin view Access, Limits, Keys. Items
// both views share keep one relative order: Runs, Workloads, Approvals, then Workspaces, Templates, Getting
// started, Settings.
export interface NavItem {
  to: string;
  label: string;
  icon: React.ElementType;
  badge?: "approvals" | "attention";
  // Which admin tier the item belongs to, when only one: a security admin's
  // nav shows only what that tier can write or read org-wide (section 2.1).
  // Secrets and Recordings are super-only; Getting started and Settings are the super
  // admin's own pages (a security admin has neither).
  tier?: "super" | "security";
  // Other paths that keep this item lit (Settings' cards open their own pages).
  also?: string[];
  // The heading the item sits under.
  group: NavGroup;
}
export const ADMIN_NAV: NavItem[] = [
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
  // Images: pre-wrapped images are added and checked there (securityOps server-side, design final, section 3).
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
export const USER_NAV: NavItem[] = [
  { to: "/runs", label: "Runs", icon: Activity, badge: "attention", group: "runs" },
  { to: "/workloads", label: "Workloads", icon: Layers, group: "runs" },
  { to: "/approvals", label: "Approvals", icon: ShieldCheck, badge: "approvals", group: "runs" },
  { to: "/workspaces", label: "Workspaces", icon: FolderOpen, group: "setup" },
  { to: "/templates", label: "Templates", icon: LayoutTemplate, group: "setup" },
  { to: "/setup", label: "Getting started", icon: Compass, group: "setup" },
  { to: "/account", label: NAV.SETTINGS, icon: Settings, group: "setup" },
];

// What a role `user` with a unit-admin grant gains: the same two screens as ADMIN_NAV's, under one heading.
export const UNIT_ADMIN_NAV: NavItem[] = [
  { to: "/admin/governance", label: GOVERNANCE_NAV_TITLE, icon: Scale, group: "limits" },
  { to: "/admin/audit", label: "Audit", icon: ScrollText, group: "limits" },
];

export function navItemsForView(view: ConsoleView, superAdmin: boolean, identityResolved: boolean, unitAdmin = false): NavItem[] {
  // B1 — `role` and the tiers are fail-open for an unresolved or failed /me,
  // so "not known yet" renders neither nav, rather than a guess, and the
  // banner says why. The fail-open defaults themselves stay (operator-context.tsx).
  if (!identityResolved) return [];
  if (view === "user") return unitAdmin ? [...USER_NAV, ...UNIT_ADMIN_NAV] : USER_NAV;
  const tier = superAdmin ? "super" : "security";
  return ADMIN_NAV.filter((i) => !i.tier || i.tier === tier);
}

export const navLinkClass = (isActive: boolean) =>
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
export function SidebarNav({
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
