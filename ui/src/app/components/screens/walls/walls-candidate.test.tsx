/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A unit's candidate allowlist under the list: the counts and the strings, from a WallsUnit with and without
// `candidate`, an all-brokered unit included.

import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { WallsTopology, WallsUnit } from "../../../lib/api/walls-view";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { candidateCards } from "./walls-model";
import { CandidateLists } from "./walls-table";

const REV = "sha256:9f3a1c07d2be5a6b7c8d9e0f1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d";
const topo = (units: WallsUnit[]): WallsTopology => ({ as_of: "", scope: "org", window_sec: 900, units, runs: { items: [] }, hosts: [], edges: {} });
const u = (id: string, name: string, candidate?: WallsUnit["candidate"]): WallsUnit => ({ id, name, depth: 1, egress_mode: "allow_all", ...(candidate ? { candidate } : {}) });

afterEach(cleanup);

describe("walls: candidate lists", () => {
  it("shows a unit's checked and brokered counts with the approved strings, and no unit without a list", () => {
    render(
      <CandidateLists
        cards={candidateCards(topo([u("u1", "Payments", { revision: REV, listed: 412, would_deny: 9, brokered: 1300 }), u("u2", "Research")]))}
      />,
    );
    const card = screen.getByRole("region", { name: C.CANDIDATE_LIST("9f3a1c07d2be") });
    expect(card.textContent).toContain("Payments");
    expect(screen.getByText(C.CANDIDATE_CHECKED(9, 421))).toBeTruthy();
    expect(screen.getByText(C.CANDIDATE_CHECKED_SUB("412", "9"))).toBeTruthy();
    expect(screen.getByText(C.CANDIDATE_BROKERED(1300))).toBeTruthy();
    expect(screen.getByText(C.CANDIDATE_NOTE)).toBeTruthy();
    expect(screen.queryByText(C.CANDIDATE_NONE)).toBeNull();
    expect(document.querySelectorAll("[data-candidate-unit]")).toHaveLength(1);
  });

  it("shows an all-brokered unit's brokered count, never nothing seen", () => {
    render(<CandidateLists cards={candidateCards(topo([u("u1", "Research", { revision: REV, listed: 0, would_deny: 0, brokered: 57 })]))} />);
    expect(screen.getByText(C.CANDIDATE_BROKERED(57))).toBeTruthy();
    expect(screen.queryByText(C.CANDIDATE_CHECKED_LABEL)).toBeNull();
    expect(screen.queryByText(C.CANDIDATE_NONE)).toBeNull();
  });

  it("says nothing was seen only when all three counts are 0", () => {
    render(<CandidateLists cards={candidateCards(topo([u("u1", "Platform", { revision: REV, listed: 0, would_deny: 0, brokered: 0 })]))} />);
    expect(screen.getByText(C.CANDIDATE_NONE)).toBeTruthy();
    expect(screen.queryByText(C.CANDIDATE_BROKERED_LABEL)).toBeNull();
  });

  it("renders nothing when no unit has a list", () => {
    const { container } = render(<CandidateLists cards={candidateCards(topo([u("u1", "Payments")]))} />);
    expect(container.innerHTML).toBe("");
  });
});
