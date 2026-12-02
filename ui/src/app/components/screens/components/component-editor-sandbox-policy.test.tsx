/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The org editor's sandbox policy for an MCP server that starts from a command. The editor shows part of a
// stored policy, so a save sends the stored policy back as it was and lays over it only the fields edited
// here; denied domains, host rules, a class and a narrower host set written through the API survive. A
// policy with no method ticked does not save.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Component, ComponentMCPSandboxPolicy } from "../../../lib/types";
import { aheadByHours } from "../../../lib/test-clock";
import { COMPONENTS_ADMIN as T } from "../../wardyn/copy/components-admin";
import { NR_TOOLS } from "../../wardyn/copy/new-run/tools";
import { setField } from "../../../../test/set-field";
import { ComponentEditor } from "./component-editor";

const put = vi.fn();
vi.mock("../../../lib/api/components", () => ({
  components: { put: (...a: unknown[]) => put(...a) },
}));

const OWN: ComponentMCPSandboxPolicy = {
  mode: "own",
  spec: {
    allowed_domains: ["docs.contoso.example"],
    denied_domains: ["evil.contoso.example"],
    first_use_approval: "always_deny",
    min_confinement_class: "CC3",
    allowed_methods: ["GET", "POST"],
    host_rules: [{ rules: [{ host: "docs.contoso.example", methods: ["POST"], paths: ["/admin"], effect: "deny" }] }],
    resources: { cpu_millis: 250, memory_mib: 256 },
  },
};

const NARROWER: ComponentMCPSandboxPolicy = {
  mode: "narrower",
  overlay: {
    allowed_domains: ["docs.contoso.example"],
    allow_all_egress: false,
    denied_domains: ["evil.contoso.example"],
    host_rules: [{ rules: [{ host: "docs.contoso.example", methods: ["DELETE"], effect: "deny" }] }],
    min_confinement_class: "CC3",
  },
};

const stdio = (policy: ComponentMCPSandboxPolicy): Component => ({
  id: "33333333-3333-4333-8333-333333333333",
  name: "Docs search",
  version: 4,
  created_at: aheadByHours(-24),
  updated_at: aheadByHours(-24),
  definition: {
    description: "Searches the docs",
    hosts: ["docs.contoso.example", "api.contoso.example"],
    mcp: { transport: "stdio", launch: { command: "npx", args: ["-y", "@contoso/docs-search@1.4.2"] }, sandbox: { policy } },
  },
});

function renderEditor(component: Component) {
  render(<ComponentEditor component={component} onClose={vi.fn()} onSaved={vi.fn()} />);
}

const sent = () => (put.mock.calls[0][1] as { definition: Component["definition"] }).definition.mcp?.sandbox?.policy;
const save = () => screen.getByRole("button", { name: T.SAVE });

beforeEach(() => {
  put.mockReset();
  put.mockResolvedValue({ warnings: [] });
});
afterEach(() => cleanup());

describe("ComponentEditor sandbox policy", () => {
  it.each([["own", OWN], ["narrower", NARROWER]] as const)("a description-only save keeps the stored %s policy exactly", async (_mode, policy) => {
    renderEditor(stdio(policy));
    setField(screen.getByLabelText(T.DESCRIPTION), "Searches the internal docs");
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(policy);
  });

  it("an edited method under Its own policy changes allowed_methods alone", async () => {
    renderEditor(stdio(OWN));
    await userEvent.click(screen.getByRole("checkbox", { name: "PUT" }));
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual({ ...OWN, spec: { ...OWN.spec, allowed_methods: ["GET", "POST", "PUT"] } });
  });

  it("an edited size under Its own policy changes that size alone", async () => {
    renderEditor(stdio(OWN));
    setField(screen.getByLabelText(/Memory/), "1024");
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual({ ...OWN, spec: { ...OWN.spec, resources: { cpu_millis: 250, memory_mib: 1024 } } });
  });

  it("an edited host under Narrower changes the overlay's hosts alone", async () => {
    renderEditor(stdio(NARROWER));
    await userEvent.click(screen.getByRole("checkbox", { name: "api.contoso.example" }));
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual({ ...NARROWER, overlay: { ...NARROWER.overlay, allowed_domains: ["docs.contoso.example", "api.contoso.example"] } });
  });

  const withSpec = (patch: object): ComponentMCPSandboxPolicy => ({ ...OWN, spec: { ...OWN.spec!, ...patch } });
  const withOverlay = (patch: object): ComponentMCPSandboxPolicy => ({ ...NARROWER, overlay: { ...NARROWER.overlay, ...patch } });
  const setHosts = (text: string) => setField(screen.getByLabelText(T.HOSTS), text);

  it.each([
    ["removing the excluded host keeps the subset", "docs.contoso.example", ["docs.contoso.example"]],
    ["removing the kept host never grants the excluded one", "api.contoso.example", []],
  ])("under Its own policy with a strict subset of the hosts, %s", async (_name, hosts, want) => {
    renderEditor(stdio(OWN));
    setHosts(hosts);
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(withSpec({ allowed_domains: want }));
  });

  it("under Its own policy, a stored host named twice is still a subset: removing it never grants the excluded host", async () => {
    renderEditor(stdio(withSpec({ allowed_domains: ["docs.contoso.example", "docs.contoso.example"] })));
    setHosts("api.contoso.example");
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(withSpec({ allowed_domains: [] }));
  });

  it.each([
    ["a removal", "docs.contoso.example", ["docs.contoso.example"]],
    ["an addition", "docs.contoso.example\napi.contoso.example\nnew.contoso.example", ["docs.contoso.example", "api.contoso.example", "new.contoso.example"]],
  ])("under Its own policy that reached every declared host, %s follows the declaration", async (_name, hosts, want) => {
    const tracked = withSpec({ allowed_domains: ["docs.contoso.example", "api.contoso.example"] });
    renderEditor(stdio(tracked));
    setHosts(hosts);
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(withSpec({ allowed_domains: want }));
  });

  it.each([
    ["own", withSpec({ allowed_methods: ["GET", "POST", "PUT", "HEAD"] }), (p: ComponentMCPSandboxPolicy) => p.spec?.allowed_methods],
    ["narrower", withOverlay({ allowed_methods: ["GET", "POST", "PUT", "HEAD"] }), (p: ComponentMCPSandboxPolicy) => p.overlay?.allowed_methods],
  ] as const)("under %s, a method not shown stays in the list, with DELETE still left out", async (_mode, policy, methodsOf) => {
    renderEditor(stdio(policy));
    await userEvent.click(screen.getByRole("checkbox", { name: "PATCH" }));
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(methodsOf(sent()!)).toEqual(["GET", "POST", "PUT", "HEAD", "PATCH"]);
  });

  it("under Narrower, a stored empty method list opens as needing a method, unlike an omitted one", async () => {
    renderEditor(stdio(withOverlay({ allowed_methods: [] })));
    expect(screen.getByRole("alert")).toHaveTextContent(NR_TOOLS.MCP_METHODS_NONE);
    expect(save()).toBeDisabled();
    await userEvent.click(screen.getByRole("checkbox", { name: "GET" }));
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(withOverlay({ allowed_methods: ["GET"] }));
    cleanup();
    renderEditor(stdio(NARROWER));
    expect(screen.queryByText(NR_TOOLS.MCP_METHODS_NONE)).toBeNull();
    expect(screen.getByRole("checkbox", { name: "DELETE" })).toBeChecked();
  });

  it("under Its own policy, a stored empty method list is every method", async () => {
    const empty = withSpec({ allowed_methods: [] });
    renderEditor(stdio(empty));
    expect(screen.queryByText(NR_TOOLS.MCP_METHODS_NONE)).toBeNull();
    setField(screen.getByLabelText(T.DESCRIPTION), "Searches the internal docs");
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual(empty);
  });

  it("switching the mode sends the new mode's policy", async () => {
    renderEditor(stdio(OWN));
    await userEvent.click(screen.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_SAME }));
    await userEvent.click(save());
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(sent()).toEqual({ mode: "same" });
  });

  it.each([["own", OWN], ["narrower", NARROWER]] as const)("under %s, no method ticked shows its error and Save is off", async (_mode, policy) => {
    renderEditor(stdio(policy));
    for (const box of screen.getAllByRole("checkbox").filter((b) => (b as HTMLInputElement).checked && /^(GET|POST|PUT|PATCH|DELETE)$/.test(b.parentElement?.textContent ?? ""))) {
      await userEvent.click(box);
    }
    expect(screen.getByRole("alert")).toHaveTextContent(NR_TOOLS.MCP_METHODS_NONE);
    expect(save()).toBeDisabled();
    await userEvent.click(screen.getByRole("checkbox", { name: "GET" }));
    expect(screen.queryByText(NR_TOOLS.MCP_METHODS_NONE)).toBeNull();
    expect(save()).toBeEnabled();
  });
});
