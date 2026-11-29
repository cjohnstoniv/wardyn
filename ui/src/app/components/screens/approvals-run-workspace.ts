/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { runs } from "../../lib/api/runs";
import { runHasWorkspace } from "../../lib/types";

// Always needs the run's recorded workspace (approvals.go), and the Approvals list has no run in hand: the run is read
// when the dialog opens. Until it answers, or if it cannot be read, Always stays off, as ReasonDialog's default.
export function useRunHasWorkspace(runId: string | undefined): boolean {
  const [has, setHas] = React.useState(false);
  React.useEffect(() => {
    setHas(false);
    if (!runId) return;
    let live = true;
    runs.getRun(runId).then((r) => live && setHas(!!r && runHasWorkspace(r)), () => {});
    return () => { live = false; };
  }, [runId]);
  return has;
}
