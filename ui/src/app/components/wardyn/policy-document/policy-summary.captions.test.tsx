/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Summary's source captions: "<field label>: changed by <source>.". One label per field of types.RunPolicySpec, no
// two alike, so two fields a preset changed read as two captions.
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import type { RunPolicySpec } from "../../../lib/types";
import { CAPTION_LABEL, SUMMARY } from "../../screens/run-detail/policy-tab-copy";
import { PolicySummary } from "./policy-summary";
import { POLICY_DOCUMENT } from "../copy/policy-document";

afterEach(cleanup);

const captions = () => [...document.querySelectorAll("p")].map((p) => p.textContent ?? "").filter((t) => t.includes(": changed by "));
const SEALED = "the Sealed wall preset";

// The json names of `RunPolicySpec`'s fields: the struct's own closing brace is the one at column 0.
function runPolicySpecFields(go: string): string[] {
  const body = /type RunPolicySpec struct \{\n([\s\S]*?)\n\}\n/.exec(go)?.[1] ?? "";
  return [...body.matchAll(/`json:"([a-z0-9_]+)[,"]/g)].map((m) => m[1]);
}

describe("CAPTION_LABEL", () => {
  it("has a label for every json field of types.RunPolicySpec", () => {
    const go = readFileSync(join(__dirname, "../../../../../../internal/types/policy.go"), "utf8");
    const fields = runPolicySpecFields(go);
    // The struct is read, not assumed: the first and the last of its fields are there.
    expect(fields).toContain("allowed_domains");
    expect(fields).toContain("local_folders");
    expect(fields.length).toBeGreaterThan(20);
    expect(fields.filter((f) => !(f in CAPTION_LABEL))).toEqual([]);
  });

  it("reads a field whose json name has a digit, and stops at the struct's closing brace", () => {
    const fake = "type RunPolicySpec struct {\n\tA string `json:\"allowed_domains\"`\n\tS3 string `json:\"s3_bucket,omitempty\"`\n}\n\ntype Other struct {\n\tY int `json:\"other\"`\n}\n";
    expect(runPolicySpecFields(fake)).toEqual(["allowed_domains", "s3_bucket"]);
  });

  it("gives no two fields the same label", () => {
    expect(new Set(Object.values(CAPTION_LABEL)).size).toBe(Object.keys(CAPTION_LABEL).length);
  });
});

describe("PolicySummary: captions", () => {
  it("a preset that changed allow_all_egress and allowed_domains gets two captions that differ", () => {
    render(
      <PolicySummary
        spec={{ allowed_domains: ["docs.example.com"] } as unknown as RunPolicySpec}
        notes={{ sources: new Map([["allow_all_egress", SEALED], ["allowed_domains", SEALED]]) }}
      />,
    );
    expect(captions()).toEqual([`Allowed hosts: changed by ${SEALED}.`, `Allow-all egress: changed by ${SEALED}.`]);
  });

  it("the resources field has one caption under Limits, whichever sizes it sets", () => {
    render(
      <PolicySummary
        spec={{ resources: { cpu_millis: 2000, memory_mib: 4096, pids_limit: 512, disk_mib: 10240 } } as unknown as RunPolicySpec}
        notes={{ sources: new Map([["resources", SEALED]]) }}
      />,
    );
    expect(captions()).toEqual([`Resources: changed by ${SEALED}.`]);
    expect(within(screen.getByRole("heading", { name: "Limits", level: 3 }).parentElement!).getByText(`Resources: changed by ${SEALED}.`)).toBeInTheDocument();
  });

  it("GitHub and Azure DevOps access both from a preset: both captions under Tools and pushes, after Pushes, none under Other settings", () => {
    render(
      <PolicySummary
        spec={{ github_capabilities: ["code_read"], azure_devops_capabilities: ["code_read"], git_push_any_branch: false } as unknown as RunPolicySpec}
        notes={{ sources: new Map([["azure_devops_capabilities", SEALED], ["github_capabilities", SEALED]]) }}
      />,
    );
    expect(captions()).toEqual([`Azure DevOps access: changed by ${SEALED}.`, `GitHub access: changed by ${SEALED}.`]);
    const tools = screen.getByRole("heading", { name: SUMMARY.tools, level: 3 }).parentElement!;
    const pushes = within(tools).getByText("Pushes", { selector: "dt" });
    for (const c of captions()) expect(pushes.compareDocumentPosition(within(tools).getByText(c)) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("with no Pushes row to read github_capabilities, its caption stays with the raw row that shows the list", () => {
    render(
      <PolicySummary spec={{ github_capabilities: ["code_read", "code_write"] } as unknown as RunPolicySpec} notes={{ sources: new Map([["github_capabilities", SEALED]]) }} />,
    );
    const other = screen.getByRole("heading", { name: POLICY_DOCUMENT.OTHER_SETTINGS, level: 3 }).parentElement!;
    expect(within(other).getByText("github_capabilities", { selector: "dt" })).toBeInTheDocument();
    expect(within(other).getByText(`GitHub access: changed by ${SEALED}.`)).toBeInTheDocument();
  });

  it("names a field with no row of its own in the group of the row it drives, with its own word", () => {
    render(
      <PolicySummary
        spec={{ first_use_approval: "always_deny", first_use_hold_seconds: 45 } as unknown as RunPolicySpec}
        notes={{ sources: new Map([["first_use_approval", SEALED], ["first_use_hold_seconds", SEALED]]) }}
      />,
    );
    expect(captions()).toEqual([`Any other host: changed by ${SEALED}.`, `Hold time for any other host: changed by ${SEALED}.`]);
  });

  it("names the local folders under their group, and keeps each wall's own layer chip on its own wall", () => {
    render(
      <PolicySummary
        spec={{ local_folders: { max_push_mib: 512, max_pull_mib: 256 } } as unknown as RunPolicySpec}
        facts={{ localFolderLayers: { max_push_mib: { layer: "boundary" }, max_pull_mib: { layer: "unit", name: "Platform" } } }}
        notes={{ sources: new Map([["local_folders", "this runner's walls"]]) }}
      />,
    );
    expect(captions()).toEqual(["Folders from your computer: changed by this runner's walls."]);
    const files = screen.getByRole("heading", { name: SUMMARY.files, level: 3 }).parentElement!;
    expect(within(files).getByText("Wardyn boundary").closest("li")).toHaveTextContent("Sends up to 512.0 MB per session");
    expect(within(files).getByText("Platform walls").closest("li")).toHaveTextContent("Brings back up to 256.0 MB per session");
  });

  it("draws no caption for a field the summary shows no row for", () => {
    render(<PolicySummary spec={{ allowed_domains: ["a.example.com"] } as unknown as RunPolicySpec} notes={{ sources: new Map([["max_holds", SEALED]]) }} />);
    expect(captions()).toEqual([]);
  });
});
