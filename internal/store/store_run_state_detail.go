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

// UpdateRunStateIfDetail is UpdateRunStateIf that also requires, in the same statement, the run's status_detail to
// equal detail and its watcher heartbeat to equal claimed, the one ClaimStaleRunWatchers wrote: the move lands only
// while the stored row still carries the marker that justified it and no live process has stamped the lease since. Like
// that claim, it leaves a run that is kept (lost_at) or whose agent a person's pause stopped. False with a nil error
// means one of these had changed. It is for a move from RUNNING to a
// terminal state; it does not take a run out of the queue.
func (s PG) UpdateRunStateIfDetail(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, detail string, claimed time.Time) (bool, error) {
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END
		 WHERE id=$2 AND state=$3 AND status_detail=$5 AND watcher_heartbeat=$6 AND lost_at IS NULL AND `+stoppedPauseIdleSQL,
		string(toState), id, string(fromState), toState.IsTerminal(), detail, claimed,
	)
	if err != nil {
		return false, fmt.Errorf("store: conditional update run state with status detail: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
