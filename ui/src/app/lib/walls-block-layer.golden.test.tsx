/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Every case of walls-block-layer.golden.json, drawn by the approval card from the server's walls_block_layer: the
// sentence, the Why card's Set by, Owner and Can change rows, and the words a case must never show. The Go side checks
// that the same file names each layer (TestWallsBlockLayer_GoldenNamesEveryLayer).
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { makeApproval } from "../../test/factories";
import { SCENARIO_HARNESSES } from "./new-run-fixtures/scenarios/harnesses";
import type { ApprovalRequest, RunDetail, SetupStatus, WallsBlockLayer } from "./types";
import type { RunnerOwnerKind } from "./types/runners";
import { ModelAccessProvider } from "../components/wardyn/model-access-context";
import { OperatorProvider } from "../components/wardyn/operator-context";
import { ApprovalCard } from "../components/screens/approvals-cards";
import GOLDEN from "./walls-block-layer.golden.json";

const getRun = vi.hoisted(() => vi.fn());
vi.mock("./api/runs", () => ({ runs: { getRun } }));
const search = vi.hoisted(() => vi.fn());
vi.mock("./api/directory", async (orig) => ({ ...(await orig<typeof import("./api/directory")>()), directory: { search } }));
beforeEach(() => { search.mockResolvedValue(null); });

const OWNER = "Ana Example";
const HOST = "evil.example.com";
const RUN = { id: "r1", created_by: OWNER, agent: "aider", repo: "acme/web-app", title: "Fix the flaky cart test", state: "RUNNING", confinement_class: "CC1" } satisfies Partial<RunDetail>;
type Case = (typeof GOLDEN)[number];

// The name a case's Set by row carries inside its layer's own words, so this file does not repeat the golden's names.
function named(setBy: string, prefix: string, suffix = ""): string {
  expect(setBy.startsWith(prefix) && setBy.endsWith(suffix)).toBe(true);
  return setBy.slice(prefix.length, setBy.length - suffix.length);
}

function item(c: Case): ApprovalRequest {
  const extra: Partial<ApprovalRequest> =
    c.layer === "runner" ? { walls_block_runner: { id: "rn1", name: "build-01", owner_kind: c.runner_owner_kind as RunnerOwnerKind, ...(c.runner_owner_kind === "person" && { owner: OWNER }) } }
    : c.layer === "unit" ? { walls_block_policy: { source: "unit", layer: "unit", name: named(c.set_by, "", " walls"), ...(c.contact_owner && { owner: c.contact_owner }) } }
    : c.layer === "boundary" ? { walls_block_policy: { source: "deployment", layer: "deployment", ...(c.contact_owner && { owner: c.contact_owner }) } }
    : c.layer === "agent_rules" ? { walls_block_name: named(c.set_by, "Your organisation's rules for ") }
    : {};
  return makeApproval({
    id: "a1", run_id: "r1", kind: "egress_domain", state: "PENDING", requested_at: "", requested_scope: { host: HOST },
    walls_block: true, walls_block_layer: c.layer as WallsBlockLayer, ...extra,
  });
}

function show(c: Case) {
  getRun.mockResolvedValue(c.layer === "preset" ? { ...RUN, wall_preset: { id: "p1", name: named(c.set_by, "Wall preset: "), scope: "builtin", version: 1 } } : RUN);
  render(
    <MemoryRouter>
      <OperatorProvider operator securityOperator={c.viewer_security} principal={c.viewer_owns ? OWNER : "lena@example.com"}>
        <ModelAccessProvider status={{ harnesses: SCENARIO_HARNESSES.full } as SetupStatus} onRefresh={() => {}}>
          <ApprovalCard item={item(c)} caps={null} onAct={() => {}} onAdoDecide={async () => {}} onPushDecide={async () => {}} />
        </ModelAccessProvider>
      </OperatorProvider>
    </MemoryRouter>,
  );
}

describe("the approval card draws every walls-block-layer golden case", () => {
  it.each(GOLDEN)("$name", async (c) => {
    show(c);
    const note = await screen.findByTestId("approval-walls-block");
    expect(note.querySelector("p")?.textContent).toBe(c.sentence);
    const rows = Object.fromEntries([...note.querySelectorAll("dt")].map((dt) => [dt.textContent, dt.nextElementSibling?.textContent ?? ""]));
    expect(rows["Set by"]).toBe(c.set_by);
    expect(rows["Owner"] ?? rows["Chosen by"]).toBe(c.owner);
    expect(rows["Can change"] ?? "").toBe(c.can_change);
    for (const w of c.never) expect(note.textContent).not.toContain(w);
    expect(screen.getByRole("button", { name: /approve/i })).toBeDisabled();
  });
});
