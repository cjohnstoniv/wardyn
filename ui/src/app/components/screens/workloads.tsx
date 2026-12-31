/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Workloads screen (mock r16 T3-a): the named run requests Wardyn keeps running, applied from the command
// line or by a Kubernetes custom resource. One screen serves the User view (/workloads: the caller's own and
// those of the service identities they sponsor) and the Admin view (/admin/workloads: every owner's); the server
// scopes the list. A row opens the detail drawer; the run header's workload chip lands here with the drawer
// open (?workload=<name>&owner=<owner>).
import * as React from "react";
import { Layers } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { HttpError, LIST_LIMIT } from "../../lib/api/core";
import { workloads as workloadsApi } from "../../lib/api/workloads";
import { usePoll } from "../../lib/use-poll";
import type { Workload } from "../../lib/types/workloads";
import { Mono } from "../wardyn/code-block";
import { runPath, useConsoleMode } from "../wardyn/console-view";
import { agoShort, WORKLOADS as W } from "../wardyn/copy/workloads";
import { usePrincipal } from "../wardyn/operator-context";
import { PageContainer } from "../wardyn/page-container";
import { PageHeader } from "../wardyn/page-header";
import { ErrorState, failureSentence, StaleNote, TableSkeleton } from "../wardyn/states";
import { WorkloadDrawer } from "./workloads/workload-drawer";
import { WorkloadBadge } from "./workloads/workload-state";

const POLL_MS = 15_000;

const sameWorkload = (w: Workload, name: string | null, owner: string | null) => w.name === name && (!owner || w.owner === owner);

export function WorkloadsScreen() {
  const view = useConsoleMode();
  const principal = usePrincipal();
  const [params, setParams] = useSearchParams();
  const [rows, setRows] = React.useState<Workload[] | null>(null);
  const [failed, setFailed] = React.useState<{ message?: string } | null>(null);
  const [now, setNow] = React.useState(() => Date.now());

  // No "loading" flip here: this is also the poll and the refresh after an action, and the first read owns the skeleton.
  // Only the newest read answers: the mount read is not tracked by usePoll's guard, so a slow one can still be out when a
  // tick starts the next, and the older list must not land after it.
  const newest = React.useRef(0);
  const load = React.useCallback(() => {
    const mine = ++newest.current;
    return workloadsApi
      .list()
      .then((list) => {
        if (mine !== newest.current) return;
        setRows(list);
        setFailed(null);
        setNow(Date.now());
      })
      .catch((e) => {
        if (mine !== newest.current) return;
        setFailed({ message: failureSentence(e) });
      });
  }, []);
  // The first read is the effect; usePoll skips a tick while one is in flight and while the tab is hidden.
  React.useEffect(() => {
    void load();
  }, [load]);
  usePoll(load, POLL_MS, false);

  const openName = params.get("workload");
  const openOwner = params.get("owner");
  const listed = rows?.find((w) => sameWorkload(w, openName, openOwner)) ?? null;
  // The list is one page: a linked workload past a full one is read by itself, again after each poll. One such read is out
  // at a time, so a slow one is not thrown away by the next poll; it is dropped only when the drawer's target changes or
  // the list gains or loses it.
  const [linked, setLinked] = React.useState<Workload | null>(null);
  const [linkedFailed, setLinkedFailed] = React.useState(false);
  const full = (rows?.length ?? 0) >= LIST_LIMIT;
  const offPage = !!openName && full && !listed;
  const reading = React.useRef<object | null>(null);
  React.useEffect(
    () => () => {
      reading.current = null;
      setLinkedFailed(false);
    },
    [offPage, openName, openOwner],
  );
  // What the list last said of it is kept, so leaving the page never brings an older read back.
  React.useEffect(() => {
    if (listed) setLinked(listed);
  }, [listed]);
  React.useEffect(() => {
    if (!offPage || reading.current) return;
    const mine = {};
    reading.current = mine;
    const answer = (then: () => void) => {
      if (reading.current !== mine) return;
      reading.current = null;
      then();
    };
    workloadsApi.get(openName, openOwner ?? undefined).then(
      (w) => answer(() => {
        setLinked(w);
        setLinkedFailed(false);
      }),
      // Gone closes the drawer; a failed read keeps what was last read, and says it is old.
      (e) => answer(() => {
        const gone = e instanceof HttpError && e.status === 404;
        if (gone) setLinked(null);
        setLinkedFailed(!gone);
      }),
    );
  }, [rows, offPage, openName, openOwner]);
  // Only the one workload's own read failed: the list behind it is current.
  const staleNote = failed ? undefined : W.STALE_ONE;
  const selected = listed ?? (full && linked && sameWorkload(linked, openName, openOwner) ? linked : null);
  const open = (w: Workload | null) => setParams(w ? { workload: w.name, owner: w.owner } : {}, { replace: true });
  // A name-only link takes the owner it first resolved to, so a poll never moves the open drawer to another owner's.
  const pin = openOwner ? "" : (selected?.owner ?? "");
  React.useEffect(() => {
    if (pin && openName) setParams({ workload: openName, owner: pin }, { replace: true });
  }, [pin, openName, setParams]);

  let body: React.ReactNode;
  if (failed && !rows) body = <ErrorState message={failed.message} onRetry={load} />;
  else if (!rows) body = <TableSkeleton rows={4} cols={6} />;
  else if (rows.length === 0)
    body = (
      <div className="flex flex-col items-center gap-2.5 px-6 py-12 text-center">
        <Layers className="size-5 text-muted-foreground" aria-hidden />
        <p className="text-sm text-foreground">
          {W.EMPTY_LEAD} <Mono className="text-foreground">{W.EMPTY_COMMAND}</Mono>
          {W.EMPTY_END}
        </p>
      </div>
    );
  else
    body = (
      <div className="overflow-x-auto">
        <table aria-label={W.LIST_ARIA} className="w-full border-collapse text-sm">
          <thead>
            <tr className="bg-surface-2 text-left">
              {[W.COL_NAME, W.COL_OWNER, W.COL_SOURCE, W.COL_RUN, W.COL_STATE, W.COL_UPDATED].map((c) => (
                <th key={c} scope="col" className="label-eyebrow px-4 py-2.5 font-medium">
                  {c}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {rows.map((w) => (
              <tr key={`${w.owner}/${w.name}`} data-testid="workload-row" className="border-t border-border hover:bg-surface-2/60">
                <td className="px-4 py-2.5">
                  <button
                    type="button"
                    onClick={() => open(w)}
                    className="rounded font-mono text-xs font-medium text-foreground hover:underline focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                  >
                    {w.name}
                  </button>
                </td>
                <td className="px-4 py-2.5">{w.owner === principal ? W.OWNER_YOU : w.owner || W.NONE}</td>
                <td className="px-4 py-2.5">
                  {w.source === "k8s" ? (
                    <>
                      {W.SOURCE_K8S_PREFIX}
                      <Mono className="text-foreground">{w.namespace}</Mono>
                    </>
                  ) : (
                    W.SOURCE_API
                  )}
                </td>
                <td className="px-4 py-2.5">
                  {w.run_id ? (
                    <Link to={runPath(view, w.run_id)} className="font-mono text-xs text-info hover:underline">
                      {w.run_id.slice(0, 8)}
                    </Link>
                  ) : (
                    W.NONE
                  )}
                </td>
                <td className="px-4 py-2.5">
                  <WorkloadBadge workload={w} />
                </td>
                <td className="px-4 py-2.5 text-muted-foreground">{agoShort(w.updated_at, now)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    );

  return (
    <PageContainer width="list" className="space-y-5 pb-24">
      <PageHeader title={W.TITLE} />
      <div className="overflow-hidden rounded-xl border border-border bg-card">
        {rows && (failed || linkedFailed) && <StaleNote onRetry={load}>{staleNote}</StaleNote>}
        {body}
      </div>
      {/* Keyed, so an open delete confirmation never carries over to another workload. */}
      <WorkloadDrawer
        key={selected ? `${selected.owner}/${selected.name}` : ""}
        workload={selected}
        view={view}
        now={now}
        onClose={() => open(null)}
        onChanged={load}
        stale={!!failed || linkedFailed}
        staleNote={staleNote}
      />
    </PageContainer>
  );
}
