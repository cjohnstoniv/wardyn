/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, act, screen, waitFor, within, fireEvent } from "@testing-library/react";

// On an unexpected WebSocket drop the component must re-attach to the
// persistent tmux session with a bounded number of retries (rather than just
// printing "[connection closed]" and giving up). A clean close (code 1000)
// must not reconnect. These tests drive a fake WebSocket to pin both
// behaviors.

// Mock xterm so we don't need real DOM measurement in jsdom
const writeln = vi.fn();
const resizeCalls: Array<[number, number]> = [];
const termOptions: unknown[] = [];
vi.mock("@xterm/xterm", () => {
  class Terminal {
    constructor(o?: unknown) {
      termOptions.push(o);
    }
    cols = 80;
    rows = 24;
    resize(cols: number, rows: number) {
      this.cols = cols;
      this.rows = rows;
      resizeCalls.push([cols, rows]);
    }
    unicode = { activeVersion: "6" };
    loadAddon() {}
    open() {}
    write() {}
    writeln(...a: unknown[]) {
      writeln(...a);
    }
    focus() {}
    onData() {
      return { dispose() {} };
    }
    onBinary() {
      return { dispose() {} };
    }
    // The component installs a custom key handler unconditionally on
    // mount; the keyboard-trap-escape behaviour itself is pinned in
    // attach-terminal-interaction.test.tsx, so this mock only needs to accept
    // the call without throwing.
    modes = { mouseTrackingMode: "none" };
    attachCustomWheelEventHandler() {}
    attachCustomKeyEventHandler() {}
    dispose() {}
  }
  return { Terminal };
});
vi.mock("@xterm/addon-fit", () => {
  class FitAddon {
    fit() {}
    proposeDimensions() {
      return { cols: 92, rows: 30 };
    }
  }
  return { FitAddon };
});
vi.mock("@xterm/xterm/css/xterm.css", () => ({}));
// Force SSO mode (no admin token) so the component actually opens a WebSocket.
// importOriginal, not a bare stub: the component now needs the REAL HttpError
// class, because a 409 from take-over ("nobody is attached") is a distinct
// outcome from a failure — it means the holder left, so the observer reclaims
// rather than showing an error it cannot act on.
vi.mock("../lib/api/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/api/core")>()),
  getToken: () => null,
}));
// Ticket mint (owner-or-admin lane): unused by the operator/cookie-lane tests
// below (tokenOnlyMode=false, operator=true never takes this path), stubbed
// for the owner test that does.
vi.mock("../lib/api/runs", () => ({ runs: { attachTicket: vi.fn(async () => "ticket"), takeoverAttach: vi.fn() } }));

// Fake WebSocket
class FakeWebSocket {
  static OPEN = 1;
  static CONNECTING = 0;
  static CLOSED = 3;
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  binaryType = "";
  onopen: (() => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((ev: unknown) => void) | null = null;
  constructor(public url: string) {
    FakeWebSocket.instances.push(this);
  }
  open() {
    this.readyState = FakeWebSocket.OPEN;
    this.onopen?.();
  }
  drop(code: number, reason = "") {
    this.readyState = FakeWebSocket.CLOSED;
    this.onclose?.({ code, reason });
  }
  sent: string[] = [];
  send(data: string) {
    this.sent.push(data);
  }
  /** Deliver a server frame. A STRING is a text/control frame (attach-mode). */
  message(data: unknown) {
    this.onmessage?.({ data });
  }
  close() {
    // Faithful to the spec's "fail the WebSocket connection": closing a socket
    // that is still CONNECTING aborts the handshake and DOES fire a close
    // event, abnormally (1006). Without that, a fake cannot express the one
    // failure this case is about — a 101 upgrade a proxy accepted and then sat
    // on. An OPEN socket keeps the old silent behaviour: the component's own
    // teardown closes those, and it has already detached the handlers.
    const wasConnecting = this.readyState === FakeWebSocket.CONNECTING;
    this.readyState = FakeWebSocket.CLOSED;
    if (wasConnecting) this.onclose?.({ code: 1006, reason: "" });
  }
}

import { AttachTerminal } from "./attach-terminal";
import { TERMINAL_THEME } from "./terminal-theme";
import { OperatorProvider } from "./wardyn/operator-context";
import { RUN_COCKPIT } from "./wardyn/copy";
import { runs } from "../lib/api/runs";
import { HttpError } from "../lib/api/core";
import { aheadByHours } from "../lib/test-clock";
import { RUN_OWNER_ONLY } from "../lib/run-entry";
import { SupportHelperContext } from "./wardyn/support-helper-context";
import { SUPPORT_BANNER } from "./wardyn/copy/support";

// The attach-mode control frame the daemon sends as a TEXT frame on EVERY
// connect (internal/api/attach_holder.go), read_only=false included.
function attachModeFrame(readOnly: boolean, principal: string) {
  return JSON.stringify({
    type: "attach-mode",
    read_only: readOnly,
    holder: {
      held: true,
      principal,
      since: aheadByHours(-1),
      cols: 132,
      rows: 50,
      source: "web",
    },
  });
}

// Shared jsdom shims: the component measures fonts and observes its container.
function stubTerminalEnv() {
  FakeWebSocket.instances = [];
  vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
  if (!("fonts" in document)) {
    Object.defineProperty(document, "fonts", { configurable: true, value: { ready: Promise.resolve(), load: () => Promise.resolve([]) } });
  }
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
}

// Attach is a SHARED tmux session. The daemon admits a second client READ-ONLY
// and says so in an attach-mode TEXT frame on every connect; a take-over closes
// the displaced client with 1008 + `taken over by <principal>`. The regression
// that matters most is in here: a displaced client that RECONNECTS lands right
// back on top of the new holder — the two-clients-fighting state the holder
// registry exists to end.
describe("AttachTerminal — attach mode, displacement, take-over", () => {
  beforeEach(() => {
    stubTerminalEnv();
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("read_only:true puts the terminal in the spectator state and names the holder", () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "alice@example.com")));

    expect(screen.getByText(RUN_COCKPIT.heldBy("alice@example.com"))).toBeInTheDocument();
    expect(screen.getByText(RUN_COCKPIT.watchingReadOnly)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: RUN_COCKPIT.takeOver })).toBeInTheDocument();
  });

  it("read_only:false leaves today's driving behaviour untouched", () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(false, "me@example.com")));

    expect(screen.getByText(RUN_COCKPIT.driving)).toBeInTheDocument();
    expect(screen.queryByText(RUN_COCKPIT.watchingReadOnly)).toBeNull();
    expect(screen.queryByRole("button", { name: RUN_COCKPIT.takeOver })).toBeNull();
    // Still the writer's own socket — nothing was torn down by the frame.
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  // The regression. Contrast with "reconnects (opens a new socket) after an
  // unexpected close" above: same non-1000 code shape, opposite required
  // behaviour, because this close means someone else is now typing.
  it("a close with code 1008 does NOT open a new socket", async () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());

    act(() => ws.drop(1008, "taken over by bob@example.com"));
    await act(() => vi.advanceTimersByTimeAsync(30000));

    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  it("a close with code 1008 shows the taken-over state", async () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(false, "me@example.com")));

    act(() => ws.drop(1008, "taken over by bob@example.com"));

    expect(screen.getByText(RUN_COCKPIT.heldBy("bob@example.com"))).toBeInTheDocument();
    // The header must stop claiming we drive a PTY we no longer hold.
    expect(screen.queryByText(RUN_COCKPIT.driving)).toBeNull();
    expect(screen.getByRole("button", { name: RUN_COCKPIT.takeOver })).toBeInTheDocument();
  });

  it("a 1008 because the terminal's lease lapsed reconnects, and never says someone took over", async () => {
    render(<AttachTerminal runId="run_1" />);
    act(() => FakeWebSocket.instances[0].open());

    act(() => FakeWebSocket.instances[0].drop(1008, "attach lease lost"));
    expect(screen.queryByText(RUN_COCKPIT.displacedUnknownHint)).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(6000));

    expect(FakeWebSocket.instances).toHaveLength(2);
  });

  // #216 — was `term.writeln([reason — not reconnecting])`; the holder footer
  // above already says it, outside the scrollback.
  it("a close with code 1008 does not write into the scrollback", async () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());

    act(() => ws.drop(1008, "taken over by bob@example.com"));

    expect(writeln).not.toHaveBeenCalledWith(expect.stringContaining("not reconnecting"));
  });

  // Only the reason survived (a proxy rewrote the code): still a displacement,
  // still no reconnect.
  it("the `taken over by ` reason alone is enough to stop the reconnect", async () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());

    act(() => ws.drop(1006, "taken over by bob@example.com"));
    await act(() => vi.advanceTimersByTimeAsync(30000));

    expect(FakeWebSocket.instances).toHaveLength(1);
  });
});

// `promoted:false` (no queued observer socket of our own on this run): after
// the POST returns, this client's socket is still the read-only one, so it
// has to reconnect to claim the writer slot. Real timers — the confirm
// dialog is Radix, driven the same way live-approvals.test.tsx drives its
// deny confirm.
describe("AttachTerminal — take-over reconnects to claim the writer slot", () => {
  beforeEach(stubTerminalEnv);
  afterEach(() => vi.unstubAllGlobals());

  it("confirm → takeoverAttach → a NEW socket is opened", async () => {
    const takeover = vi.mocked(runs.takeoverAttach);
    takeover.mockReset();
    takeover.mockResolvedValue({ promoted: false });

    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "alice@example.com")));

    fireEvent.click(screen.getByRole("button", { name: RUN_COCKPIT.takeOver }));
    const dialog = await screen.findByRole("alertdialog");
    // The confirm names the human whose session this ends.
    expect(within(dialog).getByText(RUN_COCKPIT.takeOverConfirm("alice@example.com"))).toBeInTheDocument();

    fireEvent.click(within(dialog).getByRole("button", { name: RUN_COCKPIT.takeOver }));

    await waitFor(() => expect(takeover).toHaveBeenCalledWith("run_1"));
    // The evict-then-reconnect: a second socket, opened by us, not by backoff.
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
  });

  it("a failed take-over surfaces the server's reason and does NOT reconnect", async () => {
    const takeover = vi.mocked(runs.takeoverAttach);
    takeover.mockReset();
    // A GENUINE failure (500), not the 409 "nobody is attached" — that one now
    // means the holder left while we watched, and reclaiming is the correct
    // response to it (see the test below).
    takeover.mockRejectedValue(new HttpError(500, "save failed on the daemon"));

    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "alice@example.com")));

    fireEvent.click(screen.getByRole("button", { name: RUN_COCKPIT.takeOver }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: RUN_COCKPIT.takeOver }));

    expect(await screen.findByText(/save failed on the daemon/)).toBeInTheDocument();
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  // A read-only observer whose holder leaves needs a way out: the attach-mode
  // frame is sent once, at connect, so nothing tells the observer it could now
  // drive. Take-over then 409s ("nobody is attached"), and that 409 must
  // trigger a reclaim rather than surface as an error the operator cannot act
  // on — otherwise the terminal, the hero of this whole screen, stays
  // permanently convinced it is read-only until a full page reload.
  it("a 409 take-over means the holder left, so it reclaims instead of erroring", async () => {
    const takeover = vi.mocked(runs.takeoverAttach);
    takeover.mockReset();
    takeover.mockRejectedValue(new HttpError(409, "nobody is attached to this run; nothing to take over"));

    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "alice@example.com")));

    fireEvent.click(screen.getByRole("button", { name: RUN_COCKPIT.takeOver }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: RUN_COCKPIT.takeOver }));

    // Reconnects to claim the now-free writer slot...
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
    // ...and does NOT show the 409 text as an error the operator cannot act on.
    expect(screen.queryByText(/nothing to take over/)).toBeNull();
  });

  // #507: `promoted:true` means the server already flipped THIS socket to
  // writer in place. Reconnecting on that answer would close the very socket
  // that was just promoted, releasing the writer slot to whichever bystander
  // is next in the FIFO queue — the taker ends up read-only despite winning
  // the take-over. The fix is to leave the socket alone and let the server's
  // own attach-mode frame (read_only:false) flip it.
  it("promoted:true does NOT reconnect — the same socket is promoted in place", async () => {
    const takeover = vi.mocked(runs.takeoverAttach);
    takeover.mockReset();
    takeover.mockResolvedValue({ promoted: true });

    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "alice@example.com")));

    fireEvent.click(screen.getByRole("button", { name: RUN_COCKPIT.takeOver }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: RUN_COCKPIT.takeOver }));

    await waitFor(() => expect(takeover).toHaveBeenCalledWith("run_1"));
    // No second socket: the original one is what gets promoted.
    expect(FakeWebSocket.instances).toHaveLength(1);

    // The server's promotion notice arrives on the SAME socket.
    act(() => ws.message(attachModeFrame(false, "me@example.com")));
    expect(FakeWebSocket.instances).toHaveLength(1);
  });

  // `promoted:true` names the principal, not the socket: the server flips that
  // principal's FIRST observer, which may be another tab. A displaced panel's
  // socket is already closed, so the promoted one cannot be ours — returning
  // on that answer left the panel with no socket and no way out.
  it("promoted:true on a DISPLACED panel still reconnects — its socket is gone", async () => {
    const takeover = vi.mocked(runs.takeoverAttach);
    takeover.mockReset();
    takeover.mockResolvedValue({ promoted: true });

    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(false, "me@example.com")));
    act(() => ws.drop(1008, "taken over by bob@example.com"));

    fireEvent.click(screen.getByRole("button", { name: RUN_COCKPIT.takeOver }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: RUN_COCKPIT.takeOver }));

    await waitFor(() => expect(takeover).toHaveBeenCalledWith("run_1"));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
  });
});

// A support helper (an accepted grant that opens the terminal): admitted on the ticket lane although they did not
// start the run, never offered Take over, and told once the run's owner joined.
describe("AttachTerminal — a support helper", () => {
  beforeEach(() => {
    stubTerminalEnv();
    vi.mocked(runs.attachTicket).mockReset();
    vi.mocked(runs.attachTicket).mockResolvedValue("tic_helper");
  });
  afterEach(() => vi.unstubAllGlobals());

  const helper = () =>
    render(
      <OperatorProvider operator={true} principal="sam@example.com">
        <SupportHelperContext.Provider value={true}>
          <AttachTerminal runId="run_1" createdBy="maya@example.com" />
        </SupportHelperContext.Provider>
      </OperatorProvider>,
    );

  it("opens through a ticket, not the admin cookie, on a run it did not start", async () => {
    helper();
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    expect(vi.mocked(runs.attachTicket)).toHaveBeenCalledWith("run_1");
    expect(FakeWebSocket.instances[0].url).toContain("ticket=tic_helper");
    expect(screen.queryByText(RUN_OWNER_ONLY)).toBeNull();
  });

  it("watching read-only names the holder and offers no Take over and no hint", async () => {
    helper();
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(true, "maya@example.com")));
    expect(screen.getByText(RUN_COCKPIT.heldBy("maya@example.com"))).toBeInTheDocument();
    expect(screen.getByText(RUN_COCKPIT.watchingReadOnly)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RUN_COCKPIT.takeOver })).toBeNull();
    expect(screen.queryByText(RUN_COCKPIT.heldHint)).toBeNull();
  });

  it("the owner joining closes the socket with its reason: says so, offers Reconnect only, and Reconnect attaches again", async () => {
    helper();
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.message(attachModeFrame(false, "sam@example.com")));
    act(() => ws.drop(1008, "The run's owner joined"));

    expect(screen.getByText(SUPPORT_BANNER.OWNER_JOINED)).toBeInTheDocument();
    expect(screen.getByText(SUPPORT_BANNER.OWNER_DRIVING)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: RUN_COCKPIT.takeOver })).toBeNull();
    expect(screen.queryByText(RUN_COCKPIT.displacedUnknownHint)).toBeNull();
    expect(screen.queryByText(RUN_COCKPIT.driving)).toBeNull();
    // The close reason names no principal, so nobody is "holding" the terminal.
    expect(screen.queryByText(RUN_COCKPIT.heldBy("The run's owner joined"))).toBeNull();
    expect(FakeWebSocket.instances).toHaveLength(1); // no automatic reconnect

    fireEvent.click(screen.getByRole("button", { name: SUPPORT_BANNER.RECONNECT }));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
    expect(screen.queryByText(SUPPORT_BANNER.OWNER_JOINED)).toBeNull();
  });

  it("another person's take-over stays the ordinary state for anyone who is not a helper", () => {
    render(<AttachTerminal runId="run_1" />);
    const ws = FakeWebSocket.instances[0];
    act(() => ws.open());
    act(() => ws.drop(1008, "The run's owner joined"));
    expect(screen.queryByText(SUPPORT_BANNER.OWNER_JOINED)).toBeNull();
    // That reason names nobody, so it is the unnamed displacement: no holder and no Take over from "The run's owner joined".
    expect(screen.queryByText(RUN_COCKPIT.heldBy("The run's owner joined"))).toBeNull();
    expect(screen.queryByRole("button", { name: RUN_COCKPIT.takeOver })).toBeNull();
    expect(screen.getByText(RUN_COCKPIT.displacedUnknownHint)).toBeInTheDocument();
  });
});

describe("AttachTerminal — the shared title bar (#3078)", () => {
  beforeEach(() => {
    FakeWebSocket.instances = [];
    termOptions.length = 0;
    writeln.mockClear();
    vi.stubGlobal("WebSocket", FakeWebSocket as unknown as typeof WebSocket);
    if (!("fonts" in document)) {
      Object.defineProperty(document, "fonts", {
        configurable: true,
        value: { ready: Promise.resolve(), load: () => Promise.resolve([]) },
      });
    }
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("renders the shared title bar on the terminal surface, and gives xterm the one palette", () => {
    render(<AttachTerminal runId="run_1" />);
    const bar = screen.getByTestId("terminal-title-bar");
    expect(bar).toBeInTheDocument();
    expect(termOptions).toHaveLength(1);
    expect((termOptions.at(-1) as { theme?: unknown }).theme).toEqual(TERMINAL_THEME);
    expect(bar.parentElement).toHaveClass("bg-terminal");
  });
});
