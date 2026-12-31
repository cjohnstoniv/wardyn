/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useSearchParams } from "react-router-dom";
import { hashKey, useQuery } from "@tanstack/react-query";
import {
  type ApprovalRequest,
  type AuditEvent,
  type CredentialGrant,
  type EgressDecision,
  type Recording,
  type RunDetail,
} from "../../../lib/types";
import { isTerminalRunState } from "../../../lib/types";
import { runs as runsApi } from "../../../lib/api/runs";
import { approvals as approvalsApi } from "../../../lib/api/approvals";
import { audit as auditApi, egressFromAudit, runEndingFromAudit } from "../../../lib/api/audit";
import { heldCredentials } from "../../../lib/held-credentials";
import { recordings as recordingsApi } from "../../../lib/api/recordings";
import { useRecordingDisabled } from "../../../lib/hooks/use-recording-disabled";
import { usePoll } from "../../../lib/use-poll";
import { queryClient } from "../../../lib/query-client";
import { HttpError, LIST_LIMIT } from "../../../lib/api/core";
import { failureSentence } from "../../wardyn/states";
import { desktopSessions } from "./desktop-replay";
import { readTrail, touchesRecordingIndex, type AuditTrail } from "./audit-window";
import { macOSDiskPending } from "./macos-run-facts";
import { computerFolderSettling } from "./widgets/identity-computer-folder";

// Live refresh cadence for a non-terminal run's detail.
const DETAIL_POLL_MS = 4000;
// How long after a KILLED run ended its page keeps asking whether the kill row has landed.
const KILL_SETTLE_MS = 120_000;
// How long a finished run keeps polling for its sandbox's confirmed stop, or after an answer that lost its folder's fate.
const FOLDER_SETTLE_MS = 120_000;
// How long after a run ended its page keeps asking for a recording that is not there yet: the upload can land after the end.
const RECORDING_SETTLE_MS = 120_000;
// A recording already shown is read again less often in that time: its preview may be megabytes.
const RECORDING_REREAD_MS = 30_000;

export type RecordingIndex = "complete" | "failed" | "capped";
const NO_RECORDING_ROWS: { sessions: AuditEvent[]; desktop: AuditEvent[]; gaps: AuditEvent[] } = { sessions: [], desktop: [], gaps: [] };
const NO_EVENTS: AuditEvent[] = [];
const NO_GRANTS: CredentialGrant[] = [];
const NO_APPROVALS: ApprovalRequest[] = [];
const NO_EGRESS: EgressDecision[] = [];

// The page's core read as last answered for one run: the run, its grants, its audit trail and its recording index.
// Each pane keeps its last-good value through a read of it that failed, and the trail and the recording index are
// also where the next read starts from.
type DetailRead = {
  run: RunDetail | null;
  grants: CredentialGrant[];
  grantsReadable: boolean;
  trail: AuditTrail | null;
  // Whether the last trail read, or its newest page, failed: `trail` is then what is held of it, or null when none ever landed.
  trailFailed: boolean;
  recordingRows: typeof NO_RECORDING_ROWS;
  recordingIndex: RecordingIndex;
  // Whether the last recording reads were all whole: then only a new recording row on the trail makes them due.
  recordingWhole: boolean;
  recordingDue: boolean;
  // When the last read that left the recording index as current as the trail started (0: none has).
  indexedAt: number;
};

// A run answer for a different id than this page shows is dropped: the page never renders, or acts on, a run it was
// not asked for. With nothing shown yet the page stays on loading.
const OTHER_RUN = new Error("the answer is for another run");

// One core read. allSettled, NOT all. The PAGE is the run; the others are
// panes on it — a single subsidiary rejection under Promise.all would replace
// the whole cockpit (run state, live terminal, approvals strip and the KILL
// button for a RUNNING run) with ErrorState's "we couldn't reach the Wardyn
// control plane", an outage claim that is false when GET /runs/{id} just
// returned 200. A degraded audit store fails listAudit. Each pane keeps its
// last-good value and the page stays operable. Egress is derived from the same
// audit events (egressFromAudit), never re-fetched.
async function readDetail(id: string, prev: DetailRead | undefined, onTerminal: () => void): Promise<DetailRead> {
  const startedAt = Date.now();
  const held = prev?.trail ?? null;
  const due = prev === undefined || prev.recordingDue || held === null;
  const readRecordings = () => Promise.allSettled([
    // "session.recording" names the ACTION FAMILY, prefixing both the old
    // and new action names — not itself a legacy action name (Conductor ruling, #1062).
    auditApi.listAudit(id, { actionPrefix: "session.recording" }),
    // A desktop's saved screen recordings (#2968), and apart from them its pause and resume rows.
    auditApi.listAudit(id, { action: "desktop.recording.write" }),
    auditApi.listAudit(id, { actionPrefix: "desktop.recording" }),
  ]);
  const [[r, g, a], recordings] = await Promise.all([
    Promise.allSettled([runsApi.getRun(id), runsApi.getGrants(id), readTrail(id, held)]),
    due ? readRecordings() : null,
  ]);
  // Case-insensitive: a non-canonical UUID in the URL is still this run.
  if (r.status === "fulfilled" && r.value && r.value.id.toLowerCase() !== id.toLowerCase()) throw OTHER_RUN;
  // The run itself is the one read this page cannot render without. With
  // nothing shown the page shows the error state; a background poll blip keeps
  // last-good data silently (matches the Runs board) rather than replacing a
  // live cockpit every DETAIL_POLL_MS during a control-plane hiccup.
  if (r.status === "rejected") throw r.reason;
  // A trail read that failed keeps the last trail, and the next poll reads from it again.
  const read = a.status === "fulfilled" ? a.value : null;
  let recordingRows = prev?.recordingRows ?? NO_RECORDING_ROWS;
  let recordingIndex: RecordingIndex = prev?.recordingIndex ?? "complete";
  let recordingWhole = prev?.recordingWhole ?? false;
  // Whether this read's new trail rows may hold a recording the recording reads have not seen.
  const newRecording = !read?.added || touchesRecordingIndex(read.added);
  const over = !!r.value && isTerminalRunState(r.value.state);
  // The polls stop once a run is over, so a recording that lands with its end is read now, not on the next poll.
  const answers = over && prev && read && newRecording ? await readRecordings() : recordings;
  if (answers) {
    const [recA, deskA, gapA] = answers;
    const rows = {
      sessions: recA.status === "fulfilled" ? recA.value : undefined,
      desktop: deskA.status === "fulfilled" ? deskA.value : undefined,
      gaps: gapA.status === "fulfilled" ? gapA.value : undefined,
    };
    recordingRows = { sessions: rows.sessions ?? recordingRows.sessions, desktop: rows.desktop ?? recordingRows.desktop, gaps: rows.gaps ?? recordingRows.gaps };
    recordingIndex =
      !rows.sessions || !rows.desktop
        ? "failed"
        : rows.sessions.length >= LIST_LIMIT || rows.desktop.length >= LIST_LIMIT
          ? "capped"
          : "complete";
    recordingWhole = recordingIndex === "complete" && rows.gaps !== undefined;
  }
  // A failed trail read cannot tell of a new recording, and a failed list may lack it.
  const indexed =
    read !== null && !read.failed && (answers ? answers[0].status === "fulfilled" && answers[1].status === "fulfilled" : !newRecording);
  // R-5: run.complete/run.kill/run.autostop cannot exist for a run that
  // ISN'T terminal — fetching them every DETAIL_POLL_MS tick on a live
  // run would be wasted round-trips, forever. Gated on THIS read's own
  // fresh state, so the exact tick a run turns terminal is the one that
  // catches it. DETACHED: this poll's in-flight guard must not wait on
  // five more calls (a hang costs 60s).
  if (over) onTerminal();
  return {
    run: r.value ?? null,
    grants: g.status === "fulfilled" ? g.value : (prev?.grants ?? NO_GRANTS),
    grantsReadable: g.status === "fulfilled",
    trail: read?.trail ?? held,
    trailFailed: read === null || read.failed,
    recordingRows,
    recordingIndex,
    recordingWhole,
    // The next read re-reads the recording index unless these reads were all whole and this read's new trail rows
    // hold no recording row: the trail is append-only, so the reads would answer as before.
    recordingDue: !recordingWhole || newRecording,
    indexedAt: indexed ? startedAt : (prev?.indexedAt ?? 0),
  };
}

// How a terminal run ended, read off its own scoped audit rows (#1487): the
// facts that decide a KILLED run's outcome. The run page renders without them;
// the KILLED outcome block and the Kill-again offer wait for them rather than
// guess ("no kill record" before the rows landed is a claim, not a loading
// state). Best-effort: a failed read leaves the last-good rows, and a failed
// mint read is "couldn't read which credentials". `rows` is null until the
// three ending reads have all answered once; `confirmFailed` is whether this read's run.kill.confirm read failed.
type EndingRead = { rows: AuditEvent[] | null; confirm: AuditEvent[]; confirmFailed: boolean; minted: AuditEvent[] | null };

async function readEnding(id: string, prev: EndingRead | undefined): Promise<EndingRead> {
  const [done, kill, autostop, minted, confirm] = await Promise.allSettled([
    auditApi.listAudit(id, { action: "run.complete" }),
    auditApi.listAudit(id, { action: "run.kill" }),
    auditApi.listAudit(id, { action: "run.autostop" }),
    auditApi.listAudit(id, { action: "credential.mint" }),
    // The result of a kill whose sandbox stop was still being confirmed (internal/api/run_kill_confirm.go).
    auditApi.listAudit(id, { action: "run.kill.confirm" }),
  ]);
  // A failed confirm read keeps the last rows it read: no row never proves the stop (see runEndingFromAudit),
  // so the kill's own rows still show, and the next poll reads it again.
  const confirmRows = confirm.status === "fulfilled" ? confirm.value : (prev?.confirm ?? NO_EVENTS);
  return {
    rows:
      done.status === "fulfilled" && kill.status === "fulfilled" && autostop.status === "fulfilled"
        ? [done.value, kill.value, autostop.value, confirmRows].flat()
        : (prev?.rows ?? null),
    confirm: confirmRows,
    confirmFailed: confirm.status === "rejected",
    minted: minted.status === "fulfilled" ? minted.value : null,
  };
}

// A read that must not be answered by one begun before it: a Retry, and the read after an action. With data,
// refetch() cancels the read in flight and starts its own; with none, a refetch would join the read in flight, so that
// read is cancelled first.
function fresh(key: readonly unknown[], refetch: () => Promise<unknown>): Promise<unknown> {
  return queryClient.getQueryData(key) === undefined
    ? queryClient.cancelQueries({ queryKey: key, exact: true }).then(() => refetch())
    : refetch();
}

export type Tab = "overview" | "approvals" | "policy" | "audit" | "recording" | "output";
const TABS: readonly string[] = ["overview", "approvals", "policy", "audit", "recording", "output"];

export function useRunDetail(id: string) {
  // One key per run, read and page: two pages of one run never share an answer, so each starts on loading and reads
  // whole, as each page's own state did. The page is keyed by the run id (run-detail.tsx), so a key dies with its page.
  const page = React.useId();
  const detailKey = React.useMemo(() => ["run", id, "detail", page], [id, page]);
  const approvalsKey = React.useMemo(() => ["run", id, "approvals", page], [id, page]);
  const endingKey = React.useMemo(() => ["run", id, "ending", page], [id, page]);
  // Read only when a core read finds the run terminal; a read asked for while one is out joins it.
  const eq = useQuery({ queryKey: endingKey, queryFn: () => readEnding(id, queryClient.getQueryData<EndingRead>(endingKey)), enabled: false }, queryClient);
  const { refetch: refetchEnding } = eq;
  // The core read starts from the run's last answer: its trail, and whether the recording index is due.
  const dq = useQuery(
    {
      queryKey: detailKey,
      queryFn: () => readDetail(id, queryClient.getQueryData<DetailRead>(detailKey), () => void refetchEnding({ cancelRefetch: false })),
      enabled: id !== "",
      // Every answer renders the page again, even one equal to the last: the kill wait and the folder wait below read
      // the clock as the page renders, so an unchanged run must still end them on time.
      structuralSharing: false,
    },
    queryClient,
  );
  const { refetch: refetchDetail } = dq;
  // Scoped SERVER-side (?run_id=). Filtering this list in the browser
  // instead drops the run's own approvals once the fleet has more than
  // LIST_LIMIT lifetime rows — see approvals.ts's listApprovals comment
  // and internal/api/approvals.go:56-61. Its own key, so the rows land when their answer arrives, not after the slower
  // panes. The filter is a belt-and-braces no-op kept so a backend that ignored the predicate cannot leak another
  // run's rows onto this page.
  const aq = useQuery(
    {
      queryKey: approvalsKey,
      queryFn: () => approvalsApi.listApprovals("", id).then((list) => list.filter((x) => x.run_id.toLowerCase() === id.toLowerCase())),
      enabled: id !== "",
    },
    queryClient,
  );
  const { refetch: refetchApprovals } = aq;
  React.useEffect(
    () => () => {
      for (const key of [detailKey, approvalsKey, endingKey]) {
        if (queryClient.getQueryCache().find({ queryKey: key, exact: true })?.getObserversCount() === 0) queryClient.removeQueries({ queryKey: key, exact: true });
      }
    },
    [detailKey, approvalsKey, endingKey],
  );

  const d = dq.data;
  const run = d ? d.run : undefined;
  const grants = d?.grants ?? NO_GRANTS;
  const grantsReadable = d?.grantsReadable ?? false;
  const trail = d?.trail ?? null;
  const audit = trail?.events ?? NO_EVENTS;
  // A read that failed whole keeps the last answer, whose trail is then as old as it.
  const auditFailed = !!d && (d.trailFailed || dq.isError);
  // The oldest and newest pages of a very long trail did not meet, or its last read failed: counts read off `audit`
  // are a floor, and none is not zero.
  const trailGap = trail?.gap ?? false;
  const auditGap = auditFailed || trailGap;
  const egress = React.useMemo(() => (trail ? egressFromAudit(trail.events) : NO_EGRESS), [trail]);
  // The run's recording index, read apart from the general trail so its cap can't crowd it out: the
  // terminal session casts, the saved desktop recordings (by their exact write action, so a desktop's
  // pause and resume rows can never fill the page before them) and the desktop's pause gaps. Each read
  // keeps its own last-good rows, so one that fails never hides what another found.
  const recordingRows = d?.recordingRows ?? NO_RECORDING_ROWS;
  // "failed": the latest read of a list of recordings failed; "capped": one filled its page. Either way
  // the index may be missing recordings, and the Recording tab says so. A failed gaps read hides no
  // recording: the replay still marks the gaps its recorder kept.
  const recordingIndex: RecordingIndex = d?.recordingIndex ?? "complete";
  const recordingAudit = React.useMemo(() => {
    const seen = new Set<string>();
    return [...recordingRows.sessions, ...recordingRows.desktop, ...recordingRows.gaps].filter((e) => !seen.has(e.id) && !!seen.add(e.id));
  }, [recordingRows]);
  // The rows are state, set as each answer lands, not `aq.data`, whose store update renders at once. The listener runs
  // inside the read's success, before the read's promise resolves, and its update waits for the turn to end: a click in
  // the same turn still sees the dialog it was shown (only its cap is checked against the cache below), and the rows
  // render with a state set after the read is awaited, so a decided card goes with its dialog.
  const [approvals, setApprovals] = React.useState<ApprovalRequest[]>(NO_APPROVALS);
  const approvalsHash = hashKey(approvalsKey);
  React.useEffect(
    () =>
      queryClient.getQueryCache().subscribe((e) => {
        if (e.type === "updated" && e.action.type === "success" && e.query.queryHash === approvalsHash) setApprovals(e.query.state.data as ApprovalRequest[]);
      }),
    [approvalsHash],
  );
  // The newest approvals answer received, read from the query cache, so a decision can be checked against the latest
  // cap before React has rendered it. A newer read cancels an older one, so an older late answer never undoes a
  // narrowing. A click whose handler runs before the answer has returned is covered by the server's own cap only.
  const approvalsRef = React.useMemo(
    () => ({
      get current(): ApprovalRequest[] {
        return queryClient.getQueryData<ApprovalRequest[]>(approvalsKey) ?? NO_APPROVALS;
      },
    }),
    [approvalsKey],
  );
  // F6-F2: run.complete/run.kill/run.autostop are the LATEST events on a run's
  // trail — the first ones the 1000-row cap on `audit` above pushes off —
  // scoped-fetched the same way session.recording.write is, so the exit code and
  // ending derivation stay known past that cap.
  const ending = eq.data;
  const endingAudit = ending?.rows ?? NO_EVENTS;
  const endingState: "loading" | "ready" | "failed" = ending === undefined ? "loading" : ending.rows ? "ready" : "failed";
  // #1487: this run's credential.mint rows. undefined = not fetched yet; null = the fetch failed. Joined
  // to `grants` for the kind and host by held-credentials.ts.
  const mintAudit = ending === undefined ? undefined : ending.minted;
  // The last read of this run's run.kill.confirm rows failed: no row is then not proof that none exists.
  const killConfirmReadFailed = ending?.confirmFailed ?? false;
  const status: "loading" | "error" | "ready" = d !== undefined ? "ready" : dq.isError && dq.error !== OTHER_RUN ? "error" : "loading";
  const loadMessage = status === "error" ? failureSentence(dq.error) : undefined;
  // ?tab= opens the page on that tab (the Runs list's Review button lands on Approvals).
  const [searchParams] = useSearchParams();
  const [tab, setTab] = React.useState<Tab>(() => {
    const asked = searchParams.get("tab") ?? "";
    return TABS.includes(asked) ? (asked as Tab) : "overview";
  });
  // Recording is fetched lazily the first time the Recording tab opens.
  const [recording, setRecording] = React.useState<Recording | null>(null);
  const [recState, setRecState] = React.useState<"idle" | "loading" | "error" | "ready">("idle");
  // Set when the replay was refused by the run's data_out rule (403 data_out_blocked, 503 data_out_unreadable); cleared when a new read starts.
  // The run's own recording was read once its last part could be there: it is not read again.
  const [castSettled, setCastSettled] = React.useState(false);
  // The latest read again of the run's own recording failed.
  const [castFailed, setCastFailed] = React.useState(false);
  const [recRefusal, setRecRefusal] = React.useState<{ reason: string; message: string }>();
  // Which cast to replay: the run's own (stored under the bare run id) or one
  // interactive attach session (the composite `<run-id>~<session-uuid>` key).
  const [recKey, setRecKey] = React.useState(id);
  // Now the shared hook: the same /healthz read the Recordings
  // library and the New Run rail make. See use-recording-disabled.ts.
  const recordingDisabled = useRecordingDisabled() === true;

  const settleSince = React.useRef<{ kill: string; since: number } | null>(null);
  // The run whose computer folder this page is waiting on, and since when the wait is a bounded one.
  const folderWait = React.useRef<{ id: string; since: number | null } | null>(null);

  // Re-reads the page now: the Retry (`foreground`, which has no answer on screen, so its read shows loading by itself)
  // and the read after each action. RETURNED, not fired and forgotten: usePoll's in-flight guard waits on
  // this promise, so a control plane slower than DETAIL_POLL_MS costs one
  // outstanding set of requests instead of a new set every 4s (R4-F074).
  const load = React.useCallback(
    (_foreground: boolean) =>
      id === "" ? undefined : Promise.all([fresh(detailKey, refetchDetail), fresh(approvalsKey, refetchApprovals)]).then(() => undefined),
    [id, detailKey, approvalsKey, refetchDetail, refetchApprovals],
  );

  // Re-reads the approvals alone and returns the rows of the read that landed, or null when it failed.
  const rereadApprovals = React.useCallback(async (): Promise<ApprovalRequest[] | null> => {
    if (id === "") return null;
    const r = (await fresh(approvalsKey, refetchApprovals)) as { isError?: boolean; data?: ApprovalRequest[] };
    return r.isError ? null : (r.data ?? null);
  }, [id, approvalsKey, refetchApprovals]);

  React.useEffect(() => {
    // Reset recording state on run-id change too: without it, the Recording
    // tab would keep showing the PREVIOUS run's cast (labelled as this run)
    // until something else touched recState — the lazy-load effect below
    // only fetches when recState === "idle", so a stale "ready"/"error" from
    // the last run id would block the refetch entirely.
    setRecording(null);
    setRecState("idle");
    setRecKey(id);
  }, [id]);

  const terminal = run ? isTerminalRunState(run.state) : true;

  // Lazy recording load on first Recording-tab open (and on each session pick,
  // which resets recState to "idle").
  //
  // ALSO for a finished run sitting on Overview: its terminal pane replays the
  // cast in place (design board 2d's fourth state), so the fetch can no longer
  // be keyed on the Recording tab alone. Still lazy — a LIVE run on Overview
  // fetches nothing, which is the common case.
  // A picked screen recording is no cast: its own replay loads it, and Overview shows the run's own cast.
  const screenPicked = React.useMemo(() => desktopSessions(recordingAudit).some((e) => e.target === recKey), [recordingAudit, recKey]);
  const castKey = screenPicked ? id : recKey || id;
  const wantsRecording = (tab === "recording" && !screenPicked) || (tab === "overview" && terminal && !!run);
  // F1-F2: without an ordering guard, a slow fetch for an earlier-selected
  // cast (recKey A) could resolve AFTER a later selection (recKey B) and
  // overwrite it, or setState after unmount. NOT a plain `let alive` + cleanup (the
  // sibling pattern in run-context-row.tsx/run-detail-ssh.tsx): this effect's
  // own setRecState("loading") is itself a dependency-array member, so a
  // cleanup tied to every re-run would invalidate the very request it just
  // started. A generation counter only advances when a NEW fetch actually
  // starts, so it survives the effect's own idle->loading->ready churn.
  const recRequest = React.useRef(0);
  // A new key leaves an earlier key's read behind, also when no read of the new one starts yet.
  const keyRead = React.useRef(castKey);
  React.useEffect(() => {
    if (keyRead.current === castKey) return;
    keyRead.current = castKey;
    recRequest.current++;
    setRecState("idle");
  }, [castKey]);
  const justEnded = () => terminal && Math.abs(Date.now() - Date.parse(run?.ended_at ?? "")) < RECORDING_SETTLE_MS;
  const settled = terminal && !justEnded();
  const settledRef = React.useRef(settled);
  settledRef.current = settled;
  const dataOutRefused = (err: unknown): boolean => {
    if (!(err instanceof HttpError) || (err.reason !== "data_out_blocked" && err.reason !== "data_out_unreadable")) return false;
    setRecRefusal({ reason: err.reason, message: err.message });
    return true;
  };
  React.useEffect(() => {
    if (!wantsRecording || !id || recState !== "idle") return;
    const thisRequest = ++recRequest.current;
    const settledAtStart = settledRef.current;
    setRecState("loading");
    setCastFailed(false);
    setRecRefusal(undefined);
    recordingsApi
      .getRecording(id, castKey)
      .then((rec) => {
        if (recRequest.current !== thisRequest) return;
        setRecording(rec ?? null);
        setCastSettled(settledAtStart);
        setRecState("ready");
      })
      .catch((err: unknown) => {
        if (recRequest.current !== thisRequest) return;
        dataOutRefused(err);
        setRecState("error");
      });
  }, [wantsRecording, id, castKey, recState]);
  // F1-F2's other half: setState after unmount. The counter must also
  // advance on teardown, not only when a new fetch starts — -1 never
  // matches a real (>=1) generation, so any in-flight fetch's callback is
  // permanently a no-op once this component is gone.
  React.useEffect(() => () => { recRequest.current = -1; }, []);
  // The run's own cast is uploaded in parts, the last as its agent ends, so a read made before that found none or only
  // its start. It is asked for again, with what was found still up, when the run ends, when a tab opens, and on a poll
  // for RECORDING_SETTLE_MS after the end. A preview cut at its cap already is what a later read would show.
  const ownCastOpen = wantsRecording && recState === "ready" && castKey === id && (recording === null || (!castSettled && !recording.truncated));
  const recheckOwnCast = () => {
    if (!ownCastOpen) return undefined;
    const thisRequest = ++recRequest.current;
    return recordingsApi.getRecording(id, id).then(
      (rec) => {
        if (recRequest.current !== thisRequest) return;
        setCastFailed(false);
        setCastSettled(settled);
        // The same bytes keep the same object, so a replay under way does not start over.
        if (rec) setRecording((held) => (held && held.cast === rec.cast ? held : rec));
      },
      (err: unknown) => {
        if (recRequest.current !== thisRequest) return;
        if (dataOutRefused(err)) setRecState("error");
        else setCastFailed(true); // the next check asks again
      },
    );
  };
  const recheckRef = React.useRef(recheckOwnCast);
  recheckRef.current = recheckOwnCast;
  React.useEffect(() => void recheckRef.current(), [terminal, tab]);
  // No timer at all but for that wait; the tick asks the clock again, as nothing renders when the wait runs out.
  usePoll(() => (justEnded() ? recheckOwnCast() : undefined), ownCastOpen && justEnded() ? (recording ? RECORDING_REREAD_MS : DETAIL_POLL_MS) : Infinity, false);

  // ----- top-level states -----
  const pending = approvals.filter((a) => a.state === "PENDING");
  // F6-F2: run.complete/run.kill/run.autostop rows land here even when the
  // capped `audit` trail above dropped them — duplicates are harmless, both
  // derivations below keep the last/first matching row regardless.
  const endingEvents = [...audit, ...endingAudit];
  // #1487: what a killed run held that Wardyn cannot take back. undefined until
  // the terminal-run fetch has answered, so nothing says "couldn't read" for the
  // beat before it lands.
  const held =
    mintAudit === undefined ? undefined : heldCredentials(grantsReadable ? grants : undefined, mintAudit ?? undefined);
  // What the trail alone proves, before the page's wait decides a stop still being confirmed.
  const trailEnding = run?.state === "KILLED" ? runEndingFromAudit(run.state, endingEvents) : undefined;
  const trailEvidence = trailEnding?.evidence;
  // The server marks a run KILLED BEFORE it writes the run.kill row
  // (runs_lifecycle.go), so a read can land in between. Keep polling a KILLED run
  // whose trail can still settle for two minutes, counted on THIS page's clock
  // from when it first saw such a run (a ref, so it resets on remount): the
  // server's ended_at against our Date.now() would depend on skew. The row
  // arrives, or the wait gives up and the person can kill again. A failed ending
  // read is retried on the same polls (each core read of a terminal run reads them again). A stop still
  // being confirmed waits the same way for its run.kill.confirm row; a kill row
  // that is final but proves nothing (unconfirmed) has nothing left to wait for.
  // Each run.kill row gets its own wait: a kill made after an earlier wait ran
  // out (a 202 still confirming, or another failed step) starts the clock again,
  // so polling resumes and its result is read without a reload.
  const unconfirmedKill =
    run?.state === "KILLED" && trailEvidence !== "confirmed" && trailEvidence !== "queued" && trailEvidence !== "unconfirmed";
  const killKey = trailEnding?.killId ?? "";
  if (unconfirmedKill && settleSince.current?.kill !== killKey) settleSince.current = { kill: killKey, since: Date.now() };
  const killSettling = unconfirmedKill && Date.now() - (settleSince.current?.since ?? Date.now()) < KILL_SETTLE_MS;
  // The wait ran out with no confirm row: Wardyn has no record that the sandbox stopped.
  const killConfirmWaitOver = trailEvidence === "confirming" && !killSettling;
  const killEvidence = killConfirmWaitOver ? "unconfirmed" : trailEvidence;
  // Kill again is offered on a KILLED run whose trail does not PROVE the
  // teardown: the server re-kills a KILLED run (runs_lifecycle.go), and the
  // cascade is safe to repeat — the one action that settles the doubt.
  // Kill again follows the evidence: offered once the ending facts have settled
  // (or failed to read) and the trail does not PROVE the teardown. A failed read
  // does not hide a row the main trail already holds, so a proven kill stays off.
  // A queued stop is settled too: the credentials are revoked, and a second kill cannot reach the offline runner.
  // So is a stop being confirmed: a second kill during the confirm starts nothing, and the result is on its way.
  const killSettled = killEvidence === "confirmed" || killEvidence === "queued" || killEvidence === "confirming";
  const killAgain = run?.state === "KILLED" && endingState !== "loading" && !killSettled;
  // The outcome block of a KILLED run waits for its facts (see readEnding). When
  // the read failed it still shows what the main trail proves, and nothing when
  // that holds no kill row either (no row would read as "no kill record", which a
  // failed read cannot claim).
  const outcomeReady = run?.state !== "KILLED" || endingState === "ready" || (endingState === "failed" && killEvidence !== "unknown");
  // A terminal run's computer folder changes on the server with nothing to press here. Unsettled, it is polled
  // until it settles. With only the sandbox's stop left to confirm, or after an answer that lost the fate of a
  // folder this page saw waiting (a read the server could not finish), it is polled for FOLDER_SETTLE_MS on this
  // page's clock, like the kill wait: a stop that is never confirmed must not poll for ever. A server that reports
  // no fate at all is never polled.
  const folder = computerFolderSettling(run);
  const waited = folderWait.current?.id === run?.id ? folderWait.current : null;
  if (folder === "unsettled") folderWait.current = { id: run?.id ?? "", since: null };
  else if (folder === "stopping" || (folder === "unknown" && waited)) folderWait.current = { id: run?.id ?? "", since: waited?.since ?? Date.now() };
  else folderWait.current = null;
  const folderSettling = folderWait.current !== null && Date.now() - (folderWait.current.since ?? Date.now()) < FOLDER_SETTLE_MS;
  // …and a macOS VM run whose disk is still being removed, and a run whose computer folder is still settling
  const settledDown = terminal && !killSettling && !macOSDiskPending(run) && !folderSettling;
  usePoll(() => load(false), DETAIL_POLL_MS, settledDown);
  // A session recording row can be written after the run's last read, so a run that just ended is read a while longer.
  // One interval past the settle period, so a row written late in it is still picked up.
  const endedLately = () => Math.abs(Date.now() - Date.parse(run?.ended_at ?? "")) < RECORDING_SETTLE_MS + RECORDING_REREAD_MS;
  // A tab hidden through the rest of that time still owes a read, until one that started after the upload's time ran
  // out has read the recording index: the recording may have landed unseen. Another read of the page does not count.
  const sawRecent = React.useRef(false);
  if (endedLately()) sawRecent.current = true;
  const readOwed = () =>
    sawRecent.current &&
    (queryClient.getQueryData<DetailRead>(detailKey)?.indexedAt ?? 0) < Date.parse(run?.ended_at ?? "") + RECORDING_SETTLE_MS;
  // Paused while the faster poll above runs, so one refocus never starts two reads of the page.
  usePoll(() => (endedLately() || readOwed() ? load(false) : undefined), RECORDING_REREAD_MS, !settledDown);

  return {
    run, grants, egress, approvals, approvalsRef, audit, auditFailed, auditGap, trailGap, recordingAudit, recordingIndex, status, loadMessage, tab, setTab,
    // A failed read again is not "no recording": with none shown it is the load error, with one shown that is an old answer.
    recording, recState: castFailed && recState === "ready" && recording === null ? ("error" as const) : recState, recStale: castFailed && recording !== null, recRefusal, setRecState, recKey, setRecKey, recordingDisabled,
    load, rereadApprovals, terminal, pending, endingEvents, held, killAgain, outcomeReady, killConfirmWaitOver, killConfirmReadFailed,
  };
}
