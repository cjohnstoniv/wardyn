/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The reason box stops at the server's 512-character bound (FUG-L725, FUG-L699).
import { describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { unsavedSnapshot } from "../../lib/unsaved-registry";

import { ReasonDialog } from "./reason-dialog";
import { OperatorProvider } from "./operator-context";
import { toDatetimeLocalValue } from "../../lib/datetime-local";
import { UNTIL_MISSING, UNTIL_PRESETS } from "./copy";
import { aheadByHours } from "../../lib/test-clock";
import { UNTIL_PAST } from "./copy/approvals";

describe("ReasonDialog", () => {
  it("bounds the reason at 512 characters, the length the server accepts", () => {
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "a1", action: "deny", kind: "egress_domain" }} onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText(/^Reason/)).toHaveAttribute("maxlength", "512");
  });

  it("says a deny needs a reason, and an approve does not", () => {
    const { unmount } = render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "a1", action: "deny", kind: "egress_domain" }} onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText(/^Reason \(required\)/)).toBeRequired();
    unmount();
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "a1", action: "approve", kind: "egress_domain" }} hasWorkspace onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );
    expect(screen.getByLabelText(/^Reason \(optional\)/)).not.toBeRequired();
  });

  it("says why Approve is off while Until is chosen with no time, and stops once a time is picked", async () => {
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "a1", action: "approve", kind: "egress_domain" }} hasWorkspace onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );
    expect(screen.queryByText(UNTIL_MISSING)).toBeNull();
    await userEvent.click(screen.getByRole("radio", { name: /^Until/ }));
    expect(screen.getByText(UNTIL_MISSING)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { pressed: false, name: UNTIL_PRESETS[0].label }));
    expect(screen.queryByText(UNTIL_MISSING)).toBeNull();
  });

  it("is an unsaved editor while a reason is typed, and not once it is cleared or the dialog closes (DR-0021)", async () => {
    const prompt = { id: "a1", action: "deny", kind: "egress_domain" } as const;
    const tree = (p: typeof prompt | null) => (
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={p} onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>
    );
    const { rerender } = render(tree(prompt));
    expect(unsavedSnapshot()).toBeNull();
    await userEvent.type(screen.getByLabelText(/^Reason/), "wrong host");
    expect(unsavedSnapshot()).toBe("wrong host");
    await userEvent.clear(screen.getByLabelText(/^Reason/));
    expect(unsavedSnapshot()).toBeNull();
    await userEvent.type(screen.getByLabelText(/^Reason/), "again");
    rerender(tree(null));
    expect(unsavedSnapshot()).toBeNull();
  });

  const egress = { id: "a1", action: "approve", kind: "egress_domain" } as const;
  const open = (securityOperator: boolean) =>
    render(
      <OperatorProvider operator securityOperator={securityOperator}>
        <ReasonDialog prompt={egress} hasWorkspace onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );

  // The scope radios were four Tab stops with dead arrow keys.
  it("makes the decision scope one Tab stop that the arrow keys move, skipping a disabled Always", async () => {
    open(false);
    const radio = (name: RegExp) => screen.getByRole("radio", { name });
    // Held, because Radix moves focus on a timer and only checks while the arrow is still down.
    const press = async (key: string, to: RegExp) => {
      await userEvent.keyboard(`{${key}>}`);
      await waitFor(() => expect(radio(to)).toHaveFocus());
      await userEvent.keyboard(`{/${key}}`);
    };
    act(() => radio(/^This run/).focus());
    expect(radio(/^This run/)).toHaveAttribute("tabindex", "0");
    expect(radio(/^Once/)).toHaveAttribute("tabindex", "-1");
    await press("ArrowRight", /^Until/);
    expect(radio(/^Until/)).toHaveAttribute("aria-checked", "true");
    // Always is disabled for a non-security operator: the next arrow wraps past it to Once.
    await press("ArrowRight", /^Once/);
    await press("ArrowLeft", /^Until/);
  });

  // Without any explicit focus: Tab onto the group lands on the checked scope, and the next Tab leaves it.
  it("Tab lands on the checked decision scope", async () => {
    open(false);
    const checked = screen.getByRole("radio", { checked: true });
    for (let i = 0; i < 8 && document.activeElement !== checked; i++) await userEvent.tab();
    expect(checked).toHaveFocus();
    expect(checked).toHaveAttribute("tabindex", "0");
    expect(screen.getByRole("radio", { name: /^Once/ })).toHaveAttribute("tabindex", "-1");
    await userEvent.tab();
    expect(within(screen.getByRole("radiogroup", { name: "Decision scope" })).queryAllByRole("radio").includes(document.activeElement as HTMLElement)).toBe(false);
  });

  it("does not let the Until time field's own arrow keys move the scope", async () => {
    open(true);
    await userEvent.click(screen.getByRole("radio", { name: /^Until/ }));
    const field = screen.getByLabelText("Pick a time");
    field.focus();
    await userEvent.keyboard("{ArrowRight}");
    expect(screen.getByRole("radio", { name: /^Until/ })).toHaveAttribute("aria-checked", "true");
  });

  // A preset showed no selected state, and the time field kept a stale typed value after one.
  it("marks the chosen Until preset and shows its time in the one date field", async () => {
    open(true);
    await userEvent.click(screen.getByRole("radio", { name: /^Until/ }));
    const field = screen.getByLabelText("Pick a time") as HTMLInputElement;
    expect(field.value).toBe("");
    const hour = screen.getByRole("button", { name: "1 hour" });
    expect(hour).toHaveAttribute("aria-pressed", "false");
    await userEvent.click(hour);
    expect(hour).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("button", { name: "15 minutes" })).toHaveAttribute("aria-pressed", "false");
    const shown = new Date(field.value).getTime();
    expect(Math.abs(shown - (Date.now() + 3_600_000))).toBeLessThan(2 * 60_000);

    await userEvent.click(screen.getByRole("button", { name: "24 hours" }));
    expect(hour).toHaveAttribute("aria-pressed", "false");
    expect(Math.abs(new Date(field.value).getTime() - (Date.now() + 86_400_000))).toBeLessThan(2 * 60_000);

    const picked = toDatetimeLocalValue(new Date(aheadByHours(9600)));
    fireEvent.change(field, { target: { value: picked } });
    expect(field.value).toBe(picked);
    expect(screen.getByRole("button", { name: "24 hours" })).toHaveAttribute("aria-pressed", "false");
  });

  it("holds Approve back for a time that has already passed", async () => {
    open(true);
    await userEvent.click(screen.getByRole("radio", { name: /^Until/ }));
    const field = screen.getByLabelText("Pick a time") as HTMLInputElement;
    expect(field.min).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/);
    fireEvent.change(field, { target: { value: toDatetimeLocalValue(new Date(aheadByHours(-9600))) } });
    expect(screen.getByRole("alert")).toHaveTextContent(UNTIL_PAST);
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    fireEvent.change(field, { target: { value: toDatetimeLocalValue(new Date(aheadByHours(9600))) } });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByRole("button", { name: "Approve" })).not.toBeDisabled();
  });
});

describe("ReasonDialog, a hold from an MCP server's sandbox", () => {
  it("offers Once, This run and Until... and no Always", () => {
    render(
      <OperatorProvider operator securityOperator>
        <ReasonDialog prompt={{ id: "a1", action: "approve", kind: "egress_domain", hideAlways: true }} hasWorkspace onClose={vi.fn()} onSubmit={vi.fn()} />
      </OperatorProvider>,
    );
    const names = screen.getAllByRole("radio").map((r) => r.closest("label")?.textContent ?? "");
    expect(names).toHaveLength(3);
    expect(names.some((n) => n.startsWith("Always"))).toBe(false);
  });
});
