/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What the last 30 days of runs would have met under this change's host rules, from each run's recorded egress
// decisions. No model runs and nothing is written. The question names the change, and the server reads the change's
// own stored payload as the draft, so the console sends no payload of its own. The run list is the server's: only
// runs the reader may open. The assistant being off is not an error here, the panel just has nothing to show.
import * as React from "react";
import { Link } from "react-router-dom";
import { assistant, type AssistantReplay, type AssistantReplayHost, type AssistantReplayRun } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { changeTarget } from "../../../lib/change-review";
import { CHANGE_REVIEW } from "../../../lib/change-review-copy";
import { BOUNDARY_DRY_RUN } from "../../../lib/boundary-copy";
import { getErrorMessage, relativeTime } from "../../../lib/format";
import type { GovernanceChange } from "../../../lib/types";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../ui/table";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";

type Answer = { result: AssistantReplay } | { failed: string };

/** A host the change newly allows: refused today for the runs that reached it, allowed under the change. */
const newlyAllowed = (h: AssistantReplayHost) => h.RunsChanged > 0 && h.Today === "deny" && h.Under === "allow";

function Tile({ value, label }: { value: number; label: string }) {
  return (
    <div className="min-w-0 flex-1 rounded-lg border border-border px-3 py-2">
      <p className="text-lg font-semibold text-foreground">{value}</p>
      <p className="text-meta text-muted-foreground">{label}</p>
    </div>
  );
}

// One side of a run's row: refused at the host or allowed. A host the runs met on both sides of the line has no single answer.
function Decision({ state, host }: { state: string | undefined; host: string }) {
  if (state === "deny") return <span className="text-danger">{T.REPLAY_REFUSED_AT(host)}</span>;
  if (state === "allow") return <span className="text-success">{T.REPLAY_ALLOWED}</span>;
  return null;
}

function RunRow({ run, hosts }: { run: AssistantReplayRun; hosts: readonly AssistantReplayHost[] }) {
  const host = (run.Hosts ?? [])[0] ?? "";
  const info = hosts.find((h) => h.Host === host);
  return (
    <TableRow>
      <TableCell className="whitespace-normal break-words">
        <Link to={`/runs/${encodeURIComponent(run.RunID)}`} className="mono underline underline-offset-2">
          {run.RunID.slice(0, 8)}
        </Link>
      </TableCell>
      <TableCell className="whitespace-normal break-words">{run.Owner}</TableCell>
      <TableCell className="whitespace-nowrap text-muted-foreground">{relativeTime(run.CreatedAt)}</TableCell>
      <TableCell className="whitespace-normal break-words">
        <Decision state={info?.Today} host={host} />
      </TableCell>
      <TableCell className="whitespace-normal break-words">
        <Decision state={info?.Under} host={host} />
      </TableCell>
    </TableRow>
  );
}

export function ReviewReplayPanel({ change }: { change: GovernanceChange }) {
  const [answer, setAnswer] = React.useState<Answer | null>(null);

  React.useEffect(() => {
    const controller = new AbortController();
    setAnswer(null);
    assistant
      .postReplay({ target_kind: "change", target: change.id, draft: {} }, controller.signal)
      .then((result) => !controller.signal.aborted && setAnswer({ result }))
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        // The assistant being off, unconnected or out of reach for this person is not this panel's to explain.
        if (e instanceof HttpError && e.reason.startsWith("assistant_")) setAnswer(null);
        else setAnswer({ failed: getErrorMessage(e) });
      });
    return () => controller.abort();
  }, [change.id]);

  if (!answer) return null;
  if ("failed" in answer) {
    return (
      <p role="alert" className="text-body text-danger">
        {answer.failed}
      </p>
    );
  }
  const r = answer.result;
  if (!r.computed) return null;
  const hosts = r.Hosts ?? [];
  const runs = r.Runs ?? [];
  return (
    <section data-testid="review-replay" className="min-w-0 space-y-3 rounded-xl border border-border p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h3 className="text-base font-medium text-foreground">{T.REPLAY_TITLE(changeTarget(change))}</h3>
        <span className="text-xs text-muted-foreground">{CHANGE_REVIEW.AS_OF_NOW}</span>
      </div>
      {(r.WouldAllow > 0 || r.WouldRefuse > 0) && (
        <p className="text-body text-foreground">{T.REPLAY_SENTENCE(r.WouldAllow, hosts.filter(newlyAllowed).length, r.WouldRefuse)}</p>
      )}
      <p className="text-meta text-muted-foreground">{T.REPLAY_LEAD}</p>
      <p data-testid="review-replay-basis" className="text-meta text-muted-foreground">
        {T.REPLAY_BASIS}
      </p>
      <div className="flex flex-wrap gap-3">
        <Tile value={r.RunsCounted} label={T.REPLAY_TILE_RUNS} />
        <Tile value={r.WouldAllow} label={T.REPLAY_TILE_ALLOWED} />
        <Tile value={r.WouldRefuse} label={T.REPLAY_TILE_REFUSED} />
      </div>
      {r.Truncated && <p className="text-meta text-muted-foreground">{T.REPLAY_TRUNCATED(r.RunsCounted, r.RunsInScope)}</p>}
      {runs.length > 0 && (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{T.REPLAY_RUN}</TableHead>
              <TableHead>{T.REPLAY_OWNER}</TableHead>
              <TableHead>{T.REPLAY_STARTED}</TableHead>
              <TableHead>{BOUNDARY_DRY_RUN.TODAY}</TableHead>
              <TableHead>{BOUNDARY_DRY_RUN.AFTER}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {runs.map((run) => (
              <RunRow key={run.RunID} run={run} hosts={hosts} />
            ))}
          </TableBody>
        </Table>
      )}
    </section>
  );
}
