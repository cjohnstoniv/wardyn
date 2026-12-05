// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// UpdateRunStateIf conditionally transitions a run from fromState to toState in
// a single UPDATE ... WHERE id=$ AND state=$from, returning whether it applied.
// TOCTOU-safe: a concurrent kill/stop that already moved the run to a terminal
// state is never clobbered. From QUEUED it is LeaveRunQueue, so the run's queue row goes in the same statement. False with a nil error means someone else won the
// transition (or the run doesn't exist); the caller does nothing. A run already terminal keeps its first
// ended_at; no caller moves a run from terminal back to live. The STARTING to RUNNING move also owes the run its one
// usage observation, in the same statement, so a crash right after it still leaves the run counted (usage_unobserved).
func (s PG) UpdateRunStateIf(ctx context.Context, id uuid.UUID, fromState, toState types.RunState) (bool, error) {
	if fromState == types.RunQueued {
		return s.LeaveRunQueue(ctx, id, toState, nil)
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END,
		 usage_unobserved = usage_unobserved OR ($3='STARTING' AND $1='RUNNING')
		 WHERE id=$2 AND state=$3`,
		string(toState), id, string(fromState), toState.IsTerminal(),
	)
	if err != nil {
		return false, fmt.Errorf("store: conditional update run state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UpdateRunStateIfExit is UpdateRunStateIf that also stores exit, the exit code the agent was seen to make, in the
// same statement when the move lands on a terminal state: the run never reads ended without it, and a crash or a
// failed write after the move cannot lose it. A nil exit is UpdateRunStateIf exactly. The first code stands (a run
// whose revive cleared its code takes the next), and a move to a live state stores none.
func (s PG) UpdateRunStateIfExit(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, exit *int) (bool, error) {
	if exit == nil || fromState == types.RunQueued {
		return s.UpdateRunStateIf(ctx, id, fromState, toState)
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END,
		 exit_code=CASE WHEN $4 THEN COALESCE(exit_code, $5) ELSE exit_code END,
		 usage_unobserved = usage_unobserved OR ($3='STARTING' AND $1='RUNNING')
		 WHERE id=$2 AND state=$3`,
		string(toState), id, string(fromState), toState.IsTerminal(), *exit,
	)
	if err != nil {
		return false, fmt.Errorf("store: conditional update run state with exit: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// EndUnstartedRun is UpdateRunStateIf for the end of a run that never started: the same conditional statement, and
// in it the claim on the drive the run kept (keptDriveHoldSQL), so the run reads as ended and its drive is hidden
// from every other run in one commit and the cleanup that follows finishes that claim. Only the two callers that end
// a run before any sandbox was asked for use it (the pending abort, and a macOS VM dispatch's returns); every other
// end of a run, a RUNNING failure and a kill included, goes through UpdateRunStateIf and takes no claim. From
// QUEUED it is LeaveRunQueue, which claims already.
func (s PG) EndUnstartedRun(ctx context.Context, id uuid.UUID, fromState, toState types.RunState) (bool, error) {
	if fromState == types.RunQueued {
		return s.LeaveRunQueue(ctx, id, toState, nil)
	}
	var moved int
	err := s.inRunWriteTx(ctx, func(q Querier) error {
		return q.QueryRow(ctx, `
		WITH moved AS (
			UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $4 THEN COALESCE(ended_at, now()) ELSE ended_at END
			WHERE id=$2 AND state=$3 RETURNING id),
		held AS (`+keptDriveHoldSQL+` AND $4)
		SELECT count(*) FROM moved`,
			string(toState), id, string(fromState), toState.IsTerminal()).Scan(&moved)
	})
	if err != nil {
		return false, fmt.Errorf("store: end unstarted run: %w", err)
	}
	return moved > 0, nil
}

// UpdateRunStateIfIdle is UpdateRunStateIf plus an idleness guard: it transitions
// a run only when still in fromState, updated_at has not advanced past notAfter
// (the caller's snapshot), it has no lost/end mark, and it has no open hold-aware
// request within its wait. Closes the reaper's idleness TOCTOU — an active
// `wardyn attach` TouchRun can bump updated_at between snapshot and UPDATE,
// so guarding on state alone could stop a now-active run; notAfter makes a
// touched-since-snapshot run no-op instead. The hold-aware clause enforces "idle
// stop never fires while a request is open within its wait" inside the same
// atomic CAS, since a request raised in that window is visible only to a check
// inside the statement.
func (s PG) UpdateRunStateIfIdle(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, notAfter time.Time) (bool, error) {
	if fromState == types.RunQueued {
		return false, errQueuedLeave
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $5 THEN now() ELSE ended_at END
		 WHERE id=$2 AND state=$3 AND updated_at <= $4 AND lost_at IS NULL AND NOT (`+openHoldSQL+`)`,
		string(toState), id, string(fromState), notAfter, toState.IsTerminal(),
	)
	if err != nil {
		return false, fmt.Errorf("store: conditional idle update run state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UpdateRunStateIfCreatedBefore transitions a run only when still in fromState,
// its age anchor (admitted_at when it waited in the pool queue, else created_at) is at or before createdNotAfter, and its agent still runs
// (HoldsSandboxSQL: not kept, or kept after an outage with no agent stop recorded; a
// run kept with its agent stopped is left to its files grace). The
// max-age stop's own predicate on the run's age: it carries neither the idleness
// guard nor the open-request guard of UpdateRunStateIfIdle, because an absolute
// age cap exists to end a run that is not going to finish by itself.
func (s PG) UpdateRunStateIfCreatedBefore(ctx context.Context, id uuid.UUID, fromState, toState types.RunState, createdNotAfter time.Time) (bool, error) {
	if fromState == types.RunQueued {
		return false, errQueuedLeave
	}
	tag, err := s.execRunWrite(ctx,
		`UPDATE agent_runs SET state=$1, updated_at=now(), ended_at=CASE WHEN $5 THEN now() ELSE ended_at END
		 WHERE id=$2 AND state=$3 AND COALESCE(admitted_at, created_at) <= $4 AND `+HoldsSandboxSQL,
		string(toState), id, string(fromState), createdNotAfter, toState.IsTerminal(),
	)
	if err != nil {
		return false, fmt.Errorf("store: conditional age update run state: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
