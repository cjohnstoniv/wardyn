/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Link } from "react-router-dom";
import { ArrowRight } from "lucide-react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import type { RunDetail } from "../../lib/types";
import { runs as api } from "../../lib/api/runs";
import { queryClient } from "../../lib/query-client";
import { rowHeadline } from "../screens/runs/board-groups";
import { AgentBadge, ConfinementChip } from "./primitives";
import { runPath, useConsoleMode } from "./console-view";

// The run an approval gates, inlined on the pending card (finding A3): the
// approver must see WHAT they're authorizing against — agent, task, repo, and
// barrier — with a click-through to the run's lifecycle hub in the same view
// (runPath: /admin/runs/:id from /admin/approvals, else /runs/:id). The run
// is fetched per-row via getRun(run_id); the queue is a handful of items so a
// per-row fetch is fine (the row stays mounted across the parent's poll because
// it's keyed by approval id, so [runId] never re-fires). A missing/gone run
// still renders the id + Open-run link so the approver can always drill in.
export function RunContextRow({
  runId,
  onRun,
  askedBy,
}: {
  runId: string;
  /** The agent that raised the request, on a run with several agents: its mark leads the row, not the run's own agent. */
  askedBy?: string;
  /** B4: the fetched run, handed back to the card above. The approval card has
   *  to know whether the run has ENDED — a terminal run's PENDING approvals are
   *  cancelled by the lifecycle cascade, so offering Approve/Deny on one is a
   *  dead control on a governance surface — and this row already fetches
   *  exactly that record. A second getRun in the parent would be two reads of
   *  one run that can disagree. null = gone, or unreadable by this caller. */
  onRun?: (run: RunDetail | null) => void;
}) {
  const view = useConsoleMode();
  // One read per row and run. Keeping the last run shown while another loads is what the row did before. A read that
  // fails, or a run that is gone, is null.
  const readId = React.useId();
  const read = useQuery(
    {
      queryKey: ["run-context", readId, runId],
      queryFn: () => api.getRun(runId).then((r) => r ?? null, () => null),
      placeholderData: keepPreviousData,
    },
    queryClient,
  );
  // undefined = loading, null = fetch failed / run gone, RunDetail = loaded.
  const run: RunDetail | null | undefined = read.data;
  // onRun hears each answer once. A ref, not a dependency: a fresh closure on every parent render must not re-fire it
  // (the reason attach-terminal.tsx keeps onClose in one). The run kept on screen while the next one loads is not an
  // answer.
  const onRunRef = React.useRef(onRun);
  React.useEffect(() => {
    onRunRef.current = onRun;
  }, [onRun]);
  // An answer is its run and the time it landed: two runs that are both gone are two answers.
  const answer = read.isPlaceholderData || run === undefined ? "" : `${runId} ${read.dataUpdatedAt}`;
  React.useEffect(() => {
    if (answer !== "") onRunRef.current?.(run ?? null);
  }, [answer, run]);

  return (
    <Link
      to={runPath(view, runId)}
      className="group mt-3 flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-lg border border-border bg-background px-3 py-2 transition-colors hover:border-border-strong"
    >
      {run === undefined ? (
        <span className="h-5 w-48 animate-pulse rounded bg-muted" />
      ) : run ? (
        <>
          <AgentBadge agent={askedBy ?? run.agent} withLabel={false} />
          {/* F1-F9: a local third copy of the headline chain that ignored
              run.interactive (a nameless non-interactive run read as
              "Interactive session") — the canonical helper board-groups.ts's
              rowHeadline already gets this right. */}
          <span className="min-w-0 max-w-full truncate text-sm font-medium text-foreground">
            {rowHeadline(run)}
          </span>
          <span className="font-mono text-xs text-muted-foreground">{run.repo}</span>
          <ConfinementChip value={run.confinement_class} />
        </>
      ) : (
        <>
          <span className="font-mono text-xs text-muted-foreground">{runId}</span>
          <span className="text-xs text-muted-foreground">run unavailable</span>
        </>
      )}
      <span className="ml-auto inline-flex items-center gap-1 whitespace-nowrap text-xs font-medium text-primary">
        Open run <ArrowRight className="size-3.5 transition-transform group-hover:translate-x-0.5" />
      </span>
    </Link>
  );
}
