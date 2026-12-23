/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { runs } from "../../../lib/api/runs";
import { queryClient } from "../../../lib/query-client";

export type RunDataOut = "allowed" | "review" | "blocked";

/**
 * The run's data_out rule as its recorded policy reads it, fetched once. A recorded spec with no data_out is
 * allowed. "unreadable" when a read fails, until a later read succeeds: a gate treats it as keeping content
 * in, as the server does. Unknown (undefined) while a first read is out and for a policy not yet recorded or
 * never recorded: nothing is drawn for an unknown rule. `redacted` says only that some values were withheld
 * from this reader; data_out is never one of them, so it is ignored.
 */
export function useRunDataOut(runId: string, wanted = true): RunDataOut | "unreadable" | undefined {
  // Each screen that asks reads for itself. The read is keyed by the run, so an answer for a run the screen has left
  // lands in a query nobody reads and never shows over the current one.
  const instance = React.useId();
  const q = useQuery(
    {
      queryKey: ["run", runId, "data-out", instance],
      enabled: wanted,
      queryFn: () => runs.getPolicy(runId),
    },
    queryClient,
  );
  if (!wanted) return undefined;
  // A failed read stays unreadable until a later read of this run succeeds, also while that later read is out.
  if (q.isError || (q.data === undefined && q.errorUpdateCount > 0)) return "unreadable";
  const v = q.data;
  return v?.state === "recorded" ? (v.spec?.data_out ?? "allowed") : undefined;
}
