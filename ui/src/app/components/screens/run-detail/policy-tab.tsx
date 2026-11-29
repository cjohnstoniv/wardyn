/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// PolicyTab — the run page's Policy tab: the policy a run actually got, where it
// started from, and what launch changed (GET /runs/{id}/policy). Layout and copy
// are the owner-approved mock's (run-policy-view-packet.html); the strings live
// in policy-tab-copy.ts. Radix mounts a TabsContent only while it is open, so
// mounting IS the lazy fetch: nothing is requested until the tab is opened, and
// the read repeats only when the run's state changes while it stays open.
import * as React from "react";
import { Loader2 } from "lucide-react";
import { runs } from "../../../lib/api/runs";
import { mediumDate } from "../../../lib/format";
import type {
  ConfinementClass,
  RunDetail,
  RunPolicyChange,
  RunPolicySource,
  RunPolicySpec,
  RunPolicyView,
} from "../../../lib/types";
import { CAPABILITY } from "../../wardyn/copy";
import { CC_META } from "../../wardyn/cc-meta";
import { usePrincipal } from "../../wardyn/operator-context";
import type { PolicyPresetNotes } from "../../wardyn/policy-document/policy-summary";
import { PolicyDocument, type PolicyView } from "../../wardyn/policy-document/policy-document";
import { lifecycleSummary } from "../../wardyn/policy-document/policy-facts";
import {
  cpuText,
  firstUseText,
  mibText,
  type PolicyChangeMarks,
  type PolicyMark,
} from "../../wardyn/policy-document/policy-summary";
import { Chip } from "../../wardyn/primitives";
import { ErrorState } from "../../wardyn/states";
import { cn } from "../../ui/utils";
import { AGENT_RULES } from "../../wardyn/copy/agent-rules";
import { RUNNER_WALLS } from "../../wardyn/copy/runner-walls";
import { WALL_PRESETS } from "../../wardyn/copy/wall-presets";
import { useShellSetupStatus } from "../../wardyn/model-access-context";
import { audienceOf } from "../../../lib/wall-preset-words";
import { WallPresetRunLine } from "./wall-preset-run-lines";
import { YOUR_WALLS } from "../../wardyn/copy/personal-walls";
import { HiddenChip } from "../../wardyn/policy-document/hidden-chip";
import { AS_VALUE, AS_VALUE_CAUSE, CHANGE_HEADING, FIELD_LABEL, IP_LITERALS, POLICY_TAB, SUMMARY, type PlainCause } from "./policy-tab-copy";

type Load = { status: "loading" } | { status: "error" } | { status: "ready"; view: RunPolicyView };

export function PolicyTab({ run }: { run: RunDetail }) {
  const principal = usePrincipal();
  const [load, setLoad] = React.useState<Load>({ status: "loading" });
  const [attempt, setAttempt] = React.useState(0);
  const [mode, setMode] = React.useState<PolicyView>("summary");

  React.useEffect(() => {
    let alive = true;
    // A refetch on a state change keeps the last answer on screen, so the tab
    // does not flash to a spinner while a live run moves between states.
    setLoad((cur) => (cur.status === "ready" ? cur : { status: "loading" }));
    runs
      .getPolicy(run.id)
      .then((view) => alive && setLoad({ status: "ready", view }))
      .catch(() => alive && setLoad({ status: "error" }));
    return () => {
      alive = false;
    };
  }, [run.id, run.state, attempt]);

  if (load.status === "loading") {
    return (
      <div className="flex h-[240px] items-center justify-center rounded-xl border border-border bg-card">
        <Loader2 className="size-5 animate-spin text-muted-foreground" />
      </div>
    );
  }
  if (load.status === "error") {
    return (
      <div className="rounded-xl border border-border bg-card">
        <ErrorState message={POLICY_TAB.loadError} onRetry={() => setAttempt((n) => n + 1)} />
      </div>
    );
  }

  const { view } = load;
  const sourceLine = sourceText(view.source);
  const recorded = view.state === "recorded" && !!view.spec;
  // A run that never reached its sandbox has no policy, so an "unknown" source
  // would only say "Wardyn set this policy" beside a page saying none applied.
  const showSource = recorded || view.source.kind !== "unknown";
  return (
    <div className="max-w-5xl" data-testid="run-policy-tab">
      {recorded && <p className="max-w-[78ch] text-xs text-muted-foreground">{POLICY_TAB.lead}</p>}
      {showSource && <p className="mt-2 text-sm">{sourceLine}</p>}
      {view.source.preset && (
        <p className="mt-0.5 text-xs text-muted-foreground">
          {POLICY_TAB.preset(view.source.preset, view.source.preset_version ?? 0)}
        </p>
      )}
      {run.wall_preset && (
        <WallPresetRunLine
          name={run.wall_preset.name}
          audience={run.wall_preset.name ? audienceOf({ scope: run.wall_preset.scope, group_id: run.wall_preset.group_id }, run.wall_preset.group_id && run.wall_preset.group_label ? { [run.wall_preset.group_id]: run.wall_preset.group_label } : undefined) : undefined}
          version={run.wall_preset.version}
        />
      )}
      {view.state === "not_yet" && <p className="mt-2 text-body text-muted-foreground">{POLICY_TAB.notYet}</p>}
      {view.state === "never" && <p className="mt-2 text-body text-muted-foreground">{POLICY_TAB.never}</p>}
      {recorded && (
        <RecordedPolicy
          view={view}
          spec={view.spec!}
          run={run}
          ownRun={!!principal && run.created_by === principal}
          mode={mode}
          onMode={setMode}
        />
      )}
    </div>
  );
}

// The wall preset's notes on the summary: its chip on the rows it decided (the provenance's wall_preset layer), none
// for a personal preset a non-owner reads (no name), the runner's walls chip on the rows they decided, and the
// unstoppable-push line when the server says so.
function presetNotes(view: RunPolicyView, harnessNames: ReadonlyMap<string, string>): PolicyPresetNotes | undefined {
  const name = view.wall_preset?.name;
  const fields = new Set(Object.entries(view.provenance ?? {}).filter(([, p]) => p.layer === "wall_preset").map(([field]) => field));
  const chip = name && fields.size > 0 ? { label: WALL_PRESETS.CHIP(name), fields } : undefined;
  // One chip per agent whose rules decided a field (provenance layer agent_rules, named by the harness id).
  const byAgent = new Map<string, Set<string>>();
  for (const [field, p] of Object.entries(view.provenance ?? {})) if (p.layer === "agent_rules" && p.name) byAgent.set(p.name, (byAgent.get(p.name) ?? new Set<string>()).add(field));
  const agentRulesChips = [...byAgent].map(([harness, f]) => ({ label: AGENT_RULES.RUN_CHIP(harnessNames.get(harness) ?? harness), fields: f }));
  // The runner's walls are no change group (the server records no runner cause): they show only as a chip on the rows they decided.
  const runnerFields = new Set(Object.entries(view.provenance ?? {}).filter(([, p]) => p.layer === "runner_walls").map(([field]) => field));
  const runnerWallsChip = runnerFields.size > 0 ? { label: RUNNER_WALLS.RUN_CHIP, fields: runnerFields } : undefined;
  return chip || runnerWallsChip || agentRulesChips.length > 0 || view.pushes_unstoppable ? { chip, runnerWallsChip, agentRulesChips, pushesUnstoppable: view.pushes_unstoppable } : undefined;
}

function sourceText(s: RunPolicySource): string {
  switch (s.kind) {
    case "stored":
      if (s.deleted) return s.name ? POLICY_TAB.sourceStoredDeleted(s.name) : POLICY_TAB.sourceStoredDeletedNoName;
      return s.name ? POLICY_TAB.sourceStored(s.name) : POLICY_TAB.sourceUnknown;
    case "inline":
      return POLICY_TAB.sourceInline;
    case "default":
      return POLICY_TAB.sourceDefault;
    case "unit":
      return s.name ? POLICY_TAB.sourceProfile(s.name) : POLICY_TAB.sourceDefault;
    default:
      return POLICY_TAB.sourceUnknown;
  }
}

function RecordedPolicy({
  view,
  spec,
  run,
  ownRun,
  mode,
  onMode,
}: {
  view: RunPolicyView;
  spec: NonNullable<RunPolicyView["spec"]>;
  run: RunDetail;
  ownRun: boolean;
  mode: PolicyView;
  onMode: (m: PolicyView) => void;
}) {
  const now = view.stored_policy_now;
  const banner =
    now?.state === "changed" ? POLICY_TAB.changedSince : now?.state === "updated" ? POLICY_TAB.updatedSince : null;
  // A personal preset read by anyone but its owner has no name, and its changes (its spec rows) are not shown.
  const presetName = run.wall_preset?.name;
  const changes = React.useMemo(() => view.changes.filter((c) => c.cause !== "wall_preset" || !!presetName), [view.changes, presetName]);
  const groups = groupChanges(changes, ownRun, run.created_by, spec.first_use_hold_seconds, presetName);
  const marks = React.useMemo(() => changeMarks(changes), [changes]);
  const { status: setup } = useShellSetupStatus();
  const harnessNames = React.useMemo(() => new Map((setup?.harnesses ?? []).map((h) => [h.id, h.display])), [setup]);
  return (
    <>
      {banner && (
        <p
          data-testid="policy-since-banner"
          className="mt-3 max-w-[88ch] rounded-lg border border-l-[3px] border-border border-l-warning bg-warning-subtle px-3 py-2 text-body"
        >
          {banner(now?.name || view.source.name || "")}
        </p>
      )}

      {/* S-13 says the run got the policy exactly as written, which a run from
          before changes were recorded cannot promise. */}
      {(groups.length > 0 || view.complete) && (
        <h3 className="label-eyebrow mb-1.5 mt-5">{POLICY_TAB.changesHeading}</h3>
      )}
      {groups.length === 0 && view.complete && <p className="text-body text-muted-foreground">{POLICY_TAB.nothingChanged}</p>}
      {groups.map((g) => (
        <div key={g.key} className="mt-2 min-w-0 rounded-lg border border-border px-3 py-2">
          <h4 className="text-body font-semibold">{g.heading}</h4>
          {/* T4-c: entry, field and chip sit in fixed columns, so each starts at the same x in every row and every group. */}
          <ul className="mt-1">
            {g.entries.map((e, i) => (
              <li
                key={i}
                className="flex min-h-[30px] min-w-0 flex-wrap items-center gap-x-4 gap-y-0.5 border-t border-border py-1 text-xs first:border-t-0 sm:grid sm:grid-cols-[minmax(0,1fr)_170px_128px]"
              >
                <span className={cn("min-w-0 break-all", e.mono && "font-mono")}>{e.text}</span>
                <span className="min-w-0 text-muted-foreground">{e.field}</span>
                <span className="justify-self-start">{e.mark && <MarkChip mark={e.mark} />}</span>
              </li>
            ))}
          </ul>
          {g.detail.map((d, i) => (
            <p key={i} className="mt-1.5 break-words font-mono text-meta text-muted-foreground">
              {d}
            </p>
          ))}
        </div>
      ))}
      {!view.complete && <p className="mt-3 text-body text-muted-foreground">{POLICY_TAB.incomplete}</p>}

      {view.secrets_as_value && view.secrets_as_value.length > 0 && (
        <section data-testid="policy-as-value" className="mt-5 min-w-0 rounded-lg border border-border px-3 py-2">
          <h3 className="text-body font-semibold">{AS_VALUE.heading}</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">{AS_VALUE.lede}</p>
          <ul className="mt-1">
            {view.secrets_as_value.map((s, i) => (
              <li key={i} className="min-w-0 border-t border-border py-1.5 text-xs first:border-t-0">
                <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5">
                  <span className="text-muted-foreground">{YOUR_WALLS.KINDS[s.kind] ?? s.kind}</span>
                  {s.secret_name ? <span className="break-all font-mono">{s.secret_name}</span> : <HiddenChip />}
                  <span className="break-all font-mono text-muted-foreground">{s.host}</span>
                  {s.delivery === "runner_resident" && <Chip tone="info">{AS_VALUE.toRunner}</Chip>}
                </div>
                <p className="mt-0.5">{(s.cause && AS_VALUE_CAUSE[s.cause]) || s.reason}</p>
              </li>
            ))}
          </ul>
          {view.secrets_as_value_truncated && <p className="mt-1 text-xs text-muted-foreground">{AS_VALUE.asValueTruncated}</p>}
        </section>
      )}

      {/* The shared read-only document. This run's own facts ride with it: the
          barrier it actually used, what launch added or removed, and whether
          this reader was shown everything. */}
      <PolicyDocument
        className="mt-5"
        spec={spec}
        view={mode}
        onViewChange={onMode}
        redacted={view.redacted}
        marks={marks}
        facts={{ usedClass: run.confinement_class, inspectionLeftTo: view.inspection_left_to, localFolderLayers: run.sync?.wall_layers }}
        hostMarks={view.host_marks}
        presetNotes={presetNotes(view, harnessNames)}
        headingLevel={4}
      />
      <p className="mt-4 max-w-[92ch] border-t border-dashed border-border pt-2.5 text-xs text-muted-foreground">
        {POLICY_TAB.scope}
      </p>
    </>
  );
}

/* ---------- changes ---------- */

type Group = { key: string; heading: string; detail: string[]; entries: { text: string; field: string; mono: boolean; mark?: PolicyMark }[] };

function MarkChip({ mark }: { mark: PolicyMark }) {
  return mark === "added" ? (
    <Chip tone="info">{POLICY_TAB.chipAdded}</Chip>
  ) : (
    <Chip tone="neutral">{POLICY_TAB.chipRemoved}</Chip>
  );
}

// The heading a change sits under, and what separates two headings of one cause
// (a profile's name, a restart's date).
function headingFor(c: RunPolicyChange, ownRun: boolean, person: string, presetName?: string): { key: string; heading: string } {
  switch (c.cause) {
    case "limits":
      return { key: "limits", heading: ownRun ? CHANGE_HEADING.limitsOwn : CHANGE_HEADING.limitsOther(person) };
    case "walls":
      return { key: "walls", heading: ownRun ? CHANGE_HEADING.wallsOwn : CHANGE_HEADING.wallsOther(person) };
    // A wall preset's own heading, apart from the person's walls. Its changes reach here only with its name.
    case "wall_preset":
      return { key: "wall_preset", heading: WALL_PRESETS.CHANGE_HEADING(presetName ?? "") };
    case "unit":
      if (c.unit) return { key: `profile:${c.unit}`, heading: CHANGE_HEADING.unit(c.unit) };
      break;
    case "restart":
      if (c.at) return { key: `restart:${c.at}`, heading: CHANGE_HEADING.restart(mediumDate(c.at)) };
      break;
    case "workspace":
    case "source_control":
    case "component":
    case "git_broker":
    case "model_access":
    case "mirror":
    case "org_disk":
    case "pool_disk":
    case "overlay":
      return { key: c.cause, heading: CHANGE_HEADING[c.cause as PlainCause] };
  }
  return { key: "launch", heading: CHANGE_HEADING.launch };
}

function groupChanges(changes: RunPolicyChange[], ownRun: boolean, person: string, holdSeconds?: number, presetName?: string): Group[] {
  const groups = new Map<string, Group>();
  for (const c of changes) {
    const { key, heading } = headingFor(c, ownRun, person, presetName);
    const g = groups.get(key) ?? { key, heading, detail: [], entries: [] };
    groups.set(key, g);
    // The heading of a restart or a disk change already says what happened.
    const plain = c.cause === "restart" || c.cause === "org_disk" || c.cause === "pool_disk";
    const mono = !READABLE_FIELDS.has(c.field);
    const field = FIELD_LABEL[c.field] ?? "";
    for (const text of c.added ?? []) g.entries.push({ text: entryText(c.field, text, holdSeconds), field, mono, mark: plain ? undefined : "added" });
    for (const text of c.removed ?? []) g.entries.push({ text: entryText(c.field, text, holdSeconds), field, mono, mark: plain ? undefined : "removed" });
    g.detail.push(...(c.detail ?? []));
  }
  return [...groups.values()];
}

// The fields entryText rewrites into the console's words; every other entry is a wire value (a host, a
// credential id, an app id) and stays in monospace.
const READABLE_FIELDS = new Set([
  "min_confinement_class", "first_use_approval", "first_use_hold_seconds", "git_push_any_branch",
  "allow_all_egress", "refuse_ip_literals", "auto_stop_after_sec", "resources.cpu_millis", "resources.memory_mib", "resources.disk_mib", "desktop",
]);

// Single-value fields arrive as one-entry sets of the raw value; each reads in the
// console's own words, as the Summary does, never as a wire code like CC2.
// A first-use change names how long a held connection waits, which is the policy's own number.
function entryText(field: string, text: string, holdSeconds?: number): string {
  const n = Number(text);
  switch (field) {
    case "min_confinement_class":
      return CC_META[text as ConfinementClass]?.label ?? text;
    case "first_use_approval":
      // Named by its setting: bare, "Refused" reads like a host.
      return `${SUMMARY.otherHost}: ${firstUseText(text, holdSeconds)}`;
    case "first_use_hold_seconds":
      return SUMMARY.held(n);
    case "git_push_any_branch":
      return text === "true" ? SUMMARY.anyBranch : SUMMARY.ownBranch;
    case "allow_all_egress":
      return text === "true" ? CAPABILITY.allowAllEgress : text;
    case "refuse_ip_literals":
      return text === "true" ? IP_LITERALS.on : IP_LITERALS.off;
    case "auto_stop_after_sec":
      return lifecycleSummary({ auto_stop_after_sec: n } as RunPolicySpec);
    case "resources.cpu_millis":
      return cpuText(n);
    case "resources.memory_mib":
    case "resources.disk_mib":
      return mibText(n);
    default:
      return text;
  }
}

// Which spec entries a change names, so the Summary can flag them, and which
// host-list entries it took out (those are no longer in the spec to flag).
function changeMarks(changes: RunPolicyChange[]): PolicyChangeMarks {
  const marks = new Map<string, PolicyMark>();
  const removed = new Map<string, string[]>();
  for (const c of changes) {
    for (const e of c.removed ?? []) {
      marks.set(`${c.field}\0${e}`, "removed");
      // A restart's removal happened later, so "Removed at start" would be false for it.
      if (c.cause !== "restart") removed.set(c.field, [...new Set([...(removed.get(c.field) ?? []), e])]);
    }
    for (const e of c.added ?? []) marks.set(`${c.field}\0${e}`, "added");
  }
  return {
    of: (field, entry) => marks.get(`${field}\0${entry}`),
    removed: (field) => removed.get(field) ?? [],
  };
}
