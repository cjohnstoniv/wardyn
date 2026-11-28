/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A caller that rebuilds the prompt object for the same request (a poll, a refresh) must not reset what the operator
// chose; a different request resets everything; tighter limits on the same request narrow the scope and never widen it.
import { describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ReasonDialog } from "./reason-dialog";
import { OperatorProvider } from "./operator-context";
import { setField } from "../../../test/set-field";
import type { ApprovalScope } from "../../lib/types";

type P = { id: string; action: "approve" | "deny"; kind: "egress_domain" | "credential"; maxScope?: ApprovalScope; hideAlways?: boolean };
const base: P = { id: "ap_1", action: "approve", kind: "egress_domain" };

function mount(prompt: P, onSubmit: () => Promise<boolean> = vi.fn().mockResolvedValue(true)) {
  const ui = (p: P) => (
    <OperatorProvider operator={false} securityOperator>
      <ReasonDialog prompt={p} hasWorkspace onClose={() => {}} onSubmit={onSubmit} />
    </OperatorProvider>
  );
  const r = render(ui(prompt));
  return { rerender: (p: P) => r.rerender(ui(p)) };
}
const radio = (name: RegExp) => screen.getByRole("radio", { name });
const checked = () => screen.getAllByRole("radio").filter((r) => r.getAttribute("aria-checked") === "true").map((r) => r.textContent ?? "");
const reasonBox = () => screen.getByLabelText(/^Reason/) as HTMLTextAreaElement;

describe("ReasonDialog keeps the operator's choices across a refresh", () => {
  it("keeps scope, reason and until for a new object with the same id and action", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base);
    await user.click(radio(/^Until/));
    await user.click(screen.getByRole("button", { name: "1 hour" }));
    setField(reasonBox(), "checked it");
    const until = (screen.getByLabelText("Pick a time") as HTMLInputElement).value;
    expect(until).not.toBe("");
    rerender({ ...base });
    expect(radio(/^Until/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("checked it");
    expect((screen.getByLabelText("Pick a time") as HTMLInputElement).value).toBe(until);
  });

  it("resets everything for a different id", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base);
    await user.click(radio(/^Once/));
    setField(reasonBox(), "checked it");
    rerender({ ...base, id: "ap_2" });
    expect(radio(/^This run/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("");
  });

  it("clamps to the widest allowed scope at or below it when maxScope tightens, and keeps the reason", () => {
    const { rerender } = mount(base);
    setField(reasonBox(), "checked it");
    rerender({ ...base, maxScope: "until" });
    expect(radio(/^Until/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("checked it");
    rerender({ ...base, maxScope: "once" });
    expect(checked()).toHaveLength(1);
    expect(radio(/^Once/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("checked it");
  });

  it("clamps Always to This run when Always is no longer offered", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base);
    await user.click(radio(/^Always/));
    setField(reasonBox(), "checked it");
    expect(radio(/^Always/)).toHaveAttribute("aria-checked", "true");
    rerender({ ...base, hideAlways: true });
    expect(reasonBox().value).toBe("checked it");
    expect(screen.queryByRole("radio", { name: /^Always/ })).toBeNull();
    expect(radio(/^This run/)).toHaveAttribute("aria-checked", "true");
  });

  it("keeps a decision in flight busy across a refresh of the same request", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base, () => new Promise<boolean>(() => {}));
    await user.click(screen.getByRole("button", { name: "Approve" }));
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
    rerender({ ...base });
    expect(screen.getByRole("button", { name: "Approve" })).toBeDisabled();
  });

  it("sends the narrowed scope, not the stale one, once the cap tightens", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const onSubmit = vi.fn().mockResolvedValue(true);
    const { rerender } = mount(base, onSubmit);
    rerender({ ...base, maxScope: "once" });
    await user.click(screen.getByRole("button", { name: "Approve" }));
    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(onSubmit).toHaveBeenCalledWith("", "once", undefined);
  });

  it("keeps Once and the reason when the cap on the same request is loosened or dropped", () => {
    const { rerender } = mount({ ...base, maxScope: "once" });
    expect(radio(/^Once/)).toHaveAttribute("aria-checked", "true");
    setField(reasonBox(), "checked it");
    rerender({ ...base, maxScope: "until" });
    expect(radio(/^Once/)).toHaveAttribute("aria-checked", "true");
    rerender({ ...base });
    expect(radio(/^Once/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("checked it");
  });

  it("opens a different request on its own opening scope when the limits change in the same rerender", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base);
    await user.click(radio(/^Always/));
    rerender({ ...base, id: "ap_2", maxScope: "once" });
    expect(radio(/^Once/)).toHaveAttribute("aria-checked", "true");
    rerender({ ...base, id: "ap_3", hideAlways: true });
    expect(radio(/^This run/)).toHaveAttribute("aria-checked", "true");
  });

  it("applies no cap to a kind that has no scope menu: a credential still sends This run", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const onSubmit = vi.fn().mockResolvedValue(true);
    mount({ ...base, kind: "credential", maxScope: "once" }, onSubmit);
    expect(screen.queryByRole("radiogroup")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Approve" }));
    expect(onSubmit).toHaveBeenCalledWith("", "run", undefined);
  });

  it("resets everything when the same id changes action", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { rerender } = mount(base);
    await user.click(radio(/^Once/));
    setField(reasonBox(), "checked it");
    rerender({ ...base, action: "deny" });
    expect(radio(/^Deny for this run/)).toHaveAttribute("aria-checked", "true");
    expect(reasonBox().value).toBe("");
  });
});
