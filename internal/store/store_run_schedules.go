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
)

// A run_schedules row is one repeating schedule a person keeps (#3458, migration 0420): the rule, the run
// request less its start fields, and the authority it was made or last resumed under. The leader sweep books
// each occurrence as a one-time scheduled run and then advances next_at with a compare-and-set, so an
// occurrence is never advanced twice.

// ErrRunScheduleLimit is CreateRunSchedule's refusal: the owner already keeps the most schedules allowed.
var ErrRunScheduleLimit = errors.New("store: the owner keeps the most run schedules allowed")

// runScheduleListMax bounds one list read that names no page.
const runScheduleListMax = 500

// RunSchedule is one run_schedules row.
type RunSchedule struct {
	ID    uuid.UUID
	Owner string
	Name  string
	// Every is "daily", "weekdays" or "weekly"; Weekday (0 Sunday to 6 Saturday) is set for weekly only.
	Every     string
	Weekday   *int
	LocalTime string // HH:MM in TimeZone
	TimeZone  string
	// Request is the create body less start_at and start_time_zone; Authority the identity the schedule
	// acts as, taken at AuthorityAt.
	Request      json.RawMessage
	Authority    json.RawMessage
	AuthorityAt  time.Time
	NextAt       time.Time
	PausedAt     *time.Time
	PausedReason string
	LastDueAt    *time.Time
	LastRunID    *uuid.UUID
	LastOutcome  string
	CreatedAt    time.Time
	// Generation is the authority's generation: 0 at the create, one more at each resume (ResumeRunSchedule). The
	// sweep's writes and a booking's insert are fenced on it and on AuthorityAt together: the generation tells apart two
	// resumes at one clock reading, and AuthorityAt a resume by a server older than the generation, which drops it.
	Generation int64
}

// RunScheduleBooked is the outcome of a slot whose booking stands. A row whose last_due_at is its next_at with this
// outcome holds a booking its sweep has not yet settled (CreateQueuedRun writes it with the run).
const RunScheduleBooked = "booked"

// RunScheduleCancelPending prefixes the outcome of a slot whose booked run's cancel is owed and not yet settled
// (cancel_pending:<reason>). The row is that cancel's only retry, so DeleteRunSchedule keeps it.
const RunScheduleCancelPending = "cancel_pending:"

// ErrRunScheduleCancelOwed refuses the delete of a schedule whose booked run's cancel is still owed
// (RunScheduleCancelPending).
var ErrRunScheduleCancelOwed = errors.New("store: the run schedule still owes its booked run's cancel")

// runScheduleGeneration is RunSchedule.Generation in SQL: kept in the authority document, so no column was added.
const runScheduleGeneration = `COALESCE((authority->>'schedule_generation')::bigint, 0)`

const runScheduleCols = `id, owner, name, every, weekday, local_time, time_zone, request, authority, authority_at,
	next_at, paused_at, paused_reason, last_due_at, last_run_id, last_outcome, created_at, ` + runScheduleGeneration

func scanRunSchedule(row pgx.Row) (RunSchedule, error) {
	var s RunSchedule
	if err := row.Scan(&s.ID, &s.Owner, &s.Name, &s.Every, &s.Weekday, &s.LocalTime, &s.TimeZone, &s.Request, &s.Authority,
		&s.AuthorityAt, &s.NextAt, &s.PausedAt, &s.PausedReason, &s.LastDueAt, &s.LastRunID, &s.LastOutcome, &s.CreatedAt, &s.Generation); err != nil {
		return RunSchedule{}, fmt.Errorf("store: scan run schedule: %w", err)
	}
	return s, nil
}

// CreateRunSchedule inserts sc unless its owner already keeps limit schedules, which returns
// ErrRunScheduleLimit. The count and the insert run under one advisory lock per owner, so two creates at
// once cannot both pass the count.
func (s PG) CreateRunSchedule(ctx context.Context, sc RunSchedule, limit int) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin run schedule create: %w", err)
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('run_schedules:' || $1))`, sc.Owner); err != nil {
		return fmt.Errorf("store: lock an owner's run schedules: %w", err)
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM run_schedules WHERE owner = $1`, sc.Owner).Scan(&n); err != nil {
		return fmt.Errorf("store: count an owner's run schedules: %w", err)
	}
	if n >= limit {
		return ErrRunScheduleLimit
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_schedules (id, owner, name, every, weekday, local_time, time_zone, request,
			authority, authority_at, next_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		sc.ID, sc.Owner, sc.Name, sc.Every, sc.Weekday, sc.LocalTime, sc.TimeZone, jsonOrEmpty(sc.Request),
		jsonOrEmpty(sc.Authority), sc.AuthorityAt, sc.NextAt); err != nil {
		return fmt.Errorf("store: insert run schedule: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit run schedule create: %w", err)
	}
	return nil
}

// ListRunSchedules is owner's schedules, or every schedule when owner is "" (the admin view), soonest
// first (next_at, then id), one page of it: p.Limit rows from p.Offset, or the first
// runScheduleListMax when p names no limit.
func (s PG) ListRunSchedules(ctx context.Context, owner string, p Page) ([]RunSchedule, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = runScheduleListMax
	}
	return collect(ctx, s.Pool, "list", "run schedules",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE ($1 = '' OR owner = $1) ORDER BY next_at, id LIMIT $2 OFFSET $3`,
		[]any{owner, limit, max(p.Offset, 0)}, scanRunSchedule)
}

// ListRunSchedulesAfter is owner's schedules, or every schedule when owner is "", in id order, those with an id above
// after, at most limit (runScheduleListMax when limit is not positive). The id never changes, so a read that follows
// the last id of each page sees every schedule that existed throughout it exactly once, whatever the sweep advances
// meanwhile; ListRunSchedules' next_at order does not hold still between two pages.
func (s PG) ListRunSchedulesAfter(ctx context.Context, owner string, after uuid.UUID, limit int) ([]RunSchedule, error) {
	if limit <= 0 {
		limit = runScheduleListMax
	}
	return collect(ctx, s.Pool, "list", "run schedules",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE ($1 = '' OR owner = $1) AND id > $2 ORDER BY id LIMIT $3`,
		[]any{owner, after, limit}, scanRunSchedule)
}

// GetRunSchedule is one schedule, or ErrNotFound.
func (s PG) GetRunSchedule(ctx context.Context, id uuid.UUID) (RunSchedule, error) {
	sc, err := scanRunSchedule(s.Pool.QueryRow(ctx, `SELECT `+runScheduleCols+` FROM run_schedules WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return RunSchedule{}, ErrNotFound
	}
	return sc, err
}

// PauseRunSchedule pauses an active schedule with reason and answers the row it wrote, a booking committed just
// before it included; false when the schedule is gone or already paused.
func (s PG) PauseRunSchedule(ctx context.Context, id uuid.UUID, reason string, at time.Time) (RunSchedule, bool, error) {
	row, err := scanRunSchedule(s.Pool.QueryRow(ctx, `UPDATE run_schedules SET paused_at = $3, paused_reason = $2
		WHERE id = $1 AND paused_at IS NULL RETURNING `+runScheduleCols, id, reason, at))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return RunSchedule{}, false, nil
	case err != nil:
		return RunSchedule{}, false, fmt.Errorf("store: pause run schedule: %w", err)
	}
	return row, true, nil
}

// PauseRunScheduleAsRead is PauseRunSchedule for the leader sweep: it pauses the schedule only while it still holds
// the authority the sweep read, its generation and its authorityAt, so a pause decided under an authority the owner
// has since replaced by a resume never applies to the new one.
func (s PG) PauseRunScheduleAsRead(ctx context.Context, id uuid.UUID, generation int64, authorityAt time.Time, reason string, at time.Time) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE run_schedules SET paused_at = $4, paused_reason = $3
		WHERE id = $1 AND paused_at IS NULL AND `+runScheduleGeneration+` = $2 AND authority_at = $5`, id, generation, reason, at, authorityAt)
	if err != nil {
		return false, fmt.Errorf("store: pause run schedule: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ResumeRunSchedule makes a paused schedule active under a fresh authority, taken at authorityAt, and the next
// generation, due at next of the row as it stands under the resume's lock, and answers the row it wrote. The lock
// orders it with a booking's insert and the sweep's record, so next sees a booking either one wrote. False when the
// schedule is gone or not paused.
func (s PG) ResumeRunSchedule(ctx context.Context, id uuid.UUID, authority json.RawMessage, authorityAt time.Time,
	next func(cur RunSchedule) time.Time) (RunSchedule, bool, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return RunSchedule{}, false, fmt.Errorf("store: begin run schedule resume: %w", err)
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	cur, err := scanRunSchedule(tx.QueryRow(ctx, `SELECT `+runScheduleCols+` FROM run_schedules WHERE id = $1 FOR NO KEY UPDATE`, id))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return RunSchedule{}, false, nil
	case err != nil:
		return RunSchedule{}, false, err
	case cur.PausedAt == nil:
		return RunSchedule{}, false, nil
	}
	row, err := scanRunSchedule(tx.QueryRow(ctx, `UPDATE run_schedules SET paused_at = NULL, paused_reason = '',
			authority = $2::jsonb || jsonb_build_object('schedule_generation', $3::bigint), authority_at = $4, next_at = $5
			WHERE id = $1 RETURNING `+runScheduleCols,
		id, jsonOrEmpty(authority), cur.Generation+1, authorityAt, next(cur)))
	if err != nil {
		return RunSchedule{}, false, fmt.Errorf("store: resume run schedule: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return RunSchedule{}, false, fmt.Errorf("store: commit run schedule resume: %w", err)
	}
	return row, true, nil
}

// DeleteRunSchedule deletes one schedule and returns the row it deleted, as it stood under the delete's lock; nil when
// there was none. One whose booked run's cancel is still owed (RunScheduleCancelPending) stays,
// ErrRunScheduleCancelOwed: its row is that cancel's only retry. A schedule whose cancel settles between the delete and
// the read after it is refused once; the next delete takes it.
func (s PG) DeleteRunSchedule(ctx context.Context, id uuid.UUID) (*RunSchedule, error) {
	gone, err := scanRunSchedule(s.Pool.QueryRow(ctx, `DELETE FROM run_schedules WHERE id = $1 AND NOT starts_with(last_outcome, $2)
		RETURNING `+runScheduleCols, id, RunScheduleCancelPending))
	switch {
	case err == nil:
		return &gone, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("store: delete run schedule: %w", err)
	}
	var kept bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_schedules WHERE id = $1)`, id).Scan(&kept); err != nil {
		return nil, fmt.Errorf("store: read a run schedule not deleted: %w", err)
	}
	if kept {
		return nil, ErrRunScheduleCancelOwed
	}
	return nil, nil
}

// DeleteRunSchedulesOf deletes every schedule owner keeps (the run tasks and credentials erasures) and returns how
// many. A refused delete fails the erasure: schedules another role wrote may be there.
func (s PG) DeleteRunSchedulesOf(ctx context.Context, owner string) (int, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM run_schedules WHERE owner = $1`, owner)
	if err != nil {
		return 0, fmt.Errorf("store: delete an owner's run schedules: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// DueRunSchedules is the active schedules whose next start is at or before before, soonest first (next_at, then
// id), at most limit. It is a keyset read: only schedules after (afterAt, afterID) in that order, so a caller walks
// the whole due list a page at a time by passing the last row of the page before. The zero time and the nil id
// start from the first.
func (s PG) DueRunSchedules(ctx context.Context, before, afterAt time.Time, afterID uuid.UUID, limit int) ([]RunSchedule, error) {
	return collect(ctx, s.Pool, "list", "due run schedules",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE paused_at IS NULL AND next_at <= $1 AND (next_at, id) > ($2, $3)
		ORDER BY next_at, id LIMIT $4`,
		[]any{before, afterAt, afterID, limit}, scanRunSchedule)
}

// DueRunSchedulesWithFresh is DueRunSchedules' page with, ahead of the schedules after (afterAt, afterID) and in the
// same order, the due schedules at or before it that were made or last resumed at or after since (authority_at): a
// schedule made just before its start can sort behind a keyset position its reader has already passed.
func (s PG) DueRunSchedulesWithFresh(ctx context.Context, before, afterAt time.Time, afterID uuid.UUID, since time.Time, limit int) ([]RunSchedule, error) {
	return collect(ctx, s.Pool, "list", "due run schedules",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE paused_at IS NULL AND next_at <= $1
		AND ((next_at, id) > ($2, $3) OR authority_at >= $4) ORDER BY next_at, id LIMIT $5`,
		[]any{before, afterAt, afterID, since, limit}, scanRunSchedule)
}

// BoundRunCreateKey is the run a POST /runs Idempotency-Key in scope id made, and whether it made one: the repeating
// schedules' sweep reads a slot's booking here when a write after the booking failed and left none on the schedule.
func (s PG) BoundRunCreateKey(ctx context.Context, id RunCreateKeyID) (uuid.UUID, bool, error) {
	var runID uuid.UUID
	err := s.Pool.QueryRow(ctx, `SELECT run_id FROM run_create_keys
		WHERE principal = $1 AND via = $2 AND key_sha256 = $3 AND run_id IS NOT NULL`, id.Principal, id.Via, id.KeySHA256).Scan(&runID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, false, nil
	case err != nil:
		return uuid.Nil, false, fmt.Errorf("store: read idempotency key: %w", err)
	}
	return runID, true, nil
}

// AdvanceRunSchedule moves a schedule from the occurrence wasNext to next and records that occurrence's
// outcome. It is a compare-and-set on next_at: false when another advance already moved it, so one
// occurrence is never advanced twice.
func (s PG) AdvanceRunSchedule(ctx context.Context, id uuid.UUID, wasNext, next time.Time, runID *uuid.UUID, outcome string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE run_schedules SET next_at = $3, last_due_at = $2, last_run_id = $4, last_outcome = $5
		WHERE id = $1 AND next_at = $2`, id, wasNext, next, runID, outcome)
	if err != nil {
		return false, fmt.Errorf("store: advance run schedule: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RunScheduleRecord is the leader sweep's write of one occurrence's outcome to a schedule it read due at WasNext
// under the authority of generation Generation taken at AuthorityAt: the schedule moves to Next with RunID and Outcome
// recorded, and, when Pause is set, is paused with that reason as of PausedAt in the same write.
type RunScheduleRecord struct {
	ID          uuid.UUID
	WasNext     time.Time
	Generation  int64
	AuthorityAt time.Time
	Next        time.Time
	RunID       *uuid.UUID
	Outcome     string
	Pause       string
	PausedAt    time.Time
	// Owed marks an outcome that carries a booked run's cancel: it is written while the occurrence is still due
	// whatever authority the schedule now holds, and only its pause waits on the generation read.
	Owed bool
	// NextFrom, when set, is Next computed from the row under the write's lock, in place of Next: an owed record's
	// row may hold an authority newer than the one read, and its next start must follow that one.
	NextFrom func(cur RunSchedule) time.Time
}

// RecordRunSchedule writes r as one compare-and-set: on next_at = WasNext, so one occurrence is never recorded twice,
// and, unless r.Owed, on the authority read (its generation and AuthorityAt), so nothing decided under an authority
// the owner has since replaced by a resume applies to the new one. The pause applies only to an active schedule under
// that authority, so the outcome is never recorded without its pause, nor the pause without the outcome. won reports
// whether the write matched; paused whether this write paused the schedule, judged from the row as it stood under the
// write's lock. With r.NextFrom the row is locked and read first, in one transaction, and the next start computed
// from it.
func (s PG) RecordRunSchedule(ctx context.Context, r RunScheduleRecord) (won, paused bool, err error) {
	if r.NextFrom == nil {
		return recordRunSchedule(ctx, s.Pool, r)
	}
	err = s.inTx(ctx, func(q Querier) error {
		cur, err := scanRunSchedule(q.QueryRow(ctx, `SELECT `+runScheduleCols+` FROM run_schedules WHERE id = $1 FOR UPDATE`, r.ID))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("store: read run schedule for its record: %w", err)
		}
		r.Next = r.NextFrom(cur)
		won, paused, err = recordRunSchedule(ctx, q, r)
		return err
	})
	return won, paused, err
}

func recordRunSchedule(ctx context.Context, q queryRower, r RunScheduleRecord) (won, paused bool, err error) {
	const sameGen = `COALESCE((s.authority->>'schedule_generation')::bigint, 0) = $3 AND s.authority_at = $10`
	err = q.QueryRow(ctx, `UPDATE run_schedules s SET next_at = $4, last_due_at = $2, last_run_id = $5, last_outcome = $6,
		paused_reason = CASE WHEN o.paused_at IS NULL AND $7 <> '' AND `+sameGen+` THEN $7 ELSE s.paused_reason END,
		paused_at = CASE WHEN o.paused_at IS NULL AND $7 <> '' AND `+sameGen+` THEN $8 ELSE s.paused_at END
		FROM (SELECT id, paused_at FROM run_schedules WHERE id = $1 FOR UPDATE) o
		WHERE s.id = o.id AND s.next_at = $2 AND ($9 OR `+sameGen+`)
		RETURNING o.paused_at IS NULL AND $7 <> '' AND `+sameGen,
		r.ID, r.WasNext, r.Generation, r.Next, r.RunID, r.Outcome, r.Pause, r.PausedAt, r.Owed, r.AuthorityAt).Scan(&paused)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("store: record run schedule: %w", err)
	}
	return true, paused, nil
}

// PendingRunScheduleCancels is the schedules whose last outcome starts with prefix (a booking whose cancel has not
// yet gone through), paused or not, at most limit, in (next_at, id) order and only those after (afterAt, afterID), as
// DueRunSchedules pages.
func (s PG) PendingRunScheduleCancels(ctx context.Context, prefix string, afterAt time.Time, afterID uuid.UUID, limit int) ([]RunSchedule, error) {
	return collect(ctx, s.Pool, "list", "pending run schedule cancels",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE starts_with(last_outcome, $1) AND (next_at, id) > ($2, $3)
		ORDER BY next_at, id LIMIT $4`,
		[]any{prefix, afterAt, afterID, limit}, scanRunSchedule)
}

// PausedRunScheduleHolds is the paused schedules that hold a booking not yet settled (last_due_at is next_at, with
// RunScheduleBooked and its run), at most limit, in (next_at, id) order and only those after (afterAt, afterID), as
// DueRunSchedules pages: the due list reads active schedules only, so the sweep settles these from here.
func (s PG) PausedRunScheduleHolds(ctx context.Context, afterAt time.Time, afterID uuid.UUID, limit int) ([]RunSchedule, error) {
	return collect(ctx, s.Pool, "list", "run schedule bookings held on paused schedules",
		`SELECT `+runScheduleCols+` FROM run_schedules WHERE paused_at IS NOT NULL AND last_outcome = $1
		AND last_run_id IS NOT NULL AND last_due_at = next_at AND (next_at, id) > ($2, $3)
		ORDER BY next_at, id LIMIT $4`,
		[]any{RunScheduleBooked, afterAt, afterID, limit}, scanRunSchedule)
}

// SettleRunScheduleCancel records outcome in place of was for the booking runID, a compare-and-set on both: false
// when the schedule no longer records was for that run.
func (s PG) SettleRunScheduleCancel(ctx context.Context, id, runID uuid.UUID, was, outcome string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE run_schedules SET last_outcome = $4 WHERE id = $1 AND last_run_id = $2 AND last_outcome = $3`,
		id, runID, was, outcome)
	if err != nil {
		return false, fmt.Errorf("store: settle a run schedule's cancel: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ScheduleOwnerSignedInAt is the database time of principal's latest SSO sign-in to Wardyn itself (the
// principal_groups row of the empty portal, migration 0290); false when none is recorded.
func (s PG) ScheduleOwnerSignedInAt(ctx context.Context, principal string) (time.Time, bool, error) {
	var at time.Time
	err := s.Pool.QueryRow(ctx, `SELECT signed_in_at FROM principal_groups WHERE principal = $1 AND portal = ''`, principal).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: read a schedule owner's sign-in: %w", err)
	}
	return at, true, nil
}
