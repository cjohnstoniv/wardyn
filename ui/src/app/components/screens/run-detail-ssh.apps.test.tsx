/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// ConnectSSHCard (prompt-v3-ssh-pane.md): owner-only, running-only,
// gateway-enabled-only visibility, and the no-keys-yet lead-in. Standalone
// (ConnectSSHCard is exported for exactly this) rather than mounting the
// whole RunDetailScreen's fetch graph. Moved out of run-detail.test.tsx
// alongside the component — zero behavior change.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { RunDetail } from "../../lib/types";

const healthMock = vi.fn();
// The Files panel has its own tests (desktop-files-panel.test.tsx); its fetch would land in the
// global fetch stubs this file counts.
vi.mock("./run-detail/desktop-files-panel", () => ({ DesktopFilesPanel: () => null }));
vi.mock("../../lib/api/health", () => ({
  health: { health: (...a: unknown[]) => healthMock(...a) },
}));

const listKeysMock = vi.fn();
vi.mock("../../lib/api/ssh-keys", () => ({
  sshKeys: { listKeys: (...a: unknown[]) => listKeysMock(...a) },
}));

const attachTicketMock = vi.fn();
vi.mock("../../lib/api/runs", () => ({
  runs: { attachTicket: (...a: unknown[]) => attachTicketMock(...a), getPolicy: () => new Promise(() => {}) }, // the rule never answers here
}));

import { ConnectSSHCard } from "./run-detail-ssh";
import { OperatorProvider } from "../wardyn/operator-context";
import { RUN_CLI, RUN_SSH, UI_APPS_LANE } from "../wardyn/copy";
import { aheadByHours } from "../../lib/test-clock";

const OWNER = "alice@example.com";
const baseRun: RunDetail = {
  id: "11111111-1111-1111-1111-111111111111",
  created_at: aheadByHours(-1),
  updated_at: aheadByHours(-1),
  created_by: OWNER,
  agent: "claude-code",
  repo: "acme/widgets",
  task: "do the thing",
  confinement_class: "CC2",
  state: "RUNNING",
  spiffe_id: "spiffe://wardyn.local/agent-run/11111111-1111-1111-1111-111111111111",
  runner_target: "docker",
  placement: "",
  interactive: false,
};

function renderCard(run: Partial<RunDetail> = {}, principal = OWNER, operator = true) {
  return render(
    <MemoryRouter>
      <OperatorProvider operator={operator} principal={principal}>
        <ConnectSSHCard run={{ ...baseRun, ...run }} />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

// enterUIApp opens a named blank tab inside the click and sends the form (or URL) into it.
let tabStub: { opener: unknown; close: ReturnType<typeof vi.fn>; location: { replace: ReturnType<typeof vi.fn> } };

// Every health() fixture below carries status:"ok" because a real /healthz body
// always does (handleHealthz in internal/api/healthz.go) — and the card reads exactly that
// bit to tell "the daemon answered, both gateways are off" apart from "no
// answer at all", which lib/api/health.ts reports as the same resolved `{}`.
let openSpy: ReturnType<typeof vi.spyOn>;
beforeEach(() => {
  healthMock.mockReset();
  listKeysMock.mockReset();
  attachTicketMock.mockReset();
  tabStub = { opener: {}, close: vi.fn(), location: { replace: vi.fn() } };
  openSpy = vi.spyOn(window, "open").mockReturnValue(tabStub as unknown as Window);
});
afterEach(() => {
  openSpy.mockRestore();
});

// 0.9 (M-RN-3 RS2): the third lane copies `wardyn sync`. It rides the SSH gateway's sftp channel, so it
// needs SSH on and a sandbox with exec; a local run's disk link is the bind through its runner.
describe("ConnectSSHCard — Sync a folder lane", () => {
  const SSH_ON = { status: "ok", ssh: { enabled: true, advertise_addr: "wardyn.corp.example:2222" } };
  const live = { agent_exec_id: "exec-1", placement: "remote" as const };
  beforeEach(() => {
    listKeysMock.mockResolvedValue([{ fingerprint: "SHA256:x", principal: OWNER, name: "k", public_key: "", created_at: "" }]);
  });

  it("is the third lane, after the CLI and SSH lanes, with the run's sync command", async () => {
    healthMock.mockResolvedValue(SSH_ON);
    renderCard(live);
    const title = await screen.findByText("Sync a folder");
    // Like the attach command, the sync command carries no environment prefix.
    expect(screen.getByText(`wardyn sync ${baseRun.id} ./my-folder`)).toBeInTheDocument();
    expect(screen.getByText(/Copies a folder from your computer into the sandbox/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Copy sync command" })).toBeInTheDocument();
    const cli = screen.getByText("Wardyn CLI");
    const ssh = screen.getByText(`ssh ${baseRun.id}@wardyn.corp.example -p 2222`);
    expect(cli.compareDocumentPosition(title) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(ssh.compareDocumentPosition(title) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("is absent with SSH off", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: false } });
    renderCard(live);
    await screen.findByText(/Off on this deployment\. It gives you/);
    expect(screen.queryByText("Sync a folder")).toBeNull();
  });

  it("is absent for a local run and for a sandbox with no exec", async () => {
    healthMock.mockResolvedValue(SSH_ON);
    const local = renderCard({ ...live, placement: "local" });
    await screen.findByText(`ssh ${baseRun.id}@wardyn.corp.example -p 2222`);
    expect(screen.queryByText("Sync a folder")).toBeNull();
    local.unmount();
    renderCard({ placement: "remote", agent_exec_id: "" });
    await screen.findByText(`ssh ${baseRun.id}@wardyn.corp.example -p 2222`);
    expect(screen.queryByText("Sync a folder")).toBeNull();
  });
});

// The card's OFF copy is a claim about the DEPLOYMENT ("Off on this
// deployment... an operator turns it on by setting WARDYN_SSH_LISTEN"), so it
// must never render on a /healthz that never answered. The failure mode to
// guard is NOT a rejected promise — lib/api/health.ts swallows every non-ok
// response and every network/parse/abort error into a resolved `{}` — so
// these cases drive the REAL health() through a stubbed fetch, which is the
// shape a live 5xx or blip actually produces. `status:"ok"` (handleHealthz,
// present in every successful body) is the only thing that separates
// "answered: both off" from "no answer".
describe("ConnectSSHCard — a FAILED /healthz asserts nothing about the deployment", () => {
  afterEach(() => vi.unstubAllGlobals());

  async function useRealHealth() {
    const actual = await vi.importActual<typeof import("../../lib/api/health")>(
      "../../lib/api/health",
    );
    healthMock.mockImplementation(() => actual.health.health());
  }

  function haveKeys() {
    listKeysMock.mockResolvedValue([
      { fingerprint: "SHA256:x", principal: OWNER, name: "k", public_key: "", created_at: "" },
    ]);
  }

  // Every way /healthz can fail to answer, as health() actually reports it.
  const failures: [string, () => unknown][] = [
    ["a 503 from the daemon", () => ({ ok: false, status: 503, json: async () => ({}) })],
    ["a refused connection", () => { throw new TypeError("Failed to fetch"); }],
  ];

  for (const [label, respond] of failures) {
    it(`shows neither lane's OFF copy on ${label}`, async () => {
      await useRealHealth();
      vi.stubGlobal("fetch", vi.fn(async () => respond() as Response));
      haveKeys();
      const { container } = renderCard();
      // The card itself still renders — the CLI lane needs no gateway at all.
      await waitFor(() => expect(container.querySelector("section")).not.toBeNull());
      await waitFor(() => expect(healthMock).toHaveBeenCalled());
      // Let the swallowed failure settle before asserting absence.
      await new Promise((r) => setTimeout(r, 0));

      // queryAll, not query: with the defect BOTH lanes claim it, and a
      // multiple-match throw would hide which.
      expect(screen.queryAllByText(/Off on this deployment/)).toHaveLength(0);
      expect(screen.queryAllByText(new RegExp(UI_APPS_LANE.off.slice(0, 40)))).toHaveLength(0);
      // Both headings stay: the lanes exist, we just have no answer about them.
      expect(screen.getByText("SSH")).toBeInTheDocument();
      expect(screen.getByText(UI_APPS_LANE.title)).toBeInTheDocument();
    });
  }

  // The other direction, through the same real code path: a daemon that DOES
  // answer, with neither gateway configured, must still say so.
  it("says OFF for both lanes when a real /healthz answers with neither gateway", async () => {
    await useRealHealth();
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => ({ ok: true, status: 200, json: async () => ({ status: "ok" }) }) as unknown as Response),
    );
    haveKeys();
    renderCard();
    // Both lanes' OFF paragraphs open with the same sentence (copy.ts:470).
    await waitFor(() => expect(screen.getAllByText(/Off on this deployment/).length).toBe(2));
    expect(screen.getByText(new RegExp(UI_APPS_LANE.off.slice(0, 40)))).toBeInTheDocument();
  });

  // And with the module mocked, the same answer shape — a body that carries
  // status but neither gateway key — so the pin cannot be satisfied by an
  // unreachable daemon's `{}`.
  it("says OFF when health() ANSWERS status:ok with neither lane present", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    haveKeys();
    renderCard();
    await waitFor(() => expect(screen.getAllByText(/Off on this deployment/).length).toBe(2));
    expect(screen.getByText(new RegExp(UI_APPS_LANE.off.slice(0, 40)))).toBeInTheDocument();
  });
});

// M-ATT-1 (release-blocking): the copied command is `wardyn attach <id>` byte for byte. No
// environment prefix of ANY kind (the old card printed `WARDYN_URL=<origin> `), no token and
// no ticket. The console's address reaches the CLI once, through `wardyn login <url>`.
describe("ConnectSSHCard — the attach command carries no prefix", () => {
  afterEach(() => {
    delete document.documentElement.dataset.wardynBase;
  });

  const attachCommand = `wardyn attach ${baseRun.id}`;
  const copyTexts = () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    return writeText;
  };

  it("is exactly `wardyn attach <id>` in the block, with nothing before it", async () => {
    healthMock.mockResolvedValue({ status: "ok" });
    listKeysMock.mockResolvedValue([]);
    renderCard();
    await waitFor(() => expect(healthMock).toHaveBeenCalled());
    const cmd = screen.getByText(attachCommand);
    expect(cmd.textContent).toBe(attachCommand);
    // Any prefix at all fails: `WARDYN_URL=… wardyn attach <id>`, `FOO=1 wardyn attach <id>`, `env … `.
    expect(cmd.textContent).toMatch(new RegExp(`^wardyn attach ${baseRun.id}$`));
    expect(cmd.textContent).not.toMatch(/TOKEN|ticket|wdn_/i);
    // ...and nothing sits beside it in the same block either (a sibling prefix would fail here).
    expect(cmd.parentElement!.textContent).toBe(attachCommand);
  });

  it("copies exactly that string, and no WARDYN_URL= appears anywhere on the card", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: true, advertise_addr: "wardyn.corp.example:2222" } });
    listKeysMock.mockResolvedValue([]);
    const writeText = copyTexts();
    const { container } = renderCard({ agent_exec_id: "exec-1", placement: "remote" });
    await screen.findByText("Sync a folder");
    const btn = screen.getByRole("button", { name: RUN_SSH.COPY_CLI });
    expect(btn).toHaveTextContent(RUN_SSH.COPY_CLI);
    btn.click();
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(attachCommand));
    expect(container.textContent).not.toContain("WARDYN_URL");
    expect(container.textContent).not.toMatch(/wardyn run attach|wardyn auth/);
    expect(container.textContent).not.toMatch(/\bwdn_|WARDYN_TOKEN=|WARDYN_ADMIN_TOKEN/);
  });

  // The console's address reaches the CLI once, in `wardyn login <url>`, and keeps the base path
  // (#1485): under WARDYN_BASE_PATH the API is beneath it, and a root URL would aim the CLI's
  // bearer token at whatever else owns the host root.
  it("names the first-time line with origin + base path, never the bare origin", async () => {
    document.documentElement.dataset.wardynBase = "/wardyn";
    healthMock.mockResolvedValue({ status: "ok" });
    listKeysMock.mockResolvedValue([]);
    renderCard();
    await waitFor(() => expect(healthMock).toHaveBeenCalled());
    const line = screen.getByText(`wardyn login ${window.location.origin}/wardyn`);
    expect(line.textContent).toBe(`wardyn login ${window.location.origin}/wardyn`);
  });

  // The first-time line is ONE line: it reads the same whatever /healthz says about CLI sign-in
  // (an older control plane's CLI explains the token path itself), so there is no second form,
  // no assignment and no token shape in it. Revert proof: put back a `cli_sign_in` branch that
  // shows `wardyn auth set-url` / `WARDYN_TOKEN=` and the not-signed-in rows go red.
  it.each([
    ["cli_sign_in true", { status: "ok", cli_sign_in: true }],
    ["cli_sign_in false", { status: "ok", cli_sign_in: false }],
    ["an older /healthz with no cli_sign_in", { status: "ok" }],
    ["a /healthz that did not answer", {}],
  ])("shows the one first-time line when /healthz says %s", async (_n, body) => {
    healthMock.mockResolvedValue(body);
    listKeysMock.mockResolvedValue([]);
    const { container } = renderCard();
    await waitFor(() => expect(healthMock).toHaveBeenCalled());
    const url = window.location.origin;
    const p = screen.getByText((_t, el) => el?.tagName === "P" && !!el.textContent?.startsWith(RUN_CLI.FIRST_TIME));
    expect(p.textContent).toBe(`First time on this computer? wardyn login ${url}`);
    expect(container.textContent).not.toMatch(/wdn_|WARDYN_TOKEN=|WARDYN_URL=|auth set-url|auth login/);
  });
});

// 088-mock S1: an advertised ssh.proxy_command makes the ssh_config block the
// primary and moves the one-liner into a closed <details>. The strings under
// test are RUN_SSH's, and the one-liner and the config block must equal
// `wardyn run ssh --print` / `--config` (cmd/wardyn/ssh_test.go's
// TestRunSSH_ProxyCommandPrintConfigJSON pins the Go side with these literals).
describe("ConnectSSHCard — an advertised ProxyCommand", () => {
  const PROXY = "openssl s_client -quiet -verify_return_error -verify_hostname %h -connect %h:443 -servername %h";
  const alias = `wardyn-${baseRun.id}`;
  const cliPrint = `ssh -o ProxyCommand='${PROXY}' ${baseRun.id}@ssh.example.com -p 2222`;
  const cliConfig = [
    `Host ${alias}`,
    "  HostName ssh.example.com",
    "  Port 2222",
    `  User ${baseRun.id}`,
    `  ProxyCommand ${PROXY}`,
  ].join("\n");

  function advertise(proxy?: string, keys = true) {
    healthMock.mockResolvedValue({
      status: "ok",
      ssh: { enabled: true, advertise_addr: "ssh.example.com:2222", host_key_fingerprint: "SHA256:abc", proxy_command: proxy },
    });
    listKeysMock.mockResolvedValue(
      keys ? [{ fingerprint: "SHA256:x", principal: OWNER, name: "k", public_key: "", created_at: "" }] : [],
    );
  }
  const blockText = (el: HTMLElement) => el.closest("pre")?.textContent;

  it("Case A: leads with the config block, closes the one-liner, and equals the CLI's output", async () => {
    advertise(PROXY);
    renderCard();
    await screen.findByText(RUN_SSH.PROXY_NOTE);
    const config = screen.getByText((_, el) => el?.tagName === "CODE" && el.textContent === cliConfig);
    // Nearest <details> is the folded SSH lane itself, not a disclosure of its own.
    expect(config.closest("details")!.querySelector("summary")!.textContent).toContain(RUN_CLI.SSH_TITLE);
    const oneLiner = screen.getByText(cliPrint);
    const details = oneLiner.closest("details");
    expect(details).not.toBeNull();
    expect(details).not.toHaveAttribute("open");
    expect(details!.querySelector("summary")!.textContent).toBe(RUN_SSH.ONE_LINE);
    expect(screen.getByText((_, el) => el?.tagName === "P" && el.textContent === RUN_SSH.CONFIG_USE(alias))).toBeInTheDocument();
    expect(screen.getByText((_, el) => el?.tagName === "P" && el.textContent === RUN_SSH.CLI_PROXY(baseRun.id))).toBeInTheDocument();
    expect(screen.getByText(RUN_SSH.CLI_PROXY_WHY)).toBeInTheDocument();
    // The old hint would send the person to a command that exits non-zero.
    expect(screen.queryByText(/Or skip retyping it/)).toBeNull();
    expect(screen.queryByText(RUN_SSH.PROXY_REFUSED)).toBeNull();
    // The card paints ssh_config in place of the one-liner as the primary: the
    // config block comes before the one-line summary in document order.
    expect(config.compareDocumentPosition(details!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("leaves the SSH lane closed when no key is registered", async () => {
    advertise(PROXY, false);
    renderCard();
    await screen.findByText(RUN_SSH.PROXY_NOTE);
    expect(screen.getByText(RUN_CLI.SSH_TITLE).closest("details")!.open).toBe(false);
  });

  it("gives the VS Code reason without claiming the sandbox has no internet", async () => {
    advertise(PROXY);
    renderCard();
    expect(await screen.findByText(RUN_SSH.VSCODE_WHY)).toBeInTheDocument();
    expect(screen.queryByText(/has no internet/)).toBeNull();
  });

  it("Case A: the three Copy buttons carry their own accessible names", async () => {
    advertise(PROXY);
    renderCard();
    await screen.findByText(RUN_SSH.PROXY_NOTE);
    for (const name of [RUN_SSH.COPY_CLI, RUN_SSH.COPY_CONFIG, RUN_SSH.COPY_COMMAND]) {
      expect(screen.getAllByRole("button", { name, hidden: true })).toHaveLength(1);
    }
    // Only the VS Code settings line keeps the bare name; the mock names three.
    expect(screen.getAllByRole("button", { name: "Copy", hidden: true })).toHaveLength(1);
    expect(blockText(screen.getByText(cliPrint))).toBe(cliPrint);
  });

  it("Case B: absent proxy_command draws today's card, with the same Copy names", async () => {
    advertise(undefined);
    renderCard();
    const plain = `ssh ${baseRun.id}@ssh.example.com -p 2222`;
    expect(await screen.findByText(plain)).toBeInTheDocument();
    expect(screen.getByText("ssh config").closest("details")).not.toHaveAttribute("open");
    expect(screen.getByText(/Or skip retyping it/)).toBeInTheDocument();
    expect(screen.queryByText(RUN_SSH.PROXY_NOTE)).toBeNull();
    expect(screen.queryByText(RUN_SSH.PROXY_REFUSED)).toBeNull();
    expect(screen.getAllByRole("button", { name: RUN_SSH.COPY_COMMAND, hidden: true })).toHaveLength(1);
  });

  it("a value the daemon would refuse draws Case B plus the one warning box, never the value", async () => {
    for (const bad of ["ncat %h\nProxyCommand evil", "x\u0007y", "echo 'hi'", "a".repeat(513)]) {
      healthMock.mockReset();
      advertise(bad);
      const { unmount } = renderCard();
      const warn = await screen.findByText(RUN_SSH.PROXY_REFUSED);
      expect(warn.parentElement).toHaveClass("rounded-lg", "border", "border-warning/30", "bg-warning-subtle", "px-3", "py-2.5");
      expect(screen.getByText(`ssh ${baseRun.id}@ssh.example.com -p 2222`)).toBeInTheDocument();
      expect(screen.queryByText(RUN_SSH.PROXY_NOTE)).toBeNull();
      expect(document.body.textContent).not.toContain("ProxyCommand evil");
      unmount();
    }
  });

  it("accepts a 512-byte value", async () => {
    const edge = "a".repeat(512);
    advertise(edge);
    renderCard();
    await screen.findByText(RUN_SSH.PROXY_NOTE);
    expect(screen.queryByText(RUN_SSH.PROXY_REFUSED)).toBeNull();
  });

  it("SSH off ignores proxy_command, and an unanswered /healthz draws the heading alone", async () => {
    healthMock.mockResolvedValue({ status: "ok", ssh: { enabled: false, proxy_command: PROXY } });
    listKeysMock.mockResolvedValue([]);
    const off = renderCard();
    await screen.findByText(/Off on this deployment\. It gives you/);
    expect(screen.queryByText(RUN_SSH.PROXY_NOTE)).toBeNull();
    expect(screen.queryByText(RUN_SSH.PROXY_REFUSED)).toBeNull();
    off.unmount();

    healthMock.mockResolvedValue({});
    renderCard();
    await waitFor(() => expect(healthMock).toHaveBeenCalledTimes(2));
    expect(screen.getByText("SSH")).toBeInTheDocument();
    expect(screen.queryByText(RUN_SSH.ONE_LINE)).toBeNull();
    expect(screen.queryByText(/Off on this deployment\. It gives you/)).toBeNull();
  });

  it("no key: the warning box sits above the block and both Case A blocks dim together", async () => {
    advertise(PROXY, false);
    renderCard();
    const warn = await screen.findByText("Add your SSH key first");
    const config = screen.getByText((_, el) => el?.tagName === "CODE" && el.textContent === cliConfig);
    expect(warn.compareDocumentPosition(config) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    const dimmed = config.closest(".opacity-50");
    expect(dimmed).not.toBeNull();
    expect(dimmed).toContainElement(screen.getByText(cliPrint));
  });
});
