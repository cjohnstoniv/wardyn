/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Is this server's web app gateway on? /healthz's ui_sandbox is the one place it says so (absent when
// WARDYN_UI_SANDBOX_LISTEN is unset), read on mount and again on `recheck`. `undefined` means unknown: the answer has not
// landed or the daemon did not answer, and a caller must not read that as off (run-detail-ssh.tsx does the same).
import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { health } from "../api/health";
import { queryClient } from "../query-client";

export function useUIGateway(): { on: boolean | undefined; recheck: () => void } {
  const readId = React.useId();
  const key = React.useMemo(() => ["health", "ui-gateway", readId], [readId]);
  // A /healthz that did not say ok throws, so a failed read keeps the last answer, as a failed recheck did before.
  const read = useQuery(
    {
      queryKey: key,
      queryFn: async () => {
        const h = await health.health();
        if (h.status !== "ok") throw new Error("healthz did not answer ok");
        return !!h.ui_sandbox?.enabled;
      },
    },
    queryClient,
  );
  const { refetch } = read;
  // Drop a read still out, as the old effect did, or a recheck joins it and waits out its timeout.
  const recheck = React.useCallback(
    () => void queryClient.cancelQueries({ queryKey: key, exact: true }).then(() => refetch()),
    [key, refetch],
  );
  return { on: read.data, recheck };
}
