/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { AuditEvent } from "../../lib/types";
import { aheadByHours } from "../../lib/test-clock";

// MEDIUM fixes pinned here:
//  - run_id filter must query the SERVER with run_id (api.listAudit(runId)),
//    not filter client-side over a truncated global window.
//  - server append (seq) order must be preserved — no client re-sort by time.
//  - a capped (>= LIST_LIMIT) window must show a "truncated" indicator — and a
//    smaller page must NOT (both views ask for, and get, the server's 1000 max).
//  - the Event facet (kind bucketing) must narrow the loaded window.

const listAuditMock = vi.fn();
const getRunMock = vi.fn();
const listRunsMock = vi.fn();
vi.mock("../../lib/api/audit", async (importOriginal) => ({
  audit: {
    listAudit: (...a: unknown[]) => listAuditMock(...a),
  },
  // The real reading of a row's call id, not a stub.
  gatewayCallId: (await importOriginal<typeof import("../../lib/api/audit")>()).gatewayCallId,
}));
vi.mock("../../lib/api/runs", () => ({
  runs: {
    getRun: (...a: unknown[]) => getRunMock(...a),
    listRuns: (...a: unknown[]) => listRunsMock(...a),
  },
}));
const healthMock = vi.fn();
const whoamiMock = vi.fn();
vi.mock("../../lib/api/health", () => ({
  health: {
    health: () => healthMock(),
    whoami: () => whoamiMock(),
  },
}));

// The Retention view reads its own endpoints; the tab panel around it is what these cases are about.
vi.mock("./audit-retention", () => ({ AuditRetention: () => <p>retention view</p> }));

import { AuditScreen } from "./audit";

function ev(partial: Partial<AuditEvent> & { id: string }): AuditEvent {
  return {
    time: aheadByHours(-1),
    actor_type: "agent",
    actor: "spiffe://wardyn/agent",
    action: "tool.call",
    outcome: "success",
    ...partial,
  } as AuditEvent;
}

// The screen renders a real react-router <Link> (Open run, in the drill
// banner) — wrap it in a MemoryRouter so that mounts outside the app's real
// BrowserRouter (main.tsx) without throwing.
function renderScreen() {
  return render(
    <MemoryRouter>
      <AuditScreen />
    </MemoryRouter>,
  );
}

// 15s suite default, not vitest's 5s: the truncation tests render 1000-event
// feeds through the day-grouping pipeline — ~1-2s alone, but they sit right at
// the 5s ceiling when the full suite runs parallel on a loaded box (same
// rationale as setup-screen.test.tsx's suite timeout).

describe("AuditScreen", { timeout: 15_000 }, () => {
  beforeEach(() => {
    listAuditMock.mockReset();
    // Persistent fallback so a background usePoll tick that fires AFTER a test's
    // mockResolvedValueOnce sequence is exhausted still resolves a Promise —
    // otherwise listAudit() returns undefined and audit.tsx's `.then` throws an
    // uncaught error (surfaces only under the slower coverage run). Matches the
    // getRun/health persistent defaults below. Per-test Once mocks take priority.
    listAuditMock.mockResolvedValue([]);
    getRunMock.mockReset();
    getRunMock.mockResolvedValue(undefined);
    listRunsMock.mockReset();
    listRunsMock.mockResolvedValue([]);
    healthMock.mockReset();
    healthMock.mockResolvedValue({});
    whoamiMock.mockReset();
    whoamiMock.mockResolvedValue(null);
  });

  // DEADCODE-4: nine tier-1/tier-2/integration actions shipped with zero
  // ACTION_VERB rows, so they rendered as raw dotted strings — the audit
  // trail for exactly the work that range shipped.
  it("renders prose, not raw dotted actions, for the tier-1/tier-2/integration range", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "source.scan", target: "src-1" }),
      ev({ id: "e2", action: "base_image.write", target: "img-1" }),
      ev({ id: "e3", action: "integration.delete", target: "corp-anthropic" }),
      ev({ id: "e4", action: "workspace.requirement.write", target: "ws-1" }),
    ]);
    renderScreen();

    expect(await screen.findByText(/Scanned a source — src-1/)).toBeInTheDocument();
    expect(screen.getByText(/Added a base image — img-1/)).toBeInTheDocument();
    expect(screen.getByText(/Deleted an integration — corp-anthropic/)).toBeInTheDocument();
    expect(screen.getByText(/Added a workspace requirement — ws-1/)).toBeInTheDocument();
    expect(screen.queryByText("source.scan")).not.toBeInTheDocument();
  });

  // #2851: four backend actions printed as raw keys beside plain-English rows,
  // and a run that ended in failure read "Completed" next to a failure badge.
  it("renders prose for workspace.create, setup, authz and auth rows, and run.complete does not claim success", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "p1", action: "workspace.create", target: "ws-1" }),
      ev({ id: "p2", action: "setup.onboarding.complete", target: "site_config" }),
      ev({ id: "p3", action: "authz.denied", target: "/api/v1/drives" }),
      ev({ id: "p4", action: "auth.fail", target: "/api/v1/runs" }),
      ev({ id: "p5", action: "run.complete", target: "run-1", outcome: "failure" }),
    ]);
    renderScreen();

    expect(await screen.findByText("Created a workspace — ws-1")).toBeInTheDocument();
    expect(screen.getByText("Finished setup — site_config")).toBeInTheDocument();
    expect(screen.getByText("Was refused access to — /api/v1/drives")).toBeInTheDocument();
    expect(screen.getByText("Failed to sign in to — /api/v1/runs")).toBeInTheDocument();
    expect(screen.getByText("The run ended — run-1")).toBeInTheDocument();
    expect(screen.queryByText(/^Completed/)).not.toBeInTheDocument();
  });

  // credential.revoke ends a run's own credentials and touches no stored
  // sign-in; rows written before `scope` existed are the ones that misled, so
  // the sentence applies to the action, with or without the field.
  it("reads credential.revoke as the end of the run's own credentials, with or without scope", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "r1", action: "credential.revoke", target: "spiffe://wardyn/run/1", data: { jti: "a", scope: "run_credentials" } }),
      ev({ id: "r2", action: "credential.revoke", target: "spiffe://wardyn/run/2", data: { jti: "b" } }),
    ]);
    renderScreen();

    const sentence = "Recorded the end of this run's own credentials. The person's sign-in is not affected.";
    expect(await screen.findAllByText(sentence)).toHaveLength(2);
    expect(screen.queryByText(/revoked a credential/i)).not.toBeInTheDocument();
  });

  it("reads a cache-hit run.build row as a reused image, and a build as built", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "b1", action: "run.build", target: "ws-hit", data: { cache_hit: true } }),
      ev({ id: "b2", action: "run.build", target: "ws-miss", data: { cache_hit: false } }),
    ]);
    renderScreen();

    expect(await screen.findByText("Reused the cached sandbox image — ws-hit")).toBeInTheDocument();
    expect(screen.getByText("Built the sandbox image — ws-miss")).toBeInTheDocument();
  });

  it("reads credential.expired.delete by its reason, and an unknown reason as the raw line", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "x1", action: "credential.expired.delete", target: "s1", data: { reason: "invalid_grant" } }),
      ev({ id: "x2", action: "credential.expired.delete", target: "s2", data: { reason: "invalid_grant", after_lost_reply: true } }),
      ev({ id: "x3", action: "credential.expired.delete", target: "s3", data: { reason: "expired" } }),
      ev({ id: "x4", action: "credential.expired.delete", target: "s4", data: { reason: "something_else" } }),
    ]);
    renderScreen();

    expect(await screen.findByText("Removed a stored sign-in the provider refused")).toBeInTheDocument();
    expect(
      screen.getByText("Removed a stored sign-in: the provider may have accepted a renewal whose reply was lost"),
    ).toBeInTheDocument();
    expect(screen.getByText("Removed a stored sign-in that had expired")).toBeInTheDocument();
    expect(screen.getByText("credential.expired.delete — s4")).toBeInTheDocument();
  });

  // A failure row is a deletion that did not happen: the store refused it, or
  // the sweep's own scan failed (that row names no sign-in). It never says
  // "Removed".
  it("reads a failed credential.expired.delete as not removed, by its reason", async () => {
    const error = "store: 403 permission denied";
    listAuditMock.mockResolvedValue([
      ev({ id: "f1", action: "credential.expired.delete", outcome: "failure", target: "s1", data: { reason: "expired", error } }),
      ev({ id: "f2", action: "credential.expired.delete", outcome: "failure", target: "s2", data: { reason: "invalid_grant", error } }),
      ev({ id: "f3", action: "credential.expired.delete", outcome: "failure", target: "s3", data: { reason: "invalid_grant", after_lost_reply: true, error } }),
      ev({ id: "f4", action: "credential.expired.delete", outcome: "failure", target: "", data: { reason: "expired", error: "scan: connection reset" } }),
      ev({ id: "f5", action: "credential.expired.delete", outcome: "failure", target: "s5", data: { reason: "something_else" } }),
    ]);
    renderScreen();

    expect(await screen.findAllByText("Could not remove a stored sign-in that had expired")).toHaveLength(2);
    expect(screen.getByText("Could not remove a stored sign-in the provider refused")).toBeInTheDocument();
    expect(
      screen.getByText("Could not remove a stored sign-in after a renewal whose reply may have been lost"),
    ).toBeInTheDocument();
    expect(screen.getByText("credential.expired.delete — s5")).toBeInTheDocument();
    expect(screen.queryAllByText(/^Removed a stored sign-in/)).toHaveLength(0);
  });

  // #1020: no Go code emits these four, so they carry no verb row and render
  // as the raw action, like any action the table does not know.
  it("has no verb rows for actions the server never emits", async () => {
    const dead = ["integration.adopt", "run.compose", "run.compose.assist", "run.compose.clarify"];
    listAuditMock.mockResolvedValue(dead.map((action, i) => ev({ id: `d${i}`, action, target: "" })));
    renderScreen();

    for (const action of dead) {
      expect((await screen.findAllByText(action)).length).toBeGreaterThan(0);
    }
    expect(screen.queryByText(/Adopted an integration|Produced a run proposal|clarifying question|composer question/)).not.toBeInTheDocument();
  });

  // DEADCODE-4: an integration IS credential material by reference — it
  // belongs beside secret.*/credential.* under the Credentials facet, not the
  // Lifecycle catch-all every one of these nine actions defaulted to.
  it("classifies integration.* actions under the Credentials facet, not Lifecycle", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "integration.write", target: "corp-anthropic" }),
      ev({ id: "e2", action: "run.create" }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(/Stored an integration/);
    await user.click(screen.getByRole("combobox", { name: /event/i }));
    await user.click(await screen.findByRole("option", { name: /^Credentials$/i }));

    expect(screen.getByText(/Stored an integration/)).toBeInTheDocument();
    expect(screen.queryByText("Created the run")).not.toBeInTheDocument();
  });

  // The ssh gateway, workspace-requirement fold, and LLM dispatch families had
  // no ACTION_VERB rows either — same DEADCODE-4 shape (real backend actions,
  // zero prose), just discovered after the tier-1/tier-2/integration sweep.
  it("renders prose, not raw dotted actions, for the ssh/workspace-requirement/llm families", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "ssh.authenticate", target: "SHA256:abc", outcome: "success" }),
      ev({ id: "e2", action: "ssh.exec", target: "run-1" }),
      ev({ id: "e3", action: "ssh.sftp.transfer", target: "run-1" }),
      ev({ id: "e4", action: "ssh.forward", target: "127.0.0.1:8080" }),
      ev({ id: "e5", action: "run.requirement.allow", target: "ws-1" }),
      ev({ id: "e6", action: "run.requirement.grant", target: "OPENAI_API_KEY" }),
      ev({ id: "e7", action: "run.requirement.inject", target: "corp-anthropic" }),
      ev({ id: "e8", action: "run.bedrock.configure", target: "run-1" }),
      ev({ id: "e9", action: "run.subscription.inject", target: "run-1" }),
      ev({ id: "e10", action: "ssh.sync.transfer", target: "run-1" }),
    ]);
    renderScreen();

    expect(await screen.findByText(/An ssh authentication attempt against a run's terminal/)).toBeInTheDocument();
    expect(screen.getByText(/Ran a command over the run's ssh channel/)).toBeInTheDocument();
    expect(screen.getByText(/An sftp session against the run's sandbox/)).toBeInTheDocument();
    expect(screen.getByText(/A wardyn sync session against the run's sandbox/)).toBeInTheDocument();
    expect(screen.queryByText("ssh.sync.transfer")).not.toBeInTheDocument();
    expect(screen.getByText(/An ssh port forward into the run's sandbox/)).toBeInTheDocument();
    expect(screen.getByText(/Applied a workspace's required egress to the run — ws-1/)).toBeInTheDocument();
    expect(
      screen.getByText(/Granted a workspace's required secret to the run — OPENAI_API_KEY/),
    ).toBeInTheDocument();
    expect(
      screen.getByText(/Applied a workspace's required integration to the run — corp-anthropic/),
    ).toBeInTheDocument();
    expect(screen.getByText(/Configured Bedrock model access for the run/)).toBeInTheDocument();
    expect(screen.getByText(/Injected the subscription credential at the proxy/)).toBeInTheDocument();
    expect(screen.queryByText("ssh.authenticate")).not.toBeInTheDocument();
    expect(screen.queryByText("run.requirement.allow")).not.toBeInTheDocument();
    expect(screen.queryByText("run.subscription.inject")).not.toBeInTheDocument();
  });

  // The two dispatch-time resolve rows every run writes — the effective policy
  // and the corporate upstream proxy — rendered as raw dotted names, which is
  // the exact sentence an operator reads when asking "what did this run
  // actually run under".
  it("renders prose for the dispatch-time policy and upstream-proxy resolve rows", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "run.policy.resolve", target: "run-1", data: { allowed_domains: ["example.test"] } }),
      ev({ id: "e2", action: "run.upstream_proxy.resolve", target: "run-1", data: { in_effect: true } }),
      ev({ id: "e3", action: "run.upstream_proxy.resolve", target: "run-2", outcome: "failure", data: { in_effect: false, reason: "unresolvable" } }),
    ]);
    renderScreen();

    expect(await screen.findByText(/Resolved the policy this run was given/)).toBeInTheDocument();
    // A failure row reads the same sentence as a success one: the outcome
    // chip carries the difference, and a proxy that did not resolve left the
    // run on direct egress rather than refusing it.
    expect(screen.getAllByText(/Checked the corporate proxy setting for the run's egress/)).toHaveLength(2);
    expect(screen.queryByText("run.policy.resolve")).not.toBeInTheDocument();
    expect(screen.queryByText("run.upstream_proxy.resolve")).not.toBeInTheDocument();
  });

  // run.subscription.inject is a credential event (the subscription
  // credential being injected proxy-side) wearing a run.* prefix — without an
  // explicit override it falls into the run.*/session.*/policy.* lifecycle
  // catch-all, same trap integration.* was in before DEADCODE-4.
  it("classifies run.subscription.inject under the Credentials facet, not Lifecycle", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "run.subscription.inject", target: "run-1" }),
      ev({ id: "e2", action: "run.create" }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText(/Injected the subscription credential at the proxy/);
    await user.click(screen.getByRole("combobox", { name: /event/i }));
    await user.click(await screen.findByRole("option", { name: /^Credentials$/i }));

    expect(screen.getByText(/Injected the subscription credential at the proxy/)).toBeInTheDocument();
    expect(screen.queryByText("Created the run")).not.toBeInTheDocument();
  });

  it("filters by event kind via the Event facet select", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "run.create" }),
      ev({ id: "e2", action: "egress.deny", target: "evil.example.com", outcome: "denied" }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();

    await screen.findByText("Created the run");
    expect(screen.getByText(/Denied egress to evil\.example\.com/)).toBeInTheDocument();

    await user.click(screen.getByRole("combobox", { name: /event/i }));
    await user.click(await screen.findByRole("option", { name: /^Egress$/i }));

    await waitFor(() => expect(screen.queryByText("Created the run")).not.toBeInTheDocument());
    expect(screen.getByText(/Denied egress to evil\.example\.com/)).toBeInTheDocument();
  });

  // Inbound rows answer to the Egress facet, say allow or deny, and carry their request as a second line.
  it("shows an inbound call with its decision and its request, under the Egress facet", async () => {
    listAuditMock.mockResolvedValue([
      ev({ id: "e1", action: "inbound.allow", target: "api", data: { method: "GET", path: "/v1/invoices", via: "token", caller: "service:billing" } }),
      ev({ id: "e2", action: "inbound.deny", target: "api", outcome: "denied", data: { reason: "not_found", via: "session", method: "GET", path: "/" } }),
      ev({ id: "e3", action: "run.create" }),
    ]);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderScreen();
    expect(await screen.findByText("Allowed inbound to api")).toBeInTheDocument();
    expect(screen.getByText("Denied inbound to api")).toBeInTheDocument();
    expect(screen.getByText("GET /v1/invoices · via token · caller service:billing")).toBeInTheDocument();
    expect(screen.getByText("reason not_found · via session · GET /")).toBeInTheDocument();
    expect(screen.getByText("allow")).toBeInTheDocument();
    expect(screen.getByText("deny")).toBeInTheDocument();
    await user.click(screen.getByRole("combobox", { name: /event/i }));
    await user.click(await screen.findByRole("option", { name: /^Egress$/i }));
    await waitFor(() => expect(screen.queryByText("Created the run")).not.toBeInTheDocument());
    expect(screen.getByText("Allowed inbound to api")).toBeInTheDocument();
  });

  it("r15 T2-f: labels service rows by source, names no caller for a credential-less refusal, and ends an inbound detail with the run", async () => {
    const run_id = "run_7c41e0a9-1111", sys = { actor_type: "system", actor: "wardynd", run_id } as const, data = { reason: "service_renewed", via: "token", method: "GET", path: "/" };
    listAuditMock.mockResolvedValue([ev({ id: "e1", action: "run.service.health", ...sys }), ev({ id: "e2", action: "run.end.set", ...sys, data }), ev({ id: "e3", action: "inbound.deny", target: "api", actor: "", run_id, data })]);
    renderScreen();
    expect([await screen.findByText("sandbox"), screen.getByText("server"), screen.getByText("no caller")]).toHaveLength(3);
    expect(screen.getByText("reason service_renewed · via token · GET / · 7c41e0a9")).toBeInTheDocument();
  });
});
