/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The other host name rows: add, remove, the cap at eight, where a refusal goes, the purge notice, and what a
// save writes.
import * as React from "react";
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../test/set-field";
import { PROVIDER_EDITOR as E } from "../../../lib/model-providers-copy";
import type { ModelProvider } from "../../../lib/types/site";
import { addressChanged, draftFrom, providerFrom, refusedField } from "./model-provider-draft";
import { AliasHosts, aliasRefusal } from "./model-provider-alias-hosts";

function Harness({ start = [], refused = null, saved, editing = false }: { start?: string[]; refused?: string | null; saved?: string[]; editing?: boolean }) {
  const [rows, setRows] = React.useState<string[]>(start);
  return (
    <>
      <AliasHosts rows={rows} onChange={setRows} refused={refused} saved={saved} editing={editing} />
      <output data-testid="rows">{JSON.stringify(rows)}</output>
    </>
  );
}
const rows = () => JSON.parse(screen.getByTestId("rows").textContent ?? "[]") as string[];

describe("AliasHosts", () => {
  it("starts empty: the group, the help line and an enabled Add host name", () => {
    render(<Harness />);
    expect(screen.getByRole("group", { name: "Other host names" })).toBeInTheDocument();
    expect(screen.getByText(E.ALIAS_HINT)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Add host name" })).toBeEnabled();
    expect(screen.queryByRole("textbox")).toBeNull();
  });

  it("adds a row, takes a name, and removes it again", async () => {
    const user = userEvent.setup();
    render(<Harness />);
    await user.click(screen.getByRole("button", { name: "Add host name" }));
    setField(screen.getByRole("textbox", { name: "Host name 1" }), "gw-apps.corp.example");
    expect(rows()).toEqual(["gw-apps.corp.example"]);
    await user.click(screen.getByRole("button", { name: "Remove host name" }));
    expect(rows()).toEqual([]);
  });

  it("at eight rows Add host name is disabled, with the cap beside it", () => {
    render(<Harness start={Array.from({ length: 8 }, (_, i) => `gw-${i}.corp.example`)} />);
    expect(screen.getByRole("button", { name: "Add host name" })).toBeDisabled();
    expect(screen.getByText("At most 8 host names.")).toBeInTheDocument();
  });

  it("puts a refusal that names a row under that row, counting only the rows sent", () => {
    const refused = `model_providers: "corp-gateway": alias_hosts[1] "gateway.corp.example" is base_url's own host`;
    render(<Harness start={["gw-apps.corp.example", "", "gateway.corp.example"]} refused={refused} />);
    const bad = screen.getByRole("textbox", { name: "Host name 3" });
    expect(bad).toHaveAttribute("aria-invalid", "true");
    expect(bad).toHaveAccessibleDescription(`alias_hosts[1] "gateway.corp.example" is base_url's own host`);
    expect(screen.getByRole("textbox", { name: "Host name 1" })).not.toHaveAttribute("aria-invalid");
  });

  it("puts a refusal that names no row under the group, and marks the group", () => {
    const refused = `model_providers: "corp-gateway": alias_hosts cannot be combined with gateway_identity: the run identity token goes only to base_url's host`;
    render(<Harness start={["gw-apps.corp.example"]} refused={refused} />);
    expect(screen.getByRole("group", { name: "Other host names" })).toHaveAttribute("aria-invalid", "true");
    expect(screen.getByText(/^alias_hosts cannot be combined with gateway_identity/)).toBeInTheDocument();
    expect(aliasRefusal(["a.example"], null)).toBeNull();
  });

  it("an edit of a saved provider's names says every stored credential goes", () => {
    const { unmount } = render(<Harness start={["gw-apps.corp.example"]} saved={["GW-Apps.corp.example."]} editing />);
    expect(screen.queryByText(E.ALIAS_PURGE_NOTICE)).toBeNull();
    unmount();
    render(<Harness start={["gw-b.corp.example"]} saved={["gw-apps.corp.example"]} editing />);
    expect(screen.getByText("Saving removes every person's stored credential for this provider, as a base URL change does.")).toBeInTheDocument();
  });
});

describe("alias_hosts on the wire", () => {
  const row: ModelProvider = {
    id: "corp-gateway",
    name: "Corp gateway",
    kind: "custom_endpoint",
    base_url: "https://gateway.corp.example/inference",
    alias_hosts: ["gw-apps.corp.example"],
    harnesses: [{ harness: "codex-cli", path: "/v1" }],
  } as ModelProvider;

  it("round-trips through the draft, dropping blank rows", () => {
    const d = draftFrom(row, []);
    expect(d.aliasHosts).toEqual(["gw-apps.corp.example"]);
    const out = providerFrom({ ...d, aliasHosts: [" gw-apps.corp.example ", ""] }, row, []);
    expect(out.alias_hosts).toEqual(["gw-apps.corp.example"]);
    expect(providerFrom({ ...d, aliasHosts: [] }, row, []).alias_hosts).toBeUndefined();
  });

  it("a name change is an address change; order and spelling are not", () => {
    expect(addressChanged(row, { ...row, alias_hosts: ["gw-b.corp.example"] })).toBe(true);
    expect(addressChanged(row, { ...row, alias_hosts: undefined })).toBe(true);
    expect(addressChanged(row, { ...row, alias_hosts: ["GW-Apps.corp.example."] })).toBe(false);
  });

  it("a refusal at alias_hosts outlines no base URL", () => {
    expect(refusedField(`model_providers: "corp-gateway": alias_hosts[0] "gateway.corp.example" is base_url's own host`)).toBeNull();
  });
});
