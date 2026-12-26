// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// UpdateRunStateIfStranded is UpdateRunStateIf for a sweep's end of a run it judged stranded from a snapshot: it
// lands only while the run still has the sandbox reference and agent exec id the snapshot read, and no watcher
// heartbeat younger than staleAfter (RunWatcherFresh's predicate; 0 asks for no age). claimed, when set, is the
// heartbeat ClaimStaleRunWatchers wrote, which must still be the run's: any stamp since, whatever its age now, is a
// live process's. A dispatcher that recorded its sandbox or exec after the read keeps the run too, and a run that is kept
// (lost_at) is never ended here. Never from QUEUED.
func (s PG) UpdateRunStateIfStranded(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, ref, execID string, claimed time.Time, staleAfter time.Duration) (bool, error) {
	if fromState == types.RunQueued {
		return false, errQueuedLeave
	}
	if staleAfter < 0 {
		staleAfter = 0
	}
	var stamp *time.Time
	if !claimed.IsZero() {
		stamp = &claimed
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END
		 WHERE id=$2 AND state=$3 AND sandbox_ref=$5 AND agent_exec_id=$6 AND lost_at IS NULL
		   AND ($7::timestamptz IS NULL OR watcher_heartbeat = $7::timestamptz)
		   AND ($8::interval = interval '0' OR NOT (watcher_heartbeat > now() - $8::interval))`,
		string(toState), id, string(fromState), toState.IsTerminal(), ref, execID, stamp, staleAfter.String())
	if err != nil {
		return false, fmt.Errorf("store: conditional update stranded run state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UpdateRunStateIfNotKept is UpdateRunStateIfExit for a sweep's end that holds no snapshot: it never lands on a
// run that is kept (lost_at), however late that mark was written. Never from QUEUED.
func (s PG) UpdateRunStateIfNotKept(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, exit *int) (bool, error) {
	if fromState == types.RunQueued {
		return false, errQueuedLeave
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END,
		 exit_code=CASE WHEN $4 THEN COALESCE(exit_code, $5::int) ELSE exit_code END
		 WHERE id=$2 AND state=$3 AND lost_at IS NULL`,
		string(toState), id, string(fromState), toState.IsTerminal(), exit)
	if err != nil {
		return false, fmt.Errorf("store: conditional update run state of a run not kept: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
