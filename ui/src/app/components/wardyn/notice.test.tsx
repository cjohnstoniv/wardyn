/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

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
