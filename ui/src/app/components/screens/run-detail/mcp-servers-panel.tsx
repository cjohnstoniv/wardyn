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
import { toast } from "../../../lib/account-toasts";
import { HttpError } from "../../../lib/api/core";
import { runMcp, type RunMCPServer } from "../../../lib/api/run-mcp";
import { runs } from "../../../lib/api/runs";
import { getErrorMessage } from "../../../lib/format";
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

type Action = { kind: "restart" | "stop"; server: string };

export function McpServersPanel({ runId, live }: { runId: string; live: boolean }) {
  const operator = useOperator();
  const securityOperator = useSecurityOperator();
  const principal = usePrincipal();
  const [rows, setRows] = React.useState<RunMCPServer[]>([]);
  const [owner, setOwner] = React.useState(false);
  const [action, setAction] = React.useState<Action | null>(null);
  const [busy, setBusy] = React.useState(false);
  const alive = React.useRef(true);
  // Bumped by every confirmed action, every authoritative refusal and every change of who is reading. A read or a
  // response that began under an older number is obsolete and is dropped, so a poll that saw Ready before a Stop
  // committed cannot write Ready back over the Stop's own answer.
  const gen = React.useRef(0);
  // Whether `owner` was read for the reader now reading. Cleared whenever the reader changes or a refusal clears the panel;
  // set again only by an ownership response that was still current when it landed.
  const ownerFresh = React.useRef(false);
  // The generation an ownership read was last asked for, so a poll that lands while it is in flight does not ask again.
  const ownerAsked = React.useRef(-1);
  React.useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
    };
  }, [runId]);

  // A refusal that settles the matter: the reader may not list, or the run is gone. Nothing from before it stays shown.
  const shutOut = React.useCallback(() => {
    gen.current += 1;
    ownerFresh.current = false;
    setRows([]);
    setOwner(false);
    setAction(null);
  }, []);

  // Whether this reader started the run: an admin never needs to know, a member's buttons do. The server's own rule is
  // the same: Restart is the owner's or a super admin's, Stop and the list the owner's or an admin's.
  const readOwner = React.useCallback(() => {
    if (operator || !principal || ownerAsked.current === gen.current) return Promise.resolve();
    const at = gen.current;
    ownerAsked.current = at;
    return runs
      .getRun(runId)
      .then((run) => {
        if (!alive.current || at !== gen.current) return;
        if (!run) return shutOut();
        setOwner(run.created_by === principal);
        ownerFresh.current = true;
      })
      .catch((err: unknown) => {
        if (!alive.current || at !== gen.current) return;
        if (isDenied(err)) shutOut();
        else ownerAsked.current = -1; // a hiccup: the next list read asks again
      });
  }, [runId, operator, principal, shutOut]);

  const read = React.useCallback(() => {
    const at = gen.current;
    return runMcp
      .list(runId)
      .then((list) => {
        if (!alive.current || at !== gen.current) return;
        setRows(list);
        // A list that loads for a reader whose ownership is not known yet (a new reader, or one the refusal cleared) asks who started the run.
        if (!ownerFresh.current) void readOwner();
      })
      .catch((err: unknown) => {
        if (alive.current && at === gen.current && isDenied(err)) shutOut();
        // Any other failure keeps the last list: the next read answers it.
      });
  }, [runId, shutOut, readOwner]);

  // Who is reading changed (or another run is open): what was read for the last reader is not shown to the next, and
  // a response still in flight for the last reader is dropped. The read below fetches again.
  React.useEffect(() => {
    gen.current += 1;
    ownerFresh.current = false;
    setRows([]);
    setOwner(false);
    setAction(null);
  }, [runId, operator, securityOperator, principal]);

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
    const at = gen.current;
    try {
      const list = await (action.kind === "restart" ? runMcp.restart(runId, action.server) : runMcp.stop(runId, action.server));
      // A confirmed action makes every read begun before it obsolete, whichever answer lands last.
      if (alive.current && at === gen.current) {
        gen.current += 1;
        setRows(list);
      }
    } catch (err) {
      if (alive.current && at === gen.current) toast.error(getErrorMessage(err));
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
