/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The person's own-token Azure DevOps rows, one per organisation, in server order (#2146). /setup/status carries
// only the first row; GET /me/scm-access returns every one. Re-reads when `refresh` changes, so a page that
// reloads its status after a token is stored or removed shows the new state. A failed read is no rows: the
// page then shows what /setup/status already told it.
import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { scmAccess } from "../api/scm-access";
import { queryClient } from "../query-client";
import type { SCMAccessPAT } from "../types/ado-pat";

const NONE: SCMAccessPAT[] = [];

export function useOwnTokenRows(refresh?: unknown): SCMAccessPAT[] {
  const readId = React.useId();
  const key = React.useMemo(() => ["scm-access", "own-token-rows", readId], [readId]);
  const read = useQuery(
    {
      queryKey: key,
      queryFn: () =>
        scmAccess.getMine().then(
          (all) => (Array.isArray(all) ? (all as SCMAccessPAT[]) : []).filter((r) => r.token_mode === "own_pat"),
          () => NONE,
        ),
    },
    queryClient,
  );
  const { refetch } = read;
  // `refresh` counts by identity, not content: a status re-read that says the same again still re-reads the rows. A
  // re-read drops one still out, as the old effect did, or it joins it and shows its answer instead.
  const seen = React.useRef(refresh);
  React.useEffect(() => {
    if (Object.is(seen.current, refresh)) return;
    seen.current = refresh;
    void queryClient.cancelQueries({ queryKey: key, exact: true }).then(() => refetch());
  }, [refresh, key, refetch]);
  // The last rows stay while a re-read is out; a failed read is none.
  return read.data ?? NONE;
}
