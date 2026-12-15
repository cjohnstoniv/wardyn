/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { Notice } from "./notice";

describe("Notice", () => {
  it("shows its words with a glyph for every tone, and the glyph is decorative", () => {
    for (const tone of ["info", "warning", "danger", "success"] as const) {
      const { container, unmount } = render(<Notice tone={tone} title="Heads up">Body {tone}</Notice>);
      expect(screen.getByText("Heads up")).toBeVisible();
      expect(screen.getByText(`Body ${tone}`)).toBeVisible();
      expect(container.querySelector("svg")).toHaveAttribute("aria-hidden", "true");
      expect(container.firstElementChild).toHaveClass(`bg-${tone}-subtle`);
      unmount();
    }
  });

  it("is a status region only when live", () => {
    const { rerender } = render(<Notice tone="info">Quiet</Notice>);
    expect(screen.queryByRole("status")).toBeNull();
    rerender(<Notice tone="info" live>Quiet</Notice>);
    expect(screen.getByRole("status")).toHaveTextContent("Quiet");
  });

  it("puts its actions in a row under the words, and none when there are none", () => {
    const { rerender } = render(<Notice tone="danger" actions={<button type="button">Re-check</button>}>Body</Notice>);
    expect(screen.getByRole("button", { name: "Re-check" })).toBeVisible();
    rerender(<Notice tone="danger" actions={false}>Body</Notice>);
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("renders the full variant's density unchanged", () => {
    const { container } = render(<Notice tone="info">Body</Notice>);
    expect(container.firstElementChild).toHaveClass("gap-2.5", "rounded-lg", "p-3", "text-sm", "border-info/25");
    expect(container.querySelector("svg")).toHaveClass("size-4", "mt-0.5");
  });

  it("renders the compact density: padding, gap, 13px text, glyph and radius", () => {
    for (const tone of ["info", "success", "warning", "danger"] as const) {
      const { container, unmount } = render(<Notice tone={tone} compact>Body</Notice>);
      expect(container.firstElementChild).toHaveClass(
        "gap-2", "rounded-md", "px-2.5", "py-1.5", "text-body", "border", `border-${tone}/25`, `bg-${tone}-subtle`,
      );
      expect(container.firstElementChild).not.toHaveClass("rounded-lg", "p-3", "text-sm", "gap-2.5");
      expect(container.querySelector("svg")).toHaveClass("size-3.5", "mt-0.5", `text-${tone}`);
      expect(container.querySelector("svg")).toHaveAttribute("aria-hidden", "true");
      unmount();
    }
  });

  it("centres the compact glyph on the single line beside a button action", () => {
    const { container } = render(
      <Notice tone="danger" compact actions={<button type="button">Reload</button>}>Body</Notice>,
    );
    expect(container.querySelector("svg")).toHaveClass("mt-1.75");
    expect(container.querySelector("svg")).not.toHaveClass("mt-0.5");
  });

  it("keeps secondary lines in the foreground colour in both variants", () => {
    for (const compact of [false, true]) {
      const { container, unmount } = render(
        <Notice tone="warning" compact={compact}>
          <p>Lead</p>
          <p>Second line</p>
        </Notice>,
      );
      const body = screen.getByText("Second line").parentElement;
      expect(body).toHaveClass("text-foreground");
      expect(container.innerHTML).not.toContain("text-muted-foreground");
      unmount();
    }
  });

  it("takes an explicit role, which wins over live", () => {
    const { rerender } = render(<Notice tone="danger" role="alert">Refused</Notice>);
    expect(screen.getByRole("alert")).toHaveTextContent("Refused");
    rerender(<Notice tone="danger" role="alert" live>Refused</Notice>);
    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByRole("status")).toBeNull();
    rerender(<Notice tone="info" role="note">Aside</Notice>);
    expect(screen.getByRole("note")).toHaveTextContent("Aside");
    rerender(<Notice tone="info" role="status">Later</Notice>);
    expect(screen.getByRole("status")).toHaveTextContent("Later");
  });

  it("passes an id and a test id through to the box", () => {
    const { container } = render(<Notice tone="info" compact id="n1" data-testid="n-1">Body</Notice>);
    expect(container.firstElementChild).toHaveAttribute("id", "n1");
    expect(container.firstElementChild).toHaveAttribute("data-testid", "n-1");
  });

  it("rejects a title on a compact notice at the type level", () => {
    // Compile-time only: tsc fails this file if the directive below stops being needed.
    const rejected = () => (
      // @ts-expect-error compact has no title; a titled notice is the full variant
      <Notice tone="info" compact title="Heads up">Body</Notice>
    );
    expect(rejected).toBeTypeOf("function");
  });
});

// The guard for #3071: an alert box is a Notice. A hand-built one is a JSX tag (or class string) that draws
// the box itself: a tone-tinted background with a radius, a border, a left accent or an announcing role
// (role alert, status, note or a role expression), or an announcing element with a tone border and no tint.
// Chips (rounded-full or inline-flex pills) and fixed-size icon tiles are not boxes for words.
const TONE = "(?:info|warning|danger|success)";
const TINT = new RegExp(`(?<![:\\w-])bg-${TONE}(?:-subtle|/\\d+)`);
const TONE_BORDER = new RegExp(`(?<![:\\w-])border(?:-[a-z]+)?-${TONE}\\b`);
const BOX_RADIUS = /(?<![:\w-])rounded(?:-[a-z]+)?-(?:sm|md|lg|xl|2xl|3xl|\[)/;
const BORDER = /(?<![:\w-])border(?:-[a-z]+)?(?=[\s"'`/]|$)|(?<![:\w-])border-(?:[a-z]+-)?\d/;
const LEFT_ACCENT = /(?<![:\w-])border-l-\d/;
const NOT_A_BOX = /\binline-flex\b|\bsize-\d|\brounded-full\b/;
const ANNOUNCES = /\brole\s*=\s*(?:(["'])(?:alert|status|note)\1|\{)/;

/** The 1-based line of every hand-built alert box in a .tsx source. */
export function handBuiltBoxLines(src: string): number[] {
  const lines = new Set<number>();
  const lineOf = (i: number) => src.slice(0, i).split("\n").length;
  const taken: Array<[number, number]> = [];
  const isBox = (classes: string, announces: boolean) => {
    if (NOT_A_BOX.test(classes)) return false;
    if (TINT.test(classes)) return BOX_RADIUS.test(classes) || BORDER.test(classes) || LEFT_ACCENT.test(classes) || announces;
    return announces && TONE_BORDER.test(classes);
  };
  const tags = /<([a-z][a-zA-Z0-9]*)\b((?:[^<>{}]|\{(?:[^{}]|\{(?:[^{}]|\{[^{}]*\})*\})*\})*)>/g;
  for (const m of src.matchAll(tags)) {
    if (isBox(m[2], ANNOUNCES.test(m[2]))) {
      lines.add(lineOf(m.index));
      taken.push([m.index, m.index + m[0].length]);
    }
  }
  for (const m of src.matchAll(/(["'`])((?:\\.|(?!\1)[^\\\n])*)\1/g)) {
    if (taken.some(([a, b]) => m.index >= a && m.index < b)) continue;
    // A class string on its own (a tone table, a constant): a tint beside a tone border, or the tag-level shapes.
    if (isBox(m[2], false) || (TINT.test(m[2]) && TONE_BORDER.test(m[2]) && !NOT_A_BOX.test(m[2]))) lines.add(lineOf(m.index));
  }
  return [...lines].sort((a, b) => a - b);
}

// Boxes that must stay hand-built, by file under ui/src/app, with how many and why. A new box in a file
// listed here raises its count and fails; so does a file that gets fixed and stays listed.
const STRIP = "a full-bleed bar (a border-b or border-t strip across the viewport or panel); Notice has no bar form";
const APPROVAL_CARD = "an approval card: the decision itself with its own actions, not a message about one";
const KEPT_CUSTOM: Record<string, { count: number; why: string }> = {
  "components/attach-terminal-copy-offer.tsx": { count: 1, why: "an inline code chip (the copied command), a label not a message" },
  "components/attach-terminal.tsx": { count: 1, why: "a full-bleed bar (a border-b or border-t strip across the viewport or panel); Notice has no bar form: the terminal footer" },
  "components/screens/app-shell.tsx": { count: 4, why: STRIP },
  "components/screens/approvals-cards.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/composer/composer-draft-panel.tsx": { count: 1, why: "a proposed-part card with a chip header, not an alert" },
  "components/screens/composer/editor/part-card.tsx": { count: 1, why: "a part card tinted while it is proposed, not an alert" },
  "components/screens/elevation/elevation-decider-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/elevation/image-decider-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/new-run-flow/launch/launched-screen.tsx": { count: 1, why: "a control (button or tab) that wears a tone, not a message" },
  "components/screens/new-run-flow/launch/name-run-dialog.tsx": { count: 1, why: "the check summary box: a success tint beside a neutral layout with a chip, not a message" },
  "components/screens/new-run-flow/review/review-screen.tsx": { count: 3, why: "a tone class table for chips, marks or pills, which are labels, not boxes for words" },
  "components/screens/new-run-flow/steps/files/files-step.tsx": { count: 1, why: "a selectable option card tinted when chosen" },
  "components/screens/new-run-flow/steps/tools/setup-needed.tsx": { count: 1, why: "a per-item setup row with its own button, tinted until it is done" },
  "components/screens/permissions.tsx": { count: 1, why: "a capability row tinted while nothing is allowed, with its own controls" },
  "components/screens/profile-review.tsx": { count: 1, why: "the Anomalies panel: a count chip in its header and a list under it" },
  "components/screens/providers/entra-editor.tsx": { count: 1, why: "a permission row highlighted when it is over the ceiling" },
  "components/screens/run-detail/agent-config-section.tsx": { count: 3, why: "a tone class table for chips, marks or pills, which are labels, not boxes for words" },
  "components/screens/run-detail/desktop-replay-panels.tsx": { count: 1, why: "a control (button or tab) that wears a tone, not a message" },
  "components/screens/run-detail/desktop-replay.tsx": { count: 2, why: "the centred pause card over the replay, with Skip and Show buttons" },
  "components/screens/settings/model-chips.tsx": { count: 1, why: "a tone class table for chips, marks or pills, which are labels, not boxes for words" },
  "components/screens/setup/access-panel.tsx": { count: 1, why: "an address card tinted when it needs care, with chips and actions" },
  "components/screens/setup/environment-step.tsx": { count: 1, why: "the no-runner card: ui/e2e/console-ux-tier-b-admin.spec.ts (#2875) pins its 20px icon by the no-runner-icon test id, which Notice's glyph cannot carry" },
  "components/wardyn/ado-capability-card.tsx": { count: 2, why: APPROVAL_CARD },
  "components/wardyn/ado-signin-banner.tsx": { count: 2, why: STRIP },
  "components/wardyn/azure-signin-banner.tsx": { count: 2, why: STRIP },
  "components/wardyn/collapsible-card.tsx": { count: 3, why: "a tone table for the collapsible card's header and status chip, a card not a message" },
  "components/wardyn/confinement-posture.tsx": { count: 1, why: STRIP },
  "components/wardyn/decision-bar.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/error-boundary.tsx": { count: 1, why: "the crash fallback: it uses no shared component, so a crash in one cannot break the page that reports it" },
  "components/wardyn/everyone-admin-banner.tsx": { count: 1, why: STRIP },
  "components/wardyn/file-download-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/governed-admin-banner.tsx": { count: 1, why: STRIP },
  "components/wardyn/host-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/kube-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/live-approvals.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/mcp-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/model-access-banner.tsx": { count: 2, why: STRIP },
  "components/wardyn/oidc-signin-result.tsx": { count: 1, why: STRIP },
  "components/wardyn/policy-document/document-editor.tsx": { count: 1, why: "a document line highlighted where the editor found an error, not a box" },
  "components/wardyn/primitives.tsx": { count: 4, why: "a tone class table for chips, marks or pills, which are labels, not boxes for words" },
  "components/wardyn/push-content-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/reauth-layer.tsx": { count: 2, why: STRIP },
  "components/wardyn/refusal.tsx": { count: 1, why: "the refusal card: a title row with a chip, the cause and its fix buttons" },
  "components/wardyn/segmented.tsx": { count: 2, why: "a control (button or tab) that wears a tone, not a message" },
  "components/wardyn/states.tsx": { count: 1, why: STRIP },
  "components/wardyn/substrate-health-banner.tsx": { count: 1, why: STRIP },
  "components/wardyn/takeover-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/user-preview.tsx": { count: 1, why: STRIP },
  "components/wardyn/view-switch.tsx": { count: 1, why: STRIP },
};

function sources(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((e) => {
    const p = path.join(dir, e.name);
    if (e.isDirectory()) return sources(p);
    return e.name.endsWith(".tsx") && !e.name.endsWith(".test.tsx") && e.name !== "notice.tsx" ? [p] : [];
  });
}

describe("hand-built alert boxes (#3071)", () => {
  it("flags a tinted box with a border, a radius, a left accent or an announcing role", () => {
    expect(handBuiltBoxLines('<div className="rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('\n<p role="alert" className="bg-danger-subtle text-danger">x</p>')).toEqual([2]);
    expect(handBuiltBoxLines('const BOX = "rounded-md border border-info/25 bg-info-subtle px-3";')).toEqual([1]);
    expect(handBuiltBoxLines('<div role="status" className={cn("a", ok && "bg-success-subtle")}>x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('<div role={tone === "danger" ? "alert" : "status"} className="bg-danger-subtle">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('<div className="flex border-b border-border bg-warning-subtle px-4 py-2">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('<div className="rounded-r-lg border-l-2 border-warning/50 bg-warning-subtle px-2">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('const T = { danger: "border-danger/30 bg-danger-subtle text-danger" };')).toEqual([1]);
  });

  it("flags a box with a radius and a tint but no border, and an announcing one with a tone border but no tint", () => {
    expect(handBuiltBoxLines('<div className="flex flex-col gap-1 rounded-lg bg-danger-subtle p-3 text-danger">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('<p role="alert" className="border border-danger/30 px-3">x</p>')).toEqual([1]);
    expect(handBuiltBoxLines("<p role='alert' className=\"border border-danger/30 px-3\">x</p>")).toEqual([1]);
    expect(handBuiltBoxLines('<p role = "alert" className="border border-danger/30 px-3">x</p>')).toEqual([1]);
  });

  it("flags the two boxes the first version of this guard scored 0 on, as they were at the lane's base", () => {
    // ui/.../providers/images-tab.tsx and wardyn/policy-ado-capabilities.tsx at 648cdd257a.
    expect(handBuiltBoxLines('<div className="flex flex-col gap-1 rounded-lg bg-danger-subtle p-3 text-body text-danger">\n<b>t</b></div>')).toEqual([1]);
    expect(
      handBuiltBoxLines('<p className="mt-2.5 flex flex-wrap items-baseline gap-2 rounded-lg bg-danger-subtle px-3 py-2 text-xs text-danger">\n<Badge /></p>'),
    ).toEqual([1]);
  });

  it("leaves a Notice, a chip, a pill, a tile and a plain status line alone", () => {
    expect(handBuiltBoxLines('<Notice tone="warning" compact role="status">x</Notice>')).toEqual([]);
    expect(handBuiltBoxLines('<span className="rounded-full border border-warning/25 bg-warning-subtle px-2">x</span>')).toEqual([]);
    expect(handBuiltBoxLines('<span className="inline-flex rounded-md border border-warning/30 bg-warning-subtle px-1">x</span>')).toEqual([]);
    expect(handBuiltBoxLines('<div className="flex size-12 rounded-xl border border-danger/30 bg-danger-subtle">x</div>')).toEqual([]);
    expect(handBuiltBoxLines('<p role="status" className="text-xs text-muted-foreground">x</p>')).toEqual([]);
    expect(handBuiltBoxLines('<Button className="hover:bg-danger/10 rounded-md border border-border">x</Button>')).toEqual([]);
  });

  it("finds none outside the kept-custom list", () => {
    const root = path.resolve(__dirname, "../..");
    const found: Record<string, number> = {};
    for (const file of sources(root)) {
      const n = handBuiltBoxLines(readFileSync(file, "utf8")).length;
      if (n) found[path.relative(root, file).split(path.sep).join("/")] = n;
    }
    const counts = Object.fromEntries(Object.entries(KEPT_CUSTOM).map(([f, v]) => [f, v.count]));
    expect(found).toEqual(counts);
  });

  it("gives every kept-custom box a reason", () => {
    for (const [file, { why }] of Object.entries(KEPT_CUSTOM)) expect(why.trim().length, file).toBeGreaterThan(10);
  });
});
