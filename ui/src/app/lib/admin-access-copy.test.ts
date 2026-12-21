/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { ADMIN_ACCESS_BANNER, SIGNIN_HELP } from "./access-posture-copy";
import { SIGNIN_HELP_LINK_LABEL } from "./sign-in-copy";
import { parseFrozenTables } from "./copy-doc-parity";

// The mock round's whole value is that it stays CHECKABLE (the sign-in/
// ado-entra precedent, copy-doc-parity.ts's parseFrozenTables(), T-66): this
// suite PARSES docs/design/admin-access-canon.md's "## Frozen strings" table
// back out of the doc and compares every UI-owned key.
//
// Owner ruling 2026-09-25 (#726): the doc's table was reordered to
// `Id | Where | String` (purely structural — parseFrozenTables() always
// takes the LAST cell as the frozen value, and the doc used to put `Where`
// last) so it parses cleanly here.
//
// The table's 31 rows are not all this module's to carry: `sso_rbac.*` and
// `sign_in_help_url.*` are server-composed setup-check text
// (internal/api/setup_checks.go / setup_checks_siteconfig.go), the two
// `refusal: *` rows are Go 400 messages (internal/api/site_config_signin_
// help.go), and the four `SSH keys chip*`/`SSH keys Admin override note`/`SSH pane description` rows are
// inline JSX literals in ssh-keys.tsx with no exported constant (M-5, #636,
// added the third; r11 #2244 the fourth). Only the ADMIN_ACCESS_BANNER.*, SIGNIN_HELP.* and
// SIGNIN_HELP_LINK_LABEL rows (17 of 31, counting #491's
// BODY_DEFAULT_ROLE) live in access-posture-copy.ts / people-access-copy.ts,
// per the build-queue spec and the owner's own scoping — those are the 17
// pinned below.
const DOC = resolve(process.cwd(), "../docs/design/admin-access-canon.md");

// The table's header cell reads "Id", not "Key" — the only literal
// parseFrozenTables() skips as a header — so the raw parse carries one
// spurious "Id" -> "String" row (the literal header text), filtered out here
// rather than in the shared parser.
const rawDoc = parseFrozenTables(DOC, /^## Frozen strings/);
const doc = new Map([...rawDoc].filter(([key, value]) => !(key === "Id" && value === "String")));

// SIGNIN_HELP.COUNTER is a function ((n: number) => `${n} / 1000`); the doc
// spells its placeholder inline as "{n}" rather than the `KEY(args)` shape
// splitKey()/renderFromNamespaces() parse, so it's called directly here with
// its own placeholder text (the same convention those helpers use elsewhere).
const rendered: Record<string, string> = {
  "ADMIN_ACCESS_BANNER.TITLE": ADMIN_ACCESS_BANNER.TITLE,
  "ADMIN_ACCESS_BANNER.BODY": ADMIN_ACCESS_BANNER.BODY,
  "ADMIN_ACCESS_BANNER.ACTION": ADMIN_ACCESS_BANNER.ACTION,
  "ADMIN_ACCESS_BANNER.BODY_DEFAULT_ROLE": ADMIN_ACCESS_BANNER.BODY_DEFAULT_ROLE,
  "SIGNIN_HELP.TITLE": SIGNIN_HELP.TITLE,
  "SIGNIN_HELP.LEAD": SIGNIN_HELP.LEAD,
  "SIGNIN_HELP.TEXT_LABEL": SIGNIN_HELP.TEXT_LABEL,
  "SIGNIN_HELP.TEXT_PLACEHOLDER": SIGNIN_HELP.TEXT_PLACEHOLDER,
  "SIGNIN_HELP.TEXT_HINT": SIGNIN_HELP.TEXT_HINT,
  "SIGNIN_HELP.COUNTER": (SIGNIN_HELP.COUNTER as unknown as (n: string) => string)("{n}"),
  "SIGNIN_HELP.URL_LABEL": SIGNIN_HELP.URL_LABEL,
  "SIGNIN_HELP.URL_PLACEHOLDER": SIGNIN_HELP.URL_PLACEHOLDER,
  "SIGNIN_HELP.URL_HINT": SIGNIN_HELP.URL_HINT,
  "SIGNIN_HELP.EMPTY_NOTE": SIGNIN_HELP.EMPTY_NOTE,
  "SIGNIN_HELP.PREVIEW_HEADING": SIGNIN_HELP.PREVIEW_HEADING,
  "SIGNIN_HELP.APPLIES_NOTE": SIGNIN_HELP.APPLIES_NOTE,
  SIGNIN_HELP_LINK_LABEL: SIGNIN_HELP_LINK_LABEL,
};

describe("admin-access-copy — admin-access-canon.md, #489", () => {
  it("finds all 31 rows in the doc's Frozen strings table", () => {
    expect(doc.size).toBe(31);
  });

  it("the 17 UI-owned rows are byte-exact", () => {
    for (const key of Object.keys(rendered)) {
      expect(rendered[key], key).toBe(doc.get(key));
    }
  });

  // The UI-owned rows are the doc's own: every key the doc freezes under these namespaces, read back from the doc, so a
  // row added to the table without a pin here fails this test (the rest are the server's, the Go refusals and the SSH pane).
  it("every UI-owned row in the doc is pinned, and every pin has a row", () => {
    const owned = [...doc.keys()].filter((key) => /^(ADMIN_ACCESS_BANNER\.|SIGNIN_HELP[._])/.test(key));
    expect(Object.keys(rendered).sort()).toEqual(owned.sort());
  });

  // The "Implementation strings" table sits under its own heading, so the parse above never sees it.
  it("the save-mechanics strings in the doc's Implementation strings table are byte-exact", () => {
    const impl = parseFrozenTables(DOC, /^## Implementation strings/);
    impl.delete("Id");
    const owned = [...impl.keys()].filter((key) => key.startsWith("SIGNIN_HELP."));
    expect(owned.length).toBe(6);
    for (const key of owned) {
      expect((SIGNIN_HELP as Record<string, unknown>)[key.slice("SIGNIN_HELP.".length)], key).toBe(impl.get(key));
    }
  });
});
