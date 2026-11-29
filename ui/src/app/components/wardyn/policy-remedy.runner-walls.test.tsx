/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Why card for a runner's walls and for an organisation's rules for an agent, and the ask line a caller can set:
// who owns them, who can change them, and how to ask.
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import type { PolicyRef } from "../../lib/api/health";
import { WHY_CARD } from "../../lib/why-card-copy";
import { OperatorProvider } from "./operator-context";
import { PolicyRemedy } from "./policy-remedy";

const show = (policy: PolicyRef, ask?: string) =>
  render(
    <OperatorProvider operator securityOperator={false} principal="ana@example.com">
      <PolicyRemedy policy={policy} ask={ask} />
    </OperatorProvider>,
  );
const rows = () => Object.fromEntries([...screen.getByTestId("policy-remedy").querySelectorAll("dt")].map((dt) => [dt.textContent, dt.nextElementSibling?.textContent]));
const askLine = () => screen.getByTestId("policy-remedy-ask").textContent;
const RUNNER = { source: "runner_walls", layer: "runner_walls" };

describe("PolicyRemedy: a runner's walls", () => {
  it("to the runner's owner: no Can change row and no ask line", () => {
    show({ ...RUNNER, owner: "ana@example.com" });
    expect(rows()).toEqual({ "Set by": "This runner's walls", Owner: "ana@example.com" });
    expect(askLine()).toBe("");
  });

  it("an organisation's runner: no owner, no Can change row and no ask line", () => {
    show(RUNNER);
    expect(rows()).toEqual({ "Set by": "This runner's walls", Owner: "Not listed" });
    expect(askLine()).toBe("");
  });

  it("to anyone else: the runner's owner can, and a contact line that names them", () => {
    show({ ...RUNNER, owner: "sam@example.com" });
    expect(rows()).toEqual({ "Set by": "This runner's walls", Owner: "sam@example.com", "Can change": "Not from here. The runner's owner can." });
    expect(askLine()).toBe("No way to ask is listed. Contact sam@example.com directly.");
  });
});

describe("PolicyRemedy: an organisation's rules for an agent", () => {
  it("names the agent, lists no owner, says a security admin can change them, and has no ask line", () => {
    show({ source: "agent_rules", layer: "agent_rules", name: "Release agent" });
    expect(rows()).toEqual({ "Set by": "Your organisation's rules for Release agent", Owner: "Not listed", "Can change": "A security admin can change them." });
    expect(askLine()).toBe("");
  });
});

describe("PolicyRemedy: the ask prop", () => {
  const BOUNDARY = { source: "deployment", layer: "deployment", owner: "Security team", request_url: "https://example.com/ask" };

  it("without it, the boundary's contact is the ask line, as on every other surface", () => {
    show(BOUNDARY);
    expect(screen.getByRole("link", { name: /Request access/ })).toHaveAttribute("href", "https://example.com/ask");
  });

  it("replaces the contact with the caller's line", () => {
    show(BOUNDARY, WHY_CARD.ASK_BOUNDARY);
    expect(askLine()).toBe("Ask a security admin to change the boundary.");
    expect(screen.queryByRole("link")).toBeNull();
  });
});
