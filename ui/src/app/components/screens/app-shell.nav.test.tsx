/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";

import { MobileNav } from "./app-shell";
import { type Role } from "../wardyn/operator-context";
import { UnsavedGuardProvider } from "../../lib/use-unsaved-guard";
import { MEMBER_GETTING_STARTED } from "../wardyn/copy/getting-started";

// below md the desktop aside is hidden, so this Sheet-based hamburger is
// the ONLY navigation. These pins fail if the drawer stops opening, drops nav
// items, or loses its aria-expanded/Escape wiring.
// role is the full three-valued union since 0.7. operator/securityOperator
// mirror the server's two predicates exactly: "admin" is both, "security_admin"
// is only the second, "user" is neither.
function renderMobileNav(role: Role = "admin", memberMode = false, path = "/") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <UnsavedGuardProvider>
        <MobileNav
          pendingApprovals={2}
          attentionCount={0}
          meta={{
            trustDomain: "example.test",
            identityProvider: "spiffe",
            principal: "u@example.test",
            identityRevision: 0,
            authGeneration: 0,
            email: "",
            name: "",
            method: "sso",
            resolved: true,
            identityResolved: true,
            operator: role === "admin",
            securityOperator: role !== "user",
            userViewSuperAdmin: false,
            role,
            sessionExpiresAt: null,
            memberLocalDirRoot: null,
            userDrive: null,
            userDriveDeniedByUnit: "",
            userDriveUnavailable: "",
            userViewPreselectType: "",
            userViewDropped: null,
            userViewTypes: [],
            memberMode,
            memberModeNoCredential: false,
            memberPreviewAvailable: false,
            runner: "",
            networkPolicy: "",
            sso: false,
          }}
        />
      </UnsavedGuardProvider>
    </MemoryRouter>,
  );
}

describe("MobileNav (below-md nav fallback)", () => {
  it("starts collapsed: trigger present, aria-expanded=false, no nav links rendered", () => {
    renderMobileNav();
    const trigger = screen.getByRole("button", {
      name: /open navigation menu/i,
    });
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("link", { name: "Runs" })).toBeNull();
  });

  it("opening the drawer reveals every nav item and flips aria-expanded to true", async () => {
    const user = userEvent.setup();
    renderMobileNav();
    const trigger = screen.getByRole("button", {
      name: /open navigation menu/i,
    });
    await user.click(trigger);

    expect(trigger).toHaveAttribute("aria-expanded", "true");
    for (const label of [
      "Runs",
      "Approvals",
      "People",
      "Workspaces",
      "Policies",
      "Governance",
      "Permissions",
      "Secrets",
      "Audit",
      "Recordings",
    ]) {
      expect(
        screen.getByRole("link", { name: new RegExp(`^${label}`) }),
      ).toBeInTheDocument();
    }
  });

  it("keeps Runs lit on a run's own page, not only on the list (#2908)", async () => {
    const user = userEvent.setup();
    renderMobileNav("admin", false, "/admin/runs/run-1");
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.getByRole("link", { name: /^Runs/ })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("link", { name: /^Approvals/ })).not.toHaveAttribute("aria-current");
  });

  it("Escape closes the drawer and returns aria-expanded to false", async () => {
    const user = userEvent.setup();
    renderMobileNav();
    const trigger = screen.getByRole("button", {
      name: /open navigation menu/i,
    });
    await user.click(trigger);
    expect(trigger).toHaveAttribute("aria-expanded", "true");

    await user.keyboard("{Escape}");
    await waitFor(() =>
      expect(trigger).toHaveAttribute("aria-expanded", "false"),
    );
    expect(screen.queryByRole("link", { name: "Runs" })).toBeNull();
  });
});

// member nav is Runs · Approvals · Workspaces, nothing else — no Policies/
// Permissions/Secrets/Audit/Recordings. Hiding is cosmetic (the server is the
// real boundary); this pins the UI half of that contract. Demos/Integrations
// left the sidebar entirely — Demos moved to the account
// menu (TopBar), which since Phase 5 hides it for members (its own describe
// block below) — routes.go still has no server-side gate on it at all.
describe("SidebarNav (member role)", () => {
  // Workspaces joined the member set: a member launches runs AGAINST
  // workspaces and could previously only glimpse them inside the New run
  // picker.
  it("shows Runs, Approvals and Workspaces — admin-only items are absent", async () => {
    const user = userEvent.setup();
    renderMobileNav("user");
    await user.click(
      screen.getByRole("button", { name: /open navigation menu/i }),
    );

    for (const label of ["Runs", "Approvals", "Workspaces"]) {
      expect(
        screen.getByRole("link", { name: new RegExp(`^${label}`) }),
      ).toBeInTheDocument();
    }
    // Governance joins this list in 0.7: MEMBER_NAV_PATHS is unchanged, a
    // member never sees the item, and there is no member governance route.
    for (const label of [
      "Policies",
      "Governance",
      "Permissions",
      "Secrets",
      "Audit",
      "Recordings",
    ]) {
      expect(
        screen.queryByRole("link", { name: new RegExp(`^${label}`) }),
      ).toBeNull();
    }
  });

  // Recordings is back on the admin sidebar after Audit: the route
  // and screen already existed and were reachable only by deep link, which
  // made the evidence trail undiscoverable.
  it("admin nav carries every item, with Recordings right after Audit", async () => {
    const user = userEvent.setup();
    renderMobileNav("admin");
    await user.click(
      screen.getByRole("button", { name: /open navigation menu/i }),
    );

    // The grouped order (#3056) — the contract this asserts, not an accident of the array.
    const labels = [
      "Runs",
      "Approvals",
      "Audit",
      "Recordings",
      "Workspaces",
      "People",
      "Permissions",
      "Policies",
      "Governance",
      "Secrets",
    ];
    for (const label of labels) {
      expect(
        screen.getByRole("link", { name: new RegExp(`^${label}`) }),
      ).toBeInTheDocument();
    }
    // Order is part of the contract, not an accident of the array.
    const rendered = screen
      .getAllByRole("link")
      .map((el) => el.textContent ?? "")
      .filter((t) => labels.some((l) => t.startsWith(l)));
    expect(rendered.map((t) => labels.find((l) => t.startsWith(l)))).toEqual(
      labels,
    );
  });

  // #460: Settings is an admin-only entry in the Admin view, last in its Setup group (after
  // Getting started), right before Access. The account menu keeps its own entry for BOTH roles
  // (TopBar's own describe block below has the general Demos-gating precedent for that menu).
  it("Settings ends the Setup group in the admin sidebar", async () => {
    const user = userEvent.setup();
    renderMobileNav("admin");
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    const links = screen.getAllByRole("link").map((el) => el.textContent ?? "");
    const at = links.findIndex((t) => /^Settings/.test(t));
    expect(links[at - 1]).toMatch(/^Getting started/);
    expect(links[at + 1]).toMatch(/^People/);
  });

  // #2872: Providers and Components are reached from Settings' cards and
  // have no nav entry, so Settings stays lit on them instead of nothing.
  it.each(["/admin/providers", "/admin/components"])("Settings stays lit on %s", async (path) => {
    const user = userEvent.setup();
    renderMobileNav("admin", false, path);
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.getByRole("link", { name: /^Settings/ })).toHaveClass("bg-sidebar-accent");
  });

  it("Settings is not lit on an unrelated admin page", async () => {
    const user = userEvent.setup();
    renderMobileNav("admin", false, "/admin/runs");
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.getByRole("link", { name: /^Settings/ })).not.toHaveClass("bg-sidebar-accent");
  });

  // User drives has its own item now, so it is lit on /admin/drives and Settings is not.
  it("User drives is lit on its page and Settings is not", async () => {
    const user = userEvent.setup();
    renderMobileNav("admin", false, "/admin/drives");
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.getByRole("link", { name: /^User drives/ })).toHaveClass("bg-sidebar-accent");
    expect(screen.getByRole("link", { name: /^Settings/ })).not.toHaveClass("bg-sidebar-accent");
  });

  // The User view's Settings is the person's own page (/account), not the deployment's.
  it("a member's Settings opens their own page", async () => {
    const user = userEvent.setup();
    renderMobileNav("user");
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.getByRole("link", { name: /^Settings/ })).toHaveAttribute("href", "/account");
  });

  // A custom trust domain has no break opportunity, so in the 178px panel it grew a sideways scrollbar.
  it("lets a long custom trust domain break inside the sidebar panel", async () => {
    const user = userEvent.setup();
    const LONG = "spiffe.platform-prod.eu-west.contoso-internal.example.com";
    render(
      <MemoryRouter>
        <MobileNav
          pendingApprovals={0}
          attentionCount={0}
          meta={{
            trustDomain: LONG,
            identityProvider: "spiffe",
            principal: "u@example.test",
            identityRevision: 0,
            authGeneration: 0,
            email: "",
            name: "",
            method: "sso",
            resolved: true,
            identityResolved: true,
            operator: true,
            securityOperator: true,
            userViewSuperAdmin: false,
            role: "admin",
            sessionExpiresAt: null,
            memberLocalDirRoot: null,
            userDrive: null,
            userDriveDeniedByUnit: "",
            userDriveUnavailable: "",
            userViewPreselectType: "",
            userViewDropped: null,
            userViewTypes: [],
            memberMode: false,
            memberModeNoCredential: false,
            memberPreviewAvailable: false,
            runner: "",
            networkPolicy: "",
            sso: false,
          }}
        />
      </MemoryRouter>,
    );
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    const domain = await screen.findByText(LONG);
    expect(domain.className).toContain("break-all");
    expect(domain.className).toContain("min-w-0");
  });

  // #460 review — `role`'s own fail-open default is "admin"
  // (operator-context.tsx) while identity is still unresolved. Gating only
  // on `role !== "user"` (as an earlier draft did) would show Settings
  // during that window for EVERY role — including a member, who then sees
  // it vanish the instant their real "user" role lands. Pinning
  // identityResolved directly, independent of role, is what a mutation
  // dropping that clause back to the old shape would fail here.
  it("Settings is absent while identity is unresolved, even though role fails open to admin", async () => {
    const user = userEvent.setup();
    render(
      <MemoryRouter>
        <MobileNav
          pendingApprovals={0}
          attentionCount={0}
          meta={{
            trustDomain: "example.test",
            identityProvider: "spiffe",
            principal: "",
            identityRevision: 0,
            authGeneration: 0,
            email: "",
            name: "",
            method: "",
            resolved: false,
            identityResolved: false,
            operator: true,
            securityOperator: true,
            userViewSuperAdmin: false,
            role: "admin",
            sessionExpiresAt: null,
            memberLocalDirRoot: null,
            userDrive: null,
            userDriveDeniedByUnit: "",
            userDriveUnavailable: "",
            userViewPreselectType: "",
            userViewDropped: null,
            userViewTypes: [],
            memberMode: false,
            memberModeNoCredential: false,
            memberPreviewAvailable: false,
            runner: "",
            networkPolicy: "",
            sso: false,
          }}
        />
      </MemoryRouter>,
    );
    await user.click(screen.getByRole("button", { name: /open navigation menu/i }));
    expect(screen.queryByRole("link", { name: /^Settings/ })).toBeNull();
  });
});

// two nav sets, the security-admin filter, the eyebrow and
// the lower slot, and the switch at the top of the sheet.
const USER_LABELS = ["Runs", "Workloads", "Approvals", "Workspaces", "Templates", MEMBER_GETTING_STARTED.TITLE, "Settings"];

describe("SidebarNav — per view (M-2)", () => {
  async function open(role: Role, memberMode = false) {
    renderMobileNav(role, memberMode);
    await userEvent.setup().click(screen.getByRole("button", { name: /open navigation menu/i }));
    const sheet = screen.getByRole("dialog");
    const labels = within(sheet)
      .getAllByRole("link")
      .map((el) => el.textContent?.replace(/\d+$/, "") ?? "");
    return { sheet, labels };
  }

  it("an admin's Admin view: the eyebrow, then Runs (no heading), Setup, Access, Limits and Keys", async () => {
    const { sheet, labels } = await open("admin");
    expect(within(sheet).getByText("Admin view", { selector: ".label-eyebrow" })).toBeInTheDocument();
    expect(labels).toEqual([
      "Runs", "Workloads", "Approvals", "Audit", "Recordings",
      "Workspaces", "Templates", "Runners", "User drives", "Images", MEMBER_GETTING_STARTED.TITLE, "Settings",
      "People", "User types", "Permissions", "Policies", "Governance", "Credentials", "Secrets",
    ]);
    // The top group has no heading; each later heading sits right before its group's first item.
    expect(within(sheet).getAllByTestId(/^nav-group-/).map((el) => el.textContent)).toEqual([
      "Setup", "Access", "Limits", "Keys",
    ]);
    expect(within(sheet).queryByTestId("nav-group-runs")).toBeNull();
    for (const [group, first] of [["setup", "Workspaces"], ["access", "People"], ["limits", "Policies"], ["keys", "Credentials"]]) {
      expect(within(sheet).getByTestId(`nav-group-${group}`).nextElementSibling).toBe(
        within(sheet).getByRole("link", { name: new RegExp(`^${first}`) }),
      );
    }
    expect(within(sheet).getByRole("link", { name: /^Runs/ })).toHaveAttribute("href", "/admin/runs");
    expect(within(sheet).getByRole("link", { name: /^Workloads/ })).toHaveAttribute("href", "/admin/workloads");
    expect(within(sheet).getByRole("link", { name: /^Settings/ })).toHaveAttribute("href", "/admin/settings");
  });

  it("a security admin's Admin view: the same groups; Secrets, Recordings, Getting started and Settings do not appear", async () => {
    const { sheet, labels } = await open("security_admin");
    expect(labels).toEqual([
      "Runs", "Workloads", "Approvals", "Audit", "Workspaces", "Templates", "Runners", "User drives", "Images",
      "People", "User types", "Permissions", "Policies", "Governance", "Credentials",
    ]);
    expect(within(sheet).getAllByTestId(/^nav-group-/).map((el) => el.textContent)).toEqual([
      "Setup", "Access", "Limits", "Keys",
    ]);
  });

  it("Templates (0.9): the shared items keep one order in both views (#3056), both admin tiers", async () => {
    const shared = ["Runs", "Workloads", "Approvals", "Workspaces", "Templates"];
    const member = await open("user");
    expect(member.labels.slice(0, 5)).toEqual(shared);
    expect(within(member.sheet).getByRole("link", { name: /^Templates/ })).toHaveAttribute("href", "/templates");
    cleanup();
    for (const role of ["admin", "security_admin"] as const) {
      const { sheet, labels } = await open(role);
      expect(labels.filter((l) => shared.includes(l))).toEqual(shared);
      expect(within(sheet).getByRole("link", { name: /^Templates/ })).toHaveAttribute("href", "/admin/templates");
      cleanup();
    }
  });

  it("People (ppl-p2): first under Access for the super admin and a security admin; not for a member or an admin in the User view", async () => {
    for (const role of ["admin", "security_admin"] as const) {
      const { sheet, labels } = await open(role);
      expect(within(sheet).getByTestId("nav-group-access").nextElementSibling).toHaveTextContent(/^People$/);
      expect(labels).toContain("People");
      expect(within(sheet).getByRole("link", { name: /^People/ })).toHaveAttribute("href", "/admin/people");
      cleanup();
    }
    const member = await open("user");
    expect(within(member.sheet).queryByRole("link", { name: /^People/ })).toBeNull();
    cleanup();
    const userView = await open("admin", true);
    expect(within(userView.sheet).queryByRole("link", { name: /^People/ })).toBeNull();
  });

  it("Runners (0.9): under Setup, after Templates, for both admin tiers; not for a member or an admin in the User view", async () => {
    for (const role of ["admin", "security_admin"] as const) {
      const { sheet, labels } = await open(role);
      expect(labels.indexOf("Runners")).toBe(labels.indexOf("Templates") + 1);
      expect(within(sheet).getByRole("link", { name: /^Runners/ })).toHaveAttribute("href", "/admin/runners");
      cleanup();
    }
    const member = await open("user");
    expect(within(member.sheet).queryByRole("link", { name: /^Runners/ })).toBeNull();
    cleanup();
    const userView = await open("admin", true);
    expect(within(userView.sheet).queryByRole("link", { name: /^Runners/ })).toBeNull();
  });

  it("a user: no eyebrow, Runs (no heading) then Setup ending in Getting started and Settings", async () => {
    const { sheet, labels } = await open("user");
    expect(within(sheet).queryByText("Admin view", { selector: ".label-eyebrow" })).toBeNull();
    expect(labels).toEqual(USER_LABELS);
    expect(within(sheet).getAllByTestId(/^nav-group-/).map((el) => el.textContent)).toEqual(["Setup"]);
    expect(within(sheet).getByTestId("nav-group-setup").nextElementSibling).toBe(
      within(sheet).getByRole("link", { name: /^Workspaces/ }),
    );
    expect(within(sheet).getByRole("link", { name: /^Workloads/ })).toHaveAttribute("href", "/workloads");
    expect(within(sheet).getByRole("link", { name: /^Settings/ })).toHaveAttribute("href", "/account");
    expect(within(sheet).queryByText("Your account")).toBeNull();
    expect(within(sheet).queryByRole("group", { name: "Console view" })).toBeNull();
  });

  it("an admin in the User view gets the user's nav, and the switch tops the sheet", async () => {
    const { sheet, labels } = await open("user", true);
    expect(labels).toEqual(USER_LABELS);
    const group = within(sheet).getByRole("group", { name: "Console view" });
    expect(within(group).getByRole("button", { name: "User view" })).toHaveAttribute("aria-pressed", "true");
  });
});
