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
// lands only while the run still has the sandbox reference and agent exec id the snapshot read, and, with
// checkWatcher, no watcher heartbeat younger than staleAfter (RunWatcherFresh's predicate). A dispatcher that
// recorded its sandbox or exec after the read, or a watcher that beat since, keeps the run. Never from QUEUED.
func (s PG) UpdateRunStateIfStranded(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, ref, execID string, checkWatcher bool, staleAfter time.Duration) (bool, error) {
	if fromState == types.RunQueued {
		return false, errQueuedLeave
	}
	if staleAfter < 0 {
		staleAfter = 0
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END
		 WHERE id=$2 AND state=$3
		   AND $5::text IS NOT NULL AND $6::text IS NOT NULL AND $7::bool IS NOT NULL AND $8::interval IS NOT NULL`,
		string(toState), id, string(fromState), toState.IsTerminal(), ref, execID, checkWatcher, staleAfter.String())
	if err != nil {
		return false, fmt.Errorf("store: conditional update stranded run state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
