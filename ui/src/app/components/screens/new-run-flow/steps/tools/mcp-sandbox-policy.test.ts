/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The policy editor's value: what each choice sends, what a stored policy reads back as, and the clamp warnings.
import { describe, expect, it } from "vitest";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import { DEFAULT_POLICY, clampWarnings, policyDraftOf, policyOf, widens } from "./mcp-sandbox-policy";

const HOSTS = ["docs.example.com", "api.example.com"];

describe("the policy an MCP server's sandbox gets", () => {
  it("Same as the run sends only its mode", () => {
    expect(policyOf(DEFAULT_POLICY, HOSTS)).toEqual({ mode: "same" });
  });

  it("Narrower keeps only declared hosts it was given, with open egress off, and sends methods only when some are off", () => {
    const d = { ...DEFAULT_POLICY, mode: "narrower" as const, picked: ["docs.example.com", "other.example.com"] };
    expect(policyOf(d, HOSTS)).toEqual({ mode: "narrower", overlay: { allowed_domains: ["docs.example.com"], allow_all_egress: false } });
    expect(policyOf({ ...d, methods: ["GET"] }, HOSTS).overlay?.allowed_methods).toEqual(["GET"]);
  });

  it("Its own policy sends the declared hosts and the size in milli-CPU and MiB, never a hold", () => {
    const p = policyOf({ ...DEFAULT_POLICY, mode: "own", cpu: "0.25", memoryMiB: "256" }, HOSTS);
    expect(p).toEqual({ mode: "own", spec: { allowed_domains: HOSTS, first_use_approval: "always_deny", min_confinement_class: "CC1", resources: { cpu_millis: 250, memory_mib: 256 } } });
  });

  it.each([
    ["same", false],
    ["narrower", true],
    ["own", false],
  ] as const)("Any host widens only under Narrower: %s", (mode, want) => {
    expect(widens({ ...DEFAULT_POLICY, mode, anyHost: true })).toBe(want);
    expect(widens({ ...DEFAULT_POLICY, mode, anyHost: false })).toBe(false);
  });

  it("reads a stored policy back into the editor", () => {
    expect(policyDraftOf(undefined, HOSTS).mode).toBe("same");
    const narrower = policyDraftOf({ mode: "narrower", overlay: { allowed_domains: ["docs.example.com"], allow_all_egress: false } }, HOSTS);
    expect(narrower).toMatchObject({ mode: "narrower", picked: ["docs.example.com"], anyHost: false });
    const own = policyDraftOf({ mode: "own", spec: { allowed_domains: HOSTS, first_use_approval: "always_deny", min_confinement_class: "CC1", resources: { cpu_millis: 250, memory_mib: 256 } } }, HOSTS);
    expect(own).toMatchObject({ mode: "own", cpu: "0.25", memoryMiB: "256" });
  });
});

describe("the clamp warnings of Its own policy", () => {
  const own = { ...DEFAULT_POLICY, mode: "own" as const, cpu: "0.5", memoryMiB: "512" };
  it("name each host outside the limits and each size above them", () => {
    expect(clampWarnings(own, ["api.other.example.com"], { cpuMillis: 250, memoryMiB: 256 })).toEqual([
      NR_TOOLS.MCP_CLAMP_HOST("api.other.example.com"),
      NR_TOOLS.MCP_CLAMP_CPU("0.25"),
      NR_TOOLS.MCP_CLAMP_MEMORY(256),
    ]);
  });
  it("say nothing within the limits, with no limits known, or under another choice", () => {
    expect(clampWarnings(own, [], { cpuMillis: 500, memoryMiB: 512 })).toEqual([]);
    expect(clampWarnings(own)).toEqual([]);
    expect(clampWarnings({ ...own, mode: "narrower" }, ["x.example.com"], { cpuMillis: 1 })).toEqual([]);
  });
});
