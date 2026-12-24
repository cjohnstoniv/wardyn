/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

/**
 * useAttachSession drives AttachTerminal's socket/ticket-mint/credential/xterm
 * lifecycle. Split out of attach-terminal.tsx purely to keep that file under
 * its 1000-line cap (scripts/check-file-size.sh, split-by-seam, never
 * allowlist) — this hook has exactly one caller and is not meant to grow a
 * second.
 */

import * as React from "react";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import { Unicode11Addon } from "@xterm/addon-unicode11";
import { WebLinksAddon } from "@xterm/addon-web-links";
import { createOutputFlow } from "./attach-terminal-flow";
import { decideKey } from "./attach-terminal-keys";
import { terminalLinkHandlers } from "./attach-terminal-links";
import { TERMINAL_THEME } from "./terminal-theme";
import { exposeTerminalForE2E } from "./attach-terminal-e2e-seam";
import { createRenderer } from "./attach-terminal-renderer";
import { createCopyGate, type GateTerm, isMacPlatform } from "./attach-terminal-clipboard";
import { runs } from "../lib/api/runs";
import { shortTime } from "../lib/format";
import { TERMINAL_SESSION } from "../lib/session-continuity-copy";
import { HttpError } from "../lib/api/core";
import { sessionExpiry } from "../lib/api/session-activity";
import { ATTACH_CAP_REASON, entryErrorMessage } from "../lib/run-entry";
import { SUPPORT_HELPER } from "./wardyn/copy/support";
import { attachWheelCoalescer } from "./attach-terminal-wheel";
import type { AttachModeMsg } from "../lib/types/runs";
import {
  AUTH_ENDED_CLOSE_CODE,
  AUTH_ENDED_REASON,
  buildWsUrl,
  CONNECT_TIMEOUT_MS,
  MAX_RECONNECT_ATTEMPTS,
  mintMayRecover,
  LEASE_LOST_REASON,
  OWNER_JOINED_REASON,
  realFit,
  RECONNECT_BASE_DELAY_MS,
  RECONNECT_MAX_DELAY_MS,
  SETTLED_OPEN_MS,
  TAKEN_OVER_CLOSE_CODE,
  TAKEN_OVER_REASON_PREFIX,
  type UseAttachSessionArgs,
} from "./attach-session-contract";

export { MAX_RECONNECT_ATTEMPTS, OWNER_JOINED_REASON, realFit } from "./attach-session-contract";
export type { ConnState, UseAttachSessionArgs } from "./attach-session-contract";

export function useAttachSession(args: UseAttachSessionArgs) {
  const {
    runId,
    signedOut,
    operator,
    operatorResolved,
    mayEnter,
    refusal,
    createdBy,
    tokenOnlyMode,
    supportHelper,
    containerRef,
    panelRef,
    termRef,
    fitAddonRef,
    wsRef,
    onCloseRef,
    autoRunRef,
    onOutputRef,
    reclaimRef,
    manualReconnectRef,
    refit,
    observerPinRef,
    setConnState,
    setErrorMsg,
    setRefusalCard,
    setMode,
    setTakenOverBy,
    setReconnectAttempt,
    setReconnectExhausted,
    setCopyOffer,
    setCopyNotice,
    copyGateRef,
    keepsInRef,
    offerCopyRef,
    setLinkTarget,
    rendererRef,
    rendererPrefRef,
    setRenderer,
  } = args;

  // Read at each (re)connect, not keyed on: /me landing late must not rebuild
  // the terminal (one socket and one ticket per page load). Teardown on a
  // changed authorisation still rides `mayEnter` below.
  const operatorRef = React.useRef(operator);
  const operatorResolvedRef = React.useRef(operatorResolved);
  operatorRef.current = operator;
  // Latched: the page's poll can read the grant as ended before this socket's close arrives, and the line must still
  // be the helper's. Never reset, so a person who was a helper here never reads "sign in again".
  const helperRef = React.useRef(false);
  if (supportHelper) helperRef.current = true;
  // The page's current answer: false after the latch is the poll's result that the grant is no longer open. While
  // it still says open, a 4401 is only a close: the server sends it for a failed grant read as well as an ended one.
  const helperOpenRef = React.useRef(false);
  helperOpenRef.current = !!supportHelper;
  operatorResolvedRef.current = operatorResolved;
  // Signing out mid-page closes the socket and stops retries and input, but
  // keeps the terminal and what it shows: the same person signing back in
  // reconnects into it. Someone else signing in reloads the page (reauth.ts
  // reloadAs), which disposes it with everything else.
  const signedOutRef = React.useRef(signedOut);
  signedOutRef.current = signedOut;
  const suspendRef = React.useRef<(on: boolean) => void>(() => {});

  React.useEffect(() => {
    // Fail-open default (operator-context.tsx) means this stays exactly
    // today's behavior — connects immediately — for every deployment that
    // never sets WARDYN_OIDC_OPERATOR_EMAILS. A confirmed non-operator on a run
    // whose stated creator is somebody else skips straight to the reason below,
    // before creating a terminal or a socket.
    if (!mayEnter) {
      const showRefusal = (on: boolean) => {
        setConnState(on ? "closed" : "error");
        setErrorMsg(on ? "" : refusal);
      };
      showRefusal(signedOutRef.current);
      suspendRef.current = showRefusal;
      return;
    }

    const mount = containerRef.current;
    if (!mount) return;

    // xterm setup
    const links = terminalLinkHandlers(setLinkTarget);
    const term = new Terminal({
      cursorBlink: true,
      scrollback: 50000,
      // The unicode addon uses xterm's proposed API.
      allowProposedApi: true,
      // Box-drawing and block glyphs are drawn exactly, not taken from the font.
      customGlyphs: true,
      // Option+drag keeps xterm's native selection on macOS while tmux owns the mouse.
      macOptionClickForcesSelection: true,
      // OSC 8 links share the detected-link policy.
      linkHandler: links.osc8,
      fontFamily: "'JetBrains Mono Terminal', 'JetBrains Mono', ui-monospace, 'Cascadia Code', monospace",
      fontSize: 13,
      theme: { ...TERMINAL_THEME },
    });

    let disposedFont = false;
    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    // Unicode 11 widths match tmux and glibc (emoji take two cells); the default table is Unicode 6.
    term.loadAddon(new Unicode11Addon());
    term.unicode.activeVersion = "11";
    term.loadAddon(new WebLinksAddon(links.detected));
    term.open(mount);
    termRef.current = term;
    // After open: the GPU addon needs the DOM renderer in place to fall back to.
    const renderer = createRenderer(term, rendererPrefRef.current ?? "auto", setRenderer);
    rendererRef.current = renderer;
    const unexpose = exposeTerminalForE2E(term);
    fitAddonRef.current = fitAddon;
    // Measure now so the attach URL carries the real geometry.
    refit();

    // Initial fit after the browser has laid the container out.
    const rafId = requestAnimationFrame(() => refit());
    // The web font is font-display: swap, so xterm may have measured cells
    // against the fallback (17px vs 15px). fit() resizes only when the grid
    // dimensions change, so once the font is in, nudge cols-1 to make the next
    // refit a real change and re-measure the cells.
    document.fonts
      .load("13px 'JetBrains Mono Terminal'")
      .then(() => {
        if (disposedFont || termRef.current !== term) return;
        if (term.cols > 1) term.resize(term.cols - 1, term.rows);
        refit();
      })
      .catch(() => {});

    // WebSocket (with bounded reconnect)
    // The terminal/xterm instance above persists across reconnects; only the
    // socket is re-created. Input handlers read the *current* socket from
    // wsRef.current so they keep working after a reconnect swaps the socket.
    let reconnectAttempts = 0;
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
    let disposed = false; // set in cleanup so a pending backoff never reconnects
    // Signed out: no socket, no retry, no input. `gen` retires a ticket mint
    // still in flight when the sign-out landed.
    let suspended = signedOutRef.current;
    let gen = 0;
    // M12: a terminal that had a live socket, lost it to a sign-out, and is signed in again says so once,
    // in its own scrollback, when the new socket opens: the output above is the same terminal's.
    let wasOpen = false;
    let resumedAfterSignOut = false;

    // Streaming decoder for the output observer (a multibyte glyph split across
    // frames stays correct; our token of interest is ASCII regardless).
    const outDecoder = new TextDecoder();
    // autoRun fires once per mounted run, across reconnects.
    let autoRunSent = false;
    let autoRunTimer: ReturnType<typeof setTimeout> | null = null;
    let connectTimer: ReturnType<typeof setTimeout> | null = null;
    // An observer promoted in place (read_only true→false on
    // the same socket, no reconnect) inherits the departed holder's tmux
    // geometry — the server skips handshake geometry for a non-writer and
    // drops an observer's resize frames, so refit() never ran for this
    // client's real size. null on the first frame so an initial writer
    // connect (never "was read-only") does not spuriously force-refit.
    let lastReadOnly: boolean | null = null;
    // The socket the server last announced as the WRITER, and only that one: an
    // observer, or the gap between sockets, is never entitled to a copy offer.
    let writerWs: WebSocket | null = null;
    const copyGate = createCopyGate({
      term: term as unknown as GateTerm,
      isWriter: () => writerWs !== null && writerWs === wsRef.current && writerWs.readyState === WebSocket.OPEN,
      onOffer: setCopyOffer,
      onNotice: setCopyNotice,
      keepsIn: () => keepsInRef.current,
    });
    copyGateRef.current = copyGate;

    const send = (payload: ArrayBufferView | string) => {
      const cur = wsRef.current;
      if (cur && cur.readyState === WebSocket.OPEN) cur.send(payload);
    };

    // Paste plumbing. Sandbox shells don't reliably unwrap xterm's bracketed-paste
    // markers (\x1b[200~ … \x1b[201~), which then show up as literal ^[[200~
    // garbage. So we OWN paste and send the clipboard text RAW. A native paste
    // event (Ctrl+Shift+V / right-click / Cmd+V) and a Ctrl+V keydown can BOTH
    // fire for one paste, so coalesce within a short window to avoid double-paste.
    let lastPasteAt = 0;
    let nativePastes = 0;
    const sendPaste = (text: string | null | undefined) => {
      if (!text) return;
      const now = performance.now();
      if (now - lastPasteAt < 120) return; // one paste, whichever path fired first
      lastPasteAt = now;
      send(new TextEncoder().encode(text));
    };

    // What the server is told this client's size is. A pinned observer's local grid
    // is the writer's, so a reconnect URL built from it would hand the server the
    // writer's size as the observer's own.
    const connectSize = () => (observerPinRef.current ? realFit(fitAddonRef.current) : null) ?? { cols: term.cols, rows: term.rows };

    const connect = () => {
      if (disposed || suspended) return;
      const g = gen;
      setConnState(reconnectAttempts > 0 ? "reconnecting" : "connecting");
      // Ticket lane needed for token-only mode (the bearer can't ride a WS
      // handshake) AND for a non-operator owner (the cookie lane is
      // admin-only server-side — ticketOrHumanAuth's fall-through, http.go);
      // an operator on a cookie session keeps using the cookie lane directly.
      //
      // ...and ALSO whenever the admin role is not POSITIVELY known
      // (R4-F110). `operator` is fail-open by design, so one swallowed /me
      // failure (health.ts's whoami returns null on any 4xx/5xx) leaves a
      // MEMBER reading as an operator with principal "unknown" — `owned` false,
      // `operator` true — and this branch then picked the ADMIN-ONLY cookie
      // lane for a member who owns the run. The server refuses it 403 and
      // writes an authz.denied/admin_surface row against the legitimate owner,
      // once per reconnect attempt, while the ticket lane that would have
      // worked was never tried. Preferring the ticket lane when unsure costs an
      // admin nothing: minting is itself owner-or-admin (handleAttachTicket,
      // attach_ticket.go), so the lane serves both.
      if (tokenOnlyMode || !operatorRef.current || !operatorResolvedRef.current) {
        // Mint a fresh single-use ticket per (re)connect — the previous one was
        // consumed by the last handshake — then open the WS with ?ticket=.
        runs
          .attachTicket(runId)
          .then((ticket) => {
            if (disposed || g !== gen) return;
            const sz = connectSize();
            openSocket(buildWsUrl(runId, ticket, sz.cols, sz.rows));
          })
          .catch((e: unknown) => {
            if (disposed || g !== gen) return;
            // A mint that failed for want of a network or a healthy daemon is the same drop a socket close is:
            // spend the reconnect budget instead of ending on a final error with no way back but a reload.
            if (mintMayRecover(e)) {
              retry();
              return;
            }
            setConnState("error");
            setRefusalCard(e instanceof HttpError && (e.policy || e.reason === ATTACH_CAP_REASON) ? { policy: e.policy } : null);
            setErrorMsg(
              entryErrorMessage(e, (err) => `Could not mint an attach ticket: ${err instanceof Error ? err.message : String(err)}`, { created_by: createdBy }),
            );
            onCloseRef.current?.();
          });
        return;
      }
      const sz = connectSize();
      openSocket(buildWsUrl(runId, undefined, sz.cols, sz.rows), true);
    };

    // Unexpected drop: re-attach to the persistent tmux session with backoff.
    const retry = () => {
      if (disposed) return;
      if (reconnectAttempts < MAX_RECONNECT_ATTEMPTS) {
        // Drop the stale attach mode, exactly as the taken-over branch does.
        // Whether we come back as writer or observer is the SERVER's call,
        // announced by the next attach-mode frame — carrying the old answer
        // across the gap asserts "you are driving" for a whole round trip on
        // a socket that currently holds nothing. That is inferring mode from
        // silence, which this protocol exists to avoid.
        setMode(null);
        reconnectAttempts += 1;
        const delay = Math.min(
          RECONNECT_MAX_DELAY_MS,
          RECONNECT_BASE_DELAY_MS * 2 ** (reconnectAttempts - 1),
        );
        setConnState("reconnecting");
        // #216 — was a writeln; TerminalConnectionStatus below the grid
        // renders the same count, outside the buffer.
        setReconnectAttempt(reconnectAttempts);
        reconnectTimer = setTimeout(connect, delay);
        return;
      }
      // Budget exhausted: give up and surface the closed state.
      // #216 — was a writeln; TerminalConnectionStatus below now carries it,
      // with Reconnect, instead of scrolling out of view.
      setReconnectExhausted(true);
      setConnState("closed");
      onCloseRef.current?.();
    };

    const openSocket = (url: string, direct = false) => {
      if (disposed || suspended) return;
      let opened = false;
      const openedUnder = sessionExpiry();
      const ws = new WebSocket(url);
      ws.binaryType = "arraybuffer";
      wsRef.current = ws;
      // A new connection starts with no writer standing and no offer.
      writerWs = null;
      copyGate.reset();
      const outFlow = createOutputFlow(term, (type) => {
        if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type }));
      });

      // Arm the deadline for THIS attempt. Closing a socket still in CONNECTING
      // fires onclose with an abnormal code — the one path that already knows
      // backoff, the attempt budget and the closed state, so a stalled upgrade
      // needs no second failure vocabulary of its own.
      if (connectTimer) clearTimeout(connectTimer);
      connectTimer = setTimeout(() => {
        connectTimer = null;
        if (disposed || wsRef.current !== ws) return;
        if (ws.readyState !== WebSocket.CONNECTING) return;
        try {
          ws.close();
        } catch {
          /* already closing — onclose still runs the bookkeeping */
        }
      }, CONNECT_TIMEOUT_MS);

      const clearConnectTimer = () => {
        if (connectTimer) {
          clearTimeout(connectTimer);
          connectTimer = null;
        }
      };

      // A successful attach resets the budget: the first terminal byte, or SETTLED_OPEN_MS open.
      let settleTimer: ReturnType<typeof setTimeout> | null = null;
      let settled = false;
      const settle = () => {
        if (settleTimer) clearTimeout(settleTimer);
        settleTimer = null;
        if (settled || disposed || wsRef.current !== ws) return;
        settled = true;
        reconnectAttempts = 0;
        setReconnectAttempt(0);
      };

      ws.onopen = () => {
        opened = true;
        wasOpen = true;
        if (resumedAfterSignOut) {
          resumedAfterSignOut = false;
          term.writeln(`\r\n\x1b[36m${TERMINAL_SESSION.RESUMED(shortTime(new Date().toISOString()))}\x1b[0m`);
        }
        clearConnectTimer();
        // #216 — was `term.writeln([reconnected])`; the open dot below says so.
        // The budget is NOT reset here: see SETTLED_OPEN_MS.
        settleTimer = setTimeout(settle, SETTLED_OPEN_MS);
        setReconnectExhausted(false);
        setConnState("open");
        // Fit + send the real size once the PTY is attached (deduped per socket).
        requestAnimationFrame(() => refit());
        // Auto-type the convenience command ONCE, after the shell prompt has had
        // a moment to render. Guarded so a reconnect never re-types it.
        if (!autoRunSent && autoRunRef.current) {
          autoRunSent = true;
          const cmd = autoRunRef.current;
          autoRunTimer = setTimeout(() => {
            autoRunTimer = null;
            send(new TextEncoder().encode(cmd + "\r"));
          }, 900);
        }
      };

      ws.onmessage = (ev) => {
        if (ev.data instanceof ArrayBuffer) {
          const bytes = new Uint8Array(ev.data);
          if (bytes.length > 0) settle();
          outFlow.write(bytes);
          // Mirror the decoded text to the optional observer (token detection).
          const cb = onOutputRef.current;
          if (cb) cb(outDecoder.decode(bytes, { stream: true }));
          return;
        }
        // TEXT frame = control JSON: the attach-mode frame, sent on open
        // (attach_holder.go) and again mid-stream, read_only:false, when the
        // server promotes this socket in place. Anything else — a keepalive, a
        // frame from a newer daemon — is ignored, as before this branch existed.
        if (typeof ev.data !== "string") return;
        try {
          const msg = JSON.parse(ev.data) as AttachModeMsg;
          if (msg?.type === "attach-mode") {
            const nowReadOnly = !!msg.read_only;
            // Re-pinned on EVERY frame: the server re-sends the writer's size
            // to observers each time the writer resizes. Set before the
            // promotion refit below so that one fits the container again.
            const h = msg.holder;
            observerPinRef.current = nowReadOnly && h?.cols && h?.rows ? { cols: h.cols, rows: h.rows } : null;
            if (observerPinRef.current) refit();
            if (lastReadOnly === true && !nowReadOnly) {
              // Promoted in place: force the resize nudge (refit's own doc)
              // so THIS client's size wins over the geometry it inherited.
              // Called directly, not deferred to a rAF like the connect-time
              // refit below — the terminal is already mounted and measured by
              // the time a mode change can arrive, same as the Redraw button's
              // own direct call.
              refit(true);
            }
            if (!nowReadOnly) {
              // D3: a writable socket opening (initial connect, reconnect, or
              // a promotion) is exactly when an operator expects to be able to
              // type — do not make them click first.
              term.focus();
            }
            lastReadOnly = nowReadOnly;
            // A role change voids whatever was offered under the old one.
            if ((writerWs === ws) !== !nowReadOnly) copyGate.reset();
            writerWs = nowReadOnly ? null : ws;
            setMode({ readOnly: nowReadOnly, holder: msg.holder });
          }
        } catch {
          /* not JSON — nothing to do, same as before */
        }
      };

      ws.onclose = (ev) => {
        clearConnectTimer();
        if (settleTimer) clearTimeout(settleTimer);
        settleTimer = null;
        writerWs = null;
        copyGate.reset();
        if (disposed) return;
        // Displaced — checked before the reconnect path, because it is the one
        // close that looks unexpected and must never be retried. See
        // TAKEN_OVER_CLOSE_CODE: reconnecting here re-claims the PTY on top of
        // the human who just took it, which is the whole bug this state exists
        // to prevent. No retry, no onClose() either — the parent should keep
        // this panel mounted so the operator can see what happened and take it
        // back, which is the only remaining action.
        const reason = ev.reason ?? "";
        if (reason !== LEASE_LOST_REASON && (ev.code === TAKEN_OVER_CLOSE_CODE || reason.startsWith(TAKEN_OVER_REASON_PREFIX))) {
          setTakenOverBy(reason.startsWith(TAKEN_OVER_REASON_PREFIX) ? reason.slice(TAKEN_OVER_REASON_PREFIX.length) : reason === OWNER_JOINED_REASON ? OWNER_JOINED_REASON : "");
          setMode(null); // we hold nothing now; the header must not still say "driving"
          setConnState("closed");
          // #216 — was a writeln; the holder footer's displacedHint says this.
          return;
        }
        if (ev.code === AUTH_ENDED_CLOSE_CODE || reason === AUTH_ENDED_REASON) {
          const renewedTo = sessionExpiry();
          if (renewedTo !== null && renewedTo > Date.now() && (openedUnder === null || renewedTo > openedUnder)) {
            retry();
            return;
          }
          setMode(null);
          setConnState("closed");
          const line = !helperRef.current
            ? "[session ended: sign in again to reconnect]"
            : helperOpenRef.current
              ? SUPPORT_HELPER.terminalDropped
              : SUPPORT_HELPER.terminalEnded;
          term.writeln(`\r\n\x1b[2m${line}\x1b[0m`);
          return;
        }
        // Clean, intentional close (1000) => the run finished / we unmounted.
        // Don't reconnect; persistent tmux re-attach is only for UNEXPECTED drops.
        if (ev.code === 1000) {
          setConnState("closed");
          term.writeln(
            `\r\n\x1b[2m[connection closed${ev.reason ? ": " + ev.reason : ""}]\x1b[0m`,
          );
          onCloseRef.current?.();
          return;
        }
        // A socket opened without a ticket shows a browser no status or body when its handshake is refused, so the
        // run's session cap would read as a bare failure. The ticket mint answers it with its reason (attach_ticket.go).
        if (direct && !opened) {
          const g = gen;
          runs.attachTicket(runId).then(() => {
            if (g === gen) retry();
          }, (e: unknown) => {
            if (disposed || g !== gen) return;
            if (e instanceof HttpError && e.reason === ATTACH_CAP_REASON) {
              setMode(null);
              setConnState("error");
              setRefusalCard({ policy: e.policy });
              setErrorMsg(e.message);
              onCloseRef.current?.();
              return;
            }
            retry();
          });
          return;
        }
        retry();
      };

      ws.onerror = () => {
        clearConnectTimer();
        // An error is always followed by a close event, and onclose's own
        // "budget exhausted" arm unconditionally sets "closed" right after —
        // so a setConnState("error") here is dead, never observable (R4-F143
        // — deliberate, untouched). "error" is reached only from the
        // caller's own refusal to attach at all.
      };
    };

    // Unless our own open socket was just promoted in place (doTakeover skips
    // this then), a take-over freed the slot rather than promoting us into it
    // (handleAttachTakeover). After the POST returns 200 the old holder's
    // socket is closed, but ours is still the read-only one the server
    // admitted (or we had none) — so: drop our socket and attach again; the
    // fresh attach registers as holder. Between the eviction and that attach
    // the holder endpoint honestly reports held:false.
    // A deliberate attach replaces any automatic one still pending: a ticket mint in flight (retired by `gen`) or a
    // backoff timer. Without this, one click could open two sockets.
    const cancelPendingAttach = () => {
      gen += 1;
      if (reconnectTimer) clearTimeout(reconnectTimer);
      reconnectTimer = null;
    };

    reclaimRef.current = () => {
      if (disposed) return;
      const cur = wsRef.current;
      if (cur) {
        // Detach the handlers first: this close is OUR teardown, not a drop,
        // and must not run the reconnect/closed bookkeeping on its way out.
        cur.onclose = null;
        cur.onerror = null;
        cur.onmessage = null;
        try {
          cur.close(1000, "reclaiming the writer slot");
        } catch {
          /* already closing — connect() below is what matters */
        }
      }
      wsRef.current = null;
      reconnectAttempts = 0; // a deliberate re-attach starts from a full budget
      cancelPendingAttach();
      connect();
    };

    // #216 — Reconnect: the spent socket is already closed (the browser did
    // that), so just reset the count and attach again, like a fresh mount.
    manualReconnectRef.current = () => {
      if (disposed) return;
      reconnectAttempts = 0;
      setReconnectAttempt(0);
      setReconnectExhausted(false);
      cancelPendingAttach();
      connect();
    };

    suspendRef.current = (on: boolean) => {
      if (disposed || on === suspended) return;
      suspended = on;
      if (on && wasOpen) resumedAfterSignOut = true;
      if (!on) {
        reconnectAttempts = 0;
        setReconnectAttempt(0);
        setReconnectExhausted(false);
        connect();
        return;
      }
      gen += 1;
      if (reconnectTimer) clearTimeout(reconnectTimer);
      reconnectTimer = null;
      if (connectTimer) clearTimeout(connectTimer);
      connectTimer = null;
      if (autoRunTimer) {
        // Not typed yet: the next connect types it instead.
        clearTimeout(autoRunTimer);
        autoRunTimer = null;
        autoRunSent = false;
      }
      const cur = wsRef.current;
      if (cur) {
        // Our own teardown, not a drop: no reconnect bookkeeping on the way out.
        cur.onclose = null;
        cur.onerror = null;
        cur.onmessage = null;
        try {
          cur.close(1000, "signed out");
        } catch {
          /* already closing */
        }
      }
      wsRef.current = null;
      writerWs = null;
      copyGate.reset();
      setMode(null);
      setConnState("closed");
      setErrorMsg("");
      setRefusalCard(null);
    };

    if (suspended) {
      setConnState("closed");
      setErrorMsg("");
      setRefusalCard(null);
    } else {
      connect();
    }

    // Terminal input → WebSocket binary frame (reads the current socket).
    const inputDispose = term.onData((data) => {
      send(new TextEncoder().encode(data));
    });

    const wheelDispose = attachWheelCoalescer(term, send, () => writerWs !== null && writerWs === wsRef.current);

    // Binary paste (e.g. via selection) → WebSocket binary frame.
    const binaryDispose = term.onBinary((data) => {
      send(Uint8Array.from(data, (c) => c.charCodeAt(0)));
    });

    // Shift+Enter / Ctrl+Enter → insert a newline instead of submitting. xterm
    // sends a plain CR for these (indistinguishable from Enter), so we send the
    // Alt+Enter sequence (ESC + CR) which Claude Code and similar TUIs treat as
    // "newline". (Plain Enter still submits; "\\" + Enter also works in Claude.)
    term.attachCustomKeyEventHandler((e) => {
      // R4-F144 (WCAG 2.1.2 No Keyboard Trap) + #133 (chord must be typeable
      // on every layout): decideKey (attach-terminal-keys.ts, table-tested)
      // carries the why. `false` below stops xterm from ALSO forwarding the
      // key — an escape must not also type, and a newline must not also CR.
      if (e.type !== "keydown") return true;
      switch (decideKey(e)) {
        case "escape":
          panelRef.current?.focus(); // tabIndex -1: next Tab continues in document order
          return false;
        case "newline":
          send(new TextEncoder().encode("\x1b\r"));
          return false;
        case "paste": {
          // The browser's own paste event can land while this read waits (on a permission prompt): that one is the paste.
          const before = nativePastes;
          navigator.clipboard?.readText?.().then((text) => nativePastes === before && sendPaste(text)).catch(() => {});
          return false;
        }
        default:
          // A pending copy offer owns Cmd/Ctrl+C (xterm keeps focus, so typing
          // is never swallowed); with none pending, Ctrl+C is the interrupt.
          if (
            offerCopyRef.current &&
            (isMacPlatform() ? e.metaKey && !e.ctrlKey : e.ctrlKey && !e.metaKey) &&
            !e.altKey &&
            !e.shiftKey &&
            e.key.toLowerCase() === "c" &&
            !term.hasSelection()
          ) {
            e.preventDefault();
            offerCopyRef.current();
            return false;
          }
          return true;
      }
    });

    // Native paste (Ctrl+Shift+V, right-click, Cmd+V) → send RAW and STOP xterm's
    // own (bracketed) paste from also firing. Capture phase so this wins over
    // xterm's textarea listener.
    const onPaste = (e: ClipboardEvent) => {
      const text = e.clipboardData?.getData("text");
      if (text == null) return;
      nativePastes += 1;
      e.preventDefault();
      e.stopPropagation();
      sendPaste(text);
    };
    mount.addEventListener("paste", onPaste, true);

    // Resize wiring
    // Observe the terminal's own (flex-grown) box so any layout change — panel
    // resize, fullscreen toggle, window resize — refits and re-sizes the PTY.
    // ResizeObserver and window resize coalesce into one frame, one refit.
    let resizeRaf = 0;
    const scheduleRefit = () => {
      if (resizeRaf) return;
      resizeRaf = requestAnimationFrame(() => {
        resizeRaf = 0;
        refit();
      });
    };
    const resizeObserver = new ResizeObserver(scheduleRefit);
    resizeObserver.observe(mount);
    const onWinResize = scheduleRefit;
    window.addEventListener("resize", onWinResize);

    // Cleanup
    return () => {
      if (resizeRaf) cancelAnimationFrame(resizeRaf);
      // Stop any pending backoff from spawning a new socket after unmount, and
      // mark the close as intentional (so the in-flight ws.onclose won't retry).
      disposed = true;
      disposedFont = true;
      if (reconnectTimer) clearTimeout(reconnectTimer);
      if (autoRunTimer) clearTimeout(autoRunTimer);
      if (connectTimer) clearTimeout(connectTimer);
      cancelAnimationFrame(rafId);
      window.removeEventListener("resize", onWinResize);
      mount.removeEventListener("paste", onPaste, true);
      inputDispose.dispose();
      wheelDispose();
      binaryDispose.dispose();
      copyGate.dispose();
      copyGateRef.current = null;
      unexpose();
      renderer.dispose();
      rendererRef.current = null;
      resizeObserver.disconnect();
      const ws = wsRef.current;
      if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
        ws.close(1000, "component unmounted");
      }
      term.dispose();
      termRef.current = null;
      fitAddonRef.current = null;
      wsRef.current = null;
    };
    // mayEnter is keyed on deliberately: a confirmed non-owner tears the
    // terminal down. operator, operatorResolved and signedOut are read
    // through refs; signedOut acts through suspendRef below.
    // eslint-disable-next-line react-hooks/exhaustive-deps -- refs and setters are stable identities (useRef/useState in the caller)
  }, [runId, tokenOnlyMode, refit, mayEnter, refusal, createdBy]);

  // Declared after the effect above, so on mount it finds suspendRef already
  // set to the state that effect started in, and does nothing.
  React.useEffect(() => {
    suspendRef.current(signedOut);
  }, [signedOut]);
}
