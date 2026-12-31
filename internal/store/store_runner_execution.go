// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrRunnerExecutionRefused covers foreign, stale and incomplete incarnations.
var ErrRunnerExecutionRefused = errors.New("runner execution refused")

// RunnerExecution is an org-issued execution intent. An empty ExecID requires
// explicit reconciliation of the ambiguous command result before exit ingestion.
type RunnerExecution struct {
	RunID      uuid.UUID
	RunnerID   uuid.UUID
	Generation uuid.UUID
	Operation  string
	ExecID     string
}

// BeginRunnerExecution persists the H3-selected generation before LEASE and
// Exec/Start. Retries retain generation; a new incarnation supplies the previous
// generation as a CAS. The existing run-operation lock serializes its entire
// state phases with exit teardown. H3 releases this phase before waiting for
// remote Exec/Start, then reacquires through Bind with the exact generation.
// RetractRunnerExecution takes back a generation the caller shows no Exec or
// Start carried; one that may have been sent stays.
//
// The same transaction stamps the run's watcher heartbeat, so the heartbeat is
// never older than the generation: RunnerExecutionUnsent reads from it that an
// inventory began after the generation was issued.
func (s PG) BeginRunnerExecution(ctx context.Context, runnerID, runID, previous, generation uuid.UUID, operation string) (RunnerExecution, error) {
	var out RunnerExecution
	if generation == uuid.Nil || (operation != runnerwire.MethodExec && operation != runnerwire.MethodStart) {
		return out, ErrRunnerExecutionRefused
	}
	ctx, unlock, err := s.Locker().Lock(ctx, db.NewLockKey(db.RunOpLockClass, runID.String()), db.LockWait)
	if err != nil {
		return out, err
	}
	defer unlock()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return out, err
	}
	defer rollbackRunWrite(ctx, tx)
	if err := setRunWriteTimeout(ctx, tx); err != nil {
		return out, err
	}
	current, err := runnerExecutionOpen(ctx, tx, runnerID, runID)
	if err != nil {
		return out, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat=clock_timestamp() WHERE id=$1`, runID); err != nil {
		return out, err
	}
	if current.Generation == generation {
		if current.RunnerID != runnerID || current.Operation != operation {
			return out, ErrRunnerExecutionRefused
		}
		var accepted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runner_execution_exits WHERE run_id=$1 AND generation=$2)`, runID, generation).Scan(&accepted); err != nil {
			return out, err
		}
		if accepted {
			return out, ErrRunnerExecutionRefused
		}
		return current, commitRunWrite(ctx, tx)
	}
	if err := runnerExecutionFollows(ctx, tx, runID, previous, current); err != nil {
		return out, err
	}
	out = RunnerExecution{RunID: runID, RunnerID: runnerID, Generation: generation, Operation: operation}
	_, err = tx.Exec(ctx, `INSERT INTO runner_executions(run_id,runner_id,generation,operation) VALUES($1,$2,$3,$4) ON CONFLICT(run_id) DO UPDATE SET runner_id=EXCLUDED.runner_id,generation=EXCLUDED.generation,operation=EXCLUDED.operation,exec_id=''`, runID, runnerID, generation, operation)
	if err != nil {
		return out, err
	}
	return out, commitRunWrite(ctx, tx)
}

// RunnerExecutionAdmits answers, writing nothing, whether BeginRunnerExecution would now write a new generation for
// runnerID after previous: the same reads and refusals (runnerExecutionOpen, runnerExecutionFollows) under the same
// lock, in a transaction it rolls back. It returns the run's current execution, zero when it has none; a refusal is
// ErrRunnerExecutionRefused. BeginRunnerExecution judges them all again when it writes.
func (s PG) RunnerExecutionAdmits(ctx context.Context, runnerID, runID, previous uuid.UUID) (RunnerExecution, error) {
	ctx, unlock, err := s.Locker().Lock(ctx, db.NewLockKey(db.RunOpLockClass, runID.String()), db.LockWait)
	if err != nil {
		return RunnerExecution{}, err
	}
	defer unlock()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return RunnerExecution{}, err
	}
	defer rollbackRunWrite(ctx, tx)
	if err := setRunWriteTimeout(ctx, tx); err != nil {
		return RunnerExecution{}, err
	}
	current, err := runnerExecutionOpen(ctx, tx, runnerID, runID)
	if err != nil {
		return RunnerExecution{}, err
	}
	if err := runnerExecutionFollows(ctx, tx, runID, previous, current); err != nil {
		return RunnerExecution{}, err
	}
	return current, nil
}

// runnerExecutionOpen is what BeginRunnerExecution refuses any generation on: the runner unclaimed, revoked or not
// the run's (runnerExecutionRun), the run neither starting nor running or marked lost, or a runner action of the run
// unsettled. It returns the run's current execution, read for update, zero when it has none.
func runnerExecutionOpen(ctx context.Context, tx pgx.Tx, runnerID, runID uuid.UUID) (RunnerExecution, error) {
	run, err := runnerExecutionRun(ctx, tx, runnerID, runID)
	if err != nil {
		return RunnerExecution{}, err
	}
	if (run.State != types.RunStarting && run.State != types.RunRunning) || run.LostAt != nil {
		return RunnerExecution{}, ErrRunnerExecutionRefused
	}
	var fenced bool
	if err := tx.QueryRow(ctx, runnerActionUnsettledSQL, runID).Scan(&fenced); err != nil {
		return RunnerExecution{}, err
	}
	if fenced {
		return RunnerExecution{}, ErrRunnerExecutionRefused
	}
	current, err := readRunnerExecution(ctx, tx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunnerExecution{}, nil
	}
	return current, err
}

// runnerExecutionFollows is what BeginRunnerExecution refuses a new generation after previous on: a current
// generation other than previous, one never bound (a Start whose outcome is unknown), or an exit of the run whose
// tail is not complete.
func runnerExecutionFollows(ctx context.Context, tx pgx.Tx, runID, previous uuid.UUID, current RunnerExecution) error {
	if current.Generation != previous || (current.Generation != uuid.Nil && current.ExecID == "") {
		return ErrRunnerExecutionRefused
	}
	var incomplete bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runner_execution_exits WHERE run_id=$1 AND NOT tail_complete)`, runID).Scan(&incomplete); err != nil {
		return err
	}
	if incomplete {
		return ErrRunnerExecutionRefused
	}
	return nil
}

// BindRunnerExecution accepts only H3's correlated Exec/Start result or its
// explicit generation-bound reconciliation. It must never be called with a
// first-seen agent_exit handle as proof of which execution the org dispatched.
func (s PG) BindRunnerExecution(ctx context.Context, runnerID, runID, generation uuid.UUID, execID string) error {
	if generation == uuid.Nil || execID == "" {
		return ErrRunnerExecutionRefused
	}
	ctx, unlock, err := s.Locker().Lock(ctx, db.NewLockKey(db.RunOpLockClass, runID.String()), db.LockWait)
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackRunWrite(ctx, tx)
	if err := setRunWriteTimeout(ctx, tx); err != nil {
		return err
	}
	if _, err := runnerExecutionRun(ctx, tx, runnerID, runID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE runner_executions SET exec_id=$4 WHERE run_id=$1 AND runner_id=$2 AND generation=$3 AND (exec_id='' OR exec_id=$4)`, runID, runnerID, generation, execID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrRunnerExecutionRefused
	}
	return commitRunWrite(ctx, tx)
}

// RetractRunnerExecution takes back generation, which BeginRunnerExecution wrote for runnerID and for which no Exec
// or Start was sent: its caller failed before that call. prior, the row generation replaced (read under the run's
// lock before the write; zero for none), is put back, or the row is removed when there was none, so the run's next
// generation is not refused for this one. A row that does not hold generation (a write that never committed) is left
// as it is. A generation that is bound, or that an exit receipt or a runner action names, is never taken back
// (ErrRunnerExecutionRefused): it stays, and every later generation is refused, as after a Start whose outcome is
// unknown.
func (s PG) RetractRunnerExecution(ctx context.Context, runnerID, runID, generation uuid.UUID, prior RunnerExecution) error {
	if generation == uuid.Nil || prior.Generation == generation || (prior.Generation != uuid.Nil && prior.ExecID == "") {
		return ErrRunnerExecutionRefused
	}
	ctx, unlock, err := s.Locker().Lock(ctx, db.NewLockKey(db.RunOpLockClass, runID.String()), db.LockWait)
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer rollbackRunWrite(ctx, tx)
	if err := setRunWriteTimeout(ctx, tx); err != nil {
		return err
	}
	if _, err := runnerExecutionRun(ctx, tx, runnerID, runID); err != nil {
		return err
	}
	// The row is locked before the receipts and actions are read: a runner action queued for the run reads it FOR
	// UPDATE too (lockRunnerActionRun), so it either committed first and is seen below, or binds the restored row.
	current, err := readRunnerExecution(ctx, tx, runID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && current.Generation != generation) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.RunnerID != runnerID || current.ExecID != "" {
		return ErrRunnerExecutionRefused
	}
	var named bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runner_execution_exits WHERE run_id=$1 AND generation=$2)
		OR EXISTS(SELECT 1 FROM runner_pending_actions WHERE run_id=$1 AND execution_generation=$2)`, runID, generation).Scan(&named); err != nil {
		return err
	}
	if named {
		return ErrRunnerExecutionRefused
	}
	if prior.Generation == uuid.Nil {
		_, err = tx.Exec(ctx, `DELETE FROM runner_executions WHERE run_id=$1`, runID)
	} else {
		_, err = tx.Exec(ctx, `UPDATE runner_executions SET runner_id=$2,generation=$3,operation=$4,exec_id=$5 WHERE run_id=$1`,
			runID, prior.RunnerID, prior.Generation, prior.Operation, prior.ExecID)
	}
	if err != nil {
		return err
	}
	return commitRunWrite(ctx, tx)
}

// RunnerExecutionOf is the run's persisted execution intent, ErrNotFound while it has none. It is the
// check an issued generation is verified against, never a source for one.
func (s PG) RunnerExecutionOf(ctx context.Context, runID uuid.UUID) (RunnerExecution, error) {
	var out RunnerExecution
	err := s.Pool.QueryRow(ctx, `SELECT run_id,runner_id,generation,operation,exec_id FROM runner_executions WHERE run_id=$1`, runID).Scan(&out.RunID, &out.RunnerID, &out.Generation, &out.Operation, &out.ExecID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	return out, err
}

// RunnerExecutionUnsent reports whether run id's execution is shown never to have been acted on: its runner's current
// inventory is complete, holds nothing of the run, and began more than silentFor after the run's last watcher
// heartbeat, which is never older than the execution (BeginRunnerExecution). A dispatcher silent that long is gone
// (RunWatcherFresh), and a runner records a sandbox before it creates it, so a hand-off the runner took is in that
// inventory. A run with a sandbox, or an execution that is bound or that an exit or a runner action names, is never
// unsent; nor is one whose runner has not reported since. ask is not uuid.Nil when only that report is missing: the
// dispatcher is silent and the inventory lacks the run but began too early to say so, and ask, the session it is of,
// sends no other while it lasts.
func (s PG) RunnerExecutionUnsent(ctx context.Context, runID uuid.UUID, silentFor time.Duration) (unsent bool, ask uuid.UUID, err error) {
	var session uuid.UUID
	err = s.Pool.QueryRow(ctx, `SELECT i.created_at > a.watcher_heartbeat + $2::interval, i.session_id FROM runner_executions e
		JOIN agent_runs a ON a.id=e.run_id AND a.runner_id=e.runner_id
		JOIN runner_inventories i ON i.runner_id=e.runner_id
		WHERE e.run_id=$1 AND e.exec_id='' AND a.sandbox_ref=''
		AND i.complete AND a.watcher_heartbeat < now() - $2::interval
		AND NOT EXISTS (SELECT 1 FROM runner_inventory_observations o WHERE o.runner_id=i.runner_id AND o.run_id=e.run_id)
		AND NOT EXISTS (SELECT 1 FROM runner_execution_exits x WHERE x.run_id=e.run_id)
		AND NOT EXISTS (SELECT 1 FROM runner_pending_actions p WHERE p.run_id=e.run_id)`, runID, silentFor.String()).Scan(&unsent, &session)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, uuid.Nil, nil
	}
	if err != nil || unsent {
		return unsent, uuid.Nil, err
	}
	return false, session, nil
}

// RunTokenRenewedAt is the run's token renewal stamp, the one the lapsed-token sweep reads.
func (s PG) RunTokenRenewedAt(ctx context.Context, runID uuid.UUID) (time.Time, error) {
	var at time.Time
	err := s.Pool.QueryRow(ctx, `SELECT token_renewed_at FROM agent_runs WHERE id=$1`, runID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, ErrNotFound
	}
	return at, err
}

// ListLiveRunnerRuns is every run bound to the runner that is starting, running or held for a confirmation
// and not lost: the runs a runner's new session must be leased again.
func (s PG) ListLiveRunnerRuns(ctx context.Context, runnerID uuid.UUID) ([]types.AgentRun, error) {
	return collect(ctx, s.Pool, "list", "live runner runs", `SELECT `+runCols+` FROM agent_runs WHERE runner_id=$1 AND placement='local'
		AND state IN ('STARTING','RUNNING','WAITING_FOR_CONFIRMATION') AND lost_at IS NULL ORDER BY id`, []any{runnerID}, scanRun)
}

func readRunnerExecution(ctx context.Context, tx pgx.Tx, runID uuid.UUID) (RunnerExecution, error) {
	var out RunnerExecution
	err := tx.QueryRow(ctx, `SELECT run_id,runner_id,generation,operation,exec_id FROM runner_executions WHERE run_id=$1 FOR UPDATE`, runID).Scan(&out.RunID, &out.RunnerID, &out.Generation, &out.Operation, &out.ExecID)
	return out, err
}

func runnerExecutionRun(ctx context.Context, tx pgx.Tx, runnerID, runID uuid.UUID) (types.AgentRun, error) {
	var kind, owner, state string
	var revoked *time.Time
	err := tx.QueryRow(ctx, `SELECT owner_kind,owner,state,revoked_at FROM runners WHERE id=$1 FOR SHARE`, runnerID).Scan(&kind, &owner, &state, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.AgentRun{}, ErrRunnerExecutionRefused
	}
	if err != nil {
		return types.AgentRun{}, err
	}
	if state != string(types.RunnerClaimed) || revoked != nil {
		return types.AgentRun{}, ErrRunnerExecutionRefused
	}
	run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM agent_runs WHERE id=$1 FOR UPDATE`, runID))
	if err != nil {
		return run, err
	}
	if run.RunnerID == nil || *run.RunnerID != runnerID || !runnerReportsOn(kind, owner, run.CreatedBy) || run.Placement != types.PlacementLocal {
		return run, ErrRunnerExecutionRefused
	}
	return run, nil
}
