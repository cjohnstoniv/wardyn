/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalRequest, HostCallScope, HostExactCall } from "../../lib/types";
import { OperatorProvider } from "./operator-context";
import { DECIDERS_INBOX } from "./copy/deciders-inbox";
import { APPROVAL, APPROVAL_HOST_EXACT, APPROVAL_MCP_CALL, APPROVAL_POLICY, APPROVAL_SCOPE_LABEL, RULES_UNREADABLE } from "./copy/approvals";
import { HOST_CALL_CARD as C } from "./copy/files-review";
import { HostCallCard } from "./host-call-card";

const scope: HostCallScope = { host: "api.payments.example.com", method: "POST", path: "/v1/refunds", call_sha256: "7ab4c1e09d3f".padEnd(64, "0"), hold_seconds: 90 };

const row = (s: HostCallScope = scope, over: Partial<ApprovalRequest> = {}) =>
  ({
    id: "apr_host",
    run_id: "run_1",
    kind: "tool_call",
    state: "PENDING",
    requested_at: new Date(Date.now() - 40_000).toISOString(),
    requested_scope: s,
    held: true,
    ...over,
  }) as ApprovalRequest & { requested_scope: HostCallScope };

function renderCard(item: ReturnType<typeof row>, canDecide = true, run: { state: string } | null = null) {
  const onApprove = vi.fn();
  const onDeny = vi.fn();
  render(
    <OperatorProvider operator={false} securityOperator={false} principal="dana@acme.example">
      <HostCallCard item={item} canDecide={canDecide} run={run as never} busy={null} onApprove={onApprove} onDeny={onDeny} />
    </OperatorProvider>,
  );
  return { onApprove, onDeny };
}

const inFuture = () => new Date(Date.now() + 60_000).toISOString();
const inPast = () => new Date(Date.now() - 60_000).toISOString();

describe("the host call card (HC-1)", () => {
  it("shows host, method and path, the run-wide sentences and the verdict's exact strings", async () => {
    const { onApprove, onDeny } = renderCard(row(scope, { held_until: inFuture(), deciders: ["unit_admins"] }));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByText("Approve requests to one host")).toBeInTheDocument();
    expect(within(card).getByText(APPROVAL_SCOPE_LABEL.run)).toBeInTheDocument();
    expect(within(card).getAllByRole("term").map((d) => d.textContent)).toEqual(["Host", "Method", "Path"]);
    expect(within(card).getAllByRole("definition").map((d) => d.textContent)).toEqual([scope.host, "POST", "/v1/refunds"]);
    expect(card).toHaveTextContent(
      "allowing POST requests to /v1/refunds on api.payments.example.com for the rest of this run in this proxy.",
    );
    expect(card).toHaveTextContent("This covers any query or body sent with this host, method and path. Other policy rules still apply.");
    expect(card).toHaveTextContent("If the request is still waiting, approving lets it proceed when all other rules allow it.");
    expect(card).toHaveTextContent("Refuses this method and path on this host in this proxy; a new proxy asks again.");
    expect(card).not.toHaveTextContent("Another method or path asks again");
    expect(within(card).queryByText(APPROVAL_MCP_CALL.ONCE)).toBeNull();
    expect(card).not.toHaveTextContent("Approve once");
    await userEvent.click(within(card).getByRole("button", { name: "Approve for this run" }));
    expect(onApprove).toHaveBeenCalledTimes(1);
    await userEvent.click(within(card).getByRole("button", { name: "Deny" }));
    expect(onDeny).toHaveBeenCalledTimes(1);
  });

  it("after the hold deadline, reads the no-longer-waiting note", () => {
    renderCard(row(scope, { held: false, held_until: inPast() }));
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent(
      "No longer waiting. This approval covers retries with the same host, method and path in this proxy; a new proxy asks again. Other policy rules still apply.",
    );
    expect(card).not.toHaveTextContent(C.HELD_NOTE);
  });

  it("renders no held or expired note when the wire supplies no hold deadline", () => {
    renderCard(row(scope, { held: true }));
    const card = screen.getByTestId("host-call-card");
    expect(card).not.toHaveTextContent(C.HELD_NOTE);
    expect(card).not.toHaveTextContent(C.HELD_EXPIRED);
    // hold_seconds (in the scope above) is a duration, not a deadline.
    expect(card).not.toHaveTextContent("No longer waiting");
  });

  it("a long path wraps in its definition rather than clipping", () => {
    const path = "/v1/customers/cus_9f3b27e1a4c8/payment-methods/pm_1Q2w3e4r5t6y7u8i/refunds";
    renderCard(row({ ...scope, path }));
    const card = screen.getByTestId("host-call-card");
    const dd = within(card).getAllByRole("definition")[2];
    expect(dd).toHaveTextContent(path);
    expect(dd.className).toContain("break-all");
  });

  it("a known terminal run withdraws the buttons and says nothing was decided", () => {
    renderCard(row(scope, { held_until: inFuture() }), true, { state: "COMPLETED" });
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent(APPROVAL.CANCELLED_BODY);
    expect(within(card).queryByRole("button")).toBeNull();
    expect(card).not.toHaveTextContent(C.HELD_NOTE);
  });

  it("a viewer who may not decide gets no buttons, and the second-person line shows", () => {
    renderCard(row(scope, { requested_by: "dana@acme.example" } as Partial<ApprovalRequest>), false);
    expect(screen.queryByRole("button", { name: C.APPROVE })).toBeNull();
    expect(screen.getByTestId("host-call-card")).toHaveTextContent(APPROVAL_MCP_CALL.CANNOT_DECIDE);
    expect(DECIDERS_INBOX.DECIDED_BY_LABEL).toBeTruthy();
  });
});

describe("a host call row whose proxy accepts once", () => {
  const onceScope: HostCallScope = { ...scope, accepts_once: true };

  it("offers Just this request beside Approve for this run, which then names the run", async () => {
    const { onApprove } = renderCard(row(onceScope));
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent(C.ONCE_NOTE);
    expect(card).toHaveTextContent(C.DENY_NOTE);
    await userEvent.click(within(card).getByRole("button", { name: C.APPROVE_ONCE }));
    expect(onApprove).toHaveBeenLastCalledWith("once");
    await userEvent.click(within(card).getByRole("button", { name: C.APPROVE }));
    expect(onApprove).toHaveBeenLastCalledWith("run");
  });

  it("says the approval reaches one request or the run, and so does the no-longer-waiting note", () => {
    renderCard(row(onceScope, { held: false, held_until: inPast() }));
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent(C.WHAT_EITHER("POST", "/v1/refunds", scope.host));
    expect(card).toHaveTextContent(C.HELD_EXPIRED_EITHER);
    expect(card).not.toHaveTextContent(C.HELD_EXPIRED);
  });

  it("under a deciders rule capped below run, Approve for this run is off and the note says Deny refuses one request", () => {
    renderCard(row(onceScope, { max_scope: "once", held: false, held_until: inPast() }));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByText(APPROVAL_SCOPE_LABEL.once)).toBeInTheDocument();
    expect(within(card).queryByText(APPROVAL_SCOPE_LABEL.run)).toBeNull();
    expect(card).toHaveTextContent(C.WHAT_ONE("POST", "/v1/refunds", scope.host));
    expect(card).not.toHaveTextContent("for the rest of this run");
    expect(card).toHaveTextContent(C.HELD_EXPIRED_ONE);
    expect(within(card).getByRole("button", { name: C.APPROVE })).toBeDisabled();
    expect(within(card).getByRole("button", { name: C.APPROVE_ONCE })).toBeEnabled();
    expect(card).toHaveTextContent(C.CAP_NOTE);
    expect(card).not.toHaveTextContent(C.DENY_NOTE);
  });

  it("a row without accepts_once offers no once and sends no scope, under a cap too", async () => {
    const { onApprove } = renderCard(row(scope, { max_scope: "once" }));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).queryByRole("button", { name: C.APPROVE_ONCE })).toBeNull();
    expect(card).not.toHaveTextContent(C.ONCE_NOTE);
    expect(card).not.toHaveTextContent(C.CAP_NOTE);
    await userEvent.click(within(card).getByRole("button", { name: C.APPROVE }));
    expect(onApprove).toHaveBeenCalledTimes(1);
    expect(onApprove.mock.calls[0][0]).toBeUndefined();
  });
});

// Frames 1 and 2: an approve_each row, approved once for the one request it names, and the banner on a stale row.
describe("an exact request hold (approve_each)", () => {
  const sha = (c: string) => c.repeat(64);
  const exact: HostExactCall = {
    scheme: "https",
    port: 8443,
    instance: "5be14c09a7d2" + "0".repeat(20),
    query_sha256: "3a7b9c01d4e2" + "f".repeat(52),
    query_bytes: 214,
    media_type: "application/json",
    content_type_sha256: "7c1e09d4b2a6" + "e".repeat(52),
    content_type_bytes: 31,
    content_encoding: "",
    body_sha256: "e4d27f1a9c05" + "d".repeat(52),
    body_bytes: 1229,
  };
  const exactScope = (e: Partial<HostExactCall> = {}, over: Partial<HostCallScope> = {}): HostCallScope => ({
    host: "api.example.com",
    method: "POST",
    path: "/v1/items",
    call_sha256: sha("a"),
    hold_seconds: 90,
    exact: { ...exact, ...e },
    ...over,
  });
  const stamped = { policy_generation: 3, policy_digest: "9f2c41ab07e3" + "c".repeat(52) } as Partial<ApprovalRequest>;
  const E = APPROVAL_HOST_EXACT;

  it("frame 1: shows the origin, the instance and each fingerprint, and approves once", async () => {
    const { onApprove, onDeny } = renderCard(row(exactScope(), stamped));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByText(E.TITLE)).toBeInTheDocument();
    expect(within(card).getByText(E.BADGE)).toBeInTheDocument();
    expect(card).toHaveTextContent("Assigned policy generation 3 (sha256 9f2c41ab07e3…)");
    expect(card).toHaveTextContent("https://api.example.com:8443 · POST /v1/items");
    expect(card).toHaveTextContent("Proxy instance: 5be14c09a7d2…");
    expect(card).toHaveTextContent("Query: 214 bytes · sha256 3a7b9c01d4e2…");
    expect(card).toHaveTextContent("Body: 1,229 bytes (1.2 KB) · application/json · sha256 e4d27f1a9c05…");
    expect(card).toHaveTextContent("Content-Type: 31 bytes · sha256 7c1e09d4b2a6…");
    expect(card).toHaveTextContent("Content-Encoding: none");
    expect(card).toHaveTextContent("What you're approving: Allow this proxy instance to send one matching POST to /v1/items on api.example.com:8443.");
    expect(card).toHaveTextContent(
      "Blast radius: Wardyn hides the query and body. Approval lets this proxy send at most one matching request. Other headers are outside this approval and may differ.",
    );
    expect(card).toHaveTextContent(E.CHECKED);
    expect(card).toHaveTextContent("The proxy waits up to 90 seconds for this attempt. After that, approval cannot resume this attempt.");
    expect(card).toHaveTextContent("Deny blocks matching requests in this proxy instance for the rest of the run. Another instance can ask again.");
    // No run chip, no run choice, no host/method/path list.
    expect(within(card).queryByText(APPROVAL_SCOPE_LABEL.run)).toBeNull();
    expect(card).not.toHaveTextContent(C.APPROVE);
    expect(card).not.toHaveTextContent(C.APPROVE_ONCE);
    expect(within(card).queryAllByRole("term")).toHaveLength(0);
    expect(within(card).queryByTestId("policy-changed-banner")).toBeNull();
    await userEvent.click(within(card).getByRole("button", { name: APPROVAL_HOST_EXACT.APPROVE }));
    expect(onApprove).toHaveBeenCalledTimes(1);
    expect(onApprove).toHaveBeenLastCalledWith("once");
    await userEvent.click(within(card).getByRole("button", { name: "Deny" }));
    expect(onDeny).toHaveBeenCalledTimes(1);
  });

  it("frame 1: each digest and the instance copy their full value", () => {
    renderCard(row(exactScope(), stamped));
    const card = screen.getByTestId("host-call-card");
    for (const name of [APPROVAL_POLICY.COPY_DIGEST, E.COPY_INSTANCE, E.COPY_QUERY, E.COPY_BODY, E.COPY_CONTENT_TYPE]) {
      expect(within(card).getByRole("button", { name })).toBeInTheDocument();
    }
  });

  it("frame 1 variant: no query, a gzip body, and a viewer who cannot decide", () => {
    renderCard(
      row(exactScope({ query_bytes: 0, content_encoding: "gzip", body_bytes: 3412, content_type_bytes: 16 }, { host: "uploads.example.com", method: "PUT", path: "/batches/2026-11-30" }), stamped),
      false,
    );
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent("https://uploads.example.com:8443 · PUT /batches/2026-11-30");
    expect(card).toHaveTextContent("Query: none");
    expect(within(card).queryByRole("button", { name: E.COPY_QUERY })).toBeNull();
    expect(card).toHaveTextContent("Content-Encoding: gzip");
    expect(card).toHaveTextContent(APPROVAL_MCP_CALL.CANNOT_DECIDE);
    expect(within(card).queryByRole("button", { name: E.APPROVE })).toBeNull();
  });

  it("frame 1 variant: a bodyless GET with a query shows empty, none and none, and the default port", () => {
    renderCard(
      row(
        exactScope(
          { scheme: "http", port: 80, query_bytes: 58, body_bytes: 0, media_type: "", content_type_bytes: 0, content_encoding: "" },
          { host: "reports.internal.example", method: "GET", path: "/export" },
        ),
      ),
    );
    const card = screen.getByTestId("host-call-card");
    expect(card).toHaveTextContent("http://reports.internal.example:80 · GET /export");
    expect(card).toHaveTextContent("Query: 58 bytes · sha256 3a7b9c01d4e2…");
    expect(card).toHaveTextContent("Body: empty");
    expect(card).toHaveTextContent("Content-Type: none");
    expect(card).toHaveTextContent("Content-Encoding: none");
    expect(within(card).queryByRole("button", { name: E.COPY_BODY })).toBeNull();
    expect(within(card).queryByRole("button", { name: E.COPY_CONTENT_TYPE })).toBeNull();
  });

  it("a small body shows its exact size once, and a body with no media type names none", () => {
    renderCard(row(exactScope({ body_bytes: 214, media_type: "" })));
    expect(screen.getByTestId("host-call-card")).toHaveTextContent(/Body: 214 bytes · sha256 e4d27f1a9c05…/);
  });

  it("frame 2: a stale row shows the banner and both buttons go off, whoever could decide", () => {
    renderCard(row(exactScope(), { ...stamped, policy_changed: true }));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByTestId("policy-changed-banner")).toHaveTextContent(APPROVAL_POLICY.BANNER);
    expect(card).toHaveTextContent("Assigned policy generation 3 (sha256 9f2c41ab07e3…)");
    expect(within(card).getByRole("button", { name: E.APPROVE })).toBeDisabled();
    expect(within(card).getByRole("button", { name: "Deny" })).toBeDisabled();
  });

  it("frame 2: a viewer who cannot decide still sees the banner beside their usual line", () => {
    renderCard(row(exactScope(), { ...stamped, policy_changed: true }), false);
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByTestId("policy-changed-banner")).toBeInTheDocument();
    expect(card).toHaveTextContent(APPROVAL_MCP_CALL.CANNOT_DECIDE);
  });

  it("frame 2: a stale hold that is not exact turns all of its buttons off too", () => {
    renderCard(row({ ...scope, accepts_once: true }, { policy_generation: 2, policy_changed: true }));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).getByTestId("policy-changed-banner")).toBeInTheDocument();
    for (const b of within(card).getAllByRole("button")) expect(b).toBeDisabled();
  });

  it("a current row has no banner, and a pending row with no stamp says its policy is unknown", () => {
    renderCard(row(exactScope()));
    const card = screen.getByTestId("host-call-card");
    expect(within(card).queryByTestId("policy-changed-banner")).toBeNull();
    expect(card).toHaveTextContent(APPROVAL_POLICY.STAMP_UNKNOWN);
    expect(within(card).getByRole("button", { name: E.APPROVE })).toBeEnabled();
  });
});

describe("HostCallCard reads the row's own mark for rules that cannot be read", () => {
  it("a hold that takes Once shows the Once state and Deny sends Once", async () => {
    const { onDeny } = renderCard(row({ ...scope, accepts_once: true }, { rules_unreadable: true }));
    expect(screen.getByText(C.DENY_ONE_NOTE)).toBeTruthy();
    await userEvent.setup().click(screen.getByRole("button", { name: /^Deny$/ }));
    expect(onDeny).toHaveBeenCalledWith("once");
  });

  it("a legacy hold says to retry later and offers nothing", () => {
    renderCard(row(scope, { rules_unreadable: true }));
    expect(screen.getByText(RULES_UNREADABLE.RETRY_ONLY)).toBeTruthy();
    expect(screen.getByRole("button", { name: /^Deny$/ })).toBeDisabled();
  });

  it("an unmarked hold keeps today's words and a bare Deny", async () => {
    const { onDeny } = renderCard(row({ ...scope, accepts_once: true }));
    expect(screen.getByText(C.DENY_NOTE)).toBeTruthy();
    await userEvent.setup().click(screen.getByRole("button", { name: /^Deny$/ }));
    expect(onDeny).toHaveBeenCalledWith(undefined);
  });
});
