// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// StageRunnerExit is the checked read-loop path. It stores one immutable,
// bounded candidate for the issued generation without binding its asserted
// handle or changing lifecycle/audit. The durable stage is sufficient for ACK.
func (s PG) StageRunnerExit(ctx context.Context, runnerID, runID uuid.UUID, exit runnerwire.AgentExit) error {
	payload, hash := runnerExitHash(exit)
	if len(payload) > 4096 || exit.Generation == uuid.Nil || exit.ExecID == "" || exit.Ref == "" || exit.ObservedAt.IsZero() {
		return ErrRunnerExecutionRefused
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed tx is already closed
	run, err := runnerExecutionRun(ctx, tx, runnerID, runID)
	// Permanent, so refused (DR-0436): no production path deletes an agent_runs row, and the runner learns a
	// run's id only after the run commits, so the same exit always meets the same missing run.
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrRunnerExecutionRefused, err)
	}
	if err != nil {
		return err
	}
	var oldHash string
	err = tx.QueryRow(ctx, `SELECT payload_hash FROM runner_execution_exits WHERE run_id=$1 AND generation=$2`, runID, exit.Generation).Scan(&oldHash)
	if err == nil {
		if oldHash != hash {
			return ErrRunnerExecutionRefused
		}
		return tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	current, err := readRunnerExecution(ctx, tx, runID)
	// Permanent, so refused: the run is locked and present, its execution row is upserted (store_runner_execution.go
	// BeginRunnerExecution) and deleted only when a generation no Exec or Start was sent for is taken back
	// (RetractRunnerExecution), and it commits before the LEASE that carries its generation; no row means no
	// generation was ever attempted for this run, and a later one is a fresh uuid.New().
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w", ErrRunnerExecutionRefused, err)
	}
	if err != nil {
		return err
	}
	// A finalize clears a terminal run's ref, and the runner's exit for the same generation can land
	// after it: with no ref left, the generation is the binding. Refused, the exit is never
	// acknowledged and is replayed on every reconnect, so no session of the runner would last.
	refCleared := run.State.IsTerminal() && run.SandboxRef == ""
	if current.RunnerID != runnerID || current.Generation != exit.Generation || (run.SandboxRef != exit.Ref && !refCleared) {
		return ErrRunnerExecutionRefused
	}
	// The org already settled this run (terminal, or ended at its lease): the
	// exit can make no transition. A terminal run keeps it as a receipt-only
	// row, so its retirement receipt names the exit the runner holds; it never
	// enters exit work, acceptance or the tail, and is never overwritten.
	if run.State.IsTerminal() {
		if _, err := tx.Exec(ctx, `INSERT INTO runner_execution_exits(run_id,generation,runner_id,payload,payload_hash,receipt_only) VALUES($1,$2,$3,$4,$5,true)
 ON CONFLICT (run_id,generation) DO NOTHING`, runID, exit.Generation, runnerID, payload, hash); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// Permanent, so refused: a run takes an exec id only from an Exec result, and Exec runs after its
	// STARTING→RUNNING CAS, so no exit exists for a run that is not yet RUNNING and none ever will.
	if run.State != types.RunRunning {
		return ErrRunnerExecutionRefused
	}
	// A kept run that no exit can finish (ended at its lease, lost to a reboot, or an interactive outage):
	// the exit is not a refusal (DR-0436). It is kept as a receipt-only row, so a later terminal
	// retirement receipt names it, and tail_complete, so a revive's next generation is not blocked
	// (BeginRunnerExecution); it never enters exit work, park, acceptance or the tail.
	if run.LostAt != nil && (run.Interactive || run.LostReason != types.LostOutage) {
		if _, err := tx.Exec(ctx, `INSERT INTO runner_execution_exits(run_id,generation,runner_id,payload,payload_hash,receipt_only,tail_complete) VALUES($1,$2,$3,$4,$5,true,true)
 ON CONFLICT (run_id,generation) DO NOTHING`, runID, exit.Generation, runnerID, payload, hash); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	_, err = tx.Exec(ctx, `INSERT INTO runner_execution_exits(run_id,generation,runner_id,payload,payload_hash) VALUES($1,$2,$3,$4,$5)`, runID, exit.Generation, runnerID, payload, hash)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RunnerExitWork is durable staged or accepted work. Only a bound matching
// handle can be applied; ambiguous results wait for H3 reconciliation.
type RunnerExitWork struct {
	RunnerID uuid.UUID
	RunID    uuid.UUID
	Exit     runnerwire.AgentExit
}

// ListRunnerExitWork pages by run UUID. Generation cannot advance while one
// incomplete receipt exists, so a run has at most one item in this work list.
// A parked receipt (ParkRunnerExit) is not listed.
func (s PG) ListRunnerExitWork(ctx context.Context, after uuid.UUID) ([]RunnerExitWork, error) {
	return collect(ctx, s.Pool, "list", "runner exit work", `SELECT x.runner_id,x.run_id,x.payload FROM runner_execution_exits x
 JOIN runner_executions e ON e.run_id=x.run_id AND e.generation=x.generation
 WHERE NOT x.tail_complete AND NOT x.receipt_only AND x.parked_at IS NULL AND x.run_id>$1 AND e.exec_id<>'' AND e.exec_id=x.payload->>'exec_id'
 ORDER BY x.run_id LIMIT 100`, []any{after}, func(row pgx.Row) (RunnerExitWork, error) {
		var out RunnerExitWork
		var payload []byte
		err := row.Scan(&out.RunnerID, &out.RunID, &payload)
		if err != nil {
			return out, err
		}
		err = json.Unmarshal(payload, &out.Exit)
		return out, err
	})
}
