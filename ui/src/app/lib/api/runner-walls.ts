/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A runner's walls: limits on every run that starts on one runner, read and written at
// /me/runners/{id}/walls for a person's runner (its owner) and /runners/{id}/walls for an organisation's runner (an
// admin or a security admin); internal/api/runner_walls.go. The document is the personal walls' shape, replaced whole on
// a write and versioned: a write names the version it read (0 when none is saved), and a stale one is refused 409
// runner_walls_conflict. A route answers 404 runner_not_found for a runner it does not serve, and 501 where the store
// keeps none; the card draws nothing for either.
import { asJson, asNoContent, HttpError, wfetch } from "./core";
import type { PersonalWallsSpec } from "./walls";

/** Mirrors Go's runnerWallsDoc. `version` is absent until the first save. */
export interface RunnerWalls {
  spec: PersonalWallsSpec;
  version?: number;
  updated_at?: string;
}

/** The two answers that mean this runner has no walls section: not served by this route, or a store that keeps none. */
export const runnerWallsAbsent = (e: unknown): boolean => e instanceof HttpError && (e.status === 501 || (e.status === 404 && e.reason === "runner_not_found"));

const path = (id: string, org: boolean) => (org ? `/runners/${encodeURIComponent(id)}/walls` : `/me/runners/${encodeURIComponent(id)}/walls`);

export const runnerWalls = {
  // GET: {spec, version?, updated_at?}, {spec: {}} when none are set.
  async get(id: string, org: boolean): Promise<RunnerWalls> {
    return asJson<RunnerWalls>(await wfetch(path(id, org), { method: "GET" }));
  },

  // PUT: replaces the whole document; the answer carries the new version.
  async put(id: string, org: boolean, spec: PersonalWallsSpec, version: number): Promise<RunnerWalls> {
    return asJson<RunnerWalls>(await wfetch(path(id, org), { method: "PUT", asPerson: true, body: JSON.stringify({ spec, version }) }));
  },

  // DELETE ?version=<n> -> 204: the stored document is removed.
  async clear(id: string, org: boolean, version: number): Promise<void> {
    await asNoContent(await wfetch(`${path(id, org)}?version=${version}`, { method: "DELETE", asPerson: true }));
  },
};
