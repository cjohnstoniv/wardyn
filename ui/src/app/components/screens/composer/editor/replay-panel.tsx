/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// What the last 30 days of runs would have met under this draft's host rules: counts from their recorded egress
// decisions, and the runs the person may open. It asks only when the person presses Simulate, and an answer belongs
// to the draft it was asked for: a changed draft drops it and abandons the question still out.
import * as React from "react";
import { Link } from "react-router-dom";
import { assistant, type AssistantReplay, type AssistantTarget } from "../../../../lib/api/assistant";
import { getErrorMessage } from "../../../../lib/format";
import { shortDate } from "../../../../lib/format";
import { Button } from "../../../ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../../ui/table";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";

// A host whose changed runs can only be refusals: allowed today and refused on some or every port under the draft, or
// refused today in part and on every port under it. A host the draft changes in both directions is left to the overall count.
const refuses = (h: { Under: string; Today: string; RunsChanged: number }) =>
  h.RunsChanged > 0 && ((h.Today === "allow" && (h.Under === "deny" || h.Under === "mixed")) || (h.Today === "mixed" && h.Under === "deny"));

export interface ReplayPanelProps {
  /** The accepted draft; a change to it drops the answer. */
  draft: Record<string, unknown>;
  target: AssistantTarget;
}

type Answer = { result: AssistantReplay } | { failed: string };

export function ReplayPanel({ draft, target }: ReplayPanelProps) {
  const key = JSON.stringify(draft);
  const [answer, setAnswer] = React.useState<Answer | null>(null);
  const [loading, setLoading] = React.useState(false);
  const pending = React.useRef<AbortController | null>(null);

  React.useEffect(() => {
    pending.current?.abort();
    pending.current = null;
    setLoading(false);
    setAnswer(null);
  }, [key]);
  React.useEffect(() => () => pending.current?.abort(), []);

  const simulate = () => {
    pending.current?.abort();
    const controller = new AbortController();
    pending.current = controller;
    setLoading(true);
    setAnswer(null);
    assistant
      .postReplay({ target_kind: target.kind, ...(target.id ? { target: target.id } : {}), draft }, controller.signal)
      .then((result) => {
        if (controller.signal.aborted) return;
        setAnswer({ result });
        setLoading(false);
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        setAnswer({ failed: getErrorMessage(e) });
        setLoading(false);
      });
  };

  const result = answer && "result" in answer ? answer.result : null;
  const refused = (result?.Hosts ?? []).filter(refuses);
  const refusedHosts = new Set(refused.map((h) => h.Host));
  const runs = (result?.Runs ?? []).filter((r) => (r.Hosts ?? []).some((h) => refusedHosts.has(h)));

  return (
    <section data-testid="composer-replay" aria-busy={loading ? true : undefined} className="min-w-0 space-y-2 rounded-lg border border-border px-2.5 py-2">
      <p className="text-meta text-muted-foreground">{T.SIMULATE_LEAD}</p>
      <div className="flex flex-wrap items-center gap-2">
        <Button type="button" size="sm" variant="outline" disabled={loading} onClick={simulate}>
          {T.SIMULATE}
        </Button>
        {loading && <span className="text-meta text-muted-foreground">{T.SIMULATE_SLOW}</span>}
      </div>
      {answer && "failed" in answer && (
        <p role="alert" className="text-body text-danger">
          {answer.failed}
        </p>
      )}
      {result && !result.computed && <p className="text-body text-foreground">{T.REPLAY_NO_RULES}</p>}
      {result && result.computed && (
        <div className="space-y-2">
          {refused.map((h) => (
            <p key={h.Host} className="text-body font-medium text-foreground">
              {T.REPLAY_REFUSED(h.RunsChanged, result.RunsCounted, h.Host)}
            </p>
          ))}
          {refused.length === 0 && result.WouldRefuse > 0 && <p className="text-body font-medium text-foreground">{T.REPLAY_REFUSED_ANY(result.WouldRefuse, result.RunsCounted)}</p>}
          {result.WouldRefuse === 0 && <p className="text-body text-foreground">{T.REPLAY_NONE(result.RunsCounted)}</p>}
          {result.Truncated && <p className="text-meta text-muted-foreground">{T.REPLAY_TRUNCATED(result.RunsCounted, result.RunsInScope)}</p>}
          {runs.length > 0 && (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{T.REPLAY_RUN}</TableHead>
                  <TableHead>{T.REPLAY_OUTCOME}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {runs.map((r) => (
                  <TableRow key={r.RunID}>
                    <TableCell className="whitespace-normal break-words">
                      <Link to={`/runs/${encodeURIComponent(r.RunID)}`} className="mono underline underline-offset-2">
                        {r.RunID.slice(0, 8)}
                      </Link>{" "}
                      <span className="text-meta text-muted-foreground">{shortDate(r.CreatedAt)}</span>
                    </TableCell>
                    <TableCell className="mono whitespace-normal break-words">{(r.Hosts ?? []).filter((h) => refusedHosts.has(h)).join(", ")}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </div>
      )}
    </section>
  );
}
