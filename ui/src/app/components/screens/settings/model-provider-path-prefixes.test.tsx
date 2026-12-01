/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The path prefix rows: add, remove, the cap at eight, each row's inline message, and what a save writes.
import * as React from "react";
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../test/set-field";
import { PROVIDER_EDITOR as E } from "../../../lib/model-providers-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { addressChanged, draftFrom, providerFrom, refusedField } from "./model-provider-draft";
import { PathPrefixes, prefixProblem } from "./model-provider-path-prefixes";

const BASE = "https://gw.example/inference";

function Harness({ start = [], baseUrl = BASE, invalid }: { start?: string[]; baseUrl?: string; invalid?: boolean }) {
  const [rows, setRows] = React.useState<string[]>(start);
  return (
    <>
      <PathPrefixes rows={rows} baseUrl={baseUrl} onChange={setRows} invalid={invalid} />
      <output data-testid="rows">{JSON.stringify(rows)}</output>
    </>
  );
}
const rows = () => JSON.parse(screen.getByTestId("rows").textContent ?? "[]") as string[];

describe("PathPrefixes", () => {
  it("starts empty: the label, the hint and an enabled Add path", () => {
    render(<Harness />);
    expect(screen.getByText(E.PREFIXES_LABEL)).toBeInTheDocument();
    expect(screen.getByText(E.PREFIXES_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.PREFIXES_ADD })).toBeEnabled();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("adds a row, takes a path, and removes it again", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: E.PREFIXES_ADD }));
    setField(screen.getByRole("textbox", { name: "Path 1" }), "/deployments");
    expect(rows()).toEqual(["/deployments"]);
    await user.click(screen.getByRole("button", { name: E.PREFIXES_REMOVE }));
    expect(rows()).toEqual([]);
  });

  it("at eight rows Add path is disabled, with the cap beside it", () => {
    render(<Harness start={Array.from({ length: 8 }, (_, i) => `/p${i}`)} />);
    expect(screen.getByRole("button", { name: E.PREFIXES_ADD })).toBeDisabled();
    expect(screen.getByText(E.PREFIXES_CAP)).toBeInTheDocument();
  });

  it("says under a row what the server would refuse, and marks the field", () => {
    render(<Harness start={["/deployments", "/deployments/../admin"]} />);
    const bad = screen.getByRole("textbox", { name: "Path 2" });
    expect(bad).toHaveAttribute("aria-invalid", "true");
    expect(bad).toHaveAccessibleDescription(E.PREFIX_NOT_CLEAN);
    expect(screen.getByRole("textbox", { name: "Path 1" })).not.toHaveAttribute("aria-invalid");
  });

  it("marks every row when the server's refusal named the list", () => {
    render(<Harness start={["/deployments"]} invalid />);
    expect(screen.getByRole("textbox", { name: "Path 1" })).toHaveAttribute("aria-invalid", "true");
  });
});

describe("prefixProblem", () => {
  const at = (list: string[], i = list.length - 1, base = BASE) => prefixProblem(list, i, base);
  it("accepts a plain path beside the base URL's, and says nothing for an empty row", () => {
    expect(at(["/deployments"])).toBeNull();
    expect(at(["/deployments/"])).toBeNull();
    expect(at(["/inferencex"])).toBeNull();
    expect(at([""])).toBeNull();
  });
  it("refuses what is not a plain path", () => {
    for (const p of ["deployments", "https://gw.example/deployments", "/a?x=1", "/a#f", "/a%2e%2e", "/a\\b", "/a b", "/a;v=1", "/", " / ", "/déployments", "/a!b", "/a(b)"]) {
      expect(at([p])).toBe(E.PREFIX_NOT_PATH);
    }
  });
  it("refuses an empty, . or .. segment", () => {
    for (const p of ["//other/x", "/a/../b", "/./a", "/a//b", "/deployments//", "//"]) expect(at([p])).toBe(E.PREFIX_NOT_CLEAN);
  });
  it("refuses a path that overlaps the base URL's path, and every path when the base URL has none", () => {
    expect(at(["/inference"])).toBe(E.PREFIX_IN_BASE);
    expect(at(["/inference/v2"])).toBe(E.PREFIX_IN_BASE);
    expect(at(["/deployments"], 0, "https://gw.example/api/inference")).toBeNull();
    expect(at(["/api"], 0, "https://gw.example/api/inference")).toBe(E.PREFIX_IN_BASE);
    expect(at(["/deployments"], 0, "https://gw.example")).toBe(E.PREFIX_BASE_ROOT);
  });
  it("refuses a duplicate or a path inside an earlier one, on whole segments", () => {
    expect(at(["/deployments", "/deployments/"])).toBe(E.PREFIX_DUPLICATE);
    expect(at(["/deployments", "/deployments/app"])).toBe(E.PREFIX_DUPLICATE);
    expect(at(["/deployments", "/deploymentsX"])).toBeNull();
  });
});

describe("path prefixes: the record a save writes and the address rule", () => {
  const stored = (path_prefixes?: string[]): ModelProvider => ({
    id: "gw",
    kind: "custom_endpoint",
    base_url: BASE,
    harnesses: [{ harness: "codex-cli", path: "/v1" }],
    path_prefixes,
  });
  const HARNESSES = [{ id: "codex-cli", display: "Codex CLI" }];

  it("sends each row as typed, trimmed, with blank rows dropped and no key when none is left", () => {
    const d = draftFrom(stored(["/deployments"]), HARNESSES);
    expect(d.prefixes).toEqual(["/deployments"]);
    expect(providerFrom({ ...d, prefixes: [" /deployments/ ", "", "  ", "/batch"] }, stored(), []).path_prefixes).toEqual(["/deployments/", "/batch"]);
    expect("path_prefixes" in JSON.parse(JSON.stringify(providerFrom({ ...d, prefixes: [""] }, stored(["/x"]), [])))).toBe(false);
  });

  it("editing the last prefix to the root, or to repeated trailing slashes, is refused and sent, never saved as no list", async () => {
    const user = userEvent.setup();
    render(<Harness start={["/deployments"]} />);
    const row = screen.getByRole("textbox", { name: "Path 1" });
    for (const [typed, problem] of [
      ["/", E.PREFIX_NOT_PATH],
      ["/deployments//", E.PREFIX_NOT_CLEAN],
    ] as const) {
      await user.clear(row);
      setField(row, typed);
      expect(row).toHaveAttribute("aria-invalid", "true");
      expect(row).toHaveAccessibleDescription(problem);
      const sent = providerFrom({ ...draftFrom(stored(["/deployments"]), HARNESSES), prefixes: rows() }, stored(["/deployments"]), []);
      expect(sent.path_prefixes).toEqual([typed]);
    }
  });

  it("a refusal about the path rows never outlines Base URL, though it names base_url's path", () => {
    expect(refusedField(`invalid model providers: model_providers: "gw": path_prefixes[0] "/inference" overlaps base_url's path "/inference"`)).toBeNull();
    expect(refusedField(`invalid model providers: model_providers: "gw": base_url must be https`)).toBe("base_url");
  });

  it("a prefix edit is an address change; the same list normalised is not", () => {
    expect(addressChanged(stored(["/deployments"]), stored(["/deployments", "/batch"]))).toBe(true);
    expect(addressChanged(stored(["/deployments"]), stored())).toBe(true);
    expect(addressChanged(stored(["/deployments"]), stored(["/deployments/"]))).toBe(false);
    expect(addressChanged(stored(), stored([]))).toBe(false);
    expect(addressChanged(stored(["/deployments", "/batch"]), stored(["/batch", "/deployments"]))).toBe(false);
  });
});
