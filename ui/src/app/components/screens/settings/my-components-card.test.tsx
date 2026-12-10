/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { STATES } from "../../wardyn/states";
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { Component, MyComponents } from "../../../lib/types";
import { REQUEST_RULES as R } from "../components/request-rules-field";
import { setField } from "../../../../test/set-field";
import { MyComponentsCard } from "./my-components-card";
import { aheadByHours } from "../../../lib/test-clock";
import { COMPONENTS_ADMIN } from "../../wardyn/copy/components-admin";

const rulesOn = vi.hoisted(() => ({ on: false }));
vi.mock("../../wardyn/model-access-context", () => ({
  useShellSetupStatus: () => ({ status: { features: rulesOn.on ? { scheduled_runs: false, component_request_rules: true } : undefined }, refresh: () => {} }),
}));

const row = (id: string, name: string, secrets = 0): Component => ({
  id,
  owner: "me",
  name,
  definition: {
    hosts: ["api.acme.test", "cdn.acme.test"],
    ...(secrets > 0 && { secrets: Array.from({ length: secrets }, (_, i) => ({ secret_name: `k${i}`, delivery: { mode: "header" as const, host: "api.acme.test" } })) }),
  },
  version: 1,
  created_at: aheadByHours(-24),
  updated_at: aheadByHours(-24),
});
const A = row("11111111-1111-1111-1111-111111111111", "Acme", 1);
const B = row("22222222-2222-2222-2222-222222222222", "Beta");

const reply = (over: Partial<MyComponents> = {}): MyComponents => ({
  may_define: true, resident_delivery_allowed: true, autonomy_cap: "", mine: [A, B], org: [], clis: [], ...over,
});

let mine: MyComponents;
let fetchMock: ReturnType<typeof vi.fn>;
beforeEach(() => {
  rulesOn.on = false;
  mine = reply();
  fetchMock = vi.fn(async (_path: string, init?: RequestInit) => {
    const method = init?.method;
    if (method === "DELETE") return new Response(null, { status: 204 });
    if (method === "PUT") return new Response(JSON.stringify({ ...A, name: "Acme v2", requirements: [] }), { status: 200, headers: { "content-type": "application/json" } });
    return new Response(JSON.stringify(mine), { status: 200, headers: { "content-type": "application/json" } });
  });
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => vi.unstubAllGlobals());

const user = userEvent.setup({ pointerEventsCheck: 0 });
const mount = () =>
  render(
    <MemoryRouter>
      <MyComponentsCard />
    </MemoryRouter>,
  );
const openCard = async () => {
  await screen.findByText("2 saved");
  await user.click(screen.getByRole("button", { name: /Your components/ }));
};
const sent = () => fetchMock.mock.calls.map(([p, i]) => `${i?.method} ${p}`);

describe("MyComponentsCard", () => {
  // The three account cards word "nothing yet" alike: No components, No pools, No keys.
  it("says No components when nothing is saved", async () => {
    mine = reply({ mine: [] });
    mount();
    expect(await screen.findByText("No components")).toBeInTheDocument();
  });

  it("summarises the saved count, then lists each row with its hosts and secrets", async () => {
    mount();
    await openCard();
    expect(screen.getByText("2 hosts · 1 secret")).toBeInTheDocument();
    expect(screen.getByText("2 hosts · no secrets")).toBeInTheDocument();
    expect(sent()).toEqual(["GET /api/v1/me/components"]);
  });

  it("deletes a row through DELETE /me/components/{id} after confirmation, then reloads", async () => {
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "Delete Acme" }));
    const confirm = await screen.findByRole("button", { name: COMPONENTS_ADMIN.DELETE_CONFIRM });
    mine = reply({ mine: [B] });
    await user.click(confirm);
    await waitFor(() => expect(sent()).toContain(`DELETE /api/v1/me/components/${A.id}`));
    await screen.findByText("1 saved");
  });

  it("edits a row in the same form New Run uses, saving with PUT", async () => {
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "Edit Acme" }));
    const name = await screen.findByLabelText(/^Name/);
    expect(name).toHaveValue("Acme");
    setField(name, "Acme v2");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(sent()).toContain(`PUT /api/v1/me/components/${A.id}`));
    const put = fetchMock.mock.calls.find(([, i]) => i?.method === "PUT")!;
    expect(JSON.parse(String(put[1].body)).name).toBe("Acme v2");
  });

  it("while request rules are off, a saved component with rules opens with the remove-only row, and Remove then Save succeeds without them", async () => {
    const rules = [{ host: "api.acme.test", methods: ["GET"], paths: ["/v1"], effect: "allow" as const }];
    const withRules = { ...A, definition: { ...A.definition, request_rules: rules } };
    mine = reply({ mine: [withRules, B] });
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "Edit Acme" }));
    await screen.findByLabelText(/^Name/);
    expect(screen.getByText("1 rule")).toBeInTheDocument();
    expect(screen.getByText(R.OFF_SENTENCE)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: R.ADD })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: R.REMOVE_ALL }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(sent()).toContain(`PUT /api/v1/me/components/${A.id}`));
    const put = fetchMock.mock.calls.find(([, i]) => i?.method === "PUT")!;
    const body = JSON.parse(String(put[1].body));
    expect(body.definition).not.toHaveProperty("request_rules");
    expect(body.definition.hosts).toEqual(A.definition.hosts);
  });

  it("while request rules are on, the same dialog edits the rules and sends them with the save", async () => {
    rulesOn.on = true;
    const rules = [{ host: "api.acme.test", methods: ["GET"], paths: ["/v1"], effect: "allow" as const }];
    mine = reply({ mine: [{ ...A, definition: { ...A.definition, request_rules: rules } }, B] });
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "Edit Acme" }));
    await screen.findByLabelText(/^Name/);
    await user.click(within(within(screen.getByRole("group", { name: R.RULE(1) })).getByRole("group", { name: R.EFFECT_OF(1) })).getByRole("button", { name: R.DENY }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(sent()).toContain(`PUT /api/v1/me/components/${A.id}`));
    const put = fetchMock.mock.calls.find(([, i]) => i?.method === "PUT")!;
    expect(JSON.parse(String(put[1].body)).definition.request_rules).toEqual([{ ...rules[0], effect: "deny" }]);
  });

  it("closing the form reads the list again, so the next edit names the version now saved", async () => {
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "Edit Acme" }));
    await screen.findByLabelText(/^Name/);
    mine = reply({ mine: [{ ...A, name: "Acme (renamed)", version: 2 }, B] });
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    await user.click(await screen.findByRole("button", { name: "Edit Acme (renamed)" }));
    await screen.findByLabelText(/^Name/);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(sent()).toContain(`PUT /api/v1/me/components/${A.id}`));
    const put = fetchMock.mock.calls.find(([, i]) => i?.method === "PUT")!;
    expect(JSON.parse(String(put[1].body)).expected_version).toBe(2);
  });

  it("creates a new one with POST", async () => {
    mount();
    await openCard();
    await user.click(screen.getByRole("button", { name: "New component" }));
    setField(await screen.findByLabelText(/^Name/), "Gamma");
    setField(screen.getByLabelText(/^Hosts it reaches/), "gamma.test");
    fetchMock.mockImplementationOnce(async () => new Response(JSON.stringify(mine), { status: 200, headers: { "content-type": "application/json" } }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(sent().some((s) => s === "POST /api/v1/me/components")).toBe(true));
  });

  it("when they may no longer define components: no New, no Edit, Delete stays, and it says why", async () => {
    mine = reply({ may_define: false });
    mount();
    await openCard();
    expect(screen.queryByRole("button", { name: "New component" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Edit Acme" })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Delete Acme" })).toBeInTheDocument();
    expect(screen.getByText(/doesn't let you define your own components/)).toBeInTheDocument();
  });

  it("renders nothing when they may not define any and have none", async () => {
    mine = reply({ may_define: false, mine: [] });
    const { container } = mount();
    await waitFor(() => expect(fetchMock).toHaveBeenCalled());
    await waitFor(() => expect(container).toBeEmptyDOMElement());
  });

  it("a list the server worded shows its sentence, not the default line", async () => {
    fetchMock.mockImplementationOnce(async () => new Response(JSON.stringify({ error: "Your sentence from the server.", reason: "load_failed" }), { status: 500, headers: { "content-type": "application/json" } }));
    mount();
    await user.click(screen.getByRole("button", { name: /Your components/ }));
    expect(await screen.findByText("Your sentence from the server.")).toBeInTheDocument();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("a plain network error still shows the default line", async () => {
    fetchMock.mockImplementationOnce(async () => {
      throw new TypeError("Failed to fetch");
    });
    mount();
    await user.click(screen.getByRole("button", { name: /Your components/ }));
    expect(await screen.findByText(STATES.ERROR_DEFAULT)).toBeInTheDocument();
  });

  it("says so, and retries, when the list cannot be read", async () => {
    fetchMock.mockImplementationOnce(async () => new Response(JSON.stringify({ error: "boom" }), { status: 500, headers: { "content-type": "application/json" } }));
    mount();
    await user.click(screen.getByRole("button", { name: /Your components/ }));
    // UXA-74: the shared compact failure block, not red text beside a button.
    expect(await screen.findByRole("heading", { name: "Couldn't load your components.", level: 4 })).toBeInTheDocument();
    expect(document.querySelector('[data-size="compact"]')).not.toBeNull();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    await screen.findByText("2 saved");
    expect(within(screen.getByTestId("my-components-card")).getByText("Acme")).toBeInTheDocument();
  });
});
