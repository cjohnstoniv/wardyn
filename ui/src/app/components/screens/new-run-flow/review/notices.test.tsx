/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { RUN_WAIT } from "../../../../lib/runner-pool-refusals";
import { SCENARIO_PREFLIGHT } from "../../../../lib/new-run-fixtures/scenarios/preflight";
import type { AppliedResources } from "../../../../lib/types/new-run-contract";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import type { UngovernedNotice } from "../../../../lib/types/policy-preview";
import { Notices } from "./notices";

afterEach(cleanup);

const narrowedBy = (over: Partial<AppliedResources["cpu_millis"]>): AppliedResources => ({
  cpu_millis: { requested: 16000, applied: 8000, capped: true, ...over },
  memory_mib: { requested: 16384, applied: 8192, capped: true, ...over },
});

describe("Review notices", () => {
  it("names the server's own sentence when the pool is at its limit", () => {
    const full = SCENARIO_PREFLIGHT.full;
    render(<Notices poolName="CI jobs" slots={full.runner_pool_slots} applied={full.resources_applied} askedByYou={false} />);
    expect(screen.getByText(RUN_WAIT.AT_CAPACITY("CI jobs", 40))).toBeInTheDocument();
  });

  it("does not say a pool with a free slot is at its limit", () => {
    const { rerender } = render(<Notices poolName="General" slots={{ used: 1, max: 2, waiting: 1, verdict: "waits" }} askedByYou={false} />);
    expect(screen.getByText(NR_REVIEW.QUEUE_AHEAD("General"))).toBeInTheDocument();
    expect(screen.queryByText(RUN_WAIT.AT_CAPACITY("General", 2))).toBeNull();
    rerender(<Notices poolName="General" slots={{ used: 1, max: 2, waiting: 0, verdict: "waits" }} askedByYou={false} />);
    expect(screen.getByText(RUN_WAIT.RUNNERS_AT_CAPACITY("General"))).toBeInTheDocument();
  });

  it("stays quiet when the run starts now or the pool has no limit", () => {
    const { container, rerender } = render(<Notices poolName="General" slots={{ used: 6, max: 10, waiting: 0, verdict: "starts_now" }} askedByYou={false} />);
    expect(container).toBeEmptyDOMElement();
    rerender(<Notices poolName="General" slots={{ used: 6, waiting: 2, verdict: "waits" }} askedByYou={false} />);
    expect(container).toBeEmptyDOMElement();
  });

  it.each([
    ["the ceiling", { source: "governance", source_name: "Platform team" } as const, NR_REVIEW.NARROWED_BY("Platform team"), NR_REVIEW.NARROWED_TAIL_CEILING],
    ["the pool", { source: "pool", source_name: "CI jobs" } as const, NR_REVIEW.NARROWED_BY("CI jobs"), NR_REVIEW.NARROWED_TAIL_POOL("CI jobs")],
    ["the server", { source: "deployment" } as const, undefined, NR_REVIEW.NARROWED_TAIL_SERVER],
    ["the runners", { source: "runner" } as const, undefined, NR_REVIEW.NARROWED_TAIL_RUNNERS],
  ])("says what narrowed the request: %s", (_name, source, title, tail) => {
    render(<Notices poolName="General" applied={narrowedBy(source)} askedByYou />);
    if (title) expect(screen.getByText(title)).toBeInTheDocument();
    else expect(screen.queryByText(/was narrowed by/)).toBeNull();
    expect(screen.getByText("16 CPU · 16,384 MiB").tagName).toBe("S");
    expect(screen.getByText(`${NR_REVIEW.NARROWED_APPLIES("8 CPU · 8,192 MiB")} ${tail}`)).toBeInTheDocument();
    expect(screen.getByText((_t, el) => el?.tagName === "P" && el.textContent === `16 CPU · 16,384 MiB · ${NR_REVIEW.PROV_ADDED}`)).toBeInTheDocument();
  });

  it("shows the ask as the person's only when they set it, and nothing for a size that was not cut", () => {
    const { container, rerender } = render(<Notices poolName="General" applied={narrowedBy({ source: "governance", source_name: "Platform team" })} askedByYou={false} />);
    expect(screen.queryByText(NR_REVIEW.PROV_ADDED, { exact: false })).toBeNull();
    rerender(<Notices poolName="General" applied={SCENARIO_PREFLIGHT.member.resources_applied} askedByYou />);
    expect(container).toBeEmptyDOMElement();
  });

  it("gives one notice per source when CPU and memory were cut by different limits", () => {
    const applied: AppliedResources = {
      cpu_millis: { requested: 16000, applied: 8000, capped: true, source: "governance", source_name: "Platform team" },
      memory_mib: { requested: 16384, applied: 8192, capped: true, source: "pool", source_name: "General" },
    };
    render(<Notices poolName="General" applied={applied} askedByYou />);
    expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
    expect(screen.getByText(NR_REVIEW.NARROWED_BY("General"))).toBeInTheDocument();
  });

  it("shows each server warning as its own notice, as written, and drops the resources-capped line when the narrowed notice says it", () => {
    const warn = ["inline_policy: allowed_domains narrowed by your ceiling", "resources capped to operator maximum"];
    render(<Notices poolName="General" applied={narrowedBy({ source: "governance", source_name: "Platform team" })} askedByYou={false} warnings={warn} />);
    expect(screen.getByText(warn[0])).toBeInTheDocument();
    expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
    expect(screen.queryByText(warn[1])).toBeNull();
  });

  describe("the shared resources-capped line (DR-0263)", () => {
    const line = "resources capped to operator maximum";
    const cpuOnly: AppliedResources = {
      cpu_millis: { requested: 16000, applied: 8000, capped: true, source: "governance", source_name: "Platform team" },
      memory_mib: { requested: 4096, applied: 4096 },
    };
    const memoryOnly: AppliedResources = {
      cpu_millis: { requested: 2000, applied: 2000 },
      memory_mib: { requested: 16384, applied: 8192, capped: true, source: "pool", source_name: "General" },
    };

    it.each([["CPU only", cpuOnly], ["memory only", memoryOnly]])("is said once, by the narrowed notice, when only %s was cut", (_name, applied) => {
      render(<Notices poolName="General" applied={applied} askedByYou={false} warnings={[line]} />);
      expect(screen.queryByText(line)).toBeNull();
    });

    it("stays beside the narrowed notice when the process limit was cut too (CPU + PIDs)", () => {
      const withPids: AppliedResources = { ...cpuOnly, pids_limit: { requested: 4096, applied: 256, capped: true, source: "governance", source_name: "Platform team" } };
      render(<Notices poolName="General" applied={withPids} askedByYou={false} warnings={[line]} />);
      expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
      expect(screen.getByText(line)).toBeInTheDocument();
    });

    it("is not kept by a process limit that was not cut", () => {
      const uncut: AppliedResources = { ...cpuOnly, pids_limit: { requested: 64, applied: 64 } };
      render(<Notices poolName="General" applied={uncut} askedByYou={false} warnings={[line]} />);
      expect(screen.queryByText(line)).toBeNull();
    });

    it("stays beside the narrowed notice when the main drive was cut too (CPU + disk)", () => {
      render(<Notices poolName="General" applied={cpuOnly} askedByYou={false} warnings={[line]} diskCut />);
      expect(screen.getByText(NR_REVIEW.NARROWED_BY("Platform team"))).toBeInTheDocument();
      expect(screen.getByText(line)).toBeInTheDocument();
    });
  });

  it("shows the resources-capped line when no CPU or memory cut is rendered (a pids or disk cut)", () => {
    render(<Notices askedByYou={false} warnings={["resources capped to operator maximum"]} />);
    expect(screen.getByText("resources capped to operator maximum")).toBeInTheDocument();
  });

  it("keeps two identical warnings from two sources", () => {
    render(<Notices askedByYou={false} warnings={["same", "same"]} />);
    expect(screen.getAllByText("same")).toHaveLength(2);
  });

  it("shows no warnings notice when there are none", () => {
    const { container } = render(<Notices askedByYou={false} warnings={[]} />);
    expect(container).toBeEmptyDOMElement();
  });

  it("says a host the ceiling dropped in the ceiling's words (FUG-L749 N3)", () => {
    render(<Notices askedByYou={false} warnings={["dropped 1 egress domain(s) not in operator allowlist: pastebin.com", 'confinement raised from "CC1" to operator minimum "CC2"']} />);
    expect(screen.getByText(NR_REVIEW.DROPPED_HOST_ONE("pastebin.com"))).toBeInTheDocument();
    expect(screen.getByText('confinement raised from "CC1" to operator minimum "CC2"')).toBeInTheDocument();
  });
});

// Mock packet rc.6 §5a: a drop warning whose policy publishes a way to ask names the policy and the ask under it.
describe("the policy under a drop warning", () => {
  const drop = "dropped 1 egress domain(s) not in operator allowlist: registry.npmjs.org";
  const unit = { source: "unit", name: "Payments platform", owner: "Platform Security", request_url: "https://example.com/access", layer: "unit" };

  it("names the unit and its owner's request link, keyed by the warning's own index", () => {
    render(
      <Notices poolName="General" askedByYou={false} warnings={["resources capped to operator maximum", drop]}
        warningContext={[{ warning_index: 1, kind: "egress_policy_drop", policy: unit }]} />,
    );
    expect(screen.getByText(NR_REVIEW.DROPPED_HOST_ONE("registry.npmjs.org"))).toBeInTheDocument();
    expect(screen.getByTestId("drop-warning-policy")).toHaveTextContent(NR_REVIEW.POLICY_CONTEXT("Payments platform"));
    expect(screen.getByTestId("policy-remedy")).toHaveTextContent("Owned by Platform Security · Request access");
    expect(screen.queryByText(/Set by/)).toBeNull();
  });

  it("names the deployment ceiling and its request text", () => {
    render(
      <Notices poolName="General" askedByYou={false} warnings={[drop]}
        warningContext={[{ warning_index: 0, kind: "egress_policy_drop", policy: { source: "deployment", request_text: "Ask in #wardyn-access" } }]} />,
    );
    expect(screen.getByTestId("drop-warning-policy")).toHaveTextContent(NR_REVIEW.POLICY_CONTEXT_DEPLOYMENT);
    expect(screen.getByTestId("policy-remedy")).toHaveTextContent("Ask in #wardyn-access");
  });

  it("leaves the warning as it is when the policy publishes no way to ask, or the context is for another warning", () => {
    const { rerender } = render(
      <Notices poolName="General" askedByYou={false} warnings={[drop]}
        warningContext={[{ warning_index: 0, kind: "egress_policy_drop", policy: { source: "unit", name: "Infra", owner: "Infra team" } }]} />,
    );
    expect(screen.queryByTestId("drop-warning-policy")).toBeNull();
    rerender(<Notices poolName="General" askedByYou={false} warnings={[drop]} warningContext={[{ warning_index: 3, kind: "egress_policy_drop", policy: unit }]} />);
    expect(screen.queryByTestId("drop-warning-policy")).toBeNull();
    expect(screen.getByText(NR_REVIEW.DROPPED_HOST_ONE("registry.npmjs.org"))).toBeInTheDocument();
  });

  describe("the walls' host warning", () => {
    const warn = ["your walls narrowed allowed_domains", "your walls narrowed denied_domains"];

    it("is left to the Access group's leave-out line when one is drawn (a host the person added)", () => {
      const { container } = render(<Notices askedByYou={false} warnings={warn} wallsLeftOut={["allowed_domains", "denied_domains"]} />);
      expect(container).toBeEmptyDOMElement();
    });

    it("drops only the list a leave-out line speaks for, and keeps the other's warning", () => {
      render(<Notices askedByYou={false} warnings={warn} wallsLeftOut={["denied_domains"]} />);
      expect(screen.getByText("Your walls narrowed allowed hosts.")).toBeInTheDocument();
      expect(screen.queryByText("Your walls narrowed blocked hosts.")).toBeNull();
    });

    it("stays a notice when no leave-out line is drawn (a base-policy host the walls cut)", () => {
      render(<Notices askedByYou={false} warnings={warn} />);
      expect(screen.getByText("Your walls narrowed allowed hosts.")).toBeInTheDocument();
      expect(screen.getByText("Your walls narrowed blocked hosts.")).toBeInTheDocument();
    });
  });

  describe("the ungoverned admin run line", () => {
    const text = (u: UngovernedNotice) => {
      const { container } = render(<Notices askedByYou={false} ungoverned={u} />);
      return container.textContent;
    };
    it("names the unit and joins at most three limits", () => {
      expect(text({ unit: "Contractors", limits: ["2 CPUs", "4 GiB of memory", "3 runs at once"] })).toBe(
        "This admin run bypasses member limits. As a member, Contractors would limit this run to 2 CPUs, 4 GiB of memory, and 3 runs at once.",
      );
    });
    it("joins one and two limits without a comma", () => {
      cleanup();
      expect(text({ unit: "U", limits: ["no web apps"] })).toContain("to no web apps.");
      cleanup();
      expect(text({ unit: "U", limits: ["2 CPUs", "no web apps"] })).toContain("to 2 CPUs and no web apps.");
    });
    it("says and more only when the server reports further limits", () => {
      expect(text({ unit: "U", limits: ["a", "b", "c"] })).not.toContain("and more");
      cleanup();
      expect(text({ unit: "U", limits: ["a", "b", "c"], more: true })).toContain("to a, b, c, and more.");
    });
    it.each([
      ["no person", { no_person: true }, NR_REVIEW.ADMIN_BYPASS_NO_PERSON],
      ["no member profile", { no_unit: true }, NR_REVIEW.ADMIN_BYPASS_NO_PROFILE],
      ["the comparison failed", { unavailable: true }, NR_REVIEW.ADMIN_BYPASS_UNAVAILABLE],
      ["a block with no unit", {}, NR_REVIEW.ADMIN_BYPASS_UNAVAILABLE],
      ["a unit with no headline limit", { unit: "U" }, NR_REVIEW.ADMIN_BYPASS_NO_LIMITS],
    ])("says the whole sentence for %s, never a blank unit or 'no limits'", (_n, u, want) => {
      const got = text(u);
      expect(got).toBe(want);
      expect(got).not.toMatch(/no limits|undefined|would limit this run to \./i);
    });
    it("draws nothing for a governed caller", () => {
      const { container } = render(<Notices askedByYou={false} />);
      expect(container).toBeEmptyDOMElement();
    });
  });
});
