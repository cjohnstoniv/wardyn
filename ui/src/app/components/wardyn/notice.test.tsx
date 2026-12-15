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
// the box itself: a rounded box with a border and a tone-tinted background, or a tinted element that
// announces itself with role alert, status or note. Chips (rounded-full), marks and full-bleed strips
// (border-b, no rounded) are not boxes.
const TONE = "(?:info|warning|danger|success)";
const TINT = new RegExp(`(?<![:\\w-])bg-${TONE}(?:-subtle|/\\d+)`);
const BOX_RADIUS = /\brounded-(?:md|lg|xl|2xl|\[)/;
const BORDER = /\bborder\b/;
// Chips and tiles are not boxes for words: an inline-flex pill, or a fixed-size icon tile.
const NOT_A_BOX = /\binline-flex\b|\bsize-\d/;
const ANNOUNCES = /\brole=(?:"|\{["'])(?:alert|status|note)\b/;

/** The 1-based line of every hand-built alert box in a .tsx source. */
export function handBuiltBoxLines(src: string): number[] {
  const lines = new Set<number>();
  const lineOf = (i: number) => src.slice(0, i).split("\n").length;
  const taken: Array<[number, number]> = [];
  const tags = /<([a-z][a-zA-Z0-9]*)\b((?:[^<>{}]|\{(?:[^{}]|\{(?:[^{}]|\{[^{}]*\})*\})*\})*)>/g;
  for (const m of src.matchAll(tags)) {
    const attrs = m[2];
    if (!TINT.test(attrs) || NOT_A_BOX.test(attrs)) continue;
    if ((BOX_RADIUS.test(attrs) && BORDER.test(attrs)) || ANNOUNCES.test(attrs)) {
      lines.add(lineOf(m.index));
      taken.push([m.index, m.index + m[0].length]);
    }
  }
  for (const m of src.matchAll(/(["'`])((?:\\.|(?!\1)[^\\\n])*)\1/g)) {
    if (taken.some(([a, b]) => m.index >= a && m.index < b)) continue;
    if (TINT.test(m[2]) && BOX_RADIUS.test(m[2]) && BORDER.test(m[2]) && !NOT_A_BOX.test(m[2])) lines.add(lineOf(m.index));
  }
  return [...lines].sort((a, b) => a - b);
}

// Boxes that must stay hand-built, by file under ui/src/app, with how many and why. A new box in a file
// listed here raises its count and fails; so does a file that gets fixed and stays listed.
const STRIP = "a full-bleed shell strip (a border-b bar across the viewport that announces itself); Notice has no bar form";
const APPROVAL_CARD = "an approval card: the decision itself with its own actions, not a message about one";
const KEPT_CUSTOM: Record<string, { count: number; why: string }> = {
  "components/screens/app-shell.tsx": { count: 3, why: STRIP },
  "components/screens/approvals-cards.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/composer/composer-draft-panel.tsx": { count: 1, why: "a proposed-part card with a chip header, not an alert" },
  "components/screens/composer/editor/part-card.tsx": { count: 1, why: "a part card tinted while it is proposed, not an alert" },
  "components/screens/elevation/elevation-decider-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/elevation/image-decider-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/screens/new-run-flow/launch/name-run-dialog.tsx": { count: 1, why: "the check summary box: a success tint beside a neutral layout with a chip, not a message" },
  "components/screens/new-run-flow/steps/files/files-step.tsx": { count: 1, why: "a selectable option card tinted when chosen" },
  "components/screens/new-run-flow/steps/tools/setup-needed.tsx": { count: 1, why: "a per-item setup row with its own button, tinted until it is done" },
  "components/screens/profile-review.tsx": { count: 1, why: "the Anomalies panel: a count chip in its header and a list under it" },
  "components/screens/providers/entra-editor.tsx": { count: 1, why: "a permission row highlighted when it is over the ceiling" },
  "components/screens/run-detail/desktop-replay.tsx": { count: 1, why: "the centred pause card over the replay, with Skip and Show buttons" },
  "components/screens/setup/access-panel.tsx": { count: 1, why: "an address card tinted when it needs care, with chips and actions" },
  "components/screens/setup/environment-step.tsx": { count: 1, why: "the no-runner danger card (T-9), which tests find by its no-runner-icon test id" },
  "components/wardyn/ado-capability-card.tsx": { count: 2, why: APPROVAL_CARD },
  "components/wardyn/decision-bar.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/error-boundary.tsx": { count: 1, why: "the crash fallback: it uses no shared component, so a crash in one cannot break the page that reports it" },
  "components/wardyn/file-download-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/host-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/kube-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/live-approvals.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/mcp-call-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/push-content-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/reauth-layer.tsx": { count: 2, why: STRIP },
  "components/wardyn/refusal.tsx": { count: 1, why: "the refusal card: a title row with a chip, the cause and its fix buttons" },
  "components/wardyn/states.tsx": { count: 1, why: STRIP },
  "components/wardyn/takeover-card.tsx": { count: 1, why: APPROVAL_CARD },
  "components/wardyn/tier-picker.tsx": { count: 1, why: "the no-runner danger card (T-9), which tests find by its own icon" },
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
  it("flags a rounded tinted bordered box, and a tinted role=alert or status one", () => {
    expect(handBuiltBoxLines('<div className="rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2">x</div>')).toEqual([1]);
    expect(handBuiltBoxLines('\n<p role="alert" className="bg-danger-subtle text-danger">x</p>')).toEqual([2]);
    expect(handBuiltBoxLines('const BOX = "rounded-md border border-info/25 bg-info-subtle px-3";')).toEqual([1]);
    expect(handBuiltBoxLines('<div role="status" className={cn("a", ok && "bg-success-subtle")}>x</div>')).toEqual([1]);
  });

  it("leaves a Notice, a chip, a plain status line and a full-bleed strip alone", () => {
    expect(handBuiltBoxLines('<Notice tone="warning" compact role="status">x</Notice>')).toEqual([]);
    expect(handBuiltBoxLines('<span className="rounded-full border border-warning/25 bg-warning-subtle px-2">x</span>')).toEqual([]);
    expect(handBuiltBoxLines('<p role="status" className="text-xs text-muted-foreground">x</p>')).toEqual([]);
    expect(handBuiltBoxLines('<div className="flex border-b border-border bg-warning-subtle px-4 py-2 text-sm">x</div>')).toEqual([]);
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
