/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Audit rows that carry a second line (a gateway call id or a detail): the sentence's floor, the call id with its
// copy button, and the gateway token mint row. Its own file: audit.test.tsx is at the file-size limit.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { AuditEvent } from "../../lib/types";
import { aheadByHours } from "../../lib/test-clock";

const listAuditMock = vi.fn();
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
  // The real reading of a row's call id, not a stub.
  gatewayCallId: (await importOriginal<typeof import("../../lib/api/audit")>()).gatewayCallId,
}));
vi.mock("../../lib/api/runs", () => ({
  runs: { getRun: vi.fn().mockResolvedValue(undefined), listRuns: vi.fn().mockResolvedValue([]) },
}));
vi.mock("../../lib/api/health", () => ({
  health: { health: () => Promise.resolve({}), whoami: () => Promise.resolve(null) },
}));

import { AuditScreen } from "./audit";

function ev(partial: Partial<AuditEvent> & { id: string }): AuditEvent {
  return { time: aheadByHours(-1), actor_type: "agent", actor: "spiffe://wardyn/agent", action: "tool.call", outcome: "success", ...partial } as AuditEvent;
}

function renderScreen() {
  return render(
    <MemoryRouter>
      <AuditScreen />
    </MemoryRouter>,
  );
}

describe("AuditScreen rows with a second line", () => {
  beforeEach(() => listAuditMock.mockReset());

  it("keeps the sentence-and-detail column's floor (#1878), as the plain row does", async () => {
    const id = "3f2a1c70-8e4b-4d19-a6f2-5b0c7de19a44";
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "egress.allow", target: "gateway.example.com", data: { gateway_call_id: id } }),
    ]);
    renderScreen();
    const column = (await screen.findByText("Allowed egress to gateway.example.com")).parentElement!;
    expect(column).toHaveClass("min-w-0", "flex-1", "sm:min-w-[10rem]");
  });

  // The call id a row went to a gateway under. Untrusted text: shown only as a UUID, only as text, and copied whole.
  it("shows the gateway call id on an egress row with a copy button, and a row without it looks as it did", async () => {
    const id = "3f2a1c70-8e4b-4d19-a6f2-5b0c7de19a44";
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "egress.allow", target: "gateway.example.com", data: { gateway_call_id: id } }),
      ev({ id: "e2", action: "egress.deny", target: "gateway.example.com", outcome: "denied", data: { gateway_call_id: id.replace("3f2a", "b81e") } }),
      ev({ id: "e3", action: "egress.allow", target: "registry.example.com", data: {} }),
      ev({ id: "e4", action: "egress.allow", target: "no-data.example.com" }),
      // Not a UUID, or on a row that is not an egress decision: no line, and the text is never parsed as markup.
      ev({ id: "e5", action: "egress.allow", target: "evil.example.com", data: { gateway_call_id: "<img src=x onerror=alert(1)>" } }),
      ev({ id: "e6", action: "run.create", data: { gateway_call_id: id } }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    // After setup(), which installs a clipboard of its own.
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const { container } = renderScreen();
    expect(await screen.findByText(`Call id ${id}`)).toBeInTheDocument();
    expect(screen.getByText(`Call id ${id.replace("3f2a", "b81e")}`)).toBeInTheDocument();
    expect(screen.getAllByTestId("audit-call-id")).toHaveLength(2);
    expect(screen.getByText("Allowed egress to registry.example.com").parentElement?.children).toHaveLength(1);
    expect(screen.getByText("Allowed egress to no-data.example.com").parentElement?.children).toHaveLength(1);
    expect(screen.getByText("Allowed egress to evil.example.com").parentElement?.children).toHaveLength(1);
    expect(container.querySelector("img")).toBeNull();
    expect(screen.queryByText(/onerror/)).not.toBeInTheDocument();
    expect(screen.getByText("Created the run").parentElement?.children).toHaveLength(1);
    // Copy takes the whole id, never the "Call id" label.
    const [copy] = screen.getAllByRole("button", { name: "Copy call id" });
    expect(screen.getAllByRole("button", { name: "Copy call id" })).toHaveLength(2);
    await user.click(copy);
    expect(writeText).toHaveBeenCalledWith(id);
  });

  it("words a gateway token mint row, and files it under Credentials", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", actor_type: "agent", action: "gateway_identity.mint", target: "corp-gateway", data: { provider: "corp-gateway" } }),
      ev({ id: "e2", action: "gateway_identity.mint", target: "old-gateway", outcome: "denied", data: { reason: "identity_deactivated" } }),
      ev({ id: "e3", action: "run.create" }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    expect(await screen.findByText("Signed a gateway token for corp-gateway")).toBeInTheDocument();
    expect(screen.getByText("Refused a gateway token for old-gateway")).toBeInTheDocument();
    expect(screen.queryByTestId("audit-call-id")).not.toBeInTheDocument();
    await user.click(screen.getByRole("combobox", { name: /event/i }));
    await user.click(await screen.findByRole("option", { name: /^Credentials$/i }));
    await waitFor(() => expect(screen.queryByText("Created the run")).not.toBeInTheDocument());
    expect(screen.getByText("Signed a gateway token for corp-gateway")).toBeInTheDocument();
  });
});

// The run.kill chip and sentence come from what the row recorded: outcome, data.sandbox_stop and data.queued
// (internal/api/runs_lifecycle.go, run_queue.go), never from the action alone.
describe("AuditScreen run.kill rows", () => {
  beforeEach(() => listAuditMock.mockReset());

  const shapes: [string, Partial<AuditEvent>, string, string][] = [
    ["the completed kill", { outcome: "success" }, "Killed", "Killed the run"],
    ["a stop still confirming", { data: { sandbox_stop: "confirming" } }, "Stop pending", "Requested a stop and is waiting for confirmation"],
    ["a stop queued for an offline runner", { data: { sandbox_stop: "queued" } }, "Stop pending", "Requested a stop and is waiting for confirmation"],
    ["a run that never started", { data: { queued: true } }, "Cancelled", "Cancelled the run before it started"],
    ["a failed teardown", { outcome: "failure", data: { runner_error: "teardown still terminating" } }, "Kill failed", "Tried to kill the run, but part of the operation failed"],
    ["a failure of the credential revocation alone", { outcome: "failure", data: { broker_error: "revoke failed" } }, "Kill failed", "Tried to kill the run, but part of the operation failed"],
    ["an older row with no outcome", { outcome: undefined }, "Kill requested", "Asked to kill the run"],
  ];

  it.each(shapes)("words %s", async (_name, partial, chip, sentence) => {
    listAuditMock.mockResolvedValue([ev({ id: "k1", action: "run.kill", actor_type: "human", actor: "sam@acme.io", ...partial })]);
    renderScreen();
    expect(await screen.findByText(sentence)).toBeInTheDocument();
    expect(screen.getByText(chip)).toBeInTheDocument();
    if (chip !== "Killed") expect(screen.queryByText("Killed")).not.toBeInTheDocument();
  });
});

// A day's rows are grouped only while they are contiguous: the feed's order is the server's insertion order, so a
// Tuesday row after a Monday row opens a new group instead of joining the first Tuesday one.
describe("AuditScreen day groups", () => {
  beforeEach(() => listAuditMock.mockReset());

  it("keeps rows dated Tue, Mon, Tue as three groups in the feed's order", async () => {
    const noon = (daysAgo: number) => {
      const d = new Date();
      return new Date(d.getFullYear(), d.getMonth(), d.getDate() - daysAgo, 12).toISOString();
    };
    listAuditMock.mockResolvedValue([
      ev({ id: "t1", action: "run.create", time: noon(3) }),
      ev({ id: "m1", action: "run.dispatch", time: noon(4) }),
      ev({ id: "t2", action: "run.build", time: noon(3) }),
    ]);
    const { container } = renderScreen();
    await screen.findByText("Created the run");
    const groups = Array.from(container.querySelectorAll(".space-y-4 > .rounded-xl"));
    expect(groups).toHaveLength(3);
    groups.forEach((g) => expect(g.querySelectorAll(".divide-y > *")).toHaveLength(1));
    const sentences = ["Created the run", "Dispatched the run", "Built the sandbox image"];
    sentences.forEach((text, i) => expect(groups[i]).toHaveTextContent(text));
    const label = (i: number) => groups[i].firstElementChild!.textContent;
    expect(label(0)).toBe(label(2));
    expect(label(1)).not.toBe(label(0));
  });
});
