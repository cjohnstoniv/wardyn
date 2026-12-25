/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A test counts only for the saved settings it tested (#2557, #2573, #3517), and a detected
// proxy whose password the server masked must never be saved as shown (#2572).
import * as React from "react";
import { beforeEach, describe, it, expect, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { health, type ProxyTestResult } from "../../../lib/api/health";
import { HttpError } from "../../../lib/api/core";
import type { HostProxyDetection, SiteConfig } from "../../../lib/types";
import { T } from "../../../lib/integrations";
import { SITE } from "../../wardyn/copy";
import { OperatorProvider } from "../../wardyn/operator-context";
import { CorpNetworkStep } from "./corp-network-step";
import { corpNetworkGate, corpTestFacts, redirectTestKeys } from "./steps";
import { useSetupSiteConfig } from "./use-setup-site-config";
import { baseStatus } from "../../../lib/test-fixtures";
import { useHeldGate } from "../../../../test/held-gate";
import { setField } from "../../../../test/set-field";

vi.mock("../../../lib/api/health", () => ({
  health: { testProxy: vi.fn(), testRedirect: vi.fn(), getSiteConfigSnapshot: vi.fn(), putSiteConfig: vi.fn() },
}));
vi.mock("../../../lib/api/secrets", () => ({ secrets: { setSecret: vi.fn().mockResolvedValue(undefined) } }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));

const reached = { state: "reached", detail: "reached in 42ms" } as const;
const user = userEvent.setup({ pointerEventsCheck: 0 });

// What the server holds: another tab changes it by assigning `saved`.
let saved: SiteConfig;
let readsFail: boolean;

beforeEach(() => {
  readsFail = false;
  vi.mocked(health.testProxy).mockReset().mockResolvedValue(reached);
  vi.mocked(health.testRedirect).mockReset().mockResolvedValue(reached);
  vi.mocked(health.getSiteConfigSnapshot)
    .mockReset()
    .mockImplementation(async () => {
      if (readsFail) throw new Error("503");
      return { siteConfig: saved, etag: null };
    });
  vi.mocked(health.putSiteConfig)
    .mockReset()
    .mockImplementation(async (next) => {
      saved = next;
      return { siteConfig: next, etag: null, danglingSecretRefs: [], onboardingCompletedAtIgnored: false, appliesFrom: "", sourcesNoLongerAdmitted: null };
    });
});

// The step over the real config hook, with what Next says and a way to leave the step and come back.
function Setup({ status }: { status: ReturnType<typeof baseStatus> }) {
  const site = useSetupSiteConfig(true);
  const held = useHeldGate(site.siteConfig);
  const [shown, setShown] = React.useState(true);
  const next = corpNetworkGate(
    {
      proxyConfigured: false,
      proxyDetected: false,
      redirectCount: 0,
      configUnread: site.siteConfigFailed,
      ...corpTestFacts(held.gate, site.siteConfig),
    },
    site.siteConfig?.egress_redirects ?? [],
  );
  return (
    <>
      <p data-testid="next">{!site.siteConfig ? "loading" : next.on ? "Next is open" : next.head}</p>
      <button onClick={() => setShown((s) => !s)}>leave or return</button>
      <button onClick={() => void site.reloadSiteConfig()}>re-check</button>
      {shown && <CorpNetworkStep status={status} {...site} {...held} />}
    </>
  );
}

async function openStep(config: SiteConfig, status = baseStatus()) {
  saved = config;
  render(
    <MemoryRouter>
      <OperatorProvider operator>
        <Setup status={status} />
      </OperatorProvider>
    </MemoryRouter>,
  );
  await waitFor(() => expect(next()).not.toBe("loading"));
}

const next = () => screen.getByTestId("next").textContent;
const click = (name: string | RegExp) => user.click(screen.getByRole("button", { name }));
const openTab = (name: RegExp) => user.click(screen.getByRole("tab", { name }));
/** Opens the step with a reached proxy probe, on the egress tab. */
async function openEgress(config: SiteConfig) {
  await openStep(config);
  await click(/^test connectivity$/i);
  await screen.findByText(/reached in 42ms/i);
  await openTab(/egress redirection/i);
}
async function saveTo(from: string, to: string) {
  await user.click(screen.getByText(from));
  setField(await screen.findByLabelText("To", { selector: "#eg-edit-to" }), to);
  await click(/^save$/i);
  await waitFor(() => expect(health.putSiteConfig).toHaveBeenCalled());
}
/** Holds the answer to the next call of `call`. */
function holdAnswer(call: typeof health.testRedirect | typeof health.testProxy) {
  let answer!: (r: ProxyTestResult) => void;
  let fail!: (e: unknown) => void;
  vi.mocked(call).mockReturnValueOnce(
    new Promise((resolve, reject) => {
      answer = resolve;
      fail = reject;
    }),
  );
  return { answer: () => act(async () => answer(reached)), fail: () => act(async () => fail(new Error("refused"))) };
}

const A = { from: "a.example.com", to: "mirror-a.corp.internal" };
const UNTESTED = T.GATE_HEAD_EGRESS_UNTESTED;

describe("a proxy test counts only for the upstream it tested", () => {
  it("removing the proxy drops it (#2573)", async () => {
    await openStep({ upstream_proxy_url: "http://proxy-a.corp.acme.com:8080" });
    await click(/^test connectivity$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
    await click(/^remove proxy$/i);
    await waitFor(() => expect(next()).toBe(T.GATE_HEAD_UNTESTED));
    expect(screen.queryByText(/reached in 42ms/i)).not.toBeInTheDocument();
  });

  it("an answer for the upstream before a save does not count, and the new one can be tested at once", async () => {
    await openStep({ upstream_proxy_url: "http://proxy-a.corp.acme.com:8080" });
    const first = holdAnswer(health.testProxy);
    await click(/^test connectivity$/i);
    expect(next()).toBe(T.GATE_HEAD_RUNNING);
    setField(screen.getByLabelText(/proxy url/i), "http://proxy-b.corp.acme.com:8080");
    await click(/^save$/i);
    await waitFor(() => expect(next()).toBe(T.GATE_HEAD_UNTESTED));
    await first.answer();
    expect(next()).toBe(T.GATE_HEAD_UNTESTED);
    await click(/^test connectivity$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
  });

  it("storing the proxy again under the same secret name drops it", async () => {
    await openStep({ upstream_proxy_secret_ref: "upstream-proxy-url" });
    await click(/^test connectivity$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
    await click(/enter a url instead/i);
    setField(screen.getByLabelText(/proxy url/i), "http://alice:pw@proxy.corp:8080");
    await click(/^save$/i);
    await waitFor(() => expect(next()).toBe(T.GATE_HEAD_UNTESTED));
  });
});

describe("a redirect test counts only for the saved redirect it tested", () => {
  it("saving another To drops it; saving the same To keeps it (#2557)", async () => {
    await openEgress({ egress_redirects: [A] });
    await click(/^test$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
    await saveTo(A.from, A.to);
    expect(await screen.findByText("Reached")).toBeInTheDocument();
    expect(next()).toBe("Next is open");
    await saveTo(A.from, "mirror-typo.corp.internal");
    await waitFor(() => expect(next()).toBe(UNTESTED));
    expect(await screen.findByText("Not tested")).toBeInTheDocument();
  });

  it.each([false, true])("an answer for the To before a save does not count (tab left meanwhile: %s) (#3517)", async (leaveTab) => {
    await openEgress({ egress_redirects: [A] });
    const old = holdAnswer(health.testRedirect);
    await click(/^test$/i);
    if (leaveTab) {
      await openTab(/host proxy/i);
      await openTab(/egress redirection/i);
    }
    await saveTo(A.from, "mirror-b.corp.internal");
    await old.answer();
    expect(next()).toBe(UNTESTED);
    expect(await screen.findByText("Not tested")).toBeInTheDocument();
  });

  it("a change saved in another tab drops it at the next read", async () => {
    await openEgress({ egress_redirects: [A] });
    await click(/^test$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
    await click("leave or return");
    saved = { egress_redirects: [{ ...A, to: "mirror-c.corp.internal" }] };
    await click("re-check");
    await waitFor(() => expect(next()).toBe(UNTESTED));
  });

  it("an answer for what another tab saved is not shown beside the old To", async () => {
    await openEgress({ egress_redirects: [A] });
    saved = { egress_redirects: [{ ...A, to: "mirror-c.corp.internal" }] };
    await click(/^test$/i);
    expect(await screen.findByTitle("a.example.com → mirror-c.corp.internal")).toBeInTheDocument();
    expect(screen.getByText("Not tested")).toBeInTheDocument();
    expect(next()).toBe(UNTESTED);
  });

  it("a redirect that is no longer saved goes from the list, and its replacement must be tested", async () => {
    await openEgress({ egress_redirects: [A] });
    saved = { egress_redirects: [{ from: "b.example.com", to: "mirror-b.corp.internal" }] };
    vi.mocked(health.testRedirect).mockRejectedValueOnce(new HttpError(404, "no egress_redirects entry with that from"));
    await click(/^test$/i);
    expect(await screen.findByText("b.example.com")).toBeInTheDocument();
    expect(screen.queryByText("a.example.com")).not.toBeInTheDocument();
    expect(next()).toBe(UNTESTED);
  });

  it("depends on its token, the upstream and any earlier row with a token for the same host", () => {
    const x = { from: "a.example.com", to: "https://mirror.corp.internal", token_secret_ref: "tok-a" };
    const y = { from: "b.example.com", to: "https://mirror.corp.internal:8443", token_secret_ref: "tok-a" };
    const z = { from: "c.example.com", to: "https://elsewhere.corp.internal", token_secret_ref: "tok-a" };
    const was = redirectTestKeys({ egress_redirects: [x, y, z] });
    const kept = (c: SiteConfig) => [...redirectTestKeys(c)].filter(([from, key]) => was.get(from) === key).map(([from]) => from);
    expect(kept({ egress_redirects: [x, y, z] })).toEqual([x.from, y.from, z.from]);
    expect(kept({ egress_redirects: [{ ...x, token_secret_ref: "tok-b" }, y, z] })).toEqual([z.from]);
    expect(kept({ egress_redirects: [y, x, z] })).toEqual([z.from]);
    expect(kept({ egress_redirects: [x, y] })).toEqual([x.from, y.from]);
    expect(kept({ egress_redirects: [x, y, z], upstream_proxy_url: "http://proxy.corp:8080" })).toEqual([]);
  });
});

describe("a redirect tested again", () => {
  it("a late answer to an older test is ignored", async () => {
    await openEgress({ egress_redirects: [A] });
    const older = holdAnswer(health.testRedirect);
    vi.mocked(health.testRedirect).mockRejectedValueOnce(new Error("refused"));
    await click(/^test all$/i);
    await click(/^test all$/i);
    await screen.findByText("Not tested");
    await older.answer();
    expect(next()).toBe(UNTESTED);
    expect(screen.getByText("Not tested")).toBeInTheDocument();
  });

  it.each(["tab", "step"])("an answer that lands after the %s was left and opened again reaches the row and Next alike", async (left) => {
    const leaveAndReturn = async () => {
      if (left === "step") {
        await click("leave or return");
        await click("leave or return");
      } else await openTab(/host proxy/i);
      await openTab(/egress redirection/i);
    };
    await openEgress({ egress_redirects: [A] });
    const pass = holdAnswer(health.testRedirect);
    await click(/^test$/i);
    await leaveAndReturn();
    expect(screen.getByRole("button", { name: "Testing…" })).toBeDisabled();
    await pass.answer();
    expect(await screen.findByText("Reached")).toBeInTheDocument();
    expect(next()).toBe("Next is open");

    const refused = holdAnswer(health.testRedirect);
    await click(/^test$/i);
    await leaveAndReturn();
    await refused.fail();
    expect(await screen.findByText("Not tested")).toBeInTheDocument();
    expect(next()).toBe(UNTESTED);
  });
});

describe("saved settings that could not be read again", () => {
  it("a saved first redirect whose reload fails holds Next until a retry, then asks for its test", async () => {
    await openEgress({});
    await waitFor(() => expect(next()).toBe("Next is open"));
    readsFail = true;
    await user.click(screen.getByRole("combobox"));
    setField(screen.getByPlaceholderText("https://…, host, or IP"), A.from);
    await user.click(await screen.findByText(A.from));
    setField(screen.getByPlaceholderText(/artifactory\.corp\.internal/i), A.to);
    await click(/\+ add redirect/i);
    expect(await screen.findByRole("alert")).toHaveTextContent(SITE.PROXY_LOAD_FAILED);
    expect(next()).toBe(T.GATE_HEAD_CONFIG_UNREAD);
    readsFail = false;
    await click(SITE.PROXY_RETRY);
    await waitFor(() => expect(next()).toBe(UNTESTED));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("a read that started before a save does not bring the old settings back", async () => {
    await openEgress({ egress_redirects: [A] });
    await click(/^test$/i);
    await waitFor(() => expect(next()).toBe("Next is open"));
    let landOld!: () => void;
    const old = saved;
    vi.mocked(health.getSiteConfigSnapshot).mockReturnValueOnce(
      new Promise((resolve) => (landOld = () => resolve({ siteConfig: old, etag: null }))),
    );
    await click("re-check");
    await saveTo(A.from, "mirror-b.corp.internal");
    await waitFor(() => expect(next()).toBe(UNTESTED));
    await act(async () => landOld());
    expect(next()).toBe(UNTESTED);
  });
});

describe("a detected proxy whose password was masked (#2572)", () => {
  const masked: HostProxyDetection = {
    has_credentials: true,
    https_proxy: { value: "http://alice:***@proxy.corp:8080", source: "env", has_credentials: true },
  };

  it("offers no one-click save; 'Use this' prefills the username only and asks for the password", async () => {
    await openStep({}, baseStatus({ host_proxy: masked }));
    expect(screen.queryByRole("button", { name: /use detected proxy/i })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /^use this$/i }));
    expect(screen.getByLabelText(/proxy url/i)).toHaveValue("http://alice@proxy.corp:8080");
    expect(screen.getByText(T.CRED_PASSWORD_MASKED)).toBeInTheDocument();
    expect(health.putSiteConfig).not.toHaveBeenCalled();
  });

  it("an unparseable value withheld by the server has no Use button", async () => {
    await openStep(
      {},
      baseStatus({
        host_proxy: {
          has_credentials: true,
          https_proxy: { value: "<redacted: unparseable proxy URL>", source: "env", has_credentials: true },
        },
      }),
    );
    expect(screen.queryByRole("button", { name: /^use this$/i })).not.toBeInTheDocument();
  });
});
