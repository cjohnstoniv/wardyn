/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// 0.9 Your account -> My runner and My pools (packet M-RN-2, mock M-POOLS v6). The strings are written out,
// not read from the copy modules, so a drift in them fails this suite.
import { STATES } from "../../wardyn/states";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { RunnerView } from "../../../lib/types/runners";

const pools = {
  list: vi.fn(),
  listMine: vi.fn(),
  get: vi.fn(),
  members: vi.fn(),
  addMyRunner: vi.fn(),
  removeMyRunner: vi.fn(),
  addMyRemoteRunner: vi.fn(),
  removeMyRemoteRunner: vi.fn(),
  setMyDefaults: vi.fn(),
  clearMyDefaults: vi.fn(),
  removeMine: vi.fn(),
  usePolicy: vi.fn(),
  createMine: vi.fn(),
  myDefaults: vi.fn(),
};
const remoteMineMock = vi.fn();
vi.mock("../../../lib/api/runner-pools", () => ({
  runnerPools: new Proxy({}, { get: (_t, k: string) => (...a: unknown[]) => (pools as Record<string, (...x: unknown[]) => unknown>)[k](...a) }),
  remoteRunners: { listMine: (...a: unknown[]) => remoteMineMock(...a) },
}));
const navigateMock = vi.fn();
vi.mock("react-router-dom", async (orig) => ({ ...(await orig<typeof import("react-router-dom")>()), useNavigate: () => navigateMock }));

const listMineMock = vi.fn();
const updateMineMock = vi.fn();
const claimMock = vi.fn();
const revokeMineMock = vi.fn();
vi.mock("../../../lib/api/runners", () => ({
  RUNNERS_DISABLED: "runners_disabled",
  runners: {
    listMine: (...a: unknown[]) => listMineMock(...a),
    claim: (...a: unknown[]) => claimMock(...a),
    revokeMine: (...a: unknown[]) => revokeMineMock(...a),
    updateMine: (...a: unknown[]) => updateMineMock(...a),
  },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
// The walls card's GET never answers here: its Retry would be a second one beside My pools' own.
vi.mock("../../../lib/api/runner-walls", () => ({ runnerWalls: { get: () => new Promise(() => {}) }, runnerWallsAbsent: () => false }));

import { HttpError } from "../../../lib/api/core";
import { PollPauseContext } from "../../../lib/use-poll";
import { aheadByHours } from "../../../lib/test-clock";
import { OperatorProvider } from "../../wardyn/operator-context";
import { MyRunnerCard } from "./my-runner-card";
import { setField } from "../../../../test/set-field";
import { MY_RUNNER, RUNNER } from "../../wardyn/copy/runners";
import { ADD_COMPUTER, ADD_COMPUTER_COMMANDS } from "../../wardyn/copy/add-computer";
import { MY_POOLS, RES } from "../../wardyn/copy/runner-pools";

const FULL = "SHA256:3Jd1d8XqTHEWHOLEFINGERPRINTVALUEk2Q9";
const ABBREV = "SHA256:3Jd1d8…k2Q9";

function usageWith(runs: number): RunnerView["usage"] {
  const none = { runs: 0, cpu_millis: 0, memory_mib: 0, disk_mib: 0 };
  return { online: runs > 0, in_use: { ...none, runs }, available: none, disk_capped: true, reported: { cpu_millis: 8000, memory_mib: 16384, disk_mib: 512000 } };
}

function runner(over: Partial<RunnerView> = {}): RunnerView {
  return {
    id: "r-laptop",
    name: "laptop-7",
    state: "claimed",
    owner_kind: "person",
    trust_class: "personal",
    online: true,
    key_fingerprint: FULL,
    key_fingerprint_abbreviated: false,
    version: "0.9.0",
    created_at: aheadByHours(-72),
    claimed_at: aheadByHours(-71),
    last_seen_at: aheadByHours(0),
    posture: { mdm_managed: true, disk_encrypted: true, os: "darwin", os_version: "15.2", evidence: "mdm_file" },
    posture_reported_at: aheadByHours(-0.05),
    capacity: { cpu_millis_max: 4000, memory_mib_max: 8192 },
    classes: ["CC1"],
    allowed_roots: ["/Users/alice/src", "/Users/alice/scratch"],
    kind: "self_hosted",
    limits: { runs_at_once: 2, total: { cpu_millis: 4000, memory_mib: 8192, disk_mib: 102400 }, per_run: { cpu_millis: 2000, memory_mib: 4096, disk_mib: 51200 } },
    usage: usageWith(2),
    machine_name: "alice-mbp-16.corp.example.com",
    arch: "arm64",
    pools: [],
    ...over,
  };
}
const CLAIMED = runner();
const WAITING = runner({
  id: "r-mbp",
  name: "mbp-ben",
  state: "unclaimed",
  online: false,
  key_fingerprint: ABBREV,
  key_fingerprint_abbreviated: true,
  claimed_at: undefined,
  claim_expires_at: aheadByHours(23),
  created_at: aheadByHours(-0.03),
  minted_by: "alice",
  posture: undefined,
  capacity: undefined,
  classes: undefined,
  allowed_roots: undefined,
  usage: usageWith(0),
});
function renderCard(hash = "", admin = false, signedOut = false) {
  return render(
    <PollPauseContext.Provider value={signedOut}>
      <MemoryRouter initialEntries={[`/account${hash}`]}>
        <OperatorProvider operator={admin} securityOperator={admin} operatorResolved principal="alice">
          <MyRunnerCard />
        </OperatorProvider>
      </MemoryRouter>
    </PollPauseContext.Provider>,
  );
}

const expand = async (user: ReturnType<typeof userEvent.setup>) => {
  await user.click(await screen.findByRole("button", { name: /^My runner/ }));
};

// Add this computer reads /healthz for its install line.
const HEALTHZ = JSON.stringify({ status: "ok", version: "0.10.0", cli_sign_in: true });

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response(HEALTHZ, { status: 200 })));
  for (const m of [listMineMock, claimMock, revokeMineMock, updateMineMock, remoteMineMock, navigateMock, ...Object.values(pools)]) m.mockReset();
  listMineMock.mockResolvedValue([CLAIMED]);
  pools.list.mockResolvedValue({ pools: [] });
  pools.listMine.mockResolvedValue({ pools: [] });
  remoteMineMock.mockResolvedValue([]);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("My runner card", () => {
  // A5: the packet's rule is "no row, no card": with runners off the section is not a card with an empty state.
  it.each(["runners_disabled", "runner_session_required"])("renders nothing on a 403 %s", async (reason) => {
    listMineMock.mockRejectedValue(new HttpError(403, "runners are off", reason));
    const { container } = renderCard();
    await waitFor(() => expect(listMineMock).toHaveBeenCalled());
    await waitFor(() => expect(container).toBeEmptyDOMElement());
    expect(screen.queryByText("My runner")).toBeNull();
  });

  it("summarises: none, one, many, and a waiting runner wins", async () => {
    const summaries: [RunnerView[], string][] = [
      [[], "Not registered"],
      [[CLAIMED], "laptop-7 · Online"],
      [[CLAIMED, runner({ id: "r2", name: "desk-2", online: false })], "2 runners · 1 online"],
      [[CLAIMED, WAITING], "1 waiting for you to claim"],
    ];
    for (const [rows, text] of summaries) {
      listMineMock.mockResolvedValue(rows);
      const { unmount } = renderCard();
      expect(await screen.findByRole("button", { name: new RegExp(`^My runner\\s*${text}`) })).toBeInTheDocument();
      unmount();
    }
  });

  it("with nothing registered, says so and shows Add this computer in place of Register a runner", async () => {
    listMineMock.mockResolvedValue([]);
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(
      screen.getByText(
        "A computer you registered runs your own runs, several at once up to its \"Runs at once\" limit, under your organisation's policy and audit. One runner per computer is enough. While it's offline it runs nothing new.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText(MY_RUNNER.NO_RUNNER)).toBeInTheDocument();
    expect(screen.queryByText("Register one, then put it in one of your pools. You can create a pool first.")).toBeNull();
    expect(screen.queryByRole("button", { name: "Register a runner" })).toBeNull();
    expect(screen.getByRole("heading", { name: ADD_COMPUTER.TITLE })).toBeInTheDocument();
    // One level under the card's own h3 title: the block's title is an h4 and its steps are h5.
    expect(screen.getByRole("heading", { name: ADD_COMPUTER.TITLE, level: 4 })).toBeInTheDocument();
    const block = screen.getByRole("heading", { name: ADD_COMPUTER.TITLE }).closest("section") as HTMLElement;
    expect(within(block).getAllByRole("heading", { level: 5 }).map((h) => h.textContent)).toEqual([ADD_COMPUTER.STEP_INSTALL, "Sign in", ADD_COMPUTER.STEP_SETUP]);
    expect(await screen.findByText("curl -fsSL https://github.com/cjohnstoniv/wardyn/releases/download/v0.10.0/install-cli.sh | sh")).toBeInTheDocument();
    expect(screen.getByText(ADD_COMPUTER_COMMANDS.setup)).toBeInTheDocument();
    // A person's own block has no MDM section: that is the admin page's.
    expect(screen.queryByText(ADD_COMPUTER.MDM_TITLE)).toBeNull();
    // My pools is there before any runner is: a pool can be created first.
    expect(await screen.findByText(MY_POOLS.EMPTY)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Create a pool" })).toBeInTheDocument();
  });

  // #3423: GET /me/capabilities may_self_host_runner=false puts the one-line refusal in place of the three steps.
  it("says Personal runners aren't turned on, in place of the steps, when the server says the person may not self-host", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) =>
        String(url).includes("/me/capabilities") ? new Response(JSON.stringify({ grants: [], enforcement: {}, may_self_host_runner: false }), { status: 200 }) : new Response(HEALTHZ, { status: 200 }),
      ),
    );
    listMineMock.mockResolvedValue([]);
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText(ADD_COMPUTER.SELF_HOST_OFF)).toBeInTheDocument();
    const block = screen.getByRole("heading", { name: ADD_COMPUTER.TITLE }).closest("section") as HTMLElement;
    expect(within(block).queryByText(ADD_COMPUTER_COMMANDS.setup)).toBeNull();
    expect(within(block).queryByRole("heading", { level: 5 })).toBeNull();
  });

  it("a read the server worded shows its sentence, not the default line", async () => {
    listMineMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "runners_failed"));
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText("Your sentence from the server.")).toBeInTheDocument();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("a plain network error still shows the default line", async () => {
    listMineMock.mockRejectedValueOnce(new Error("Failed to fetch"));
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText(STATES.ERROR_DEFAULT)).toBeInTheDocument();
  });

  it("a read failure says so with a Retry and no summary", async () => {
    listMineMock.mockRejectedValueOnce(new HttpError(500, "boom"));
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    // UXA-74: the shared compact failure block.
    expect(await screen.findByRole("heading", { name: MY_RUNNER.FETCH_FAILED, level: 4 })).toBeInTheDocument();
    expect(document.querySelector('[data-size="compact"]')).not.toBeNull();
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("laptop-7")).toBeInTheDocument();
  });

  it("opens and focuses the card from the #my-runner deep link", async () => {
    renderCard("#my-runner");
    const section = (await screen.findByRole("button", { name: /^My runner/ })).closest("section") as HTMLElement;
    await waitFor(() => expect(section).toHaveFocus());
    expect(screen.getByText("laptop-7")).toBeInTheDocument();
  });
});

describe("My runner card: a claimed runner", () => {
  it("shows version, Machine, folders, posture and the whole fingerprint, each fact labelled as reported, with no copy control", async () => {
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText("Version 0.9.0")).toBeInTheDocument();
    expect(screen.getByText("alice-mbp-16.corp.example.com")).toBeInTheDocument();
    expect(document.querySelector("[data-machine] [data-arch]")).toHaveTextContent("Architecture: arm64");
    expect(screen.getByText("Self-hosted")).toBeInTheDocument();
    expect(screen.getByText("/Users/alice/src")).toBeInTheDocument();
    expect(screen.getByText("Runs on it can use folders inside these only. They're set on the computer itself.")).toBeInTheDocument();
    expect(screen.getByText("macOS 15.2 · Managed by MDM · Disk encrypted")).toBeInTheDocument();
    expect(screen.getAllByText(/^Reported by this runner/).length).toBeGreaterThanOrEqual(3);
    expect(screen.getByText(FULL)).toBeInTheDocument();
    // The runner's own row has no copy control (Add this computer's commands do, and sit outside the row).
    expect(within(screen.getByText(FULL).closest("li") as HTMLElement).queryByRole("button", { name: /copy/i })).toBeNull();
    expect(screen.queryByText("Use a folder from laptop-7")).toBeNull();
  });

  it("an offline runner says when it was last seen, or that it never connected; unreported facts are not guessed", async () => {
    listMineMock.mockResolvedValue([
      runner({ online: false, last_seen_at: aheadByHours(-3) }),
      runner({ id: "r2", name: "desk-2", online: false, last_seen_at: undefined, posture: undefined, capacity: undefined, classes: undefined, allowed_roots: undefined }),
    ]);
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText("Last seen 3h ago")).toBeInTheDocument();
    expect(screen.getByText(RUNNER.NEVER_CONNECTED)).toBeInTheDocument();
    expect(screen.getAllByText(RUNNER.NOT_REPORTED).length).toBeGreaterThanOrEqual(2);
    expect(screen.queryByText(RUNNER.DISK_NO)).toBeNull();
  });

  // Board D2a: a runner that registered but never connected names the service and its log, whether or not
  // limits are set; one that dropped keeps today's notice.
  it("a runner that never connected names the service and its log, with or without limits", async () => {
    listMineMock.mockResolvedValue([
      runner({ id: "r-a", name: "mbp-dev", online: false, last_seen_at: undefined, limits: undefined, usage: usageWith(0) }),
      runner({ id: "r-b", name: "desk-9", online: false, last_seen_at: undefined, usage: usageWith(0) }),
      runner({ id: "r-c", name: "old-1", online: false, last_seen_at: aheadByHours(-3), usage: usageWith(0) }),
    ]);
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    const rowOf = async (name: string) => (await screen.findByRole("heading", { name })).closest("li") as HTMLElement;
    for (const name of ["mbp-dev", "desk-9"]) {
      const notes = (await rowOf(name)).querySelectorAll("[data-offline-note]");
      expect(notes).toHaveLength(1);
      expect(notes[0].textContent).toBe("This runner registered but has never connected to this server. On that computer, check that wardyn-runnerd runs as a service (wardyn-runnerd setup installs one) and read its log: ~/Library/Logs/wardyn/runnerd.log on macOS, journalctl --user -u wardyn-runnerd on Linux. Behind a proxy, the service needs its own HTTPS_PROXY.");
      expect([...notes[0].querySelectorAll("code")].map((c) => c.textContent)).toEqual(["wardyn-runnerd setup", "~/Library/Logs/wardyn/runnerd.log", "journalctl --user -u wardyn-runnerd", "HTTPS_PROXY"]);
    }
    const old = await rowOf("old-1");
    expect(old.querySelectorAll("[data-offline-note]")).toHaveLength(1);
    expect(within(old).getByText(RES.OFFLINE_NOTE)).toBeInTheDocument();
    expect(within(old).queryByText(/never connected to this server/)).toBeNull();
  });

  it("revoking your own runner confirms with the run count and sends no not-mine marker", async () => {
    revokeMineMock.mockResolvedValue({ id: "r-laptop", state: "revoked", runs_killed: 2 });
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    await user.click(await screen.findByRole("button", { name: "Revoke" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText("Revoke laptop-7?")).toBeInTheDocument();
    expect(within(confirm).getByText("2 runs are on it now.")).toBeInTheDocument();
    // The confirm uses the killed-run page's words.
    expect(confirm).toHaveTextContent("Wardyn issues them no more credentials");
    expect(confirm).not.toHaveTextContent("credentials are revoked");
    expect(within(confirm).getByRole("button", { name: "Cancel" })).toHaveFocus();
    await user.click(within(confirm).getByRole("button", { name: "Revoke runner" }));
    await waitFor(() => expect(revokeMineMock).toHaveBeenCalledWith("r-laptop", false));
  });

  // MR7r: an administrator's revoke is shown for the owner to see; the row has no action.
  it("a runner someone else revoked shows who and when, with no action", async () => {
    listMineMock.mockResolvedValue([runner({ state: "revoked", online: false, revoked_at: aheadByHours(-24), revoked_by: "sub-sec", revoked_by_email: "security@example.com" })]);
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText(/laptop-7 was revoked by security@example.com .* Register it again to use it\./)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Revoke" })).toBeNull();
    expect(screen.getByRole("button", { name: /^My runner\s*Not registered/ })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Register a runner" })).toBeNull();
    expect(screen.getByRole("heading", { name: ADD_COMPUTER.TITLE })).toBeInTheDocument();
  });
});

describe("My runner card: a waiting runner and the claim", () => {
  beforeEach(() => listMineMock.mockResolvedValue([WAITING]));

  it("shows only the abbreviated fingerprint the server sent, with no copy control, and says whose token it came from", async () => {
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    expect(await screen.findByText(ABBREV)).toBeInTheDocument();
    expect(within(screen.getByText(ABBREV).closest("li") as HTMLElement).queryByRole("button", { name: /copy/i })).toBeNull();
    expect(screen.getByText("From a token you created.")).toBeInTheDocument();
    expect(screen.getByText(/Registered .* · claim it within 23 hours/)).toBeInTheDocument();
    cleanup();
    listMineMock.mockResolvedValue([{ ...WAITING, minted_by: "sub-admin", minted_by_email: "admin@example.com" }]);
    renderCard();
    await expand(user);
    expect(await screen.findByText("From a token admin@example.com created for you.")).toBeInTheDocument();
  });

  it("the claim field starts empty (never filled from the row), is trimmed, and a mismatch marks it", async () => {
    claimMock.mockRejectedValueOnce(new HttpError(403, "the fingerprint does not match the one this runner registered with; compare it with what the runner printed", "runner_claim_mismatch"));
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    await user.click(await screen.findByRole("button", { name: "Claim" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Claim mbp-ben")).toBeInTheDocument();
    expect(within(dialog).getByText("wardyn runner claim", { selector: "code" })).toBeInTheDocument();
    const field = within(dialog).getByRole("textbox", { name: /Fingerprint from your computer/ });
    expect(field).toHaveValue("");
    expect(field).toHaveFocus();
    const submit = within(dialog).getByRole("button", { name: "Claim runner" });
    expect(submit).toBeDisabled();
    expect(field).toBeRequired();
    await user.keyboard("{Enter}");
    expect(claimMock).not.toHaveBeenCalled();
    setField(field, `  ${FULL}  `);
    await user.click(submit);
    await waitFor(() => expect(claimMock).toHaveBeenCalledWith("r-mbp", FULL));
    expect(field).toHaveAttribute("aria-invalid", "true");
    expect(within(dialog).getByText(/That fingerprint doesn't match mbp-ben's key\. Check you're claiming the computer you registered\. If you didn't register mbp-ben, revoke it\./)).toBeInTheDocument();
    expect(field.getAttribute("aria-describedby")).toContain("claim-runner-mismatch");
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  it("a claim that matches closes the dialog and re-reads", async () => {
    claimMock.mockResolvedValue({ runner_id: "r-mbp", fingerprint: FULL, state: "claimed", org_url_sha256: "" });
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    await user.click(await screen.findByRole("button", { name: "Claim" }));
    const dialog = await screen.findByRole("dialog");
    setField(within(dialog).getByRole("textbox", { name: /Fingerprint from your computer/ }), FULL);
    listMineMock.mockResolvedValue([{ ...CLAIMED, id: "r-mbp", name: "mbp-ben" }]);
    await user.click(within(dialog).getByRole("button", { name: "Claim runner" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(screen.getByRole("button", { name: /^My runner\s*mbp-ben · Online/ })).toBeInTheDocument());
  });

  // A7 at the card: the not-mine door marks the revoke.
  it("This isn't mine revokes with the not-mine marker, after a confirm that opens on Cancel", async () => {
    revokeMineMock.mockResolvedValue({ id: "r-mbp", state: "revoked", runs_killed: 0 });
    const user = userEvent.setup();
    renderCard();
    await expand(user);
    await user.click(await screen.findByRole("button", { name: "This isn't mine" }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText("Revoke mbp-ben?")).toBeInTheDocument();
    expect(within(confirm).getByText(/It has never run anything as you, and once revoked it never can\./)).toBeInTheDocument();
    expect(within(confirm).getByRole("button", { name: "Cancel" })).toHaveFocus();
    await user.click(within(confirm).getByRole("button", { name: "Revoke runner" }));
    await waitFor(() => expect(revokeMineMock).toHaveBeenCalledWith("r-mbp", true));
  });
});
