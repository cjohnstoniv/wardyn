/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import type { RendererControl, RendererPref, RendererState } from "./attach-terminal-renderer";
import type { CopyGate, CopyOffer } from "./attach-terminal-clipboard";
import { wsURL } from "../lib/base-path";
import { HttpError, TIMEOUT_STATUS } from "../lib/api/core";
import type { PolicyRef } from "../lib/api/health";
import { ATTACH_CAP_REASON } from "../lib/run-entry";
import type { AttachHolder } from "../lib/types/runs";

export type ConnState = "connecting" | "open" | "reconnecting" | "closed" | "error";

// Bounded reconnect/backoff. The server keeps a PERSISTENT tmux session per run,
// so an unexpected WebSocket drop (proxy hiccup, brief network blip, idle
// timeout) does NOT mean the session is gone — re-attaching restores it. We try
// a few times with exponential backoff before giving up. A CLEAN close (code
// 1000, e.g. component unmount or the run finishing) is intentional and is never
// retried.
export const MAX_RECONNECT_ATTEMPTS = 4;

// Only a refusal that will not change ends a ticket mint for good (owner-only, the session cap, signed out, not
// found). No answer at all, a 5xx and a 429 are the network or the daemon coming back, except the session cap:
// the server answers it with a 503 that names its reason, and it will not change by asking again.
export const mintMayRecover = (e: unknown): boolean =>
  !(e instanceof HttpError) ||
  (e.reason !== ATTACH_CAP_REASON && (e.status === TIMEOUT_STATUS || e.status === 429 || e.status >= 500));
export const RECONNECT_BASE_DELAY_MS = 600;
export const RECONNECT_MAX_DELAY_MS = 5000;

// ponytail: a handshake that neither completes nor closes (R4-F143). Every
// state here is driven off the socket's open/close/error events, and a
// WebSocket upgrade can do none of the three — the deploy README's own
// warning, "an ingress controller in front of it must not buffer or strip
// the 101 upgrade" (deploy/helm/wardyn/README.md), names exactly a proxy
// that accepts the TCP connection and then sits on it. Measured in Chromium:
// "Connecting…" with a spinner, no message, indefinitely. This deadline
// turns that silence into a failed attempt for the reconnect budget below,
// so the panel reaches the same honest closed state a refused socket does.
// Longer than any healthy upgrade (one round trip), shorter than a human's
// patience.
export const CONNECT_TIMEOUT_MS = 15_000;

// The daemon accepts the socket and sends the attach-mode frame before the guest has started the shell, so an open
// proves nothing about the terminal. The reconnect budget comes back only once the socket has carried a terminal
// byte, or has stayed open this long (a quiet shell is still a shell).
export const SETTLED_OPEN_MS = 15_000;

// The displacement contract (internal/api/attach_holder.go): a take-over
// closes the displaced client's socket with code 1008 (StatusPolicyViolation)
// and a reason of exactly `taken over by <principal>`. That close must not
// take the bounded-reconnect path above: the reconnect would land this
// browser straight back on the PTY as a competing client — the exact
// two-clients-fighting state the holder registry exists to end — and it
// would do it while the new holder is typing. We match on the code and on
// the reason prefix (a proxy that rewrites the code still forwards the
// reason, and vice versa: either signal alone is enough to stop). Every
// other close keeps the reconnect path.
export const TAKEN_OVER_CLOSE_CODE = 1008;
export const TAKEN_OVER_REASON_PREFIX = "taken over by ";
/** The 1008 that is no take-over (attach_lease.go): the hold on the terminal lapsed. It reconnects, and the server decides
 *  whether it comes back driving or watching whoever holds it now. */
export const LEASE_LOST_REASON = "attach lease lost";
/** The close reason of a helper whose terminal the run's owner took (the server's support arm). Exactly this and no other. */
export const OWNER_JOINED_REASON = "The run's owner joined";

// The authority contract (internal/api/attach_authority.go): an open socket
// whose sign-in stopped authorizing it (signed out, revoked or expired) is
// closed with 4401 and the reason "session ended". A check that gets no answer
// closes 1013 once the session budget runs out, which takes the reconnect path
// below. Reconnecting would only fail the same check, so like a
// take-over it is final: no retry. The one exception is a session renewed
// since the socket opened: the socket keeps the expiry its handshake saw, so
// it ends at that while the session lives on, and a fresh ticket opens it again.
export const AUTH_ENDED_CLOSE_CODE = 4401;
export const AUTH_ENDED_REASON = "session ended";

// Helpers

/** The grid the container would fit, whatever the local grid is pinned to. */
export function realFit(fit: FitAddon | null): { cols: number; rows: number } | null {
  try {
    const d = fit?.proposeDimensions();
    return d && d.cols > 0 && d.rows > 0 ? { cols: d.cols, rows: d.rows } : null;
  } catch {
    return null;
  }
}

export function buildWsUrl(runId: string, ticket?: string, cols?: number, rows?: number): string {
  const q = new URLSearchParams();
  if (ticket) q.set("ticket", ticket);
  if (cols && rows && cols > 0 && rows > 0) {
    q.set("cols", String(cols));
    q.set("rows", String(rows));
  }
  const base = wsURL(`/runs/${encodeURIComponent(runId)}/attach`);
  const qs = q.toString();
  return qs ? `${base}?${qs}` : base;
}

export interface UseAttachSessionArgs {
  runId: string;
  signedOut: boolean;
  operator: boolean;
  operatorResolved: boolean;
  /** The one entry rule (lib/run-entry.ts), decided by the caller. */
  mayEnter: boolean;
  /** What to say when it is false. */
  refusal: string;
  /** Who created the run: a service run's sponsor arm is the one that answers a 404 run_not_found. */
  createdBy?: string;
  tokenOnlyMode: boolean;
  /** The signed-in person helps through an accepted support grant: the end line says so, not "sign in again". */
  supportHelper?: boolean;
  containerRef: React.RefObject<HTMLDivElement | null>;
  panelRef: React.RefObject<HTMLDivElement | null>;
  termRef: React.MutableRefObject<Terminal | null>;
  fitAddonRef: React.MutableRefObject<FitAddon | null>;
  wsRef: React.MutableRefObject<WebSocket | null>;
  onCloseRef: React.RefObject<(() => void) | undefined>;
  autoRunRef: React.RefObject<string | undefined>;
  onOutputRef: React.RefObject<((chunk: string) => void) | undefined>;
  reclaimRef: React.MutableRefObject<() => void>;
  manualReconnectRef: React.MutableRefObject<() => void>;
  refit: (force?: boolean) => void;
  /** The writer's grid an observer's terminal is pinned to; null = fit the container. */
  observerPinRef: React.MutableRefObject<{ cols: number; rows: number } | null>;
  setConnState: React.Dispatch<React.SetStateAction<ConnState>>;
  setErrorMsg: React.Dispatch<React.SetStateAction<string>>;
  /** Set only for a refusal that is a governance limit (the session cap, or an envelope carrying a policy): the why card shows for it. */
  setRefusalCard: React.Dispatch<React.SetStateAction<{ policy?: PolicyRef } | null>>;
  setMode: React.Dispatch<React.SetStateAction<{ readOnly: boolean; holder?: AttachHolder } | null>>;
  setTakenOverBy: React.Dispatch<React.SetStateAction<string | null>>;
  setReconnectAttempt: React.Dispatch<React.SetStateAction<number>>;
  setReconnectExhausted: React.Dispatch<React.SetStateAction<boolean>>;
  /** The clipboard gate (attach-terminal-clipboard.ts): its offer and notice state, and its handle. */
  setCopyOffer: React.Dispatch<React.SetStateAction<CopyOffer | null>>;
  setCopyNotice: React.Dispatch<React.SetStateAction<string | null>>;
  copyGateRef: React.MutableRefObject<CopyGate | null>;
  /** The run's data_out rule keeps its content in: read when a copy is asked, so it follows the rule without a reconnect. */
  keepsInRef: React.MutableRefObject<boolean>;
  /** Set while an offer card is up: Cmd/Ctrl+C in the terminal copies the offer. */
  offerCopyRef: React.MutableRefObject<(() => void) | null>;
  /** A clicked link that needs the confirm dialog (attach-terminal-links.ts). */
  setLinkTarget: React.Dispatch<React.SetStateAction<URL | null>>;
  /** The renderer (attach-terminal-renderer.ts): its live handle, the stored choice, and what is in use. */
  rendererRef: React.MutableRefObject<RendererControl | null>;
  rendererPrefRef: React.RefObject<RendererPref>;
  setRenderer: React.Dispatch<React.SetStateAction<RendererState>>;
}
