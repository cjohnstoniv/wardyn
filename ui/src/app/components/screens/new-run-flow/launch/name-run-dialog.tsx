/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Name this run: the last step before the create. Opening it asks the server one
// fresh question, and "Checked just now" and the summary under it come only from
// that answer. A create the check did not foresee is shown here in the server's
// own sentence, with the typed title and description kept. A credential refusal
// opens the existing door for it; signing in re-checks, and Launch is pressed again.

import * as React from "react";
import { Check, Loader2 } from "lucide-react";
import { HttpError } from "../../../../lib/api/core";
import { isCredentialRefusal, isGitCredentialRefusal } from "../../../../lib/api/runs";
import { WALL_PRESET_REASON } from "../../../../lib/api/wall-presets";
import { ADO_PAT } from "../../../../lib/ado-pat-copy";
import type { SCMAccessPAT } from "../../../../lib/types/ado-pat";
import type { CreateRunResult } from "../../../../lib/types/run-create";
import { Button } from "../../../ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle } from "../../../ui/dialog";
import { Input } from "../../../ui/input";
import { Label } from "../../../ui/label";
import { Textarea } from "../../../ui/textarea";
import { NR_LAUNCH } from "../../../wardyn/copy/new-run/launch";
import { NR_RUN } from "../../../wardyn/copy/new-run/run";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { AdoLaunchNote, AdoOwnTokenNote, adoLaunchNoteKind } from "../../../wardyn/ado-run-token-line";
import { scheduledRuns, startInstant, startWire, whenText, zoneWeekday } from "../../../../lib/schedule";
import { useOwnTokenRows } from "../../../../lib/hooks/use-own-token-rows";
import { useModelAccessDoor, useShellSetupStatus } from "../../../wardyn/model-access-context";
import { PolicyRemedy } from "../../../wardyn/policy-remedy";
import { useAdoLaunchDoor } from "../checks/use-ado-launch-door";
import { rememberedPreset } from "../steps/tools/use-wall-presets";
import { intentToWire } from "../draft/intent-to-wire";
import { launchStart, repeatLine, repeatWeekday, startHeld, startHeldText, startProblemText } from "../draft/launch-start";
import { RUN_SCHEDULE } from "../../../wardyn/copy/run-schedules";
import type { NewRunLocation } from "../draft/new-run-url";
import type { RunIntent } from "../draft/run-intent";
import { useDraftIdentity, useIntentChecks } from "../draft/use-intent-checks";
import { useNewRunDispatch, useNewRunDraft } from "../new-run-route";
import { BarrierChip } from "../review/barrier-chip";
import { mcpRefusalFixes } from "../review/mcp-refusal-fix";
import { RefusalFixButtons } from "../review/refusal-fix-buttons";
import { cpuNumber, resolvedLifetime, resolvedLifetimeText } from "../review/format";
import type { ReviewPreflight } from "../review/review-seams";
import { AdoLaunchDialog } from "./ado-launch-dialog";
import { unchangedSince, useLaunchRun, type PendingLaunch } from "./use-launch-run";

// Only the manual check runs here: nothing is asked again while the person types.
const MANUAL_ONLY = { local: false, backendArm: false, modelArm: false };

/**
 * pool · CPU · lifetime, from what the server just answered; a part it did not give is left out.
 * The lifetime is the resolved end: no end when asked for and allowed, else the ask held to the answer's cap,
 * or the answer's default when nothing was asked.
 */
export function summaryLine(pre: ReviewPreflight, intent: RunIntent): string {
  const pool = pre.runner_pool?.name;
  const cpuMillis = pre.resources_applied?.cpu_millis.applied;
  const lifetimeLimit = pre.limits?.lifetime_sec;
  const cpu = cpuMillis === undefined ? undefined : cpuNumber(cpuMillis);
  const lifetime = lifetimeLimit ? resolvedLifetimeText(resolvedLifetime(intent, pre.limits)) : undefined;
  if (pool && cpu !== undefined && lifetime !== undefined) return NR_LAUNCH.SUMMARY(pool, cpu, lifetime);
  const parts = [pool, cpu === undefined ? undefined : NR_SHARED.CPU(cpu), lifetime].filter((p): p is string => !!p);
  return parts.length ? parts.reduce((all, part) => NR_SHARED.JOIN(all, part)) : "";
}

export interface NameRunDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The create answered 2xx: the caller moves to the Launched screen. `edited`: the draft changed after Launch was pressed. */
  onCreated: (created: CreateRunResult, edited: boolean) => void;
  /** A repeating start made its schedule: the caller moves to the Schedules screen. */
  onScheduled?: (edited: boolean) => void;
  /** The create in flight, held by the dialog's owner so that closing and reopening cannot start a second. */
  pending?: PendingLaunch;
  /** Moves to a step, as a refusal's fix does (Choose another runner); a fix that goes somewhere closes the dialog first. */
  go?: (loc: NewRunLocation) => void;
}

export function NameRunDialog({ open, onOpenChange, onCreated, onScheduled, pending, go }: NameRunDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        onOpenAutoFocus={(e) => {
          // Input forwards no ref under React 18, so the first field is found by id.
          e.preventDefault();
          (e.currentTarget as HTMLElement).querySelector<HTMLInputElement>("#name-run-title")?.focus();
        }}
      >
        <NameRunForm onOpenChange={onOpenChange} onCreated={onCreated} onScheduled={onScheduled} pending={pending} go={go} />
      </DialogContent>
    </Dialog>
  );
}

function NameRunForm({ onOpenChange, onCreated, onScheduled, pending, go }: Pick<NameRunDialogProps, "onOpenChange" | "onCreated" | "onScheduled" | "pending" | "go">) {
  const draft = useNewRunDraft();
  const dispatch = useNewRunDispatch();
  const identity = useDraftIdentity();
  const modelDoor = useModelAccessDoor();
  const adoDoor = useAdoLaunchDoor();
  const launchButton = React.useRef<HTMLButtonElement>(null);
  const { title, description } = draft.launch;

  const wire = React.useMemo(() => intentToWire(draft.intent), [draft.intent]);
  const checks = useIntentChecks({
    body: wire.body,
    selectionKey: "",
    identity,
    externalRevision: "",
    sourceRefreshPending: false,
    autoCheck: MANUAL_ONLY,
    doorOpen: false,
    adoDoorOpen: false,
    // A dialog left open asks again, so "Checked just now" and a refusal that holds Launch stay true.
    recheckOnExpiry: true,
  });
  const check = checks.preflight;
  // Opening the dialog asks, and so does a change of the request under it (Review can drop a refused choice); the
  // answer on Review is never reused.
  React.useEffect(() => {
    void check();
  }, [check, checks.generation]);
  // The Azure DevOps door, from its own dialog or from the note under a refusal: once it is done, ask again.
  const adoBusy = adoDoor.dialog.open || adoDoor.dialog.connecting;
  const wasAdoBusy = React.useRef(false);
  React.useEffect(() => {
    if (wasAdoBusy.current && !adoBusy) void check();
    wasAdoBusy.current = adoBusy;
  }, [adoBusy, check]);
  const { status } = useShellSetupStatus();
  const on = scheduledRuns(status);
  // A start later: its line, or the reason it can't launch yet. Nothing here when the run starts now.
  const now = Date.now();
  const start = launchStart(draft, on, now);
  // The first start the server named when it refused a weekly schedule's confirmed weekday (run_schedule_weekday_moved),
  // for the start it was refused for: the line and the next create use its weekday, so a clock that disagrees with the
  // server's cannot ask the same question again. A change to the repeat, time or zone drops it.
  const [moved, setMoved] = React.useState<{ key: string; first: number } | null>(null);
  const startKey = start ? `${start.choice.repeat ?? ""}|${start.choice.time}|${start.choice.zone}` : "";
  // A Later start the switch, off or not known, does not keep: Launch is held, never turned into a launch now,
  // until the person chooses Run now (or the server says the switch is on).
  const held = startHeld(draft, on);
  const repeat = start?.choice.repeat;
  const startAt = start && !start.problem && !repeat ? startInstant(start.choice) : null;
  // A start a few seconds out passes while the dialog is open: draw again then, so its line and Launch say so.
  const [, redraw] = React.useState(0);
  React.useEffect(() => {
    if (startAt === null) return;
    const timeout = setTimeout(() => redraw((n) => n + 1), Math.max(0, startAt - Date.now()) + 1);
    return () => clearTimeout(timeout);
  }, [startAt]);
  const serverFirst = moved && moved.key === startKey ? moved.first : undefined;
  const serverWeekday = start && serverFirst !== undefined ? zoneWeekday(serverFirst, start.choice.zone) : undefined;
  const repeats = start && !start.problem && repeat ? repeatLine(start.choice, now, serverFirst) : null;
  // The weekday that line names is the one confirmed: the create sends it, and the server asks again if it has moved.
  const weekday = start && !start.problem && repeat ? (serverWeekday ?? repeatWeekday(start.choice, now)) : undefined;
  const ownRows = useOwnTokenRows(status);
  const adoAccess = status?.unreachable ? undefined : (status?.scm_access as SCMAccessPAT | undefined);

  // The last refused launch was an Azure DevOps credential one: only then is a missing own token its likely cause.
  const [gitCredentialRefused, setGitCredentialRefused] = React.useState(false);
  // The reason of the last refused launch, which picks the fix beside its sentence.
  const [launchReason, setLaunchReason] = React.useState("");
  const refused = (e: unknown) => {
    setLaunchReason(e instanceof HttpError ? e.reason : "");
    // The server's first start now falls on another weekday: that start, in the body as an RFC 3339 time, is the one to
    // confirm next.
    const detail = e instanceof HttpError && e.reason === "run_schedule_weekday_moved" ? (e.detail ?? "") : "";
    const movedTo = /^\d{4}-\d\d-\d\dT/.test(detail) ? Date.parse(detail) : NaN;
    if (Number.isFinite(movedTo)) setMoved({ key: startKey, first: movedTo });
    // The wall preset was deleted after Review loaded: it stays chosen, as an error, and Review holds Launch.
    const preset = draft.intent.wall_preset;
    if (preset && e instanceof HttpError && e.reason === WALL_PRESET_REASON.UNKNOWN) {
      dispatch({ type: "guided", patch: { wallPresetGone: { id: preset, name: rememberedPreset(preset)?.name ?? "" } } });
    }
    setGitCredentialRefused(isGitCredentialRefusal(e));
    adoDoor.notifyLaunchError(e);
    if (!isCredentialRefusal(e)) return;
    // The door of the provider the refusal names, never the one on screen.
    if (e instanceof HttpError && e.provider) {
      modelDoor.openDoor({ for: { provider: e.provider }, returnTo: launchButton.current, onSignedIn: () => void check() });
    }
    void modelDoor.refresh();
  };
  // The draft the request was made from: an answer that comes after an edit must not clear it.
  const sent = React.useRef(draft);
  const edited = () => !!pending && !(pending.draft.current && unchangedSince(pending.draft.current, sent.current));
  const create = useLaunchRun(identity, (created) => onCreated(created, edited()), refused, pending);

  const pre = checks.preflightIsCurrent ? (checks.preflightResult as ReviewPreflight | null) : null;
  const answered = pre !== null;
  // A recheck of an answer or a refusal already on screen changes nothing until it lands: Launch keeps its focus and
  // the refusal is not announced again.
  const checking = !answered && checks.preflightError === null && (checks.preflighting || !checks.preflightNotChecked);
  const sentence = create.refusal ?? (checking ? null : checks.preflightError);
  // The note for a launch the token refused. When the server's sentence is the note's own, it is said once.
  const adoNote = create.refusal && adoDoor.refusal ? adoLaunchNoteKind(adoAccess, adoDoor.refusal) : null;
  const refusalIsAdoNote = adoNote === "blocked" && sentence === ADO_PAT.LAUNCH_POLICY_REFUSED;
  // An MCP server's refusal comes with the buttons that fix it, the same ones Review shows.
  const fixes = mcpRefusalFixes(sentence ? { reason: create.refusal ? launchReason : checks.preflightReason, text: sentence } : null, pre?.access, draft.intent);
  const named = title.trim() !== "";
  const canLaunch = named && !checking && !create.creating && !checks.preflightBlock && !start?.problem && !held;
  // The visible reason a held Launch is held: the missing title, the check in flight, or the refusal.
  const heldBy = canLaunch || create.creating ? undefined : !named ? "name-run-required" : checking ? "name-run-checking" : sentence ? "name-run-sentence" : start?.problem || held ? "name-run-start" : undefined;
  // Run now unmounts the button that had focus: focus goes to Launch, or to the title while Launch is still held.
  const ranNow = React.useRef(false);
  React.useEffect(() => {
    if (!ranNow.current || held) return;
    ranNow.current = false;
    (canLaunch ? launchButton.current : document.getElementById("name-run-title"))?.focus();
  }, [held, canLaunch]);

  return (
    <>
      <form
        className="grid gap-4"
        aria-busy={create.creating}
        onSubmit={(e) => {
          e.preventDefault();
          if (!canLaunch) return;
          // The clock may have passed the start since the last draw.
          if (launchStart(draft, on, Date.now())?.problem) return redraw((n) => n + 1);
          sent.current = draft;
          const session = draft.origin.kind === "assistant" ? draft.origin.assistantSession : undefined;
          if (start && repeat) {
            // A repeating start is a schedule: the create request goes in it, with no start time of its own.
            const request = intentToWire(draft.intent, { title: title.trim(), description: description.trim() }).body;
            void create.schedule({ name: title.trim(), every: repeat, ...(weekday === undefined ? {} : { weekday }), time: start.choice.time, time_zone: start.choice.zone, request }, () => onScheduled?.(edited()), session);
            return;
          }
          void create.launch(intentToWire(draft.intent, { title: title.trim(), description: description.trim(), start: start && startWire(start.choice) }).body, session);
        }}
      >
        <DialogTitle>{NR_LAUNCH.TITLE}</DialogTitle>
        <DialogDescription>{NR_LAUNCH.INTRO}</DialogDescription>

        <div className="space-y-2">
          <div className="flex items-center gap-2">
            <Label htmlFor="name-run-title">{NR_LAUNCH.TITLE_LABEL}</Label>
            <span id="name-run-required" className="text-xs text-muted-foreground">{NR_SHARED.REQUIRED}</span>
          </div>
          <Input
            id="name-run-title"
            required
            value={title}
            placeholder={NR_LAUNCH.TITLE_PLACEHOLDER}
            onChange={(e) => dispatch({ type: "launchFields", patch: { title: e.target.value } })}
          />
        </div>

        <div className="space-y-2">
          <div className="flex items-center gap-2">
            <Label htmlFor="name-run-description">{NR_LAUNCH.DESCRIPTION_LABEL}</Label>
            <span className="text-xs text-muted-foreground">{NR_SHARED.OPTIONAL}</span>
          </div>
          <Textarea
            id="name-run-description"
            value={description}
            placeholder={NR_LAUNCH.DESCRIPTION_PLACEHOLDER}
            onChange={(e) => dispatch({ type: "launchFields", patch: { description: e.target.value } })}
          />
        </div>

        {/* The dialog has no start fields, so its start line and held row appear unasked: polite, never an alert. */}
        {start && (
          <p id="name-run-start" role="status" className={start.problem ? "text-sm text-danger" : "text-sm"}>
            {start.problem ? startProblemText(start.problem, repeat) : <strong>{repeats ?? NR_RUN.STARTS(whenText(startAt ?? 0, start.choice.zone))}</strong>}
          </p>
        )}
        {held && (
          <div className="flex flex-wrap items-center justify-between gap-3">
            <p id="name-run-start" role="status" className="min-w-0 flex-[1_1_20rem] text-sm text-danger">{startHeldText(held)}</p>
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => {
                ranNow.current = true;
                dispatch({ type: "schedule", schedule: undefined });
              }}
            >
              {NR_RUN.TIMING_NOW}
            </Button>
          </div>
        )}

        <div
          className={!checking && answered ? "flex gap-3 rounded-lg border border-success/25 bg-success-subtle p-3" : "flex flex-col gap-2 rounded-md border border-border p-3"}
          data-testid="name-run-summary"
        >
          {checking && <p id="name-run-checking" role="status" className="text-sm text-muted-foreground">{NR_LAUNCH.CHECKING}</p>}
          {!checking && answered && (
            <>
              <Check aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-success" />
              <div className="flex min-w-0 flex-1 flex-wrap items-center justify-between gap-3">
                <p className="flex flex-col gap-0.5 text-sm">
                  <strong>{NR_LAUNCH.CHECKED_JUST_NOW}</strong>
                  <span className="text-muted-foreground">{summaryLine(pre, draft.intent)}</span>
                </p>
                <BarrierChip cc={pre.enforced_confinement_class} />
              </div>
            </>
          )}
          {!checking && !answered && checks.preflightError !== null && (
            <Button type="button" variant="outline" size="sm" className="w-fit" onClick={() => void check()}>
              <Loader2 className={checks.preflighting ? "size-4 animate-spin" : "hidden"} />
              {NR_REVIEW.CHECK_AGAIN}
            </Button>
          )}
        </div>

        {sentence && !refusalIsAdoNote && (
          <div id="name-run-sentence" role="alert" className="text-sm text-danger">
            <p>{sentence}</p>
            {create.refusal && <PolicyRemedy policy={create.policy} className="mt-1" />}
          </div>
        )}
        <RefusalFixButtons
          fixes={fixes}
          describedBy="name-run-sentence"
          go={(loc) => { onOpenChange(false); go?.(loc); }}
          edit={(apply) => { dispatch({ type: "edit", apply }); onOpenChange(false); }}
        />
        {/* Several organisations each take their own token: say which ones an Azure DevOps credential refusal is missing one for. */}
        {create.refusal && gitCredentialRefused && !adoNote && <AdoOwnTokenNote rows={ownRows} />}
        {/* A launch the run's Azure DevOps token refused: the organisation blocks it, or the person connects again. */}
        {adoNote && (
          <div id={refusalIsAdoNote ? "name-run-sentence" : undefined} className={refusalIsAdoNote ? "text-danger" : undefined}>
            <AdoLaunchNote
              access={adoAccess}
              refusal={adoDoor.refusal}
              connecting={adoDoor.dialog.connecting}
              onConnect={adoDoor.dialog.onConfirm}
              blockedUrl={adoDoor.dialog.open ? null : adoDoor.dialog.blockedUrl}
              onFallbackClick={adoDoor.dialog.onFallbackClick}
            />
          </div>
        )}

        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
            {NR_LAUNCH.CANCEL}
          </Button>
          <Button ref={launchButton} type="submit" disabled={!canLaunch} aria-describedby={heldBy}>
            <Loader2 className={create.spinning ? "size-4 animate-spin" : "hidden"} />
            {repeat ? RUN_SCHEDULE.CREATE : NR_LAUNCH.LAUNCH}
          </Button>
        </DialogFooter>
      </form>
    <AdoLaunchDialog dialog={adoDoor.dialog} />
    </>
  );
}
