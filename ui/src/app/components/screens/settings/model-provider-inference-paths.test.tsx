/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The inference path rows: add, remove, the cap at sixteen, the group refusal mark, and what a save writes.
import * as React from "react";
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../test/set-field";
import { PROVIDER_EDITOR as E } from "../../../lib/model-providers-copy";
import type { InferencePath, ModelProvider } from "../../../lib/types/site";
import { draftFrom, providerFrom, refusedField } from "./model-provider-draft";
import { INFERENCE_SHAPES, InferencePaths } from "./model-provider-inference-paths";

function Harness({ start = [], invalid }: { start?: InferencePath[]; invalid?: boolean }) {
  const [rows, setRows] = React.useState<InferencePath[]>(start);
  return (
    <>
      <InferencePaths rows={rows} onChange={setRows} invalid={invalid} />
      <output data-testid="rows">{JSON.stringify(rows)}</output>
    </>
  );
}
const rows = () => JSON.parse(screen.getByTestId("rows").textContent ?? "[]") as InferencePath[];

describe("InferencePaths", () => {
  it("starts empty: the label, the one hint and an enabled Add inference path, with no cap sentence", () => {
    render(<Harness />);
    expect(screen.getByText(E.INFERENCE_LABEL)).toBeInTheDocument();
    expect(screen.getByText(E.INFERENCE_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: E.INFERENCE_ADD })).toBeEnabled();
    expect(screen.queryByText(E.INFERENCE_CAP)).toBeNull();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("adds a row with the four formats on offer, edits it, and removes it by its own name", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: E.INFERENCE_ADD }));
    await user.click(screen.getByRole("button", { name: E.INFERENCE_ADD }));
    setField(screen.getByRole("textbox", { name: "Inference path 1" }), "/inference/{deployment}/infer");
    await user.selectOptions(screen.getByRole("combobox", { name: "Usage format 1" }), "anthropic_messages");
    expect(rows()).toEqual([
      { path: "/inference/{deployment}/infer", shape: "anthropic_messages" },
      { path: "", shape: "openai_chat" },
    ]);
    expect(screen.getAllByRole("option").map((o) => o.textContent)).toEqual([...INFERENCE_SHAPES, ...INFERENCE_SHAPES]);
    await user.click(screen.getByRole("button", { name: "Remove inference path 1" }));
    expect(rows()).toEqual([{ path: "", shape: "openai_chat" }]);
  });

  it("at sixteen rows Add is disabled and the cap shows once", () => {
    render(<Harness start={Array.from({ length: 16 }, (_, i) => ({ path: `/p${i}`, shape: "openai_chat" }))} />);
    expect(screen.getByRole("button", { name: E.INFERENCE_ADD })).toBeDisabled();
    expect(screen.getAllByText(E.INFERENCE_CAP)).toHaveLength(1);
  });

  it("a refusal marks the group, not the rows", () => {
    render(<Harness start={[{ path: "/a/b", shape: "ollama" }]} invalid />);
    expect(screen.getByRole("group", { name: E.INFERENCE_LABEL })).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByRole("textbox", { name: "Inference path 1" })).not.toHaveAttribute("aria-invalid");
  });
});

describe("inference paths: the record a save writes", () => {
  const stored = (o: Partial<ModelProvider> = {}): ModelProvider => ({
    id: "gw",
    kind: "custom_endpoint",
    base_url: "https://gw.example/v1",
    harnesses: [{ harness: "codex-cli", path: "/v1" }],
    ...o,
  });
  const HARNESSES = [{ id: "codex-cli", display: "Codex CLI" }];
  const IP = [{ path: "/inference/{deployment}/infer", shape: "openai_chat" }];

  it("reads the stored rows, sends them trimmed with blank rows dropped, and no key when none is left", () => {
    const d = draftFrom(stored({ inference_paths: IP }), HARNESSES);
    expect(d.inferencePaths).toEqual(IP);
    expect(providerFrom({ ...d, inferencePaths: [{ path: " /a/b ", shape: "ollama" }, { path: " ", shape: "ollama" }] }, stored(), []).inference_paths).toEqual([{ path: "/a/b", shape: "ollama" }]);
    expect("inference_paths" in JSON.parse(JSON.stringify(providerFrom({ ...d, inferencePaths: [] }, stored({ inference_paths: IP }), [])))).toBe(false);
  });

  it("editing the name keeps the stored inference_paths", () => {
    const base = stored({ inference_paths: IP });
    const d = draftFrom(base, HARNESSES);
    expect(providerFrom({ ...d, name: "Renamed" }, base, []).inference_paths).toEqual(IP);
  });

  it("an Anthropic key with a gateway address keeps them, and none is sent with no address", () => {
    const base = stored({ kind: "anthropic_api_key", inference_paths: IP });
    const d = draftFrom(base, HARNESSES);
    expect(providerFrom(d, base, []).inference_paths).toEqual(IP);
    expect(providerFrom({ ...d, baseUrl: "" }, base, []).inference_paths).toBeUndefined();
  });

  it("a subscription gateway or a local model with a base_url keeps its stored paths through a rename", () => {
    for (const kind of ["anthropic_subscription", "local_model"] as const) {
      const base = stored({ kind, inference_paths: IP });
      const d = draftFrom(base, HARNESSES);
      const sent = providerFrom({ ...d, name: "Renamed" }, base, []);
      expect(sent.inference_paths, kind).toEqual(IP);
      expect(JSON.parse(JSON.stringify(sent)).inference_paths, kind).toEqual(IP);
      expect(providerFrom({ ...d, baseUrl: "" }, base, []).inference_paths, kind).toBeUndefined();
    }
  });

  it("deleting every row where the rows are shown clears the list", () => {
    const base = stored({ inference_paths: IP });
    expect(providerFrom({ ...draftFrom(base, HARNESSES), inferencePaths: [] }, base, []).inference_paths).toBeUndefined();
  });

  it("a refusal about the path rows never outlines Base URL, though it names base_url", () => {
    expect(refusedField(`invalid model providers: model_providers: "gw": inference_paths needs base_url: each path is on its host`)).toBeNull();
  });
});
