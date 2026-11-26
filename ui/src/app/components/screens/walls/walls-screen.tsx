/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's screen: /admin/walls (the list) and /admin/walls/runs/:id (one run). The scene is dark in both
// themes, so the root carries the `dark` class and its subtree resolves the dark tokens. This shell shows the data
// states; the slot is where the list, the run's tables and its canvas render.

import { useParams } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { useWallsList, useWallsRun, type WallsLive, type WallsStatus } from "./walls-store";

export function WallsScreen() {
  const { id } = useParams();
  return <div className="dark min-h-full bg-background text-foreground">{id ? <RunStop id={id} /> : <ListStop />}</div>;
}

function ListStop() {
  const { status } = useWallsList();
  return <States status={status} live={null} />;
}

function RunStop({ id }: { id: string }) {
  const { status, live } = useWallsRun(id);
  return <States status={status} live={live} />;
}

// A route error by its reason. A snapshot that expired is read again by the store, from page 1.
function errorText(reason: string): string {
  if (reason === "walls_view_unavailable") return C.VIEW_UNAVAILABLE;
  if (reason === "walls_snapshot_gone") return C.SNAPSHOT_GONE;
  if (reason === "walls_query_invalid") return C.QUERY_INVALID;
  return C.READ_FAILED;
}

function States({ status, live }: { status: WallsStatus; live: WallsLive | null }) {
  if (status.kind === "loading") return <p className="p-4 text-body text-muted-foreground">{C.LOADING}</p>;
  if (status.kind === "notFound") return <p className="p-4 text-body text-muted-foreground">{C.NOT_FOUND}</p>;
  if (status.kind === "error") return <p className="p-4 text-body text-info">{errorText(status.reason)}</p>;
  return (
    <>
      {live === "unavailable" && <p className="px-4 pt-4 text-body text-muted-foreground">{C.LIVE_UNAVAILABLE}</p>}
      {live === "reconnecting" && <p className="px-4 pt-4 text-body text-muted-foreground">{C.LIVE_RECONNECTING}</p>}
      <div data-testid="walls-slot" />
    </>
  );
}
