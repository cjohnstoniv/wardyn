/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A host the walls of the run's runner, a unit or the Wardyn boundary deny: the approval card reads the server's
// walls_block_layer, never the run owner's walls, and its Why card says who owns them and who can change them.
import { beforeEach, describe, it, expect, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { makeApproval } from "../../../test/factories";
import { SCENARIO_HARNESSES } from "../../lib/new-run-fixtures/scenarios/harnesses";
import type { ApprovalRequest, RunDetail, SetupStatus } from "../../lib/types";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { OperatorProvider } from "../wardyn/operator-context";
import { ApprovalCard } from "./approvals-cards";
import { WHY_CARD } from "../../lib/why-card-copy";

const getRun = vi.hoisted(() => vi.fn());
vi.mock("../../lib/api/runs", () => ({ runs: { getRun } }));
const search = vi.hoisted(() => vi.fn());
vi.mock("../../lib/api/directory", async (orig) => ({ ...(await orig<typeof import("../../lib/api/directory")>()), directory: { search } }));
const RUN = { id: "r1", created_by: "ana@example.com", agent: "aider", repo: "acme/web-app", title: "Fix the flaky cart test", state: "RUNNING", confinement_class: "CC1" } satisfies Partial<RunDetail>;
beforeEach(() => { getRun.mockResolvedValue(RUN); search.mockResolvedValue(null); });

const row = (o: Partial<ApprovalRequest>) =>
  makeApproval({ id: "a1", run_id: "r1", kind: "egress_domain", state: "PENDING", requested_at: "", requested_scope: { host: "paste.example.net" }, walls_block: true, ...o });
const show = (it: ApprovalRequest, principal: string, securityOperator = false) =>
  render(
    <MemoryRouter>
      <OperatorProvider operator securityOperator={securityOperator} principal={principal}>
        <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
          <ApprovalCard item={it} caps={null} onAct={() => {}} onAdoDecide={async () => {}} onPushDecide={async () => {}} />
        </ModelAccessProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
// The Why card's rows by label, and its ask line (the Copy details button sits at its end).
const why = (note: HTMLElement) => Object.fromEntries([...note.querySelectorAll("dt")].map((dt) => [dt.textContent, dt.nextElementSibling?.textContent]));
const ask = (note: HTMLElement) => within(note).getByTestId("policy-remedy-ask").textContent;

describe("ApprovalCard: walls that are not the run owner's", () => {
  it("a runner the row does not name: the runner's walls, no owner, no Can change row and no ask line", async () => {
    show(row({ walls_block_layer: "runner" }), "ana@example.com");
    const note = await screen.findByTestId("approval-walls-block");
    expect(note.querySelector("p")?.textContent).toBe("This runner's walls block paste.example.net.");
    expect(why(note)).toEqual({ "Set by": WHY_CARD.RUNNER_WALLS, Owner: "Not listed" });
    expect(ask(note)).toBe("Copy details");
    expect(note).not.toHaveTextContent("Your walls");
    expect(screen.getByRole("button", { name: /approve/i })).toBeDisabled();
  });

  it("someone else on a person's runner: the owner by display name, the owner's Can change and a contact line", async () => {
    search.mockResolvedValue([{ display_name: "Sam Rivera", claim_value: "sam@example.com", kind: "user" }]);
    show(row({ walls_block_layer: "runner", walls_block_runner: { id: "rn1", name: "build-01", owner_kind: "person", owner: "sam@example.com" } }), "lena@example.com", true);
    const note = await screen.findByTestId("approval-walls-block");
    expect(note.querySelector("p")?.textContent).toBe("This runner's walls block paste.example.net.");
    await waitFor(() => expect(why(note)).toEqual({ "Set by": WHY_CARD.RUNNER_WALLS, Owner: "Sam Rivera", "Can change": WHY_CARD.CAN_CHANGE_RUNNER_OTHER }));
    expect(ask(note)).toBe("No way to ask is listed. Contact Sam Rivera directly.Copy details");
    expect(note).not.toHaveTextContent("sam@example.com");
  });

  it("an organisation's runner lists no owner, whatever the row says, and no Can change row", async () => {
    show(row({ walls_block_layer: "runner", walls_block_runner: { id: "rn2", name: "pool-01", owner_kind: "org", owner: "sam@example.com" } }), "lena@example.com");
    const note = await screen.findByTestId("approval-walls-block");
    expect(why(note)).toEqual({ "Set by": WHY_CARD.RUNNER_WALLS, Owner: "Not listed" });
    expect(ask(note)).toBe("Copy details");
  });

  it("a unit the row does not name draws no sentence, and Approve stays off", async () => {
    show(row({ walls_block_layer: "unit" }), "ana@example.com");
    await screen.findByText("Fix the flaky cart test");
    expect(screen.queryByTestId("approval-walls-block")).toBeNull();
    expect(screen.getByRole("button", { name: /approve/i })).toBeDisabled();
  });

  it("the boundary: who can change it, and an ask line that is never its contact", async () => {
    show(row({ walls_block_layer: "boundary", walls_block_policy: { source: "deployment", layer: "deployment", owner: "Security team", request_url: "https://example.com/ask" } }), "ana@example.com");
    const note = await screen.findByTestId("approval-walls-block");
    expect(note.querySelector("p")?.textContent).toBe("The Wardyn boundary does not allow paste.example.net.");
    expect(why(note)).toEqual({ "Set by": "Wardyn boundary", Owner: "Security team", "Can change": "A security admin can change the boundary." });
    expect(ask(note)).toBe("Ask a security admin to change the boundary.Copy details");
    expect(within(note).queryByRole("link")).toBeNull();
  });

  it("a unit: its restriction's name, and its contact as the ask line", async () => {
    show(row({ walls_block_layer: "unit", walls_block_policy: { source: "unit", layer: "unit", name: "Platform", owner: "Priya Shah" } }), "ana@example.com");
    const note = await screen.findByTestId("approval-walls-block");
    expect(note.querySelector("p")?.textContent).toBe("Platform blocks paste.example.net for this run's owner.");
    expect(why(note)).toEqual({ "Set by": "Platform walls", Owner: "Priya Shah" });
    expect(ask(note)).toBe("No way to ask is listed. Contact Priya Shah directly.Copy details");
  });
});
