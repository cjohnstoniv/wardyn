/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Setup's AWS sign-in reachability table (the approved Setup mock): the server's own `aws_signin_reach:<kind>:<region>`
// rows, which the generic check list would show as bare lines. Never blocks a run. `via_proxy`, `latency_ms` and
// `in_use` are read when the server sends them; without them a row still reads from its status and detail.
import * as React from "react";
import { Loader2, RotateCw } from "lucide-react";
import type { SetupCheck } from "../../../lib/types";
import { setup as setupApi } from "../../../lib/api/setup";
import { Button } from "../../ui/button";
import { Chip, SectionCard } from "../../wardyn/primitives";
import { AWS_REACH } from "../settings/login-pane-copy";

const PREFIX = "aws_signin_reach:";

export const isAwsReachRow = (c: SetupCheck) => c.id.startsWith(PREFIX);

type Reach = "reachable" | "unreachable" | "not-checked";

// A reach row carries a Fix only when its probe failed, so a graded `info` row with one is a failure (the portal
// row while sign-ins run in a sandbox) and one without is a probe not answered yet.
function reachOf(c: SetupCheck): Reach {
  if (c.in_use === false) return "not-checked";
  if (c.status === "ok") return "reachable";
  if (c.status === "warn" || c.status === "fail") return "unreachable";
  return c.fix ? "unreachable" : "not-checked";
}

function ReachRow({ check }: { check: SetupCheck }) {
  const [kind] = check.id.slice(PREFIX.length).split(":");
  const host = check.label.replace(/^AWS sign-in reach:\s*/, "");
  const reach = reachOf(check);
  const detail =
    check.in_use === false
      ? AWS_REACH.NOT_IN_USE
      : reach === "reachable" && check.latency_ms !== undefined
        ? AWS_REACH.CONNECTED(check.via_proxy === true, check.latency_ms)
        : [check.detail, check.fix].filter(Boolean).join(" ");
  return (
    <div role="row" className="grid grid-cols-[minmax(0,1.4fr)_8.75rem_minmax(0,1.6fr)] items-center gap-3 border-t border-border px-4 py-3 text-body">
      <span role="cell">
        {kind === "portal" ? AWS_REACH.NAME_PORTAL : AWS_REACH.NAME_OIDC} <span className="font-mono text-xs text-muted-foreground">{host}</span>
        {check.via_proxy && (
          <span className="ml-1.5 rounded-full border border-border-strong px-1.5 py-px text-meta text-muted-foreground">{AWS_REACH.VIA_PROXY}</span>
        )}
      </span>
      <span role="cell">
        <Chip tone={reach === "reachable" ? "success" : reach === "unreachable" ? "danger" : "neutral"}>
          {reach === "reachable" ? AWS_REACH.REACHABLE : reach === "unreachable" ? AWS_REACH.UNREACHABLE : AWS_REACH.NOT_CHECKED}
        </Chip>
      </span>
      <span role="cell" className={reach === "unreachable" ? undefined : "text-muted-foreground"}>
        {detail}
      </span>
    </div>
  );
}

export function AwsSignInReach({ rows }: { rows: SetupCheck[] }) {
  // Check again re-probes these rows only; what it answers replaces what the page loaded with.
  // A later page read replaces it in turn: rows that change drop the answer Check again got.
  const [fresh, setFresh] = React.useState<SetupCheck[] | null>(null);
  const [checking, setChecking] = React.useState(false);
  const rowsKey = JSON.stringify(rows);
  React.useEffect(() => setFresh(null), [rowsKey]);
  const shown = fresh ?? rows;
  const checkAgain = async () => {
    setChecking(true);
    try {
      const next = (await setupApi.getSetupStatus({ recheck: "aws_signin" })).checks.filter(isAwsReachRow);
      if (next.length > 0) setFresh(next);
    } finally {
      setChecking(false);
    }
  };
  if (shown.length === 0) return null;
  return (
    <SectionCard title={AWS_REACH.TITLE}>
      <div className="space-y-3" data-testid="aws-signin-reach">
        <p className="text-sm text-muted-foreground">{AWS_REACH.LEAD}</p>
        <div role="table" aria-label={AWS_REACH.TITLE} className="overflow-hidden rounded-lg border border-border bg-card">
          <div role="row" className="grid grid-cols-[minmax(0,1.4fr)_8.75rem_minmax(0,1.6fr)] gap-3 bg-surface-2/40 px-4 py-3 label-eyebrow">
            <span role="columnheader">{AWS_REACH.COL_CHECK}</span>
            <span role="columnheader">{AWS_REACH.COL_STATUS}</span>
            <span role="columnheader">{AWS_REACH.COL_DETAIL}</span>
          </div>
          {shown.map((c) => (
            <ReachRow key={c.id} check={c} />
          ))}
        </div>
        <Button variant="outline" size="sm" onClick={() => void checkAgain()} disabled={checking}>
          {checking ? <Loader2 className="size-3.5 animate-spin" aria-hidden /> : <RotateCw className="size-3.5" aria-hidden />}
          {checking ? AWS_REACH.CHECKING : AWS_REACH.CHECK_AGAIN}
        </Button>
        <p className="text-xs text-muted-foreground">{AWS_REACH.FOOT}</p>
      </div>
    </SectionCard>
  );
}
