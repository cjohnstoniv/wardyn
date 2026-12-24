/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #492: a refused Egress redirection save (a 412 from another tab's write,
// or any failure) must leave the operator's draft where they left it — the
// add form keeps From/To/token, the edit row stays open with its edits. Only
// a save that landed clears or collapses. Kept out of corp-network-step.test.tsx,
// which sits near the 1000-line file-size cap.
import { describe, it, expect, vi } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { SiteConfig } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";
import { CorpNetworkStep } from "./corp-network-step";
import { baseStatus } from "../../../lib/test-fixtures";
import { heldGate } from "../../../../test/held-gate";
import { setField } from "../../../../test/set-field";
import { SITE } from "../../wardyn/copy";

vi.mock("../../../lib/api/health", () => ({ health: { testProxy: vi.fn(), testRedirect: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const FROM = "https://registry.npmjs.org";

function renderEgress(
  siteConfig: SiteConfig | null,
  saveSiteConfig: (next: SiteConfig) => Promise<void>,
  load: { failed?: boolean; reload?: () => Promise<void> } = {},
) {
  render(
    <MemoryRouter>
      <OperatorProvider operator>
        <CorpNetworkStep
          status={baseStatus()}
          siteConfig={siteConfig}
          siteConfigFailed={load.failed}
          reloadSiteConfig={load.reload ?? vi.fn().mockResolvedValue(undefined)}
          saveSiteConfig={saveSiteConfig}
          gate={heldGate()}
          onGateChange={vi.fn()}
          tab="egress"
        />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

async function fillAddForm(user: ReturnType<typeof userEvent.setup>) {
  await user.click(screen.getByRole("combobox"));
  await user.click(await screen.findByText(FROM));
  setField(screen.getByPlaceholderText(/artifactory\.corp\.internal/i), "https://mirror.corp.internal");
  setField(screen.getByLabelText(/token secret name/i), "mirror-token");
  await user.click(screen.getByRole("button", { name: /\+ add redirect/i }));
}

describe("Egress redirection — a refused save keeps the draft (#492)", () => {
  it("add: a failed save leaves From, To and the token in the form", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockRejectedValue(new Error("saved elsewhere"));
    renderEgress({}, save);
    await fillAddForm(user);
    await waitFor(() => expect(save).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByDisplayValue("https://mirror.corp.internal")).toBeInTheDocument());
    expect(screen.getByRole("combobox")).toHaveTextContent(FROM);
    expect(screen.getByDisplayValue("mirror-token")).toBeInTheDocument();
  });

  it("add: a save that lands clears the form", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockResolvedValue(undefined);
    renderEgress({}, save);
    await fillAddForm(user);
    await waitFor(() => expect(save).toHaveBeenCalled());
    await waitFor(() => expect(screen.queryByDisplayValue("https://mirror.corp.internal")).not.toBeInTheDocument());
    expect(screen.queryByDisplayValue("mirror-token")).not.toBeInTheDocument();
    expect(screen.getByRole("combobox")).not.toHaveTextContent(FROM);
  });

  it("edit: a failed save keeps the row open with the operator's edits", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockRejectedValue(new Error("saved elsewhere"));
    renderEgress({ egress_redirects: [{ from: "a.example.com", to: "mirror-a.corp.internal" }] }, save);
    await user.click(screen.getByText("a.example.com"));
    const token = await screen.findByLabelText(/token secret name/i, { selector: "#eg-edit-token" });
    setField(token, "edited-token");
    await user.click(screen.getByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByDisplayValue("edited-token")).toBeInTheDocument());
    expect(screen.getByText(/editing — full values/i)).toBeInTheDocument();
  });

  it("edit: a save that lands collapses the row", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockResolvedValue(undefined);
    renderEgress({ egress_redirects: [{ from: "a.example.com", to: "mirror-a.corp.internal" }] }, save);
    await user.click(screen.getByText("a.example.com"));
    await user.click(await screen.findByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(screen.queryByText(/editing — full values/i)).not.toBeInTheDocument());
  });
});

// #2562: only a From the server would call a duplicate (lowercased, whole string) is flagged; a different path is not.
describe("Egress redirection: an edited From is a new source", () => {
  const row = { from: "https://proxy.golang.org", to: "https://mirror.corp.internal/go", ecosystem: "go", go_checksum_db_off: true };
  const edit = async (label: string, value: string) => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockResolvedValue(undefined);
    renderEgress({ egress_redirects: [row] }, save);
    await user.click(screen.getByText("proxy.golang.org"));
    setField(screen.getByLabelText(label, { selector: "[id^=eg-edit]" }), value);
    await user.click(screen.getByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    return save.mock.calls[0][0].egress_redirects[0];
  };

  it.each([
    ["git.corp.internal", undefined],
    ["https://registry.npmjs.org", "npm"],
  ])("From %s is saved with ecosystem %s and without the Go checksum choice", async (from, ecosystem) => {
    expect(await edit("From", from)).toEqual({ from, to: row.to, ecosystem });
  });

  it("the same From keeps both", async () => {
    expect(await edit("To", "https://other.corp.internal/go")).toEqual({ ...row, to: "https://other.corp.internal/go" });
  });
});

describe("Egress redirection: a different From is not a collision", () => {
  const typeFrom = async (user: ReturnType<typeof userEvent.setup>, value: string) => {
    await user.click(screen.getByRole("combobox"));
    setField(screen.getByPlaceholderText("https://…, host, or IP"), value);
    await user.click(await screen.findByText(value));
    setField(screen.getByPlaceholderText(/artifactory\.corp\.internal/i), "https://mirror.corp.internal");
  };

  it("a different path is allowed", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderEgress({ egress_redirects: [{ from: "https://pypi.org/simple", to: "https://mirror.corp.internal/pypi" }] }, vi.fn());
    await typeFrom(user, "https://pypi.org/other");
    expect(screen.queryByText(/A redirect already exists for this From/)).toBeNull();
    expect(screen.getByRole("button", { name: /\+ add redirect/i })).toBeEnabled();
  });
});

// A save replaces the whole site-config document, so none may be built before that document has loaded.
describe("Egress redirection — no save before the site config has loaded", () => {
  it("a failed read shows the notice and Try again, and Add stays off", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const save = vi.fn().mockResolvedValue(undefined);
    const reload = vi.fn().mockResolvedValue(undefined);
    renderEgress(null, save, { failed: true, reload });
    expect(screen.getByRole("alert")).toHaveTextContent(SITE.PROXY_LOAD_FAILED);
    await fillAddForm(user);
    expect(screen.getByRole("button", { name: /\+ add redirect/i })).toBeDisabled();
    expect(save).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: SITE.PROXY_RETRY }));
    expect(reload).toHaveBeenCalled();
  });

  it("a read still out says it is loading, not that there are no redirects", () => {
    renderEgress(null, vi.fn());
    expect(screen.getByText(SITE.PROXY_LOADING)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
