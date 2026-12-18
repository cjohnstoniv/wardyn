/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// One read loop for a waiting sign-in, shared by the run page's strip and the
// Runs list row (approved 088 mock, M2 D4/D7). It asks GET /runs/{id}/sign-in
// on open and every 5 s. Reading continues until the first `waiting` answer
// during the first two minutes of reading (a run that has just reached RUNNING
// answers `not_waiting` before the code is drawn, however long it queued or
// pulled its image first); once `waiting` was seen, the next `not_waiting` ends
// the loop; past two minutes of reading the next `not_waiting` ends it either way. The
// first failed read stops the loop until `retry`, and keeps the last answer.
import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { runSignIn } from "../../../lib/api/run-sign-in";
import { queryClient } from "../../../lib/query-client";
import type { RunSignIn } from "../../../lib/types";
import { useOperatorResolved, usePrincipal } from "../../wardyn/operator-context";

export const SIGN_IN_POLL_MS = 5000;
/** How long after reading began a `not_waiting` answer still keeps the loop going. */
export const SIGN_IN_GRACE_MS = 2 * 60 * 1000;
/** The first read shows nothing until it has been in flight this long. */
export const SIGN_IN_CHECKING_MS = 1000;

export interface RunSignInRead {
  /** The latest `waiting` answer, kept through a failed read; null once it is not waiting. */
  waiting: Required<RunSignIn> | null;
  /** The sign-in was waiting and has stopped: approved, failed or expired. */
  ended: boolean;
  /** A read failed; polling is stopped until `retry`. */
  failed: boolean;
  /** The first read has been in flight for over a second. */
  checking: boolean;
  retry: () => void;
}

const EMPTY_READ = { waiting: null, ended: false, failed: false, checking: false };

interface ReadCycle {
  readingSince: number;
  seenWaiting: boolean;
  stopped: boolean;
  answered: boolean;
  refreshing: boolean;
  /** How many answers and failures of the query this cycle has already taken. */
  data: number;
  error: number;
  timer: ReturnType<typeof setTimeout> | undefined;
  checkingTimer: ReturnType<typeof setTimeout> | undefined;
}

export function useRunSignIn(runId: string, enabled: boolean): RunSignInRead {
  const principal = usePrincipal();
  const resolved = useOperatorResolved();
  const scope = React.useMemo(() => ({ runId, principal, enabled, resolved }), [runId, principal, enabled, resolved]);
  const [state, setState] = React.useState<Omit<RunSignInRead, "retry"> & { scope: typeof scope }>({ ...EMPTY_READ, scope });
  const active = scope.enabled && scope.resolved && !!scope.principal;
  // Each screen that asks reads for itself, as before: its own loop decides when to read again.
  const instance = React.useId();
  const key = React.useMemo(() => ["run", runId, "sign-in", principal, instance], [runId, principal, instance]);
  // The read goes through the shared query layer. A read for a run, person or loop the screen has left is cancelled
  // with its key, so its answer can never take the place of the current one.
  // A fresh object per answer, kept as is (no structural sharing): an answer equal to the last still changes the
  // query's data, so it is taken and the next read is scheduled.
  const q = useQuery(
    {
      queryKey: key,
      enabled: active,
      structuralSharing: false,
      queryFn: ({ signal }) => runSignIn.get(runId, signal).then((r) => ({ ...r })),
    },
    queryClient,
  );
  const { refetch } = q;
  const cycle = React.useRef<ReadCycle | null>(null);
  const retryRef = React.useRef<(() => void) | null>(null);

  React.useEffect(() => {
    setState({ ...EMPTY_READ, scope });
    if (!active) return;
    const was = queryClient.getQueryState(key);
    const c: ReadCycle = {
      readingSince: Date.now(),
      seenWaiting: false,
      stopped: false,
      answered: false,
      refreshing: false,
      data: was?.dataUpdateCount ?? 0,
      error: was?.errorUpdateCount ?? 0,
      timer: undefined,
      checkingTimer: undefined,
    };
    cycle.current = c;
    const checking = () => {
      clearTimeout(c.checkingTimer);
      if (!c.answered) c.checkingTimer = setTimeout(() => setState((s) => ({ ...s, checking: true })), SIGN_IN_CHECKING_MS);
    };
    // Drops the read in flight and asks again; a burst of focus events asks once.
    const refresh = () => {
      if (c.stopped) return;
      clearTimeout(c.timer);
      if (c.refreshing) return;
      c.refreshing = true;
      void queryClient.cancelQueries({ queryKey: key, exact: true }).then(() => {
        c.refreshing = false;
        if (cycle.current === c) void refetch();
      });
    };
    const visible = () => { if (document.visibilityState === "visible") refresh(); };
    retryRef.current = () => {
      c.stopped = false;
      setState((s) => ({ ...s, failed: false, checking: false }));
      checking();
      refresh();
    };
    checking();
    window.addEventListener("focus", refresh);
    document.addEventListener("visibilitychange", visible);
    return () => {
      cycle.current = null;
      void queryClient.cancelQueries({ queryKey: key, exact: true });
      clearTimeout(c.timer);
      clearTimeout(c.checkingTimer);
      retryRef.current = null;
      window.removeEventListener("focus", refresh);
      document.removeEventListener("visibilitychange", visible);
    };
  }, [scope, active, key, refetch]);

  // Takes each answer the query delivers once: shows it and decides whether to read again.
  React.useEffect(() => {
    const c = cycle.current;
    if (!c || !active) return;
    const st = queryClient.getQueryState<RunSignIn>(key);
    if (!st) return;
    if (st.status === "error" ? st.errorUpdateCount === c.error : st.dataUpdateCount === c.data) return;
    c.data = st.dataUpdateCount;
    c.error = st.errorUpdateCount;
    if (c.stopped) return;
    if (st.status === "error") {
      c.stopped = true;
      clearTimeout(c.checkingTimer);
      setState((s) => ({ ...s, failed: true, checking: false }));
      return;
    }
    const res = st.data;
    if (!res) return;
    c.answered = true;
    clearTimeout(c.checkingTimer);
    if (res.state === "waiting") {
      c.seenWaiting = true;
      setState((s) => {
        // Identical answers keep both the object and the live text unchanged.
        if (s.waiting && s.waiting.user_code === res.user_code && s.waiting.verification_url === res.verification_url && !s.failed) return s;
        return { scope, waiting: { state: "waiting", user_code: res.user_code ?? "", verification_url: res.verification_url ?? "" }, ended: false, failed: false, checking: false };
      });
    } else {
      setState({ scope, waiting: null, ended: c.seenWaiting, failed: false, checking: false });
      c.stopped = c.seenWaiting || Date.now() - c.readingSince > SIGN_IN_GRACE_MS;
    }
    if (!c.stopped) c.timer = setTimeout(() => void refetch({ cancelRefetch: false }), SIGN_IN_POLL_MS);
  }, [active, key, scope, q.status, q.fetchStatus, q.data, q.error, q.errorUpdateCount, refetch]);

  const retry = React.useCallback(() => retryRef.current?.(), []);
  // An effect reset alone exposes the previous person's code for one render.
  return { ...(state.scope === scope ? state : EMPTY_READ), retry };
}
