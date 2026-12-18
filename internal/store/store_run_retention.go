// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// retentionTerminalStates is the states a retention sweep may delete. POSITIVE, as NonTerminalRunStates is: a
// state added later and forgotten here is kept, never deleted.
var retentionTerminalStates = []string{
	string(types.RunCompleted), string(types.RunFailed), string(types.RunKilled),
	string(types.RunStopped), string(types.RunArchived),
}

// runRetentionHeldSQL is TRUE for a run something still holds. The first rows refuse the run's delete
// (ON DELETE RESTRICT or no action: 0182, 0183, 0288, 0085 through the run's approvals, and 0155's two
// self-references on runner_pending_actions, where another run's action, or an asserted subject's with no
// run, supersedes or settles one of this run's); the last name the run as live state (0250 kept machines and
// 0253's unconfirmed fresh start, 0241 workloads, 0286 teardown holds, and 0189's containment pending: pods
// deleted with no proof that the processes stopped, and 0244's owed end that waits for this run to be running).
// The last arm is 0426's run_moves row with move sweep work left (ListRunMovesDue's predicate): it cascades with
// the run, and the sweep keys a source cleanup, a second revoke or a held move by that row alone.
// A run with a child run is held until its children are purged, so the child's parent_run_id never blocks the delete.
const runRetentionHeldSQL = `(
	EXISTS (SELECT 1 FROM runner_output_watermarks x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM runner_retirements x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM runner_resident_runs x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM mcp_call_sends x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM approvals a JOIN push_content_paths p ON p.approval_id = a.id WHERE a.run_id = r.id) OR
	EXISTS (SELECT 1 FROM approvals a JOIN mcp_call_sends m ON m.approval_id = a.id WHERE a.run_id = r.id) OR
	EXISTS (SELECT 1 FROM runner_pending_actions a JOIN runner_pending_actions b ON b.supersedes = a.id OR b.settled_by = a.id
		WHERE a.run_id = r.id AND b.run_id IS DISTINCT FROM r.id) OR
	EXISTS (SELECT 1 FROM kept_machines x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM kept_machines x WHERE x.reset_run_id = r.id) OR
	EXISTS (SELECT 1 FROM workloads x WHERE x.current_run_id = r.id) OR
	EXISTS (SELECT 1 FROM run_teardown_holds x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM run_containment_pending x WHERE x.run_id = r.id) OR
	EXISTS (SELECT 1 FROM workload_run_ends x WHERE x.after_run_id = r.id) OR
	EXISTS (SELECT 1 FROM agent_runs x WHERE x.parent_run_id = r.id) OR
	EXISTS (SELECT 1 FROM run_moves x WHERE x.run_id = r.id AND (x.state IN ('admitted','exporting','importing')
		OR (x.state = 'committed' AND x.released_at IS NULL) OR x.cleanup = 'pending' OR x.source_revoke = 'pending')))`

// ErrRunRetentionOwed answers a deleting batch that finds a count another sweep tick opened and has not recorded.
// The batch is rolled back with its delete; the tick that owns the count, or the next tick's opening receipt,
// records it first.
var ErrRunRetentionOwed = errors.New("store: another run retention tick's audit row is still owed")

type runRetentionTickKey struct{}

// runRetentionTick is what WithRunRetentionTick puts on a context: the tick's id, and the database time of its
// first batch, which every later batch of the tick measures the window from.
type runRetentionTick struct {
	mu sync.Mutex
	id uuid.UUID
	at time.Time // zero until a batch of the tick has committed
}

// WithRunRetentionTick names the sweep tick the batches and the receipt called with ctx belong to. A batch adds its
// count only to the count its own tick opened, and the receipt called with a tick records and clears only that
// tick's count; a receipt called without one records whatever is owed, whichever tick owes it. The batches of one
// tick also share one cutoff: the database time of the first of them minus the window. Use one ctx per tick;
// a batch called without a tick measures from its own now().
func WithRunRetentionTick(ctx context.Context, tick uuid.UUID) context.Context {
	return context.WithValue(ctx, runRetentionTickKey{}, &runRetentionTick{id: tick})
}

// RunRetentionTick is the tick WithRunRetentionTick named on ctx, uuid.Nil for none.
func RunRetentionTick(ctx context.Context) uuid.UUID {
	t, _ := ctx.Value(runRetentionTickKey{}).(*runRetentionTick)
	if t == nil {
		return uuid.Nil
	}
	return t.id
}

// runRetentionStatementTimeout bounds one batch statement, as the recording sweep bounds its delete: a batch
// that cannot finish in it is cancelled, and the next tick tries again.
var runRetentionStatementTimeout = "5min"

// runRetentionReceiptTimeout bounds the database transaction of one RecordRunRetentionReceipt: the pool acquire,
// the wait for the receipt row's lock, the append behind the audit chain's own lock bound, and the commit. The
// caller runs it on a context that outlives the leader term, so without this bound a held row lock or a starved
// pool would hold the worker, and a leader's resignation could not end it. On the bound the call returns an error
// and the count stays owed for the next try. It does not cover the sink delivery after the commit, which runs on a
// detached context, as the other rows this store writes itself do.
var runRetentionReceiptTimeout = 30 * time.Second

// afterRunRetentionLock, set only by a test, runs between DeleteExpiredRuns' two statements.
var afterRunRetentionLock func()

// DeleteExpiredRuns deletes up to limit ended runs whose end time is older than olderThan, with every row that
// cascades from them, and records a run_history_tombstones row for each in the same transaction. A run held by
// runRetentionHeldSQL is kept, and so is one whose sandbox was never confirmed gone (sandbox_ref set): the
// sandbox sweeps find it through its row. So is one whose teardown is still owed (teardown_owed_at set,
// TeardownOwed): a repeat of the service identity request that killed it finds it through its row. A run whose
// recordings an erasure has marked erased (MarkRunRecordingsErased) gets a tombstone with no creator, unless the
// erasure's deletion from the recording store is still owed (recording_erasure_pending): then the creator stays, so a
// retry of the erasure finds the run, and blanks it (BlankRunTombstoneCreators). One statement locks the batch's runs,
// and the next, whose snapshot follows those locks, reads the marks and writes the tombstones, so a mark committed
// before its run was locked is seen. The statements run under runRetentionStatementTimeout. It adds the count
// to run_retention_receipts in the same transaction, so the deletion and the count it owes an audit row commit
// together (RecordRunRetentionReceipt writes the row). A count already owed keeps the window and the tick it was owed under;
// a batch of another tick finds it and fails with ErrRunRetentionOwed, its delete rolled back. It returns how many runs it deleted.
func (s PG) DeleteExpiredRuns(ctx context.Context, olderThan time.Duration, limit int) (int, error) {
	lock := `SELECT r.id FROM agent_runs r
		WHERE r.state = ANY($1) AND r.sandbox_ref = '' AND r.teardown_owed_at IS NULL AND ` + runEndTimeR + ` < COALESCE($4::timestamptz, now()) - make_interval(secs => $2::bigint)
		  AND NOT ` + runRetentionHeldSQL + `
		ORDER BY r.id LIMIT $3
		FOR UPDATE OF r SKIP LOCKED`
	q := `WITH gone AS (
		DELETE FROM agent_runs r WHERE r.id = ANY($1)
		RETURNING r.id, r.unit_id, r.created_by, r.created_at, ` + runEndTimeR + ` AS ended_at
	)
	INSERT INTO run_history_tombstones (run_id, unit_id, created_by, created_at, ended_at)
	SELECT id, unit_id, CASE WHEN EXISTS (SELECT 1 FROM recording_erasures e WHERE e.run_id = gone.id::text)
		AND NOT EXISTS (SELECT 1 FROM recording_erasure_pending p WHERE p.run_id = gone.id) THEN ''
		ELSE created_by END, created_at, ended_at FROM gone`
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("store: delete expired runs: %w", err)
	}
	defer db.Rollback(ctx, tx) // no-op after commit
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, runRetentionStatementTimeout); err != nil {
		return 0, fmt.Errorf("store: delete expired runs: %w", err)
	}
	// A tick's batches share one cutoff, measured from the database time of its first batch (a transaction's now()).
	var cutoffFrom *time.Time
	var firstAt time.Time
	if t, _ := ctx.Value(runRetentionTickKey{}).(*runRetentionTick); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.at.IsZero() {
			if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&firstAt); err != nil {
				return 0, fmt.Errorf("store: delete expired runs: %w", err)
			}
			cutoffFrom = &firstAt
		} else {
			cutoffFrom = &t.at
		}
	}
	rows, err := tx.Query(ctx, lock, retentionTerminalStates, int64(olderThan.Seconds()), limit, cutoffFrom)
	if err != nil {
		return 0, fmt.Errorf("store: delete expired runs: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, fmt.Errorf("store: delete expired runs: %w", err)
	}
	n := 0
	if len(ids) > 0 {
		if afterRunRetentionLock != nil {
			afterRunRetentionLock()
		}
		tag, err := tx.Exec(ctx, q, ids)
		if err != nil {
			return 0, fmt.Errorf("store: delete expired runs: %w", err)
		}
		n = int(tag.RowsAffected())
	}
	if n > 0 {
		// The row is locked by the upsert, so this decision and a receipt's read of the row are serialised. The
		// update runs only on no count or the tick's own: another tick's count is never added to.
		up, err := tx.Exec(ctx, `INSERT INTO run_retention_receipts AS t (id, pending_deleted, retention_sec, tick_id) VALUES (1, $1, $2, $3)
			ON CONFLICT (id) DO UPDATE SET pending_deleted = t.pending_deleted + EXCLUDED.pending_deleted,
				retention_sec = CASE WHEN t.pending_deleted = 0 THEN EXCLUDED.retention_sec ELSE t.retention_sec END,
				tick_id = CASE WHEN t.pending_deleted = 0 THEN EXCLUDED.tick_id ELSE t.tick_id END
			WHERE t.pending_deleted = 0 OR t.tick_id = EXCLUDED.tick_id`,
			int64(n), int64(olderThan.Seconds()), RunRetentionTick(ctx))
		if err != nil {
			return 0, fmt.Errorf("store: count deleted runs for the audit receipt: %w", err)
		}
		if up.RowsAffected() == 0 {
			return 0, ErrRunRetentionOwed
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: delete expired runs: %w", err)
	}
	if t, _ := ctx.Value(runRetentionTickKey{}).(*runRetentionTick); t != nil && t.at.IsZero() {
		t.at = firstAt
	}
	return n, nil
}

// RecordRunRetentionReceipt appends the one run.retention.sweep audit row for the runs DeleteExpiredRuns has
// deleted since the last receipt, and clears that count, in ONE transaction: the row and the cursor
// (run_retention_receipts.receipts) move together, so a receipt is never written twice and never lost, whether
// the process died before the commit, or after it with the caller never seeing the answer (the next call finds
// nothing owed). It does not look for an earlier audit row by id. Nothing owed, or a count owed to another tick
// than the one ctx names (WithRunRetentionTick), writes no row and returns 0. The transaction is bounded by runRetentionReceiptTimeout. The row is written past every recorder chain, so the sinks get it here after the commit, best-effort like
// the other rows this store writes itself. It returns how many deleted runs the row counts.
func (s PG) RecordRunRetentionReceipt(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, runRetentionReceiptTimeout)
	defer cancel()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("store: record run retention receipt: %w", err)
	}
	defer db.Rollback(ctx, tx) // no-op after commit
	var owed, retentionSec, receipt int64
	var owedTick uuid.UUID
	err = tx.QueryRow(ctx, `SELECT pending_deleted, retention_sec, receipts + 1, tick_id FROM run_retention_receipts WHERE id = 1 FOR UPDATE`).
		Scan(&owed, &retentionSec, &receipt, &owedTick)
	// A receipt for a tick is for that tick's count alone, read under the lock: when the count is another tick's
	// (this one lost its term and a successor has begun), it is left for its owner.
	if want := RunRetentionTick(ctx); errors.Is(err, pgx.ErrNoRows) || (err == nil && (owed == 0 || (want != uuid.Nil && owedTick != want))) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: read run retention receipt: %w", err)
	}
	data, _ := json.Marshal(map[string]any{"deleted": owed, "retention_sec": retentionSec, "receipt": receipt})
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		ActorType: types.ActorSystem,
		Actor:     "wardyn/run-retention-sweeper",
		Action:    "run.retention.sweep",
		Target:    "runs",
		Outcome:   "success",
		Data:      json.RawMessage(data),
	}
	if err := InsertAuditEventTx(ctx, tx, &ev); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE run_retention_receipts SET pending_deleted = 0, receipts = $1 WHERE id = 1`, receipt); err != nil {
		return 0, fmt.Errorf("store: clear run retention receipt: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit run retention receipt: %w", err)
	}
	if s.SIEM != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), ev)
	}
	return int(owed), nil
}

// runEndTimeR is runEndTimeSQL over the alias r.
const runEndTimeR = `CASE WHEN r.lost_reason = 'ended' THEN r.lost_at ELSE r.ended_at END`
