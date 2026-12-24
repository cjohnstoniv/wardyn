/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// MCP servers that start from a command, each in a sandbox of its own: the Add dialog's two tabs and the policy
// picker, the door card, and the chips of a harness's MCP server toggles.

import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MY_COMPONENTS, SAVED_SECRETS } from "../../../../../lib/new-run-fixtures/scenarios/catalogue";
import { SCENARIO_ACCESS } from "../../../../../lib/new-run-fixtures/scenarios/tools";
import { MODEL_PROVIDERS, PROVIDER_ACCESS } from "../../../../../lib/new-run-fixtures/scenarios/tools-harness";
import type { AccessFacts } from "../../../../../lib/types/new-run-access";
import { NR_RUN } from "../../../../wardyn/copy/new-run/run";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import { type RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../../new-run-route";
import { AnnounceContext } from "../step-shell";
import { AddTools } from "./catalogue";

const h = vi.hoisted(() => ({ features: undefined as { mcp_own_sandbox?: boolean; local_mcp_servers?: boolean } | undefined, mine: vi.fn(), names: vi.fn() }));
vi.mock("../../../../../lib/api/components", () => ({ components: { mine: h.mine, saveMine: vi.fn() } }));
vi.mock("../../../../../lib/api/secrets", () => ({ secrets: { listSecrets: h.names } }));
vi.mock("../../../../wardyn/model-access-context", () => ({
  useModelAccessDoor: () => ({ openDoor: vi.fn(), open: false, operator: false }),
  useShellSetupStatus: () => ({
    status: {
      features: h.features, model_providers: MODEL_PROVIDERS, provider_access: PROVIDER_ACCESS,
      harnesses: [{ id: "claude-code", display: "Claude Code" }, { id: "codex-cli", display: "Codex CLI" }],
    },
    refresh: () => {},
  }),
}));

const on = () => { h.features = { mcp_own_sandbox: true, local_mcp_servers: true }; };

function Seed({ intent, children }: { intent: RunIntent; children: React.ReactNode }) {
  const dispatch = useNewRunDispatch();
  const [seeded, setSeeded] = React.useState(false);
  React.useEffect(() => { dispatch({ type: "seed", origin: { kind: "import" }, intent }); setSeeded(true); }, [dispatch, intent]);
  return seeded ? <>{children}</> : null;
}
function Draft() {
  const { intent } = useNewRunDraft();
  return <pre data-testid="draft">{JSON.stringify({ components: intent.components, tools: intent.tools })}</pre>;
}

beforeEach(() => {
  h.features = undefined;
  h.mine.mockResolvedValue({ ...MY_COMPONENTS, may_define: true, resident_delivery_allowed: true });
  h.names.mockResolvedValue(SAVED_SECRETS);
});
afterEach(() => { cleanup(); vi.clearAllMocks(); });

function Catalogue({ access = SCENARIO_ACCESS.member, intent = {} }: { access?: AccessFacts; intent?: RunIntent }) {
  const { intent: live } = useNewRunDraft();
  return <AddTools access={access} answered intent={live} answeredFor={intent.components} />;
}
async function openDialog(intent: RunIntent = {}, access?: AccessFacts) {
  render(
    <AnnounceContext.Provider value={vi.fn()}>
      <NewRunDraftProvider owner="alice"><Seed intent={intent}><Catalogue access={access} intent={intent} /><Draft /></Seed></NewRunDraftProvider>
    </AnnounceContext.Provider>,
  );
  await screen.findByRole("heading", { name: NR_TOOLS.ADD_TITLE });
  await waitFor(() => expect(h.mine).toHaveBeenCalled());
}
async function openMcp() {
  await openDialog();
  await userEvent.click(await screen.findByRole("button", { name: NR_TOOLS.MCP_CARD_BUTTON }));
  return within(await screen.findByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE }));
}
const doorBody = () => (screen.getByRole("heading", { name: NR_TOOLS.MCP_CARD_TITLE }).closest("li") as HTMLElement).textContent;

describe("Add an MCP server", () => {
  it("with the deployment's switch off is the remote form alone, and says servers from a command are Coming soon", async () => {
    await openDialog();
    expect(doorBody()).toContain(NR_TOOLS.MCP_CARD_BODY);
    expect(doorBody()).not.toContain(NR_TOOLS.MCP_CARD_BODY_LOCAL);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.MCP_CARD_BUTTON }));
    const dialog = within(await screen.findByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE }));
    expect(dialog.getByText(NR_TOOLS.MCP_LOCAL_SOON)).toBeTruthy();
    expect(dialog.queryByText(NR_TOOLS.MCP_LOCAL_OFF)).toBeNull();
    expect(dialog.queryByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL })).toBeNull();
  });

  it("with the organisation's setting Off is the remote form alone, with the organisation's line", async () => {
    h.features = { mcp_own_sandbox: true };
    await openDialog();
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.MCP_CARD_BUTTON }));
    const dialog = within(await screen.findByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE }));
    expect(dialog.getByText(NR_TOOLS.MCP_LOCAL_OFF)).toBeTruthy();
    expect(dialog.queryByText(NR_TOOLS.MCP_LOCAL_SOON)).toBeNull();
    expect(dialog.queryByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL })).toBeNull();
  });

  it("with both on, the door card and the dialog offer a server that starts from a command", async () => {
    on();
    await openDialog();
    expect(doorBody()).toContain(NR_TOOLS.MCP_CARD_BODY_LOCAL);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.MCP_CARD_BUTTON }));
    const dialog = within(await screen.findByRole("dialog", { name: NR_TOOLS.MCP_CARD_TITLE }));
    expect(dialog.getByRole("button", { name: NR_TOOLS.MCP_REMOTE })).toBeTruthy();
    expect(dialog.queryByText(NR_TOOLS.MCP_LOCAL_SOON)).toBeNull();
    expect(dialog.queryByText(NR_TOOLS.MCP_LOCAL_OFF)).toBeNull();
  });

  // jsdom does no layout: this pins the class that stacks the two tabs below 400px, where they scrolled inside their track.
  it("its Remote and sandbox tabs stack on a phone", async () => {
    on();
    const dialog = await openMcp();
    expect(dialog.getByRole("button", { name: NR_TOOLS.MCP_REMOTE }).parentElement).toHaveClass("max-[399px]:flex-col");
  });

  it("the local tab says it runs in its own sandbox, offers the three policies and the proxy notice", async () => {
    on();
    const dialog = await openMcp();
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL }));
    expect(dialog.getByText(NR_TOOLS.MCP_WHERE_OWN)).toBeTruthy();
    expect(dialog.getByText(NR_TOOLS.MCP_WHERE_OWN_HINT)).toBeTruthy();
    const same = dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_SAME });
    expect(same).toBeChecked();
    expect(same).toHaveAccessibleDescription(NR_TOOLS.MCP_POLICY_SAME_HINT);
    expect(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_NARROWER })).toHaveAccessibleDescription(NR_TOOLS.MCP_POLICY_NARROWER_HINT);
    expect(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_OWN })).toHaveAccessibleDescription(NR_TOOLS.MCP_POLICY_OWN_HINT);
    expect(dialog.getByText(NR_TOOLS.MCP_PROXY_CHECKS)).toBeTruthy();
    expect(dialog.getByText(NR_TOOLS.MCP_DELIVERY_NOTE)).toBeTruthy();
    expect(dialog.queryByText(NR_TOOLS.NOTE_COMMAND)).toBeNull();
  });

  async function fill(dialog: ReturnType<typeof within>, hosts = "docs.example.com, api.example.com") {
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.MCP_TAB_LOCAL }));
    await userEvent.type(dialog.getByLabelText(NR_RUN.COMMAND_LABEL), "npx -y @example/docs-search@1.4.2");
    await userEvent.type(dialog.getByLabelText(NR_TOOLS.CC_HOSTS), hosts);
  }
  const added = () => JSON.parse(screen.getByTestId("draft").textContent ?? "{}").components?.[0]?.inline?.mcp;

  it("adds Same as the run as the server's sandbox policy", async () => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    await waitFor(() => expect(added()?.sandbox).toEqual({ policy: { mode: "same" } }));
  });

  it("Narrower than the run keeps the hosts picked, with open egress off", async () => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.click(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_NARROWER }));
    await userEvent.click(dialog.getByRole("checkbox", { name: "docs.example.com" }));
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    await waitFor(() =>
      expect(added()?.sandbox.policy).toEqual({ mode: "narrower", overlay: { allowed_domains: ["docs.example.com"], allow_all_egress: false } }),
    );
  });

  it("Any host under Narrower is refused with its error, and nothing is added", async () => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.click(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_NARROWER }));
    await userEvent.click(dialog.getByRole("switch", { name: NR_TOOLS.MCP_NARROW_ANY }));
    expect(dialog.getByRole("alert")).toHaveTextContent(NR_TOOLS.MCP_NARROW_WIDENS);
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    expect(added()).toBeUndefined();
  });

  it.each([["own", NR_TOOLS.MCP_POLICY_OWN], ["narrower", NR_TOOLS.MCP_POLICY_NARROWER]])("with no method ticked under %s, its error shows and nothing is added", async (_mode, choice) => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.click(dialog.getByRole("radio", { name: choice }));
    for (const m of ["GET", "POST", "PUT", "PATCH", "DELETE"]) await userEvent.click(dialog.getByRole("checkbox", { name: m }));
    expect(dialog.getByRole("alert")).toHaveTextContent(NR_TOOLS.MCP_METHODS_NONE);
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    expect(added()).toBeUndefined();
    await userEvent.click(dialog.getByRole("checkbox", { name: "GET" }));
    expect(dialog.queryByText(NR_TOOLS.MCP_METHODS_NONE)).toBeNull();
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    await waitFor(() => expect(JSON.stringify(added()?.sandbox.policy)).toContain('"allowed_methods":["GET"]'));
  });

  it("Its own policy sends the declared hosts and a size", async () => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.click(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_OWN }));
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    await waitFor(() => expect(added()?.sandbox.policy.spec).toMatchObject({ allowed_domains: ["docs.example.com", "api.example.com"], resources: { cpu_millis: 500, memory_mib: 512 } }));
  });

  it("Its own policy reaches the host the secret's header is for, listed or not", async () => {
    on();
    const dialog = await openMcp();
    await fill(dialog);
    await userEvent.selectOptions(dialog.getByLabelText(NR_TOOLS.SECRET_LABEL), SAVED_SECRETS[0]);
    await userEvent.type(dialog.getByLabelText(NR_TOOLS.SECRET_HOST_LABEL), "auth.example.com");
    await userEvent.click(dialog.getByRole("radio", { name: NR_TOOLS.MCP_POLICY_OWN }));
    await userEvent.click(dialog.getByRole("button", { name: NR_TOOLS.ADD_TO_RUN }));
    await waitFor(() => expect(added()?.sandbox.policy.spec.allowed_domains).toEqual(["docs.example.com", "api.example.com", "auth.example.com"]));
  });
});
