/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A probe verdict must not outlive the target it tested (#2557, #2573), and a detected
// proxy whose password the server masked must never be saved as shown (#2572).
import * as React from "react";
import type { ComponentProps } from "react";
import { describe, it, expect, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { health, type ProxyTestResult } from "../../../lib/api/health";
import type { HostProxyDetection, SiteConfig } from "../../../lib/types";
import { T } from "../../../lib/integrations";
import { OperatorProvider } from "../../wardyn/operator-context";
import { CorpNetworkStep } from "./corp-network-step";
import { keepCurrentRedirects, type CorpNetworkState } from "./steps";
import { baseStatus } from "../../../lib/test-fixtures";
import { setField } from "../../../../test/set-field";

vi.mock("../../../lib/api/health", () => ({ health: { testProxy: vi.fn(), testRedirect: vi.fn() } }));
vi.mock("../../../lib/api/secrets", () => ({ secrets: { setSecret: vi.fn() } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

type GateSlice = Pick<CorpNetworkState, "proxyProbe" | "probeRunning" | "customDraft" | "redirectProbes">;
const reached = { state: "reached", detail: "reached in 42ms" } as const;

function Harness(props: Partial<ComponentProps<typeof CorpNetworkStep>> & { spy?: (patch: Partial<GateSlice>) => void }) {
  const { gate: initial, spy, ...rest } = props;
  const [gate, setGate] = React.useState<GateSlice>({ probeRunning: false, customDraft: "", redirectProbes: {}, ...initial });
  return (
    <CorpNetworkStep
      status={baseStatus()}
      siteConfig={{}} // loaded and empty: the proxy editor is disabled until the first document loads
      reloadSiteConfig={vi.fn().mockResolvedValue(undefined)}
      saveSiteConfig={vi.fn().mockResolvedValue(undefined)}
      {...rest}
      gate={gate}
      onGateChange={(patch) => {
        spy?.(patch);
        setGate((g) => ({ ...g, ...patch }));
      }}
    />
  );
}

function renderStep(props: ComponentProps<typeof Harness> = {}) {
  const saveSiteConfig = vi.fn().mockResolvedValue(undefined);
  const spy = vi.fn();
  render(
    <MemoryRouter>
      <OperatorProvider operator>
        <Harness saveSiteConfig={saveSiteConfig} spy={spy} {...props} />
      </OperatorProvider>
    </MemoryRouter>,
  );
  return { saveSiteConfig, spy };
}

describe("a saved change drops the verdict it made stale", () => {
  it("removing the proxy forgets the held proxy probe (#2573)", async () => {
    const { spy } = renderStep({
      siteConfig: { upstream_proxy_url: "http://proxy-a.corp.acme.com:8080" },
      gate: { proxyProbe: reached, probeRunning: false, customDraft: "", redirectProbes: {} },
    });
    expect(screen.getByText(/reached in 42ms/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^remove proxy$/i }));
    await waitFor(() => expect(spy).toHaveBeenCalledWith({ proxyProbe: undefined }));
    expect(screen.queryByText(/reached in 42ms/i)).not.toBeInTheDocument();
  });

  it("editing a redirect's To forgets that redirect's verdict (#2557)", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { spy } = renderStep({
      siteConfig: { egress_redirects: [{ from: "a.example.com", to: "mirror-a.corp.internal" }] },
      gate: { probeRunning: false, customDraft: "", redirectProbes: { "a.example.com": reached } },
      tab: "egress",
    });
    await user.click(screen.getByText("a.example.com"));
    setField(await screen.findByLabelText("To", { selector: "#eg-edit-to" }), "mirror-typo.corp.internal");
    await user.click(screen.getByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(spy).toHaveBeenCalledWith({ redirectProbes: {} }));
  });

  it("saving a redirect with an unchanged To keeps its verdict", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { saveSiteConfig, spy } = renderStep({
      siteConfig: { egress_redirects: [{ from: "a.example.com", to: "mirror-a.corp.internal" }] },
      gate: { probeRunning: false, customDraft: "", redirectProbes: { "a.example.com": reached } },
      tab: "egress",
    });
    await user.click(screen.getByText("a.example.com"));
    await user.click(await screen.findByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(saveSiteConfig).toHaveBeenCalled());
    expect(spy).not.toHaveBeenCalledWith(expect.objectContaining({ redirectProbes: expect.anything() }));
  });
});

describe("a redirect test still running when its redirect is saved (#3517)", () => {
  const x = { from: "a.example.com", to: "mirror-a.corp.internal" };
  // Starts x's test with a held response, opens the row and saves it with `to`, and returns the test's resolver.
  // With leaveTab, the egress tab is left and opened again while the test runs, so a fresh tab makes the save.
  async function testThenSave(to: string, leaveTab = false) {
    let resolve!: (r: ProxyTestResult) => void;
    vi.mocked(health.testRedirect).mockReturnValueOnce(new Promise((r) => (resolve = r)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const out = renderStep({ siteConfig: { egress_redirects: [x] } });
    await user.click(screen.getByRole("tab", { name: /egress redirection/i }));
    await user.click(await screen.findByRole("button", { name: /^test$/i }));
    if (leaveTab) {
      await user.click(screen.getByRole("tab", { name: /host proxy/i }));
      await user.click(screen.getByRole("tab", { name: /egress redirection/i }));
    }
    await user.click(screen.getByText("a.example.com"));
    setField(await screen.findByLabelText("To", { selector: "#eg-edit-to" }), to);
    await user.click(screen.getByRole("button", { name: /^save$/i }));
    await waitFor(() => expect(out.saveSiteConfig).toHaveBeenCalled());
    return { ...out, resolve };
  }

  it("a result for the old To is dropped: the row shows no verdict and the gate records none", async () => {
    const { spy, resolve } = await testThenSave("mirror-b.corp.internal");
    await act(async () => resolve(reached));
    expect(screen.queryByText("Reached")).not.toBeInTheDocument();
    expect(spy).not.toHaveBeenCalledWith({ redirectProbes: expect.objectContaining({ "a.example.com": expect.anything() }) });
  });

  it("a test that outlives the egress tab is judged against what is saved now, so the gate records none", async () => {
    const { spy, resolve } = await testThenSave("mirror-b.corp.internal", true);
    await act(async () => resolve(reached));
    expect(spy).not.toHaveBeenCalledWith({ redirectProbes: expect.objectContaining({ "a.example.com": expect.anything() }) });
  });

  it("a result for a redirect saved with the same To is still recorded", async () => {
    const { spy, resolve } = await testThenSave(x.to);
    await act(async () => resolve(reached));
    expect(await screen.findByText("Reached")).toBeInTheDocument();
    expect(spy).toHaveBeenCalledWith({ redirectProbes: { "a.example.com": reached } });
  });
});

describe("a redirect tested again", () => {
  const x = { from: "a.example.com", to: "https://mirror.corp.internal", token_secret_ref: "tok-a" };
  const y = { from: "b.example.com", to: "https://mirror.corp.internal:8443", token_secret_ref: "tok-a" };
  const gateWith = (redirectProbes: Record<string, ProxyTestResult>) => ({ probeRunning: false, customDraft: "", redirectProbes });
  const lastProbes = (spy: ReturnType<typeof vi.fn>) => spy.mock.calls.map(([p]) => (p as Partial<GateSlice>).redirectProbes).filter(Boolean).at(-1);

  it("a refused retest takes the row and the gate back to not passed, also after a tab switch", async () => {
    vi.mocked(health.testRedirect).mockRejectedValueOnce(new Error("Refused: another redirect for this host on port 443 carries a token"));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { spy } = renderStep({ siteConfig: { egress_redirects: [x] }, gate: gateWith({ [x.from]: reached }) });
    await user.click(screen.getByRole("tab", { name: /egress redirection/i }));
    expect(await screen.findByText("Reached")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^test( again)?$/i }));
    await waitFor(() => expect(lastProbes(spy)).toEqual({}));
    expect(screen.queryByText("Reached")).not.toBeInTheDocument();
    await user.click(screen.getByRole("tab", { name: /host proxy/i }));
    await user.click(screen.getByRole("tab", { name: /egress redirection/i }));
    expect(screen.queryByText("Reached")).not.toBeInTheDocument();
  });

  it("a late answer to an older test is ignored", async () => {
    let older!: (r: ProxyTestResult) => void;
    vi.mocked(health.testRedirect)
      .mockReturnValueOnce(new Promise((r) => (older = r)))
      .mockRejectedValueOnce(new Error("refused"));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const { spy } = renderStep({ siteConfig: { egress_redirects: [x] }, gate: gateWith({ [x.from]: reached }) });
    await user.click(screen.getByRole("tab", { name: /egress redirection/i }));
    await user.click(await screen.findByRole("button", { name: /^test all$/i }));
    await user.click(screen.getByRole("button", { name: /^test all$/i }));
    await waitFor(() => expect(lastProbes(spy)).toEqual({}));
    await act(async () => older(reached));
    expect(lastProbes(spy)).toEqual({});
    expect(screen.queryByText("Reached")).not.toBeInTheDocument();
  });

  it("saving an earlier redirect's token drops the verdict of a later one for the same host, and no other", () => {
    const other = { from: "c.example.com", to: "https://elsewhere.corp.internal", token_secret_ref: "tok-a" };
    const held = { [x.from]: 1, [y.from]: 1, [other.from]: 1 };
    const keep = (rows: SiteConfig["egress_redirects"]) => keepCurrentRedirects({ egress_redirects: [x, y, other] }, { egress_redirects: rows }, held);
    expect(keep([x, y, other])).toBeNull();
    expect(keep([{ ...x, token_secret_ref: "tok-b" }, y, other])).toEqual({ [other.from]: 1 });
    expect(keep([y, x, other])).toEqual({ [other.from]: 1 });
    expect(keep([y, other])).toEqual({ [other.from]: 1 });
    expect(keep([x, y])).toEqual({ [x.from]: 1, [y.from]: 1 });
  });
});

describe("a detected proxy whose password was masked (#2572)", () => {
  const masked: HostProxyDetection = {
    has_credentials: true,
    https_proxy: { value: "http://alice:***@proxy.corp:8080", source: "env", has_credentials: true },
  };

  it("offers no one-click save; 'Use this' prefills the username only and asks for the password", async () => {
    const { saveSiteConfig } = renderStep({ status: baseStatus({ host_proxy: masked }) });
    expect(screen.queryByRole("button", { name: /use detected proxy/i })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^use this$/i }));
    expect(screen.getByLabelText(/proxy url/i)).toHaveValue("http://alice@proxy.corp:8080");
    expect(screen.getByText(T.CRED_PASSWORD_MASKED)).toBeInTheDocument();
    expect(saveSiteConfig).not.toHaveBeenCalled();
  });

  it("an unparseable value withheld by the server has no Use button", () => {
    renderStep({
      status: baseStatus({
        host_proxy: {
          has_credentials: true,
          https_proxy: { value: "<redacted: unparseable proxy URL>", source: "env", has_credentials: true },
        },
      }),
    });
    expect(screen.queryByRole("button", { name: /^use this$/i })).not.toBeInTheDocument();
  });
});
