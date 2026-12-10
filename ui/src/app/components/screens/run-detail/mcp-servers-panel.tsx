/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The MCP servers panel on the Output tab, beside Agents: one row for each MCP server the run starts from a command,
// each in a sandbox of its own. A state is a dot and its word, never colour alone. Restart is the run's owner's or a
// super admin's; Stop is the owner's or a security admin's, so a security admin sees Stop only and nothing on a row that
// is already stopped or failed (the same two predicates the server's routes use). A refusal is shown as the server
// words it. The list is read on the Output read's own cadence, and only while the run lives.
import * as React from "react";
import { hashKey, useQuery } from "@tanstack/react-query";
import { toast } from "../../../lib/account-toasts";
import { HttpError } from "../../../lib/api/core";
import { runMcp, type RunMCPServer } from "../../../lib/api/run-mcp";
import { runs } from "../../../lib/api/runs";
import { getErrorMessage } from "../../../lib/format";
import { queryClient } from "../../../lib/query-client";
import { usePoll } from "../../../lib/use-poll";
import { Button } from "../../ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../ui/dialog";
import { STATUS_LABEL } from "../../wardyn/copy";
import { MCP_CONFIRM, MCP_POLICY, MCP_SERVERS as T } from "../../wardyn/copy/run-detail/mcp-servers";
import { NR_TOOLS } from "../../wardyn/copy/new-run/tools";
import { cpuNumber } from "../new-run-flow/review/format";
import { NR_SHARED } from "../../wardyn/copy/new-run/shared";
import { SERVICE_PANEL } from "../../wardyn/copy/run-service";
import { useOperator, usePrincipal, useSecurityOperator } from "../../wardyn/operator-context";
import { Chip, runStateLabel } from "../../wardyn/primitives";

// The Output read's own interval (use-run-output.ts POLL_MS): this panel is never read faster than the page.
const POLL_MS = 4000;

type Tone = NonNullable<React.ComponentProps<typeof Chip>["tone"]>;
type Shown = { word: string; tone: Tone; line?: string };

/** One state's dot, word and tone, and the line under it that only some stops and failures have. */
export function shownState(r: RunMCPServer): Shown {
  switch (r.state) {
    case "starting":
      return { word: runStateLabel("STARTING"), tone: "neutral" };
    case "ready":
      return { word: STATUS_LABEL.ready, tone: "success" };
    case "restarting":
      return { word: T.STATE_RESTARTING, tone: "warning" };
    case "stopped":
      return { word: runStateLabel("STOPPED"), tone: "neutral", line: r.last_cause === "restart_limit" ? T.LINE_RESTART_LIMIT : undefined };
    case "failed":
      return { word: runStateLabel("FAILED"), tone: "danger", line: T.LINE_FAILED };
    default:
      return { word: r.state, tone: "neutral" };
  }
}

/** 401, 403 and 404 on a read: the reader may not see the list, or the run is not there. Anything else is a hiccup. */
const isDenied = (err: unknown) => err instanceof HttpError && (err.status === 401 || err.status === 403 || err.status === 404);
const refusedAsNull = (err: unknown): null => {
  if (isDenied(err)) return null;
  throw err;
};

type Action = { kind: "restart" | "stop"; server: string };

export function McpServersPanel({ runId, live }: { runId: string; live: boolean }) {
  const operator = useOperator();
  const securityOperator = useSecurityOperator();
  const principal = usePrincipal();
  const [action, setAction] = React.useState<Action | null>(null);
  const [busy, setBusy] = React.useState(false);
  const alive = React.useRef(true);
  React.useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, [runId]);

  // The list and the ownership read go through the shared query layer. The list is keyed by who is reading, so what was
  // read for the last reader is never shown to the next and its answer, still in flight, lands in a read nobody shows.
  // A refused read answers null rather than failing, so the refusal replaces what was read before it and a later hiccup
  // keeps the refusal, not the rows from before it.
  const listKey = React.useMemo(() => ["run", runId, "mcp", { operator, securityOperator, principal }], [runId, operator, securityOperator, principal]);
  const list = useQuery<RunMCPServer[] | null>({ queryKey: listKey, queryFn: () => runMcp.list(runId).catch(refusedAsNull) }, queryClient);
  // Whether this reader started the run: an admin never needs to know, a member's buttons do. The server's own rule is
  // the same: Restart is the owner's or a super admin's, Stop and the list the owner's or an admin's. It is asked once
  // a list has loaded for the reader.
  const ownerWanted = !operator && !!principal;
  const ownerKey = React.useMemo(() => ["run", runId, "mcp-owner", principal], [runId, principal]);
  const ownerRead = useQuery(
    {
      queryKey: ownerKey,
      enabled: ownerWanted && !!list.data,
      queryFn: async () => (await runs.getRun(runId).catch(refusedAsNull)) ?? null,
    },
    queryClient,
  );
  // A refusal that settles the matter: the reader may not list, or the run is gone. Nothing from before it stays shown.
  const shut = list.data === null || (ownerWanted && ownerRead.data === null);
  const rows: RunMCPServer[] = shut ? [] : (list.data ?? []);
  const owner = !shut && ownerRead.data?.created_by === principal;

  const { refetch: refetchList } = list;
  const { refetch: refetchOwner } = ownerRead;
  // What an action's answer is compared with when it lands: the reader it was confirmed for, and whether the panel was shut out since.
  const latest = React.useRef({ listKey, shut, refetchOwner });
  React.useEffect(() => {
    latest.current = { listKey, shut, refetchOwner };
  });

  const read = React.useCallback(async () => {
    await refetchList({ cancelRefetch: false });
    // A hiccup on the ownership read, or a refused one, asks again with the next list read. The refusal stays shown
    // while it is asked, so the rows do not flash back.
    const asked = latest.current;
    if (!ownerWanted || queryClient.getQueryData(asked.listKey) === null) return;
    const own = queryClient.getQueryState(ownerKey);
    if (own && (own.status === "error" || own.data === null)) void asked.refetchOwner({ cancelRefetch: false });
  }, [refetchList, ownerWanted, ownerKey]);

  // Who is reading changed (or another run is open): an open confirm for the last reader goes with it.
  React.useEffect(() => {
    setAction(null);
  }, [runId, operator, securityOperator, principal]);
  React.useEffect(() => {
    if (shut) setAction(null);
  }, [shut]);

  // One read when the page opens and one when the run ends; a live run is then read on the poll.
  React.useEffect(() => {
    void read();
  }, [read, live, operator, securityOperator, principal]);
  usePoll(read, POLL_MS, !live);

  if (rows.length === 0) return null;

  const canRestart = live && (owner || operator);
  const canStop = live && (owner || securityOperator);
  const confirm = async () => {
    if (!action) return;
    setBusy(true);
    const key = listKey;
    const current = () => alive.current && !latest.current.shut && hashKey(latest.current.listKey) === hashKey(key);
    try {
      const answer = await (action.kind === "restart" ? runMcp.restart(runId, action.server) : runMcp.stop(runId, action.server));
      // A confirmed action makes every read begun before it obsolete, whichever answer lands last.
      if (current()) {
        await queryClient.cancelQueries({ queryKey: key, exact: true });
        if (current()) queryClient.setQueryData(key, answer);
      }
    } catch (err) {
      if (current()) toast.error(getErrorMessage(err));
    } finally {
      setBusy(false);
      setAction(null);
    }
  };

  return (
    <section aria-labelledby="run-mcp-servers-h" data-testid="mcp-servers-panel" className="max-w-4xl rounded-xl border border-border bg-card">
      <div className="border-b border-border px-4 py-3">
        <h2 id="run-mcp-servers-h" className="label-eyebrow">{T.EYEBROW}</h2>
      </div>
      <div className="overflow-x-auto">
        <table className="w-full text-sm">
          <thead>
            <tr className="label-eyebrow text-left">
              <th scope="col" className="px-4 py-2 font-medium">{T.COL_NAME}</th>
              <th scope="col" className="px-2 py-2 font-medium">{T.COL_WHERE}</th>
              <th scope="col" className="px-2 py-2 font-medium">{T.COL_STATE}</th>
              <th scope="col" className="px-2 py-2 font-medium">{MCP_POLICY.SIZE}</th>
              <th scope="col" className="px-2 py-2 font-medium">{SERVICE_PANEL.RESTARTS}</th>
              <th scope="col" className="px-4 py-2" />
            </tr>
          </thead>
          <tbody className="divide-y divide-border">
            {rows.map((r) => {
              const s = shownState(r);
              const running = r.state === "starting" || r.state === "ready" || r.state === "restarting";
              return (
                <tr key={r.key} data-testid={`mcp-server-row-${r.key}`}>
                  <th scope="row" className="px-4 py-3 text-left font-normal">{r.key}</th>
                  <td className="px-2 py-3">{T.WHERE_OWN_SANDBOX}</td>
                  <td className="px-2 py-3">
                    <Chip tone={s.tone} dot pulse={r.state === "restarting"}>{s.word}</Chip>
                    {s.line && <span className={s.tone === "danger" ? "mt-1 block text-xs text-danger" : "mt-1 block text-xs text-muted-foreground"}>{s.line}</span>}
                  </td>
                  <td className="px-2 py-3">
                    {r.cpu_millis !== undefined && r.memory_mib !== undefined ? NR_TOOLS.MCP_SUMMARY_RESOURCES(cpuNumber(r.cpu_millis), r.memory_mib) : ""}
                  </td>
                  <td className="px-2 py-3">{r.restarts}</td>
                  <td className="px-4 py-3">
                    <span className="flex justify-end gap-2">
                      {canRestart && (
                        <Button type="button" size="sm" variant="outline" aria-label={T.restartLabel(r.key)} onClick={() => setAction({ kind: "restart", server: r.key })}>
                          {SERVICE_PANEL.RESTART}
                        </Button>
                      )}
                      {canStop && running && (
                        <Button type="button" size="sm" variant="outline" aria-label={T.stopLabel(r.key)} onClick={() => setAction({ kind: "stop", server: r.key })}>
                          {T.STOP}
                        </Button>
                      )}
                    </span>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      <ConfirmDialog action={action} busy={busy} onConfirm={() => void confirm()} onCancel={() => !busy && setAction(null)} />
    </section>
  );
}

// Restart and Stop each confirm first; the first focus is the confirm button, as the approved frames draw it.
function ConfirmDialog({ action, busy, onConfirm, onCancel }: { action: Action | null; busy: boolean; onConfirm: () => void; onCancel: () => void }) {
  const confirmRef = React.useRef<HTMLButtonElement>(null);
  const restart = action?.kind === "restart";
  return (
    <Dialog open={!!action} onOpenChange={(open) => !open && onCancel()}>
      <DialogContent
        className="sm:max-w-md"
        onOpenAutoFocus={(e) => {
          e.preventDefault();
          confirmRef.current?.focus();
        }}
      >
        <DialogHeader>
          <DialogTitle className="break-words">{action && (restart ? MCP_CONFIRM.restartTitle(action.server) : MCP_CONFIRM.stopTitle(action.server))}</DialogTitle>
          <DialogDescription>{action && (restart ? MCP_CONFIRM.RESTART_DESCRIPTION : MCP_CONFIRM.stopDescription(action.server))}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={onCancel} disabled={busy}>
            {NR_SHARED.CANCEL}
          </Button>
          <Button ref={confirmRef} type="button" variant={restart ? "default" : "destructive"} onClick={onConfirm} disabled={busy}>
            {restart ? SERVICE_PANEL.RESTART : T.STOP}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
