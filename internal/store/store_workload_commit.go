// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrWorkloadBindingGone is returned by SetBoundWorkloadRun, and by StartQueuedRun for a run that waited in
// its queue, when the namespace binding the launch was authorised under no longer exists: deleted by hand,
// with its service identity's retirement or with its pool. Nothing is written, so the launch's claim still
// holds for its refusal.
var ErrWorkloadBindingGone = errors.New("store: the namespace binding the launch was authorised under was deleted")

// SetBoundWorkloadRun is SetWorkloadRun for a custom resource's launch, authorised under the namespace binding
// binding: the record holds only while that binding exists. Its transaction locks the binding row first, FOR
// KEY SHARE, which a delete of the row waits for and which waits for a delete not yet committed. A delete that
// commits first refuses the record (ErrWorkloadBindingGone); a later one waits for the record to commit. Once a
// binding's delete has returned, no launch under it is recorded.
func (s PG) SetBoundWorkloadRun(ctx context.Context, id, claim uuid.UUID, generation int64, runID, binding uuid.UUID) (*uuid.UUID, error) {
	return setWorkloadRun(ctx, s.inTx, &binding, id, claim, generation, runID)
}

// WorkloadLaunch is the claimed launch a create is made for (WithWorkloadLaunch): the workload, its claim and
// generation, and the namespace binding it was authorised under, if any. CreateQueuedRun sets RunID to the run
// it recorded as the workload's and Replaced to the run that record hands back to end (SetWorkloadRun).
type WorkloadLaunch struct {
	Workload, Claim uuid.UUID
	Generation      int64
	Binding         *uuid.UUID

	RunID    uuid.UUID
	Replaced *uuid.UUID
}

type workloadLaunchCtx struct{}

// WithWorkloadLaunch makes CreateQueuedRun record the run it inserts as l's workload's current run in the
// insert's own transaction, so no run waits that its workload does not hold. A launch the record refuses
// (ErrWorkloadSuperseded, for a deleted workload too, or ErrWorkloadBindingGone) stores no run.
func WithWorkloadLaunch(ctx context.Context, l *WorkloadLaunch) context.Context {
	return context.WithValue(ctx, workloadLaunchCtx{}, l)
}

// recordQueuedWorkloadRun records runID, which tx has just queued, as the run of ctx's workload launch, if any.
func recordQueuedWorkloadRun(ctx context.Context, tx Querier, runID uuid.UUID) error {
	l, ok := ctx.Value(workloadLaunchCtx{}).(*WorkloadLaunch)
	if !ok {
		return nil
	}
	onTx := func(_ context.Context, fn func(q Querier) error) error { return fn(tx) }
	replaced, err := setWorkloadRun(ctx, onTx, l.Binding, l.Workload, l.Claim, l.Generation, runID)
	if errors.Is(err, ErrNotFound) {
		return ErrWorkloadSuperseded
	}
	if err != nil {
		return err
	}
	l.RunID, l.Replaced = runID, replaced
	return nil
}

// RefuseRecordedLaunch takes back l's record of its queued run (WithWorkloadLaunch) once the create failed after its
// commit, and reports whether it did. In one step under the workload's row lock: when l.RunID, recorded at
// l.Generation, is still the workload's current run, the workload takes back the run l.RunID was to replace (none for
// a first launch), its generation is owed a launch again, as a restart leaves it, and refusal is recorded unless a
// newer launch's is there. l.RunID is owed its end if it has not ended. Nothing is written once a newer launch was
// recorded or the workload is gone, and a claim a newer launch holds stands.
func (s PG) RefuseRecordedLaunch(ctx context.Context, l WorkloadLaunch, refusal WorkloadRefusal) (bool, error) {
	b, err := json.Marshal(refusal)
	if err != nil {
		return false, fmt.Errorf("store: encode workload refusal: %w", err)
	}
	refused := false
	err = s.inTx(ctx, func(q Querier) error {
		end := WorkloadRunEnd{RunID: l.RunID, Generation: l.Generation, Reason: WorkloadEndReplaced}
		// Generation 0 is a restart asked for since the record, whose launch is not recorded yet.
		err := q.QueryRow(ctx, `SELECT owner, name FROM workloads WHERE id = $1 AND current_run_id = $2 AND current_generation IN (0, $3) FOR UPDATE`,
			l.Workload, l.RunID, l.Generation).Scan(&end.Owner, &end.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// The run to take back is the one whose end waits on l.RunID, else the one the record handed back to end now.
		var back *uuid.UUID
		err = q.QueryRow(ctx, `DELETE FROM workload_run_ends WHERE after_run_id = $1 RETURNING run_id`, l.RunID).Scan(&back)
		if errors.Is(err, pgx.ErrNoRows) {
			back, err = l.Replaced, nil
			if back != nil {
				_, err = q.Exec(ctx, `DELETE FROM workload_run_ends WHERE run_id = $1`, *back)
			}
		}
		if err != nil {
			return err
		}
		if _, err = q.Exec(ctx, `
			UPDATE workloads SET current_run_id = (SELECT id FROM agent_runs WHERE id = $2), current_generation = 0,
				last_refusal = COALESCE(last_refusal, $3)
			WHERE id = $1`, l.Workload, back, b); err != nil {
			return err
		}
		var live bool
		if err = q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runs WHERE id = $1 AND state <> ALL($2))`,
			l.RunID, terminalStateNames()).Scan(&live); err != nil {
			return err
		}
		if live {
			err = oweWorkloadRunEnd(ctx, q, end)
		}
		refused = err == nil
		return err
	})
	if err != nil {
		return false, fmt.Errorf("store: refuse a recorded workload launch: %w", err)
	}
	return refused, nil
}

// lockWorkloadBinding locks the binding row id FOR KEY SHARE on q until q's transaction ends, the weakest
// lock a delete of the row waits for and that waits for a delete not yet committed; ErrWorkloadBindingGone
// once the row is deleted.
func lockWorkloadBinding(ctx context.Context, q Querier, id uuid.UUID) error {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM workload_bindings WHERE id = $1 FOR KEY SHARE`, id).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrWorkloadBindingGone
	}
	return err
}

// GetWorkloadBinding returns the binding id, or ErrNotFound once it is deleted.
func (s PG) GetWorkloadBinding(ctx context.Context, id uuid.UUID) (WorkloadBinding, error) {
	return scanWorkloadBinding(s.Pool.QueryRow(ctx, `SELECT `+workloadBindingCols+` FROM workload_bindings b WHERE b.id = $1`, id))
}

// WorkloadHoldsRun reports whether owner's workload name holds runID as its current run (held); false when
// there is no such workload. The row is found by its key and read under a share lock, so a record of the run
// still committing (SetWorkloadRun holds the row FOR UPDATE until it commits or rolls back) is waited for and
// its outcome is what is read, never the row as it was before a commit that then lands. A caller whose record
// answered an error that may come from a commit that landed reads the outcome back with it.
//
// deferred, when runID is not held, reports that runID was the workload's and a later record replaced it with
// a run that waits in its queue: runID is owed an end that waits on that run (after_run_id), so ending it now
// would take the service down before its replacement starts. It is a second statement under the same lock,
// which a record replacing the run needs FOR UPDATE, so it sees every record committed before the lock and
// none after; one statement would not, since its snapshot of workload_run_ends predates the lock wait.
func (s PG) WorkloadHoldsRun(ctx context.Context, owner, name string, runID uuid.UUID) (held, deferred bool, err error) {
	err = s.inTx(ctx, func(q Querier) error {
		var cur *uuid.UUID
		err := q.QueryRow(ctx, `SELECT current_run_id FROM workloads WHERE owner = $1 AND name = $2 FOR SHARE`, owner, name).Scan(&cur)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if held = cur != nil && *cur == runID; held {
			return nil
		}
		return q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workload_run_ends WHERE run_id = $1 AND owner = $2 AND name = $3 AND after_run_id IS NOT NULL)`,
			runID, owner, name).Scan(&deferred)
	})
	if err != nil {
		return false, false, fmt.Errorf("store: read a workload's current run: %w", err)
	}
	return held, deferred, nil
}

// DropWorkloadRunEndIfHeld drops runID's owed end, one that waits on no replacement, when owner's workload
// name holds runID as its current run (held). When it does not, due is whether runID is still owed an end
// that waits on nothing: false once the end was settled, or a later record made it wait on a queued
// replacement, whatever the caller's list said. The caller ends runID only when due. The workload row stays
// locked FOR SHARE until the drop commits, so a record that replaces the run (it locks the row FOR UPDATE and
// owes the run its end) lands wholly before the read or wholly after the drop: the run is never left neither
// the workload's current run nor owed its end. As in WorkloadHoldsRun, due is a second statement under the lock.
func (s PG) DropWorkloadRunEndIfHeld(ctx context.Context, owner, name string, runID uuid.UUID) (held, due bool, err error) {
	err = s.inTx(ctx, func(q Querier) error {
		var cur *uuid.UUID
		err := q.QueryRow(ctx, `SELECT current_run_id FROM workloads WHERE owner = $1 AND name = $2 FOR SHARE`, owner, name).Scan(&cur)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if held = cur != nil && *cur == runID; held {
			_, err = q.Exec(ctx, `DELETE FROM workload_run_ends WHERE run_id = $1 AND after_run_id IS NULL`, runID)
			return err
		}
		return q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workload_run_ends WHERE run_id = $1 AND after_run_id IS NULL)`, runID).Scan(&due)
	})
	if err != nil {
		return false, false, fmt.Errorf("store: drop a held workload run's owed end: %w", err)
	}
	return held, due, nil
}
