// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// DesktopVMSignIns is a VM run's sign-in store (migration 0230): what its guest made of the store at
// boot, and who paused the agent to sign in, since when, while it is paused. PauseGeneration is the
// generation the run's latest pause or stop again took (migration 0231; 0 before its first), which
// each stop and continue carries to the guest so it drops one out of order.
type DesktopVMSignIns struct {
	Store           string // "memory", "run_disk" (a macOS VM) or "none"
	PausedBy        string
	PausedAt        *time.Time
	PauseGeneration int64
	// ResumingAt is set while a resume of the pause at PausedAt is under way or its outcome is not recorded
	// (migration 0710): the guest may be running the agent whatever PausedAt says.
	ResumingAt *time.Time
}

// PausedDesktopVMAgent is a run whose agent is marked paused to sign in, with the pause's generation.
type PausedDesktopVMAgent struct {
	RunID           uuid.UUID
	PausedBy        string
	PausedAt        time.Time
	PauseGeneration int64
}

// DesktopVMSignInStore keeps it.
type DesktopVMSignInStore interface {
	// RecordDesktopVMSignIns writes the run's store at boot.
	RecordDesktopVMSignIns(ctx context.Context, runID uuid.UUID, store string) error
	// DesktopVMSignIns is the run's row; found is false for a run with none.
	DesktopVMSignIns(ctx context.Context, runID uuid.UUID) (row DesktopVMSignIns, found bool, err error)
	// NextDesktopVMPauseGeneration takes the run's next pause generation and answers it; the first is 1.
	NextDesktopVMPauseGeneration(ctx context.Context, runID uuid.UUID) (int64, error)
	// PauseDesktopVMAgent marks the agent paused by who at at, on a run whose store keeps sign-ins
	// ('memory' or 'run_disk'), not already paused (or paused with a resume's outcome unrecorded, which it
	// replaces and clears), whose generation is still gen; false when nothing changed.
	PauseDesktopVMAgent(ctx context.Context, runID uuid.UUID, by string, at time.Time, gen int64) (bool, error)
	// BeginDesktopVMAgentResume records, before the guest is asked to continue the agent, that the pause at
	// pausedAt with generation gen is being resumed; false when the row no longer marks that pause. The mark
	// stays until ResumeDesktopVMAgent clears it together with this record.
	BeginDesktopVMAgentResume(ctx context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (bool, error)
	// ResumeDesktopVMAgent clears the mark of the pause at pausedAt and answers what it was; found is
	// false when the agent was not marked paused at pausedAt with generation gen, so only one resume of
	// a pause sees it and none clears a newer pause's mark.
	ResumeDesktopVMAgent(ctx context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (by string, at time.Time, found bool, err error)
	// EndStoppedDesktopVMAgentPause clears the mark of the pause at pausedAt with generation gen, as
	// ResumeDesktopVMAgent does, only on a run kept after the outage at lostAt whose agent's stop is
	// recorded (agent_stopped_at, see RunLeaser.MarkRunAgentStopped). One transaction locks the run's
	// row before it checks that and clears the mark, so a revive, which clears the outage mark and the
	// stop together, either commits first and nothing is cleared, or waits for it. It answers the pause
	// it cleared and the recorded stop; found is false when nothing was cleared.
	EndStoppedDesktopVMAgentPause(ctx context.Context, runID uuid.UUID, lostAt, pausedAt time.Time, gen int64) (by string, at, stoppedAt time.Time, found bool, err error)
	// PausedDesktopVMAgents lists every run whose agent is marked paused.
	PausedDesktopVMAgents(ctx context.Context) ([]PausedDesktopVMAgent, error)
}

var _ DesktopVMSignInStore = PG{}

// RecordDesktopVMSignIns — see DesktopVMSignInStore.
func (s PG) RecordDesktopVMSignIns(ctx context.Context, runID uuid.UUID, store string) error {
	if _, err := s.Pool.Exec(ctx, `INSERT INTO desktop_vm_sign_ins (run_id, store) VALUES ($1, $2)
		ON CONFLICT (run_id) DO UPDATE SET store = EXCLUDED.store, paused_by = NULL, paused_at = NULL, resuming_at = NULL`, runID, store); err != nil {
		return fmt.Errorf("store: record desktop VM sign-ins: %w", err)
	}
	return nil
}

// DesktopVMSignIns — see DesktopVMSignInStore.
func (s PG) DesktopVMSignIns(ctx context.Context, runID uuid.UUID) (DesktopVMSignIns, bool, error) {
	var row DesktopVMSignIns
	var by *string
	err := s.Pool.QueryRow(ctx, `SELECT store, paused_by, paused_at, pause_generation, resuming_at FROM desktop_vm_sign_ins WHERE run_id = $1`, runID).
		Scan(&row.Store, &by, &row.PausedAt, &row.PauseGeneration, &row.ResumingAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, fmt.Errorf("store: desktop VM sign-ins: %w", err)
	}
	if by != nil {
		row.PausedBy = *by
	}
	return row, true, nil
}

// NextDesktopVMPauseGeneration — see DesktopVMSignInStore.
func (s PG) NextDesktopVMPauseGeneration(ctx context.Context, runID uuid.UUID) (int64, error) {
	var gen int64
	if err := s.Pool.QueryRow(ctx, `UPDATE desktop_vm_sign_ins SET pause_generation = pause_generation + 1
		WHERE run_id = $1 RETURNING pause_generation`, runID).Scan(&gen); err != nil {
		return 0, fmt.Errorf("store: next desktop VM pause generation: %w", err)
	}
	return gen, nil
}

// PauseDesktopVMAgent — see DesktopVMSignInStore.
func (s PG) PauseDesktopVMAgent(ctx context.Context, runID uuid.UUID, by string, at time.Time, gen int64) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE desktop_vm_sign_ins SET paused_by = $2, paused_at = $3, resuming_at = NULL
		WHERE run_id = $1 AND store IN ('memory', 'run_disk') AND (paused_at IS NULL OR resuming_at IS NOT NULL) AND pause_generation = $4`, runID, by, at, gen)
	if err != nil {
		return false, fmt.Errorf("store: pause desktop VM agent: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// BeginDesktopVMAgentResume — see DesktopVMSignInStore.
func (s PG) BeginDesktopVMAgentResume(ctx context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE desktop_vm_sign_ins SET resuming_at = now()
		WHERE run_id = $1 AND paused_at = $2 AND pause_generation = $3`, runID, pausedAt, gen)
	if err != nil {
		return false, fmt.Errorf("store: begin desktop VM agent resume: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ResumeDesktopVMAgent — see DesktopVMSignInStore.
func (s PG) ResumeDesktopVMAgent(ctx context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (string, time.Time, bool, error) {
	var by string
	var at time.Time
	err := s.Pool.QueryRow(ctx, clearDesktopVMPauseSQL, runID, pausedAt, gen).Scan(&by, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("store: resume desktop VM agent: %w", err)
	}
	return by, at, true, nil
}

// clearDesktopVMPauseSQL clears the mark of run $1's pause at $2 with generation $3 and returns what it was.
const clearDesktopVMPauseSQL = `UPDATE desktop_vm_sign_ins d SET paused_by = NULL, paused_at = NULL, resuming_at = NULL
		FROM desktop_vm_sign_ins old WHERE d.run_id = $1 AND old.run_id = d.run_id AND d.paused_at = $2
		AND d.pause_generation = $3 RETURNING old.paused_by, old.paused_at`

// EndStoppedDesktopVMAgentPause — see DesktopVMSignInStore.
func (s PG) EndStoppedDesktopVMAgentPause(ctx context.Context, runID uuid.UUID, lostAt, pausedAt time.Time, gen int64) (by string, at, stoppedAt time.Time, found bool, err error) {
	err = s.inRunWriteTx(ctx, func(q Querier) error {
		err := q.QueryRow(ctx, `SELECT agent_stopped_at FROM agent_runs
			WHERE id = $1 AND lost_at = $2 AND lost_reason = $3 AND agent_stopped_at IS NOT NULL FOR UPDATE`,
			runID, lostAt, string(types.LostOutage)).Scan(&stoppedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		err = q.QueryRow(ctx, clearDesktopVMPauseSQL, runID, pausedAt, gen).Scan(&by, &at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return "", time.Time{}, time.Time{}, false, fmt.Errorf("store: end stopped desktop VM agent pause: %w", err)
	}
	if !found {
		return "", time.Time{}, time.Time{}, false, nil
	}
	return by, at, stoppedAt, true, nil
}

// PausedDesktopVMAgents — see DesktopVMSignInStore.
func (s PG) PausedDesktopVMAgents(ctx context.Context) ([]PausedDesktopVMAgent, error) {
	rows, err := s.Pool.Query(ctx, `SELECT run_id, paused_by, paused_at, pause_generation FROM desktop_vm_sign_ins WHERE paused_at IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("store: paused desktop VM agents: %w", err)
	}
	defer rows.Close()
	var out []PausedDesktopVMAgent
	for rows.Next() {
		var p PausedDesktopVMAgent
		var by *string
		if err := rows.Scan(&p.RunID, &by, &p.PausedAt, &p.PauseGeneration); err != nil {
			return nil, fmt.Errorf("store: paused desktop VM agents: %w", err)
		}
		if by != nil {
			p.PausedBy = *by
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: paused desktop VM agents: %w", err)
	}
	return out, nil
}
