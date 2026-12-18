/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { setup as setupApi } from "./api/setup";
import { queryClient } from "./query-client";

// useK8sRunner — the ONE k8s-driver signal (B4), derived from
// /setup/status's runner.driver (setupRunnerInfo already pipes it), shared by
// every surface that needs to know "does this control plane run its sandboxes
// as Kubernetes pods" — today the Add workspace dialog, which must stop
// offering a local-directory source on k8s (mounts are structurally impossible
// there — see internal/runner/substrate's package doc).
//
// Self-contained: each caller mounts this hook rather than the caller's
// parent threading a prop down through wizard.tsx/workspaces.tsx/
// setup-screen.tsx, all of which mount SourcesLibrary/StepSources from more
// than one place and none of which otherwise need SetupStatus at all.
//
// Fail-open to false (the common case: docker/local — offer local
// directories) while loading or on a failed fetch: this is advisory UI only
// (the "hiding is cosmetic" rule applies here too — nothing server-side reads
// this hook), so a slow probe must never hide a legitimate option.
//
// Member coupling: redactSetupStatusForUser blanks runner.driver for a member
// (the Go zero value "", not "k8s") but keeps the member-safe runner.kubernetes
// bit (#1238), so this hook reads both and answers true for a member on a
// Kubernetes install too.
//
// `enabled` (default true) defers the fetch: AddSourceDialog is mounted
// (closed) for as long as its parent SourcesLibrary is on screen, not just
// while actually open — an unconditional fetch here fires one extra
// /setup/status round trip every time the Getting-started walk merely passes
// through the Sources step. Pass `open` (or similar) from a caller shaped
// like that; a caller that only ever mounts while genuinely relevant (e.g. a
// wizard step body) can ignore the parameter.
export function useK8sRunner(enabled = true): boolean {
  // A failed read leaves the default (false): never hide local directories on a mere fetch blip.
  const readId = React.useId();
  const key = React.useMemo(() => ["setup-status", "k8s-runner", readId], [readId]);
  const read = useQuery(
    { queryKey: key, enabled, queryFn: async () => { const s = await setupApi.getSetupStatus(); return s.runner.driver === "k8s" || s.runner.kubernetes === true; } },
    queryClient,
  );
  return read.data ?? false;
}
