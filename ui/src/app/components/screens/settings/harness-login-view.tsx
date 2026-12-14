/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What the harness sign-in pane draws for each phase; the pane owns the state and the watch.
import * as React from "react";
import {
  Loader2,
  ShieldCheck,
  TriangleAlert,
  KeyRound,
  Square,
  CornerDownLeft,
} from "lucide-react";
import { AttachTerminal, type AttachTerminalHandle } from "../../attach-terminal";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import {
  LOGIN_SANDBOX_READ_RETRYING,
  LOGIN_SANDBOX_SLOW_START,
  type StartWaitVerdict,
} from "./login-start-wait";
import { CAPTURE_HANDOFF, CAPTURE_VERIFYING } from "./capture-confirm";
import { openSignInTab } from "./auth-tab-handle";
import { SIGNIN_PROGRESS } from "./login-pane-copy";
import { MODEL_ACCESS_BANNER } from "../../wardyn/model-access-copy";
import RunSignInStrip from "../run-detail/run-sign-in-strip";
import { SignInDoorState, SignInSteps, signInStepOf } from "./signin-progress";
import { loginFlow } from "./login-flows";

// Force the login terminal wide so `claude setup-token` never hard-wraps the
// OAuth URL (~250 chars) or the token across lines — a narrow PTY wrap mid-URL
// dropped response_type=code and produced "Invalid OAuth Request" on the opened
// tab. AttachTerminal pins BOTH the PTY and the visual xterm grid to this width
// (the pane scrolls horizontally): the CLI is a full-screen TUI that
// cursor-addresses whatever grid it is told, so a decoupled wide-PTY/narrow-view
// split interleaved its redraw frames into garbage on screen. Wrap-proofing the
// extractors instead is a dead end — rejoining a wrapped URL cannot tell where
// the URL ends and the next word begins, and a fused tail corrupts &state=.
const LOGIN_PTY_COLS = 512;

export type Phase = "launching" | "starting" | "attached" | "saving" | "done" | "error";

export interface HarnessLoginViewProps {
  phase: Phase;
  imageFailed: boolean;
  error: string;
  flow: ReturnType<typeof loginFlow>;
  waitNote: StartWaitVerdict;
  pulling: boolean;
  running: boolean;
  interactiveStarted: boolean;
  codeShown: boolean;
  onCodeShown: () => void;
  startingSentence: string;
  runId: string | null;
  launchedAt: string;
  cancel: () => void;
  launch: () => Promise<void>;
  refused: boolean;
  stuck: boolean;
  everAttached: boolean;
  authUrl: string;
  deviceCode: string;
  tabOpened: boolean;
  setTabOpened: (v: boolean) => void;
  termRef: React.RefObject<AttachTerminalHandle | null>;
  handleOutput: (chunk: string) => void;
  autoCaptured: boolean;
  signedIn: boolean;
  code: string;
  setCode: (v: string) => void;
  sendCode: () => void;
  token: string;
  setToken: (v: string) => void;
  saveToken: (explicit?: string) => Promise<void>;
}

export function HarnessLoginView({
  phase, imageFailed, error, flow, waitNote, pulling, running, interactiveStarted, codeShown, onCodeShown,
  startingSentence, runId, launchedAt, cancel, launch, refused, stuck, everAttached, authUrl, deviceCode, tabOpened,
  setTabOpened, termRef, handleOutput, autoCaptured, signedIn, code, setCode, sendCode, token, setToken, saveToken,
}: HarnessLoginViewProps) {
  const startingStep = signInStepOf({ pulling, running, interactiveStarted, codeShown });
  return (
    <div className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-3" data-testid="harness-login-pane">
      {/* State 7: the list stops at the step that failed, above its reason. */}
      {phase === "error" && imageFailed && <SignInSteps step="download-failed" provider={flow.providerName} />}

      {/* The door's note for a sign-in that runs in a sandbox: only once a run answered, never for a server sign-in. */}
      {flow.capture === "helper" && runId && (
        <p className="text-body text-muted-foreground">{MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE}</p>
      )}

      {error && (
        <div
          role="alert"
          className={`flex items-start gap-2 rounded-lg px-3 py-2 text-xs ${imageFailed ? "border border-danger/30 bg-danger-subtle text-danger" : "border border-warning/30 bg-warning-subtle text-warning"}`}
        >
          <TriangleAlert className="mt-0.5 size-4 shrink-0" />
          {/* The server's detail is a wire value, so it reads as one. */}
          <p className={imageFailed ? "break-all font-mono" : undefined}>{error}</p>
        </div>
      )}

      {/* The wait, as the door's steps (#628) — the person stays here, not on
          a blank tab. Cancel is live from the first moment: during the launch
          POST it latches `dismissedRef`, and the id that POST returns is
          killed on arrival; after it, the id is killed directly. */}
      {(phase === "launching" || phase === "starting") && (
        <div className="space-y-2" data-testid="login-sandbox-starting">
          <SignInSteps step={startingStep} provider={flow.providerName} />
          {/* A failing read outranks everything; a download says so plainly;
              otherwise only a slow start earns a line — the substrate's
              reason when it has one, the clock's hedged guess when not. */}
          {(waitNote === "retrying" || pulling || startingStep === "wait" || waitNote === "slow") && (
            <p role="status" className="text-xs leading-relaxed text-muted-foreground">
              {waitNote === "retrying"
                ? LOGIN_SANDBOX_READ_RETRYING
                : startingStep === "wait"
                  ? SIGNIN_PROGRESS.WAIT_HINT(flow.providerName)
                  : pulling
                    ? SIGNIN_PROGRESS.DOWNLOAD_HINT
                    : startingSentence || LOGIN_SANDBOX_SLOW_START}
            </p>
          )}
          {/* The sandbox's own device code, as the run page shows it, from the moment the
              sign-in reports one — before the terminal is attached. Only the AWS sign-in
              has a device code to read (the route 409s the others). While a retry is launching, the id is
              still the old run's, which can answer until its kill lands: its code is not this launch's (#3407). */}
          {phase === "starting" && flow.capture === "helper" && runId && launchedAt && <RunSignInStrip runId={runId} onWaiting={onCodeShown} />}
          <Button size="sm" variant="ghost" onClick={cancel}>
            {SIGNIN_PROGRESS.CANCEL}
          </Button>
        </div>
      )}

      {phase === "error" && imageFailed && (
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="ghost" onClick={cancel}>
            {SIGNIN_PROGRESS.CANCEL}
          </Button>
          <Button size="sm" onClick={() => void launch()}>
            {SIGNIN_PROGRESS.RETRY}
          </Button>
        </div>
      )}

      {phase === "error" && !imageFailed && (
        <div className="flex flex-wrap gap-2">
          {/* U-11: suppressed on a 409 — the refusal above already says why, and
              a retry earns the identical answer. Cancel remains the way out. */}
          {!refused && !stuck && (
            <Button size="sm" onClick={() => void launch()}>
              <KeyRound className="size-3.5" /> Try again
            </Button>
          )}
          {/* `cancel`, not a bare onCancel: an error can now arrive while the
              sandbox is still ALIVE — the wait ended because Wardyn stopped
              being able to read the run, not because the run stopped — and
              backing out of that without a kill is the orphan P5 exists to end.
              Harmless on the arms that already killed it (killRun on a dead run
              is a caught no-op) and on a launch that never got an id. */}
          <Button size="sm" variant="ghost" onClick={cancel}>
            Cancel
          </Button>
        </div>
      )}

      {/* A refused helper capture keeps the terminal mounted, read-only in
          effect: the run is already killed (the failMarker branch above), so
          the socket just closes — but the scrollback (device-code chatter,
          the portal's reply, the helper's own preceding lines) stays on
          screen beside the alert instead of vanishing with it, since the
          extracted sentence is the operator's only other artifact. The
          interactive bits below (paste boxes, the helper's own Cancel) are
          suppressed in error phase — Try again/Cancel above already cover it. */}
      {(phase === "attached" || phase === "saving" || (phase === "error" && flow.capture === "helper" && everAttached)) && runId && (
        <div className="space-y-2">
          {phase === "attached" && (
            <SignInDoorState
              provider={flow.providerName}
              url={authUrl}
              code={deviceCode}
              opened={tabOpened}
              showUrl={flow.capture === "helper"}
              // Finding 7a: this click is the gesture the popup needs — never
              // a poll tick. A blocked open stays on the ready state, whose
              // copy-link fallback is already on screen.
              onOpen={() => {
                if (openSignInTab(authUrl)) setTabOpened(true);
              }}
            />
          )}
          <AttachTerminal
            ref={termRef}
            runId={runId}
            /* helper flows (aws): the sandbox runs the pair itself — see
               SELFRUN_MARKER above. Every other provider still auto-types. */
            autoRun={flow.capture === "helper" ? undefined : flow.cmd}
            onOutput={handleOutput}
            ptyCols={LOGIN_PTY_COLS}
            heightClass="h-96"
          />
          {phase === "error" ? null : phase === "saving" && !autoCaptured && flow.capture === "helper" ? (
            /* R-8: the corroboration round trip, narrated. Deliberately NOT the
               "captured" note below — the server has not agreed yet. Helper
               flows only: a scrape flow's `saving` with no autoCapture is a
               manual token paste, which keeps its own row (and its own Save
               spinner) and would be told about an AWS sign-in it never made. */
            /* A live region, like the error path's role="alert" beside
               it — a note that narrates a silent round trip is silence again
               for a screen-reader user. role="status" (polite), not "alert":
               this is one bounded fetch, not the Agents banner's poll loop. */
            <div className="flex flex-wrap items-center gap-2">
              <p
                role="status"
                className="flex flex-1 items-center gap-2 text-xs text-muted-foreground"
                data-testid="capture-verifying-note"
              >
                <Loader2 className="size-3.5 animate-spin" /> {CAPTURE_VERIFYING}
              </p>
              {/* review-1 S1 (design point 3): the SHORT round trip disagreeing
                  no longer ends the pane — the background watch keeps trying,
                  up to its own bound (terminal + 5 min grace, or 45 min
                  absolute). Without a way out here, a forged marker parked a
                  person on this note with nothing to do for however long that
                  takes. `cancel` kills the run, aborts the watch and closes
                  the tab — the same button does that everywhere else. */}
              <Button size="sm" variant="outline" onClick={cancel}>
                <Square className="size-3.5" /> Cancel
              </Button>
            </div>
          ) : autoCaptured ? (
            <p className="flex items-center gap-2 text-xs text-success" data-testid="auto-capture-note">
              {phase === "saving" ? <Loader2 className="size-3.5 animate-spin" /> : <ShieldCheck className="size-3.5" />}
              {flow.capture === "helper"
                ? "SSO session captured — connecting…"
                : "Token detected — connecting your subscription…"}
            </p>
          ) : flow.capture === "helper" ? (
            /* Device-code flow: the code is entered on the AWS verification PAGE,
               not in the terminal, and the credential is uploaded by the in-sandbox
               helper — so there is no code field and nothing to paste here.
               Finding 7b: swaps to CAPTURE_HANDOFF once `signedIn` (a hint). */
            <div className="flex flex-wrap items-center gap-2">
              <p className="flex-1 text-xs leading-relaxed text-muted-foreground" data-testid="helper-flow-note">
                {signedIn ? CAPTURE_HANDOFF : ""}
              </p>
              <Button size="sm" variant="outline" onClick={cancel}>
                <Square className="size-3.5" /> Cancel
              </Button>
            </div>
          ) : (
            <div className="space-y-2">
              {/* Primary interaction: paste the login-page code; we type it into
                  the terminal's stdin so the operator never needs Ctrl+Shift+V. */}
              <label className="block text-xs font-medium text-foreground" htmlFor="harness-login-code">
                Paste the code from the login page
              </label>
              <div className="flex flex-wrap items-center gap-2">
                <Input
                  id="harness-login-code"
                  value={code}
                  onChange={(e) => setCode(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") sendCode();
                  }}
                  placeholder="paste the code Claude gave you, then press Enter"
                  className="h-9 min-w-[18rem] flex-1 font-mono"
                  aria-label="login code"
                />
                <Button size="sm" onClick={sendCode} disabled={!code.trim()}>
                  <CornerDownLeft className="size-3.5" /> Send code
                </Button>
                <Button size="sm" variant="outline" onClick={cancel}>
                  <Square className="size-3.5" /> Cancel
                </Button>
              </div>
              {/* Fallback: paste the final token directly if auto-capture missed. */}
              <details className="text-xs text-muted-foreground">
                <summary className="cursor-pointer select-none py-1">Token didn&apos;t auto-capture?</summary>
                <div className="mt-1 flex flex-wrap items-center gap-2">
                  <Input
                    value={token}
                    onChange={(e) => setToken(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") void saveToken();
                    }}
                    placeholder="paste the sk-ant-oat… token"
                    className="h-9 min-w-[18rem] flex-1 font-mono"
                    aria-label="setup-token"
                    type="password"
                  />
                  <Button
                    size="sm"
                    variant="secondary"
                    onClick={() => void saveToken()}
                    disabled={phase === "saving" || !token.trim()}
                  >
                    {phase === "saving" ? (
                      <Loader2 className="size-3.5 animate-spin" />
                    ) : (
                      <ShieldCheck className="size-3.5" />
                    )}
                    Save token
                  </Button>
                </div>
              </details>
            </div>
          )}
        </div>
      )}

      {phase === "done" && (
        <p className="flex items-center gap-2 text-xs text-success">
          <ShieldCheck className="size-3.5" /> Token captured — {flow.doneLabel}.
        </p>
      )}
    </div>
  );
}
