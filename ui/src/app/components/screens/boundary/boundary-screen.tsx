/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Policies -> Wardyn boundary (board T2) and its dry run (board T4's report anatomy), over
// GET/PUT /governance/boundary and POST /governance/dry-run. Every save shows the dry run first; the PUT goes
// through the governance-writes path (202 -> SubmittedNote, 412 -> reload). A security admin can choose Hard
// limits from any stored mode; a refused write is shown in the server's words. The route is security-admin only,
// as the server's GET is.
//
// EVERY user-visible string comes from lib/boundary-copy.ts, or is canon reused from governance-copy.ts.
import * as React from "react";
import { Link } from "react-router-dom";
import { AlertTriangle, Loader2 } from "lucide-react";
import { HttpError, PendingChangeError } from "../../../lib/api/core";
import { boundary as boundaryApi, type BoundaryChange, type BoundaryMode, type BoundaryReport, type BoundaryReportAssign, type BoundarySnapshot, type BoundaryWrite } from "../../../lib/api/boundary";
import type { ConfinementClass } from "../../../lib/types/runs";
import type { DesktopControls } from "../../../lib/types/policy";
import type { GovernanceChange } from "../../../lib/types";
import { BOUNDARY, BOUNDARY_DESKTOP, BOUNDARY_DRY_RUN } from "../../../lib/boundary-copy";
import { BASELINE, CHANGES, DELIVERY } from "../../../lib/governance-copy";
import { ACCESS_STATE } from "../../../lib/people-access-copy";
import { getErrorMessage } from "../../../lib/format";
import { Button } from "../../ui/button";
import { Label } from "../../ui/label";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { Textarea } from "../../ui/textarea";
import { Chip } from "../../wardyn/primitives";
import { PageContainer } from "../../wardyn/page-container";
import { CC_META } from "../../wardyn/cc-meta";
import { useSecurityOperator } from "../../wardyn/operator-context";
import { SavedElsewhereBanner } from "../../wardyn/saved-elsewhere-banner";
import { useDiscardReload } from "../../wardyn/use-discard-reload";
import { SECURITY_ONLY_REASON } from "../../wardyn/copy";
import { EmptyState, TableSkeleton, loadFailStatus, type ScreenStatus } from "../../wardyn/states";
import { Note } from "../governance/display";
import { SubmittedNote } from "../governance/submitted-note";
import { DomainReasons, hasReason, reasonsToSend, refusedEntries, sendsReasons } from "../governance/domain-reasons";
import { DOMAIN_REASONS } from "../../wardyn/copy/domain-reasons";
import { bindingFor, ListBoundKnob, ListReasons } from "../governance/list-bound-knob";
import type { ListBinding } from "../../../lib/api/governance";
import { DataOutCard } from "./data-out-card";
import { DATA_OUT, type DataOutLevel } from "../../wardyn/copy/data-out";
import { DesktopGroupCard, desktopLocksNow, desktopNow } from "./desktop-group-card";

const CLASSES: ConfinementClass[] = ["CC1", "CC2", "CC3"];

interface Draft {
  mode: BoundaryMode;
  blocked: string;
  floor: ConfinementClass | "";
  // Absent: the boundary names no desktop, so it bounds none of its directions.
  desktop?: DesktopControls;
  data_out?: DataOutLevel;
  // The boundary's locked_knobs: the Desktop card edits its desktop ones, and the rest are kept.
  locks: string[];
  // The written reasons for the allowlist's broad entries; this page edits the reasons, never the list.
  reasons: Record<string, string>;
}

const lines = (text: string) =>
  text
    .split("\n")
    .map((l) => l.trim())
    .filter((l) => l !== "");

const draftFrom = (b: BoundaryWrite): Draft => ({
  mode: b.mode,
  blocked: (b.spec.denied_domains ?? []).join("\n"),
  floor: b.spec.min_confinement_class ?? "",
  desktop: b.spec.desktop,
  data_out: b.spec.data_out,
  locks: b.locked_knobs ?? [],
  reasons: { ...(b.domain_reasons ?? {}) },
});

const sameLocks = (a: readonly string[], b: readonly string[]) => JSON.stringify([...a].sort()) === JSON.stringify([...b].sort());

// The PUT body: the draft's knobs over the stored document, so knobs this page doesn't edit are kept. Locks
// are sent only when the draft changes them; absent keeps the stored ones. The reasons are sent whole when there are
// any to keep or to clear; absent keeps the stored ones.
const bodyFrom = (d: Draft, stored: BoundaryWrite): BoundaryWrite => {
  const blocked = lines(d.blocked);
  const reasons = reasonsToSend(stored.spec.allowed_domains ?? [], d.reasons);
  return {
    mode: d.mode,
    spec: {
      ...stored.spec,
      denied_domains: blocked.length > 0 ? blocked : undefined,
      min_confinement_class: d.floor || undefined,
      desktop: d.desktop,
      data_out: d.data_out,
    },
    limits: stored.limits,
    ...(stored.contact ? { contact: stored.contact } : {}),
    ...(sameLocks(d.locks, stored.locked_knobs ?? []) ? {} : { locked_knobs: d.locks }),
    ...(sendsReasons(reasons, stored.domain_reasons) ? { domain_reasons: reasons } : {}),
  };
};

// Which entries' reasons the draft adds, changes or clears, as the PUT would send them; "Unchanged" when none.
function reasonsAfter(stored: Record<string, string> | undefined, after: Record<string, string> | undefined): string {
  const was = stored ?? {};
  const now = after ?? {};
  const added = Object.keys(now).filter((k) => !hasReason(was, k));
  const changed = Object.keys(now).filter((k) => hasReason(was, k) && was[k] !== now[k]);
  const cleared = Object.keys(was).filter((k) => !hasReason(now, k));
  const parts = [
    [BOUNDARY_DRY_RUN.REASONS_ADDED, added],
    [BOUNDARY_DRY_RUN.REASONS_CHANGED, changed],
    [BOUNDARY_DRY_RUN.REASONS_CLEARED, cleared],
  ] as const;
  const shown = parts.filter(([, keys]) => keys.length > 0).map(([label, keys]) => `${label}: ${keys.join(", ")}`);
  return shown.length > 0 ? shown.join("; ") : BOUNDARY_DRY_RUN.REASONS_UNCHANGED;
}

const dataOutLockNow = (locks: readonly string[] | undefined) =>
  (locks ?? []).includes("data_out") ? BOUNDARY_DRY_RUN.DATA_OUT_LOCKED : BOUNDARY_DRY_RUN.DATA_OUT_UNLOCKED;

const modeLabel = (m: BoundaryMode) => (m === "hard_limits" ? BOUNDARY.MODE_HARD : BOUNDARY.MODE_ORG);
const floorLabel = (c: ConfinementClass | undefined) => CC_META[c ?? "CC1"].label;

type Outcome = { kind: "saved" } | { kind: "submitted"; change: GovernanceChange } | { kind: "refused"; message: string } | null;
// principalChanged: the 412 that says the browser's session now belongs to someone else.
type ReportState = { status: "loading" } | { status: "error"; principalChanged: boolean } | { status: "ready"; report: BoundaryReport };

export function BoundaryScreen() {
  const securityOperator = useSecurityOperator();
  const [status, setStatus] = React.useState<ScreenStatus>(securityOperator ? "loading" : "forbidden");
  const [stored, setStored] = React.useState<BoundaryWrite>({ mode: "no_limits", spec: {}, limits: {} });
  const [draft, setDraft] = React.useState<Draft>({ mode: "no_limits", blocked: "", floor: "", locks: [], reasons: {} });
  // The entries the last refusal said need a reason.
  const [refused, setRefused] = React.useState<string[]>([]);
  const [report, setReport] = React.useState<ReportState | null>(null);
  const [outcome, setOutcome] = React.useState<Outcome>(null);
  const [busy, setBusy] = React.useState(false);
  // The knobs a list source keeps on the boundary: each renders read-only.
  const [kept, setKept] = React.useState<ListBinding[]>([]);
  const [savedElsewhere, setSavedElsewhere] = React.useState<string | null>(null);
  const [held, setHeld] = React.useState(false);
  const [submittedJson, setSubmittedJson] = React.useState<string | null>(null);
  const etagRef = React.useRef<string | null>(null);
  // The dry run a reply belongs to: Back, a new review or an edit makes any earlier reply stale.
  const dryRunRef = React.useRef(0);

  const adopt = (doc: BoundarySnapshot) => {
    const b: BoundaryWrite = {
      mode: doc.mode,
      spec: doc.spec ?? {},
      limits: doc.limits ?? {},
      ...(doc.contact ? { contact: doc.contact } : {}),
      ...(doc.locked_knobs ? { locked_knobs: doc.locked_knobs } : {}),
      ...(doc.domain_reasons ? { domain_reasons: doc.domain_reasons } : {}),
    };
    setStored(b);
    setRefused([]);
    setHeld(doc.save_held_for_approval === true);
    setDraft(draftFrom(b));
    etagRef.current = doc.etag ?? null;
    setSubmittedJson(null);
  };

  const load = React.useCallback(() => {
    if (!securityOperator) {
      setStatus("forbidden");
      return;
    }
    setStatus("loading");
    // The page is ready only once both reads answer: a knob is editable only when no source is known to keep it,
    // so a pending or failed read of the sources never leaves a kept field open for edits.
    Promise.all([boundaryApi.listBindings(), boundaryApi.get()])
      .then(([bindings, doc]) => {
        setKept(bindings);
        adopt(doc);
        setStatus("ready");
      })
      .catch((e) => setStatus(loadFailStatus(e)));
  }, [securityOperator]);
  React.useEffect(load, [load]);

  const body = React.useMemo(() => bodyFrom(draft, stored), [draft, stored]);
  const keptAllowed = bindingFor(kept, "allowed_domains");
  const keptDenied = bindingFor(kept, "denied_domains");
  const json = JSON.stringify(body);
  const dirty = json !== JSON.stringify(bodyFrom(draftFrom(stored), stored)) && json !== submittedJson;

  const edit = (patch: Partial<Draft>) => {
    dryRunRef.current++;
    setOutcome(null);
    setDraft((d) => ({ ...d, ...patch }));
  };

  // The dry run judges the drafted knobs as hard_limits; a draft in no_limits narrows nothing.
  const runDryRun = React.useCallback(() => {
    const id = ++dryRunRef.current;
    setReport({ status: "loading" });
    const knobs = body.mode === "hard_limits" ? { spec: body.spec, limits: body.limits } : { spec: {}, limits: {} };
    boundaryApi
      .dryRun(knobs)
      .then((r) => {
        if (id === dryRunRef.current) setReport({ status: "ready", report: r });
      })
      .catch((e) => {
        if (id === dryRunRef.current) setReport({ status: "error", principalChanged: e instanceof HttpError && e.status === 412 && e.reason === "expected_principal_mismatch" });
      });
  }, [body]);

  const review = () => {
    setOutcome(null);
    runDryRun();
  };

  const submit = async () => {
    setBusy(true);
    setOutcome(null);
    try {
      const doc = await boundaryApi.put(body, etagRef.current);
      adopt(doc);
      setReport(null);
      setSavedElsewhere(null);
      setOutcome({ kind: "saved" });
    } catch (e) {
      if (e instanceof HttpError && e.status === 412) {
        setSavedElsewhere(JSON.stringify(body, null, 2));
        setReport(null);
        load();
      } else if (e instanceof PendingChangeError) {
        setSubmittedJson(json);
        setOutcome({ kind: "submitted", change: e.change });
      } else {
        setRefused(refusedEntries(e));
        setOutcome({ kind: "refused", message: e instanceof HttpError ? e.message : getErrorMessage(e) });
      }
    } finally {
      setBusy(false);
    }
  };

  const disabled = !securityOperator || busy;
  const hard = draft.mode === "hard_limits";
  // "No hard limits yet" only while the draft names no knob at all.
  const noKnobs = [...Object.values(body.spec), ...Object.values(body.limits)].every((v) => v === undefined);
  const chip = hard ? (
    <Chip tone="primary">{BOUNDARY.CHIP_HARD}</Chip>
  ) : (
    <Chip tone="warning">{stored.mode === "no_limits" ? BOUNDARY.MODE_ORG : BOUNDARY.CHIP_ORG_DRAFT}</Chip>
  );

  return (
    <PageContainer width="form">
      <nav aria-label="Breadcrumb" className="mb-2 flex items-center gap-1.5 text-xs text-muted-foreground">
        <Link to="/admin/policies" className="hover:text-foreground">
          {BOUNDARY.BREADCRUMB_PARENT}
        </Link>
        <span aria-hidden="true">›</span>
        <span>{BOUNDARY.TITLE}</span>
      </nav>
      <div className="flex flex-wrap items-center gap-2">
        <h1 className="text-[1.75rem] font-bold text-foreground">{BOUNDARY.TITLE}</h1>
        {status === "ready" && <span data-testid="boundary-mode-chip">{chip}</span>}
      </div>
      <p className="mt-1 max-w-[82ch] text-body text-muted-foreground">{BOUNDARY.LEAD}</p>

      {status === "loading" && (
        <div className="mt-4">
          <TableSkeleton rows={3} cols={1} />
        </div>
      )}

      {status === "forbidden" && <p className="mt-6 text-sm text-muted-foreground">{SECURITY_ONLY_REASON}</p>}

      {status === "error" && (
        <EmptyState
          icon={AlertTriangle}
          title={BOUNDARY.FETCH_FAILED_TITLE}
          action={
            <Button variant="outline" size="sm" onClick={load}>
              {ACCESS_STATE.FETCH_FAILED_RETRY}
            </Button>
          }
        />
      )}

      {status === "ready" && report === null && (
        <>
          <Rings />

          <section className="mt-4 rounded-xl border border-border bg-card px-5 py-4">
            <fieldset disabled={disabled}>
              <legend id="boundary-mode-legend" className="text-sm font-medium text-foreground">{BOUNDARY.MODE}</legend>
              <RadioGroup
                name="boundary-mode"
                aria-labelledby="boundary-mode-legend"
                value={hard ? "hard_limits" : "no_limits"}
                onValueChange={(v) => edit({ mode: v as "hard_limits" | "no_limits" })}
                className="mt-2 gap-2 md:grid-cols-2"
              >
                <label className="flex gap-2 rounded-lg border border-border p-3">
                  <RadioGroupItem value="hard_limits" className="mt-0.5" />
                  <span className="flex flex-col gap-1">
                    <span className="flex flex-wrap items-center gap-1.5 font-medium">
                      <span>{BOUNDARY.MODE_HARD}</span>
                      <Chip tone="primary">{BOUNDARY.RECOMMENDED}</Chip>
                    </span>
                    <span className="text-xs text-muted-foreground">{BOUNDARY.MODE_HARD_BODY}</span>
                  </span>
                </label>
                <label className="flex gap-2 rounded-lg border border-border p-3">
                  <RadioGroupItem value="no_limits" className="mt-0.5" />
                  <span className="flex flex-col gap-1">
                    <span className="font-medium">{BOUNDARY.MODE_ORG}</span>
                    <span className="text-xs text-muted-foreground">{BOUNDARY.MODE_ORG_BODY}</span>
                  </span>
                </label>
              </RadioGroup>
            </fieldset>
          </section>

          {hard ? (
            <section data-testid="boundary-hard-limits" className="mt-4 flex flex-col gap-4 rounded-xl border border-border bg-card px-5 py-4">
              <h2 className="text-sm font-medium text-foreground">{BOUNDARY.HARD_HEADING}</h2>
              {keptDenied ? (
                <ListBoundKnob label={BOUNDARY.BLOCKED_LABEL} entries={stored.spec.denied_domains ?? []} binding={keptDenied} testId="boundary-blocked-kept" />
              ) : (
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="boundary-blocked">{BOUNDARY.BLOCKED_LABEL}</Label>
                <Textarea
                  id="boundary-blocked"
                  rows={5}
                  value={draft.blocked}
                  disabled={disabled}
                  aria-describedby="boundary-blocked-hint"
                  onChange={(e) => edit({ blocked: e.target.value })}
                />
                <p id="boundary-blocked-hint" className="text-xs text-muted-foreground">
                  {noKnobs ? `${BOUNDARY.BLOCKED_EMPTY} ` : ""}
                  {BOUNDARY.BLOCKED_HINT}
                </p>
              </div>
              )}
              <div className="flex flex-col gap-1.5">
                <Label htmlFor="boundary-floor">{BOUNDARY.FLOOR_LABEL}</Label>
                <div className="flex flex-wrap items-center gap-2 text-sm">
                  <select
                    id="boundary-floor"
                    className="rounded-md border border-border bg-input-background px-2 py-1"
                    value={draft.floor || "CC1"}
                    disabled={disabled}
                    onChange={(e) => edit({ floor: e.target.value as ConfinementClass })}
                  >
                    {CLASSES.map((c) => (
                      <option key={c} value={c}>
                        {CC_META[c].label}
                      </option>
                    ))}
                  </select>
                  <span className="text-muted-foreground">{BOUNDARY.FLOOR_TAIL(floorLabel(draft.floor || undefined))}</span>
                </div>
              </div>
              <DesktopGroupCard
                value={draft.desktop}
                locks={draft.locks}
                disabled={disabled}
                onChange={(desktop) => edit({ desktop })}
                onLocksChange={(locks) => edit({ locks })}
              />
              <DataOutCard value={draft.data_out} locks={draft.locks} disabled={disabled} onChange={(data_out) => edit({ data_out })} onLocksChange={(locks) => edit({ locks })} />
              <p className="text-xs text-muted-foreground">
                {BOUNDARY.HARD_FOOT}
                <br />
                {BOUNDARY.ALWAYS_BLOCKED}
              </p>
            </section>
          ) : (
            <section data-testid="boundary-org" className="mt-4 flex flex-col gap-2 rounded-xl border border-dashed border-border px-5 py-4">
              <p className="text-body text-foreground">{BOUNDARY.ORG_PANEL}</p>
            </section>
          )}

          {keptAllowed ? (
            <div data-testid="boundary-allowed-kept" className="mt-4 rounded-xl border border-border bg-card px-5 py-4">
              <h2 className="text-sm font-medium text-foreground">{DOMAIN_REASONS.TITLE(BOUNDARY.TITLE)}</h2>
              <ListBoundKnob label={BOUNDARY_DRY_RUN.KNOB.allowed_domains} entries={stored.spec.allowed_domains ?? []} binding={keptAllowed} testId="boundary-allowed-kept-knob" />
              <ListReasons entries={stored.spec.allowed_domains ?? []} reasons={stored.domain_reasons ?? {}} />
            </div>
          ) : (stored.spec.allowed_domains ?? []).length > 0 && (
            <div data-testid="boundary-domain-reasons" className="mt-4 rounded-xl border border-border bg-card px-5 pb-4">
              <DomainReasons
                owner={BOUNDARY.TITLE}
                placeholder={DOMAIN_REASONS.PLACEHOLDER_BOUNDARY}
                entries={stored.spec.allowed_domains ?? []}
                stored={stored.spec.allowed_domains ?? []}
                storedReasons={stored.domain_reasons ?? {}}
                reasons={draft.reasons}
                refused={refused}
                disabled={disabled}
                onChange={(reasons) => edit({ reasons })}
              />
            </div>
          )}

          <section className="mt-4 flex flex-col gap-2 rounded-xl border border-border bg-card px-5 py-4 text-sm">
            <h2 className="font-medium text-foreground">{BOUNDARY.BINDS_TITLE}</h2>
            <div className="flex flex-wrap items-center gap-2">
              <Chip tone="warning">{BOUNDARY.BINDS_EVERY}</Chip>
              <span className="text-muted-foreground">{BOUNDARY.BINDS_EVERY_BODY}</span>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Chip tone="neutral" className="font-mono">
                {BOUNDARY.BREAK_GLASS_TAG}
              </Chip>
              <span className="text-muted-foreground">{BOUNDARY.BREAK_GLASS_BODY}</span>
            </div>
          </section>

          <div className="mt-4 flex flex-col gap-2">
            {savedElsewhere !== null && <SavedElsewhereBanner reloaded documentText={savedElsewhere} onDiscard={() => setSavedElsewhere(null)} />}
            {outcome?.kind === "saved" && <Note role="status">{DELIVERY.SAVED}</Note>}
            <div className="flex flex-wrap items-center justify-end gap-2">
              <span className="mr-auto text-xs text-muted-foreground">{held ? BOUNDARY.FOOTER_SECOND_HUMAN : BOUNDARY.FOOTER}</span>
              <Button variant="ghost" disabled={disabled || !dirty} onClick={() => edit(draftFrom(stored))}>
                {BOUNDARY.DISCARD}
              </Button>
              <Button disabled={disabled || !dirty} onClick={review}>
                {BOUNDARY.REVIEW}
              </Button>
            </div>
          </div>
        </>
      )}

      {status === "ready" && report !== null && (
        <DryRunReport
          stored={stored}
          body={body}
          held={held}
          state={report}
          outcome={outcome}
          canSubmit={!disabled && dirty}
          busy={busy}
          onRetry={runDryRun}
          onBack={() => {
            dryRunRef.current++;
            setOutcome(null);
            setReport(null);
          }}
          onSubmit={() => void submit()}
        />
      )}
    </PageContainer>
  );
}

function Rings() {
  return (
    <div aria-label={BOUNDARY.RINGS_LABEL} role="group" className="mt-4 rounded-xl border border-dashed border-border p-3 text-xs">
      <div className="flex flex-wrap gap-2 text-muted-foreground opacity-70">
        <span className="font-medium">{BOUNDARY.ORG_BOUNDARY}</span>
        <span>{BOUNDARY.NOT_VISIBLE}</span>
      </div>
      <div className="mt-2 rounded-lg border border-border bg-card p-3">
        <div className="flex flex-wrap gap-2">
          <span className="font-medium text-foreground">{BOUNDARY.TITLE}</span>
          <span className="text-muted-foreground">{BOUNDARY.RING_BOUNDARY_SUB}</span>
        </div>
        <div className="mt-2 grid gap-2 md:grid-cols-3">
          {(
            [
              [BOUNDARY.RING_TEAMS, BOUNDARY.RING_TEAMS_SUB],
              [BOUNDARY.RING_RESTRICTIONS, BOUNDARY.RING_RESTRICTIONS_SUB],
              [BOUNDARY.RING_RUN, BOUNDARY.RING_RUN_SUB],
            ] as const
          ).map(([name, sub]) => (
            <div key={name} className="flex flex-col gap-0.5 rounded-md border border-border p-2">
              <span className="font-medium text-foreground">{name}</span>
              <span className="text-muted-foreground">{sub}</span>
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}

// A knob value as the report shows it: a list joined, a barrier by its name, an unset value as "Not set".
function showValue(knob: string, v: unknown): string {
  if (v === null || v === undefined || (Array.isArray(v) && v.length === 0)) return CHANGES.DIFF_UNSET;
  if (knob === "min_confinement_class" && typeof v === "string" && v in CC_META) return CC_META[v as ConfinementClass].label;
  if (Array.isArray(v)) return v.map((x) => (typeof x === "string" ? x : JSON.stringify(x))).join(", ");
  return typeof v === "string" ? v : JSON.stringify(v);
}

function Changes({ changes }: { changes: BoundaryChange[] }) {
  return (
    <ul className="mt-1 flex flex-col gap-0.5 text-xs text-muted-foreground">
      {changes.map((c) => (
        <li key={c.knob}>
          {BOUNDARY_DRY_RUN.KNOB[c.knob] ?? c.knob}: {showValue(c.knob, c.before)} → {showValue(c.knob, c.after)}
        </li>
      ))}
    </ul>
  );
}

function ReportRows({ title, rows }: { title: string; rows: { key: string; name: string; changes: BoundaryChange[] }[] }) {
  if (rows.length === 0) return null;
  return (
    <section className="mt-4">
      <h3 className="text-sm font-medium text-foreground">{title}</h3>
      <ul className="mt-2 flex flex-col gap-2">
        {rows.map((r) => (
          <li key={r.key} className="rounded-lg border border-border px-3 py-2">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-medium text-foreground">{r.name}</span>
              <Chip tone="warning">{BOUNDARY_DRY_RUN.NARROWED}</Chip>
            </div>
            <Changes changes={r.changes} />
          </li>
        ))}
      </ul>
    </section>
  );
}

function DryRunReport({
  stored,
  body,
  held,
  state,
  outcome,
  canSubmit,
  busy,
  onRetry,
  onBack,
  onSubmit,
}: {
  stored: BoundaryWrite;
  body: BoundaryWrite;
  held: boolean;
  state: ReportState;
  outcome: Outcome;
  canSubmit: boolean;
  busy: boolean;
  onRetry: () => void;
  onBack: () => void;
  onSubmit: () => void;
}) {
  const refusedRef = React.useRef<HTMLHeadingElement>(null);
  const reload = useDiscardReload(onRetry);
  React.useEffect(() => {
    if (outcome?.kind === "refused") refusedRef.current?.focus();
  }, [outcome]);

  const changeRows: [string, string, string][] = [
    [BOUNDARY_DRY_RUN.MODE, modeLabel(stored.mode), modeLabel(body.mode)],
    [BOUNDARY.BLOCKED_LABEL, showValue("denied_domains", stored.spec.denied_domains), showValue("denied_domains", body.spec.denied_domains)],
    [BOUNDARY.FLOOR_LABEL, floorLabel(stored.spec.min_confinement_class), floorLabel(body.spec.min_confinement_class)],
    [BOUNDARY_DESKTOP.TITLE, desktopNow(stored.spec.desktop), desktopNow(body.spec.desktop)],
    [BOUNDARY_DESKTOP.LOCKS, desktopLocksNow(stored.locked_knobs), desktopLocksNow(body.locked_knobs ?? stored.locked_knobs)],
    [DATA_OUT.LABEL, DATA_OUT.label(stored.spec.data_out), DATA_OUT.label(body.spec.data_out)],
    [BOUNDARY_DRY_RUN.DATA_OUT_LOCK, dataOutLockNow(stored.locked_knobs), dataOutLockNow(body.locked_knobs ?? stored.locked_knobs)],
    [
      BOUNDARY_DRY_RUN.REASONS,
      BOUNDARY_DRY_RUN.REASONS_TODAY(Object.keys(stored.domain_reasons ?? {}).length),
      reasonsAfter(stored.domain_reasons, body.domain_reasons),
    ],
  ];

  return (
    <section data-testid="boundary-dry-run" className="mt-4 rounded-xl border border-border bg-card px-5 py-4">
      <h2 className="text-lg font-semibold text-foreground">{BOUNDARY_DRY_RUN.TITLE}</h2>
      <p className="mt-1 max-w-[82ch] text-body text-muted-foreground">{BOUNDARY_DRY_RUN.LEAD}</p>

      <h3 className="mt-4 text-sm font-medium text-foreground">{BOUNDARY_DRY_RUN.CHANGE}</h3>
      <table className="mt-2 w-full text-left text-xs">
        <thead className="text-muted-foreground">
          <tr>
            <th className="py-1 font-medium">{BOUNDARY.TITLE}</th>
            <th className="py-1 font-medium">{BOUNDARY_DRY_RUN.TODAY}</th>
            <th className="py-1 font-medium">{held ? BOUNDARY_DRY_RUN.AFTER : BOUNDARY_DRY_RUN.AFTER_SAVE}</th>
          </tr>
        </thead>
        <tbody>
          {changeRows.map(([name, today, after]) => (
            <tr key={name} className="border-t border-border">
              <td className="py-1 pr-2 font-medium text-foreground">{name}</td>
              <td className="py-1 pr-2">{today}</td>
              <td className="py-1">{after}</td>
            </tr>
          ))}
        </tbody>
      </table>

      {state.status === "loading" && (
        <div className="mt-4">
          <TableSkeleton rows={2} cols={1} />
        </div>
      )}

      {state.status === "error" && (
        <Note tone="red" role="alert">
          <b className="font-semibold">{BOUNDARY_DRY_RUN.FAILED_TITLE}</b>
          <span>{state.principalChanged ? BOUNDARY_DRY_RUN.SIGNED_IN_CHANGED_BODY : BOUNDARY_DRY_RUN.FAILED_BODY}</span>
          <Button variant="outline" size="sm" onClick={state.principalChanged ? reload : onRetry}>
            {state.principalChanged ? BOUNDARY_DRY_RUN.RELOAD : BOUNDARY_DRY_RUN.RETRY}
          </Button>
        </Note>
      )}

      {state.status === "ready" && <ReportBody report={state.report} />}

      <p className="mt-4 text-xs text-muted-foreground">{BOUNDARY_DRY_RUN.COMPARED}</p>

      <div className="mt-3 flex flex-col gap-2">
        {outcome?.kind === "submitted" && <SubmittedNote change={outcome.change} />}
        {outcome?.kind === "refused" && (
          <Note tone="red" role="alert">
            <h3 ref={refusedRef} tabIndex={-1} className="font-semibold outline-none">
              {BASELINE.REFUSED_TITLE}
            </h3>
            <span>{outcome.message}</span>
          </Note>
        )}
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="ghost" onClick={onBack}>
            {BOUNDARY_DRY_RUN.BACK}
          </Button>
          <Button disabled={!canSubmit || state.status !== "ready"} onClick={onSubmit}>
            {busy ? <Loader2 className="size-4 animate-spin" /> : null}
            {held ? BOUNDARY_DRY_RUN.SUBMIT : BOUNDARY_DRY_RUN.SUBMIT_SAVE}
          </Button>
        </div>
      </div>
    </section>
  );
}

function ReportBody({ report }: { report: BoundaryReport }) {
  const teams = [
    ...(report.deployment.length > 0 ? [{ key: "deployment", name: BOUNDARY_DRY_RUN.DEFAULT_TEAM, changes: report.deployment }] : []),
    ...report.units.map((p) => ({ key: p.id, name: p.name, changes: p.changes })),
  ];
  const policies = report.stored_policies.map((p) => ({ key: p.id, name: p.name, changes: p.changes }));
  const row = (a: BoundaryReportAssign) => ({ key: a.id, name: BOUNDARY_DRY_RUN.ASSIGNMENT_ROW(a.subject_type, a.subject, a.unit_name), changes: a.changes });
  const people = report.memberships.filter((a) => a.subject_type === "user").map(row);
  const others = report.memberships.filter((a) => a.subject_type !== "user").map(row);
  const none = teams.length + policies.length + people.length + others.length === 0;
  return (
    <>
      <div className="mt-4 grid grid-cols-3 gap-2" data-testid="boundary-dry-run-tiles">
        {(
          [
            [teams.length, BOUNDARY_DRY_RUN.TILE_TEAMS(teams.length)],
            [policies.length, BOUNDARY_DRY_RUN.TILE_POLICIES(policies.length)],
            [people.length, BOUNDARY_DRY_RUN.TILE_PEOPLE(people.length)],
          ] as const
        ).map(([n, label]) => (
          <div key={label} className="rounded-lg border border-border px-3 py-2">
            <div className="text-lg font-semibold text-foreground">{n}</div>
            <div className="text-xs text-muted-foreground">{label}</div>
          </div>
        ))}
      </div>
      {none ? (
        <div className="mt-4">
          <Chip tone="neutral">{BOUNDARY_DRY_RUN.NO_POLICY_CHANGE}</Chip>
        </div>
      ) : (
        <>
          <ReportRows title={BOUNDARY_DRY_RUN.TEAMS} rows={teams} />
          <ReportRows title={BOUNDARY_DRY_RUN.POLICIES} rows={policies} />
          <ReportRows title={BOUNDARY_DRY_RUN.PEOPLE} rows={people} />
          <ReportRows title={BOUNDARY_DRY_RUN.OTHER_ASSIGNMENTS} rows={others} />
        </>
      )}
    </>
  );
}
