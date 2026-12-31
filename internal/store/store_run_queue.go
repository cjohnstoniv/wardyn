// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run_queue row exists exactly while its run is QUEUED (migration 0162): CreateQueuedRun inserts it
// with the run, and every exit from QUEUED goes through LeaveRunQueue, which changes the state and
// deletes the row in one statement. The per-owner count, the position and the promoter's scan read
// this table alone.

// ErrRunQueueFull is CreateQueuedRun's refusal: the owner already has the most runs waiting for the pool.
var ErrRunQueueFull = errors.New("store: run queue is full for this owner")

// errQueuedLeave stops a state CAS that is not LeaveRunQueue from moving a run out of QUEUED, which
// would leave its run_queue row behind.
var errQueuedLeave = errors.New("store: a QUEUED run leaves its state through LeaveRunQueue")

// RunQueueEntry is one waiting run's queue row. PolicyRef, Authority and Launch are JSON documents the
// enqueue path owns; Authority and Launch are personal data and go with the row.
type RunQueueEntry struct {
	RunID      uuid.UUID
	PoolID     uuid.UUID
	Owner      string
	QueuedAt   time.Time
	DeadlineAt time.Time
	PolicyRef  json.RawMessage
	Authority  json.RawMessage
	Launch     json.RawMessage
	// StartAt is a scheduled run's not-before time, nil for a run that waits from its create. QueuedAt
	// stays the create time, the issue time of the authority the row holds, which the start's
	// revocation check reads.
	StartAt *time.Time
	// Components and Harnesses are the run's authorised snapshots, which CreateQueuedRun writes in
	// the queue row's own transaction, so no promotable row exists without them. Write-only: a
	// queue row read back never carries them.
	Components []types.RunComponent
	Harnesses  []types.RunHarness
	// KeptDrive is the member drive a keep_work_folder run keeps its work folder in, which
	// CreateQueuedRun inserts in the same transaction under CreateMemberDrive's lock and count
	// (KeptDriveLimit), so no promotion sees a waiting keep run without its drive. Write-only.
	KeptDrive      *types.UserDrive
	KeptDriveLimit int
	// Booking is the occurrence of a repeating schedule a booking is made for. CreateQueuedRun holds that schedule's
	// row FOR NO KEY UPDATE to its commit, so a delete of it (the owner's, or an erasure's), a pause, a resume or a
	// sweep's record waits for the run, which the erasure then reaches. A schedule no longer active at the slot under
	// the authority read is ErrScheduleBookingStale, and nothing is written; otherwise the run is recorded on the row
	// as the slot's booking, unsettled (holdScheduleBooking). A schedule already gone writes the run marked erased
	// (tasks_erased_at) in the same transaction, with no launch intent and its extras' commands left out, so it is
	// never promoted and RunsOwingErasure lists it until its erasure is done. Write-only.
	Booking *ScheduleBooking
}

// ScheduleBooking is the occurrence a booking's create is for, as the sweep read it: the schedule, its slot (next_at)
// and its authority, the generation and the time it was taken (RunSchedule.Generation).
type ScheduleBooking struct {
	Schedule    uuid.UUID
	Slot        time.Time
	Generation  int64
	AuthorityAt time.Time
}

// ErrScheduleBookingStale is CreateQueuedRun's refusal of a booking whose schedule has been paused, moved off the
// slot or resumed under a new authority since the sweep read it: no run is stored and the create's key is not bound.
var ErrScheduleBookingStale = errors.New("store: the booking's schedule changed since it was read")

const runQueueCols = `run_id, pool_id, owner, queued_at, deadline_at, policy_ref, authority, launch, start_at`

// runQueueLine is where a row stands in its pool's line: a scheduled run joins at its start time, so
// booking ahead never jumps the runs that queued before that time.
const runQueueLine = `COALESCE(start_at, queued_at)`

// lineAt is e's runQueueLine.
func (e RunQueueEntry) lineAt() time.Time {
	if e.StartAt != nil {
		return *e.StartAt
	}
	return e.QueuedAt
}

func scanRunQueueEntry(row pgx.Row) (RunQueueEntry, error) {
	var e RunQueueEntry
	if err := row.Scan(&e.RunID, &e.PoolID, &e.Owner, &e.QueuedAt, &e.DeadlineAt, &e.PolicyRef, &e.Authority, &e.Launch, &e.StartAt); err != nil {
		return RunQueueEntry{}, fmt.Errorf("store: scan run queue entry: %w", err)
	}
	return e, nil
}

// jsonOrEmpty is a JSONB column's value: the document, or {} for none.
func jsonOrEmpty(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

// CreateQueuedRun inserts r (state QUEUED, bound to a pool), its launch intent when it carries one,
// its queue row, e's component and harness snapshots and its kept drive in one transaction that holds the pool row FOR NO KEY UPDATE, the lock promotion
// takes first, so the owner's waiting count and the insert cannot interleave with a promotion.
// maxPerOwner <= 0 is unlimited; otherwise an owner with that many runs already waiting for the pool
// gets ErrRunQueueFull and nothing is written. The queue row's pool and owner are the run's own. A workload's launch
// is recorded in the same transaction (WithWorkloadLaunch).
func (s PG) CreateQueuedRun(ctx context.Context, r types.AgentRun, e RunQueueEntry, maxPerOwner int) (types.AgentRun, error) {
	if r.ParentRunID != nil {
		return types.AgentRun{}, errors.New("store: a child run is never queued")
	}
	if r.State != types.RunQueued || r.RunnerPoolID == nil {
		return types.AgentRun{}, errors.New("store: a queued run is QUEUED and bound to a runner pool")
	}
	args, err := s.createRunArgs(r)
	if err != nil {
		return types.AgentRun{}, err
	}
	g, guarded := identityGuardFrom(ctx)
	var since int64
	if guarded {
		if since, err = ReadRevocationSeq(ctx, s.Pool); err != nil {
			return types.AgentRun{}, err
		}
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.AgentRun{}, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if guarded {
		if err := checkIdentityGuard(ctx, tx, g, since); err != nil {
			return types.AgentRun{}, err
		}
	}
	keep, err := lockLaunchIntent(ctx, tx, r)
	if err != nil {
		return types.AgentRun{}, err
	}
	// The person's limit on runs at once is held as an immediate insert holds it, and before the pool's lock, in
	// the order CreateRunUnderCap takes them: a waiting run counts toward the limit.
	if r.ConcurrentRunLimit > 0 {
		if err := admitCreatorRun(ctx, tx, r.CreatedBy, r.ConcurrentRunLimit); err != nil {
			return types.AgentRun{}, err
		}
	}
	if err := lockQueuePool(ctx, tx, *r.RunnerPoolID); err != nil {
		return types.AgentRun{}, err
	}
	scheduleGone, err := lockBookingSchedule(ctx, tx, e.Booking)
	if err != nil {
		return types.AgentRun{}, err
	}
	containers := r.Containers
	if scheduleGone {
		// The erasure has finished: the copies of the task its run_tasks step blanks or deletes are never written.
		keep = false
		containers = withoutCommands(r.Containers)
	}
	if err := checkOwnerQueueRoom(ctx, tx, *r.RunnerPoolID, r.CreatedBy, maxPerOwner); err != nil {
		return types.AgentRun{}, err
	}
	anchor, err := db.CaptureAppClock(ctx, tx, s.now)
	if err != nil {
		return types.AgentRun{}, err
	}
	if r.UpdatedAt.IsZero() {
		args[2] = anchor.DatabaseAt
	} else {
		args[2] = anchor.Translate(r.UpdatedAt)
	}
	stampRunTimes(anchor, r, args)
	created, err := scanRun(tx.QueryRow(ctx, runInsertFor(r, createRunSQL), args...))
	if err != nil {
		return types.AgentRun{}, runInsertErr(err)
	}
	if err := bindRunCreateKey(ctx, tx, created.ID); err != nil {
		return types.AgentRun{}, err
	}
	if scheduleGone {
		if _, err := tx.Exec(ctx, `UPDATE agent_runs SET tasks_erased_at = now() WHERE id = $1`, created.ID); err != nil {
			return types.AgentRun{}, fmt.Errorf("store: mark a booking whose schedule is gone: %w", err)
		}
	} else if e.Booking != nil {
		if err := holdScheduleBooking(ctx, tx, *e.Booking, created.ID); err != nil {
			return types.AgentRun{}, err
		}
	}
	if err := insertRunChildren(ctx, tx, created.ID, r, containers); err != nil {
		return types.AgentRun{}, err
	}
	created.Containers = containers
	created.PodAdoption = r.PodAdoption
	if keep {
		if created, err = insertLaunchIntent(ctx, tx, created, r.LaunchIntent); err != nil {
			return types.AgentRun{}, err
		}
	}
	if err := insertQueueRowAndSnapshots(ctx, tx, created.ID, r, e); err != nil {
		return types.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.AgentRun{}, err
	}
	return created, nil
}

// lockQueuePool takes the pool row FOR NO KEY UPDATE, the lock promotion takes first, or ErrRunnerPoolStale when it is gone.
func lockQueuePool(ctx context.Context, tx pgx.Tx, poolID uuid.UUID) error {
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM runner_pools WHERE id = $1 FOR NO KEY UPDATE`, poolID).Scan(&locked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunnerPoolStale
		}
		return fmt.Errorf("store: lock runner pool: %w", err)
	}
	return nil
}

// QueuedRunAfterInsert reads run id, queued into pool poolID, once no queue insert into that pool is open. CreateQueuedRun
// holds the pool row FOR NO KEY UPDATE from its lock to its commit, so taking the same lock waits for a commit still in
// flight, and the read after it sees the row that commit wrote. ErrNotFound is a run that is not stored. A pool that is
// gone has no insert open (its row lock would have kept it): the lock finds no row, which leaves the transaction usable,
// and the run is read on it as it stands.
func (s PG) QueuedRunAfterInsert(ctx context.Context, poolID, id uuid.UUID) (types.AgentRun, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.AgentRun{}, err
	}
	defer db.Rollback(ctx, tx)
	if err := lockQueuePool(ctx, tx, poolID); err != nil && !errors.Is(err, ErrRunnerPoolStale) {
		return types.AgentRun{}, err
	}
	return scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM agent_runs WHERE id = $1`, id))
}

// lockBookingSchedule takes FOR NO KEY UPDATE on a booking's schedule and reports whether it is gone; no booking is not
// gone. A schedule no longer active at b's slot under b's authority is ErrScheduleBookingStale.
func lockBookingSchedule(ctx context.Context, tx pgx.Tx, b *ScheduleBooking) (gone bool, err error) {
	if b == nil {
		return false, nil
	}
	var current bool
	switch err := tx.QueryRow(ctx, `SELECT paused_at IS NULL AND next_at = $2 AND `+runScheduleGeneration+` = $3 AND authority_at = $4
		FROM run_schedules WHERE id = $1 FOR NO KEY UPDATE`, b.Schedule, b.Slot, b.Generation, b.AuthorityAt).Scan(&current); {
	case errors.Is(err, pgx.ErrNoRows):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("store: lock the booking's schedule: %w", err)
	case !current:
		return false, ErrScheduleBookingStale
	}
	return false, nil
}

// holdScheduleBooking records runID on its schedule's row as the booking of b's slot, unsettled (last_due_at is
// next_at, RunScheduleBooked), in the insert's transaction: no run a booking stores is unknown to its schedule,
// whatever stops the sweep after the commit, and a resume keeps the slot until the sweep settles it. The schedule shows
// the booking from this commit, so it is final there: a pause after it keeps the run.
func holdScheduleBooking(ctx context.Context, tx pgx.Tx, b ScheduleBooking, runID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE run_schedules SET last_due_at = $2, last_run_id = $3, last_outcome = $4 WHERE id = $1`,
		b.Schedule, b.Slot, runID, RunScheduleBooked); err != nil {
		return fmt.Errorf("store: hold the booking on its schedule: %w", err)
	}
	return nil
}

// checkOwnerQueueRoom is ErrRunQueueFull when owner already has maxPerOwner runs waiting for poolID; maxPerOwner <= 0 is unlimited.
// A promoted run keeps its place while RequeuePromotedRun could still put it back (that statement's guard).
func checkOwnerQueueRoom(ctx context.Context, tx pgx.Tx, poolID uuid.UUID, owner string, maxPerOwner int) error {
	if maxPerOwner <= 0 {
		return nil
	}
	var waiting int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM run_queue WHERE pool_id = $1 AND owner = $2)
		+ (SELECT count(*) FROM agent_runs WHERE runner_pool_id = $1 AND created_by = $2 AND state = $3
			AND admitted_at IS NOT NULL AND sandbox_ref = '' AND tasks_erased_at IS NULL)`,
		poolID, owner, string(types.RunPending)).Scan(&waiting); err != nil {
		return fmt.Errorf("store: count waiting runs: %w", err)
	}
	if waiting >= maxPerOwner {
		return ErrRunQueueFull
	}
	return nil
}

// insertQueueRowAndSnapshots writes the run's queue row, then e's kept drive and its component and harness snapshots,
// and records the run on the workload it was launched for, if any.
func insertQueueRowAndSnapshots(ctx context.Context, tx pgx.Tx, runID uuid.UUID, r types.AgentRun, e RunQueueEntry) error {
	if _, err := tx.Exec(ctx, `INSERT INTO run_queue (`+runQueueCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		runID, *r.RunnerPoolID, r.CreatedBy, e.QueuedAt, e.DeadlineAt,
		jsonOrEmpty(e.PolicyRef), jsonOrEmpty(e.Authority), jsonOrEmpty(e.Launch), e.StartAt); err != nil {
		return fmt.Errorf("store: insert run queue row: %w", err)
	}
	if e.KeptDrive != nil {
		if _, err := insertMemberDrive(ctx, tx, *e.KeptDrive, e.KeptDriveLimit); err != nil {
			return err
		}
	}
	if len(e.Components) > 0 {
		if err := insertRunComponents(ctx, tx, runID, e.Components); err != nil {
			return fmt.Errorf("store: put run components: %w", err)
		}
	}
	if len(e.Harnesses) > 0 {
		if err := insertRunHarnesses(ctx, tx, runID, e.Harnesses); err != nil {
			return fmt.Errorf("store: put run harnesses: %w", err)
		}
	}
	return recordQueuedWorkloadRun(ctx, tx, runID)
}

// QueueExit is what one exit from the queue writes besides the state. The zero value is UpdateRunStateIf(QUEUED, to).
type QueueExit struct {
	// Detail and Hint are the reason a queue exit ends a run: status_detail ("queue: <token>") and the sentence for
	// failure_hint. Both are written when either is set, and left as they are when both are empty.
	Detail, Hint string
	// AdmittedAt is promotion's stamp (QUEUED to PENDING) and nil for every other exit.
	AdmittedAt *time.Time
}

// LeaveRunQueueIn is the one statement by which a run leaves QUEUED: it moves the run to `to` (only while it is
// still QUEUED), writes x, deletes the run's run_queue row and, when `to` is terminal, takes the claim on the drive
// the run kept (keptDriveHoldSQL), all in one statement so no exit can keep the row, drop it or miss the claim
// without the state. q may be a caller's transaction, so a caller's lock and currency test wrap it and every
// effect commits together. false with a nil error means another exit won first.
func LeaveRunQueueIn(ctx context.Context, q Querier, id uuid.UUID, to types.RunState, x QueueExit) (applied bool, err error) {
	var moved int
	if err := q.QueryRow(ctx, `
		WITH moved AS (
			UPDATE agent_runs SET state=$2, updated_at=now(), ended_at=CASE WHEN $3 THEN now() ELSE ended_at END,
				admitted_at=COALESCE($4::timestamptz, admitted_at),
				status_detail=CASE WHEN $6::text <> '' OR $7::text <> '' THEN $6::text ELSE status_detail END,
				failure_hint=CASE WHEN $6::text <> '' OR $7::text <> '' THEN $7::text ELSE failure_hint END
			WHERE id=$1 AND state=$5 RETURNING id),
		gone AS (DELETE FROM run_queue WHERE run_id IN (SELECT id FROM moved) RETURNING run_id),
		held AS (`+keptDriveHoldSQL+` AND $3)
		SELECT count(*) FROM moved`,
		id, string(to), to.IsTerminal(), x.AdmittedAt, string(types.RunQueued), x.Detail, x.Hint).Scan(&moved); err != nil {
		return false, fmt.Errorf("store: leave run queue: %w", err)
	}
	return moved > 0, nil
}

// LeaveRunQueue is LeaveRunQueueIn on the pool with only promotion's stamp. UpdateRunStateIf from QUEUED is this
// call with no stamp.
func (s PG) LeaveRunQueue(ctx context.Context, id uuid.UUID, to types.RunState, admittedAt *time.Time) (bool, error) {
	return LeaveRunQueueIn(ctx, s.Pool, id, to, QueueExit{AdmittedAt: admittedAt})
}

// RunQueuePosition is how many runs stand ahead of run id in its pool's line (a count, never whose), or
// ErrNotFound when the run is not waiting.
func (s PG) RunQueuePosition(ctx context.Context, id uuid.UUID) (int, error) {
	var ahead int
	err := s.Pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM run_queue p WHERE p.pool_id = q.pool_id AND (COALESCE(p.start_at, p.queued_at), p.run_id) < (COALESCE(q.start_at, q.queued_at), q.run_id))
		FROM run_queue q WHERE q.run_id = $1`, id).Scan(&ahead)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("store: run queue position: %w", err)
	}
	return ahead, nil
}

// countPoolSlotHolders counts the runs holding one of poolID's slots: a slot-holding state whose
// agent still runs, never a QUEUED run. Promotion and enqueue read it under the pool row's lock;
// a count taken outside it lets two launches both pass.
func countPoolSlotHolders(ctx context.Context, q Querier, poolID uuid.UUID) (int, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE runner_pool_id = $1 AND state = ANY($2) AND `+HoldsSandboxSQL,
		poolID, slotHoldingStateNames()).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count pool slot holders: %w", err)
	}
	return n, nil
}

// CountRunnerPoolSlotHolders is countPoolSlotHolders without the lock, a read for a display; the
// authority is the in-transaction count.
func (s PG) CountRunnerPoolSlotHolders(ctx context.Context, poolID uuid.UUID) (int, error) {
	return countPoolSlotHolders(ctx, s.Pool, poolID)
}
