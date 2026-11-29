// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errAuditCommitUnanswered marks a commit whose answer did not arrive: the transaction may or may not have committed.
var errAuditCommitUnanswered = errors.New("the commit's answer was lost")

// retentionReceiptReadBound bounds the re-read of a drop's anchor after its commit answer was lost.
const retentionReceiptReadBound = 5 * time.Second

// SystemAuditActor is the actor an unattended retention drop (WARDYN_AUDIT_RETENTION_AUTODROP) records:
// audit_retention_drop treats exactly this name as the system and marks the chained event unattested.
const SystemAuditActor = "wardynd"

// The refusal reasons audit_retention_drop (migration 0123) raises, one SQLSTATE each. They are also the
// wire reasons of POST /audit/retention/drop, registered in internal/authz.
const (
	RetentionNotOldest      = "audit_retention_not_oldest"
	RetentionNotClosed      = "audit_retention_not_closed"
	RetentionInsideWindow   = "audit_retention_inside_window"
	RetentionLiveRun        = "audit_retention_live_run"
	RetentionDigestMismatch = "audit_retention_digest_mismatch"
)

// retentionSQLState maps the SQLSTATEs of audit_retention_drop to reasons. WR006 (not a partition of the
// audit log) is ErrNotFound.
var retentionSQLState = map[string]string{
	"WR001": RetentionNotOldest,
	"WR002": RetentionNotClosed,
	"WR003": RetentionInsideWindow,
	"WR004": RetentionLiveRun,
	"WR005": RetentionDigestMismatch,
}

// AuditRetentionRefused is a drop the database refused. Reason is one of the Retention* constants.
type AuditRetentionRefused struct {
	Reason    string
	Partition string
}

func (e *AuditRetentionRefused) Error() string {
	return fmt.Sprintf("store: audit retention drop of %s refused: %s", e.Partition, e.Reason)
}

// The retention wire types live in internal/types, shared with pkg/client; these are their store-side names.
type (
	AuditRetentionPolicy       = types.AuditRetentionPolicy
	AuditRetentionPartition    = types.AuditRetentionPartition
	AuditRetentionStatus       = types.AuditRetentionStatus
	AuditRetentionDrop         = types.AuditRetentionDrop
	AuditRetentionPolicyChange = types.AuditRetentionPolicyChange
)

// AuditRetention is the OPTIONAL store capability behind the retention endpoints, the daily partition
// ensure and the leader sweeper's autodrop: a test fake or non-Postgres store has no partitions.
type AuditRetention interface {
	AuditRetentionStatus(ctx context.Context) (AuditRetentionStatus, error)
	// DropAuditPartition calls audit_retention_drop; actorType is the type the chained event is recorded
	// under (the sweeper's name is always the system actor). A refusal is *AuditRetentionRefused; a name that is
	// not a partition of the audit log is ErrNotFound.
	DropAuditPartition(ctx context.Context, partition, digest, actor string, actorType types.ActorType) (AuditRetentionDrop, error)
	// AutodropAuditPartition drops the oldest partition if it is eligible, computing its digest in the
	// database, as the system actor. ok is false (and nothing was dropped) when it is not.
	AutodropAuditPartition(ctx context.Context) (drop AuditRetentionDrop, ok bool, err error)
	// SetAuditRetentionPolicy calls audit_retention_set_policy.
	SetAuditRetentionPolicy(ctx context.Context, days int) (AuditRetentionPolicyChange, error)
	// EnsureAuditPartitions calls audit_ensure_partitions and returns how many months it created.
	EnsureAuditPartitions(ctx context.Context, months int) (int, error)
	// AuditPartitionsAhead is how many months past the current one have an attached partition, counted from the current month up to the first gap.
	AuditPartitionsAhead(ctx context.Context) (int, error)
}

var _ AuditRetention = PG{}

// AuditRetentionMarker is the OPTIONAL read behind the audit export's check that retention did not run under it.
// The mark changes whenever a partition is dropped and in no other case, so an export that reads it before its
// first page and after each one knows whether a drop committed between its reads. The export does not hold one
// snapshot instead: an open read of audit_events makes every drop wait for its detach lock and fail, and a slow
// client could hold it for as long as it likes.
type AuditRetentionMarker interface {
	AuditRetentionMark(ctx context.Context) (int64, error)
}

var _ AuditRetentionMarker = PG{}

// AuditRetentionMark is the id of the newest retention drop anchor, 0 with none (and always when audit_events was
// never partitioned, which has no anchors). Every drop writes its anchor in the transaction that removes the
// partition, so the mark moves exactly when rows can have disappeared.
func (s PG) AuditRetentionMark(ctx context.Context) (int64, error) {
	var partitioned bool
	if err := s.Pool.QueryRow(ctx, `SELECT relkind = 'p' FROM pg_class WHERE oid = 'audit_events'::regclass`).Scan(&partitioned); err != nil {
		return 0, fmt.Errorf("store: read audit_events kind: %w", err)
	}
	if !partitioned {
		return 0, nil
	}
	var mark int64
	if err := s.Pool.QueryRow(ctx, `SELECT COALESCE(max(id), 0) FROM audit_chain_anchors WHERE kind = 'drop'`).Scan(&mark); err != nil {
		return 0, fmt.Errorf("store: read audit retention mark: %w", err)
	}
	return mark, nil
}

// retentionAnnotate turns a database refusal into the typed error.
func retentionAnnotate(err error, partition string) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	if pgErr.Code == "WR006" {
		return ErrNotFound
	}
	if reason, ok := retentionSQLState[pgErr.Code]; ok {
		return &AuditRetentionRefused{Reason: reason, Partition: partition}
	}
	return err
}

func (s PG) DropAuditPartition(ctx context.Context, partition, digest, actor string, actorType types.ActorType) (AuditRetentionDrop, error) {
	var d AuditRetentionDrop
	// The drop holds the chain lock only for its last steps (the digest scan is outside it, by design), so
	// the row to send is the one it names, not whatever the mark reads afterwards.
	err := s.withDBAuditRow(ctx, func(tx pgx.Tx) (int64, error) {
		err := tx.QueryRow(ctx, `SELECT dropped_partition, dropped_rows, COALESCE(dropped_seq_lo, 0), COALESCE(dropped_seq_hi, 0), dropped_digest, dropped_event_seq
			FROM audit_retention_drop($1, $2, $3, $4)`, partition, digest, actor, string(actorType)).
			Scan(&d.Partition, &d.Rows, &d.SeqLo, &d.SeqHi, &d.Digest, &d.EventSeq)
		return d.EventSeq, err
	})
	if err != nil {
		if errors.Is(err, errAuditCommitUnanswered) {
			// The commit may have landed. Its anchor is written in the same transaction, so an anchor that names
			// this partition, digest and actor is the drop's receipt. Anything else stays unknown; the drop is never
			// sent again.
			if got, ok := s.dropReceipt(ctx, partition, digest, actor); ok {
				return got, nil
			}
		}
		return AuditRetentionDrop{}, retentionAnnotate(err, partition)
	}
	return d, nil
}

// dropReceipt re-reads a drop's anchor in its own read, bounded by retentionReceiptReadBound on a context the
// caller's cancellation does not end. ok is false when no anchor names the partition, digest and actor, or when the read
// fails: the drop's outcome is then unknown.
func (s PG) dropReceipt(ctx context.Context, partition, digest, actor string) (AuditRetentionDrop, bool) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), retentionReceiptReadBound)
	defer cancel()
	var d AuditRetentionDrop
	err := s.Pool.QueryRow(rctx, `SELECT partition_name, COALESCE(row_count, 0), COALESCE(seq_lo, 0), COALESCE(seq_hi, 0),
			COALESCE(digest, ''), COALESCE(event_seq, 0)
		FROM audit_chain_anchors WHERE kind = 'drop' AND partition_name = $1 AND digest = lower($2) AND actor = $3 ORDER BY id DESC LIMIT 1`,
		partition, digest, actor).Scan(&d.Partition, &d.Rows, &d.SeqLo, &d.SeqHi, &d.Digest, &d.EventSeq)
	if err != nil {
		return AuditRetentionDrop{}, false
	}
	return d, true
}

// auditCallCommit commits withDBAuditRow's transaction. A test replaces it to lose the commit's answer.
var auditCallCommit = func(ctx context.Context, tx pgx.Tx) error { return tx.Commit(ctx) }

// withDBAuditRow runs fn, a call to a database function that may write its own audit row through
// audit_append, in one transaction. fn returns the seq of the row it wrote, 0 for none; once the
// transaction commits that row (with its chain hashes) goes to s.SIEM. Delivery is best-effort, like every
// other sink emit: the committed row is the record.
func (s PG) withDBAuditRow(ctx context.Context, fn func(tx pgx.Tx) (seq int64, err error)) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin audit-writing call: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // best-effort on the failure path
	seq, err := fn(tx)
	if err != nil {
		return err
	}
	var ev types.AuditEvent
	if seq > 0 && s.SIEM != nil {
		if ev, err = readAuditRowWithHashes(ctx, tx, seq); err != nil {
			return err
		}
	}
	if err := auditCallCommit(ctx, tx); err != nil {
		return fmt.Errorf("store: commit audit-writing call: %w: %w", errAuditCommitUnanswered, err)
	}
	if seq > 0 && s.SIEM != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), ev)
	}
	return nil
}

// chainAdvancedBy runs call and returns the seq of the row it appended, 0 when the chain did not move.
// Nothing says up front whether the call writes a row, so it is read off the high-water mark; the chain
// lock is taken first (the function takes the same one, so this is no longer a hold) so no other writer
// can move the mark between the two reads and have this call send that writer's row.
func chainAdvancedBy(ctx context.Context, tx pgx.Tx, call func() error) (int64, error) {
	if _, err := tx.Exec(ctx, db.AuditChainLockTimeoutSQL()); err != nil {
		return 0, fmt.Errorf("store: bound audit chain lock wait: %w", err)
	}
	if _, err := tx.Exec(ctx, lockAuditChainSQL, db.AuditChainLockKey); err != nil {
		return 0, fmt.Errorf("store: lock audit chain (waited up to %s): %w", db.AuditChainLockTimeout, err)
	}
	before, err := highWaterSeq(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := call(); err != nil {
		return 0, err
	}
	after, err := highWaterSeq(ctx, tx)
	if err != nil || after <= before {
		return 0, err
	}
	return after, nil
}

func highWaterSeq(ctx context.Context, tx pgx.Tx) (int64, error) {
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(hw_seq, 0) FROM audit_partition_meta`).Scan(&seq); err != nil {
		return 0, fmt.Errorf("store: read the audit high-water mark: %w", err)
	}
	return seq, nil
}

// readAuditRowWithHashes reads the audit row at seq, chain hashes included.
func readAuditRowWithHashes(ctx context.Context, tx pgx.Tx, seq int64) (types.AuditEvent, error) {
	var ev types.AuditEvent
	var actorType string
	var data []byte
	err := tx.QueryRow(ctx, `SELECT `+auditCols+`, COALESCE(prev_hash,''), COALESCE(row_hash,'')
		FROM audit_events WHERE seq = $1`, seq).
		Scan(&ev.ID, &ev.Time, &ev.RunID, &actorType, &ev.Actor, &ev.Action, &ev.Target, &ev.Outcome, &ev.SourceIP, &data, &ev.PrevHash, &ev.RowHash)
	if err != nil {
		return types.AuditEvent{}, fmt.Errorf("store: read the audit row this call wrote: %w", err)
	}
	ev.ActorType = types.ActorType(actorType)
	if len(data) > 0 {
		ev.Data = data
	}
	return ev, nil
}

func (s PG) AutodropAuditPartition(ctx context.Context) (AuditRetentionDrop, bool, error) {
	var name string
	var eligible bool
	err := s.Pool.QueryRow(ctx, `SELECT part_name, part_eligible FROM audit_retention_partitions(NULL, false) LIMIT 1`).Scan(&name, &eligible)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !eligible) {
		return AuditRetentionDrop{}, false, nil
	}
	if err != nil {
		return AuditRetentionDrop{}, false, fmt.Errorf("store: read the oldest audit partition: %w", err)
	}
	var digest string
	if err := s.Pool.QueryRow(ctx, `SELECT audit_partition_digest($1)`, name).Scan(&digest); err != nil {
		return AuditRetentionDrop{}, false, fmt.Errorf("store: digest of audit partition %s: %w", name, err)
	}
	d, err := s.DropAuditPartition(ctx, name, digest, SystemAuditActor, types.ActorSystem)
	var refused *AuditRetentionRefused
	if errors.As(err, &refused) || errors.Is(err, ErrNotFound) {
		// Eligible a moment ago, not now (a run started, another replica dropped it): nothing to do.
		return AuditRetentionDrop{}, false, nil
	}
	if err != nil {
		return AuditRetentionDrop{}, false, fmt.Errorf("store: drop audit partition %s: %w", name, err)
	}
	return d, true, nil
}

func (s PG) SetAuditRetentionPolicy(ctx context.Context, days int) (AuditRetentionPolicyChange, error) {
	var c AuditRetentionPolicyChange
	err := s.withDBAuditRow(ctx, func(tx pgx.Tx) (int64, error) {
		call := func() error {
			return tx.QueryRow(ctx, `SELECT outcome, effective_days, pending_days, pending_effective_at
				FROM audit_retention_set_policy($1)`, days).
				Scan(&c.Outcome, &c.EffectiveDays, &c.PendingDays, &c.PendingEffectiveAt)
		}
		if s.SIEM == nil {
			return 0, call()
		}
		return chainAdvancedBy(ctx, tx, call)
	})
	if err != nil {
		return AuditRetentionPolicyChange{}, fmt.Errorf("store: set audit retention policy: %w", err)
	}
	c.Days = c.EffectiveDays
	return c, nil
}

func (s PG) EnsureAuditPartitions(ctx context.Context, months int) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT audit_ensure_partitions($1)`, months).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: ensure audit partitions: %w", err)
	}
	return n, nil
}

// partitionsAheadSQL is the month distance, in UTC, from the current month to the upper bound of the last
// attached partition reached from the one holding now() with no gap, less the one month that upper bound
// sits past. A manifest entry whose table is not attached (an incomplete restore) ends the run, and so does a
// missing month, so a partition far ahead never hides a hole the audit writes would fall into.
const partitionsAheadSQL = `
	WITH RECURSIVE present AS (
	    SELECT (e->>'lo')::timestamptz AS lo, (e->>'hi')::timestamptz AS hi
	      FROM audit_partition_meta m, jsonb_array_elements(m.manifest) e
	     WHERE e->>'name' IN (SELECT c.relname::text FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
	                           WHERE i.inhparent = 'audit_events'::regclass)),
	run(hi) AS (
	    SELECT p.hi FROM present p WHERE p.lo <= now() AND p.hi > now()
	    UNION
	    SELECT p.hi FROM present p JOIN run r ON p.lo = r.hi)
	SELECT COALESCE((
	    SELECT ((extract(year FROM hi AT TIME ZONE 'UTC') * 12 + extract(month FROM hi AT TIME ZONE 'UTC'))
	          - (extract(year FROM now() AT TIME ZONE 'UTC') * 12 + extract(month FROM now() AT TIME ZONE 'UTC')) - 1)::int
	      FROM (SELECT max(hi) AS hi FROM run) x
	     WHERE hi IS NOT NULL), 0)`

func (s PG) AuditPartitionsAhead(ctx context.Context) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, partitionsAheadSQL).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: read audit partitions ahead: %w", err)
	}
	return n, nil
}

func (s PG) AuditRetentionStatus(ctx context.Context) (AuditRetentionStatus, error) {
	// One snapshot, so the policy, the partitions and their eligibility describe the same instant.
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AuditRetentionStatus{}, fmt.Errorf("store: begin audit retention status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only: nothing to undo

	var st AuditRetentionStatus
	// The effective window and the pending pair come from one database time, the same rule audit_retention_window()
	// applies: a decrease whose date has passed is the window now and no longer pending, though the sweeper has not
	// rewritten the stored row.
	if err := tx.QueryRow(ctx, `SELECT m.retention_days,
			CASE WHEN m.pending_days IS NOT NULL AND m.pending_effective_at <= c.t THEN m.pending_days ELSE m.retention_days END,
			CASE WHEN m.pending_days IS NOT NULL AND m.pending_effective_at > c.t THEN m.pending_days END,
			CASE WHEN m.pending_days IS NOT NULL AND m.pending_effective_at > c.t THEN m.pending_effective_at END,
			m.cutover
		FROM audit_partition_meta m, (SELECT clock_timestamp() AS t) c`).
		Scan(&st.Policy.Days, &st.Policy.EffectiveDays, &st.Policy.PendingDays, &st.Policy.PendingEffectiveAt, &st.Cutover); err != nil {
		return AuditRetentionStatus{}, fmt.Errorf("store: read audit retention policy: %w", err)
	}
	if err := tx.QueryRow(ctx, partitionsAheadSQL).Scan(&st.MonthsAhead); err != nil {
		return AuditRetentionStatus{}, fmt.Errorf("store: read audit partitions ahead: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT part_name, part_lo, part_hi, part_rows, part_state, part_eligible, COALESCE(part_refusal, '')
		FROM audit_retention_partitions(NULL, true)`)
	if err != nil {
		return AuditRetentionStatus{}, fmt.Errorf("store: read audit partitions: %w", err)
	}
	defer rows.Close()
	st.Partitions = []AuditRetentionPartition{}
	for rows.Next() {
		var p AuditRetentionPartition
		if err := rows.Scan(&p.Name, &p.Lo, &p.Hi, &p.Rows, &p.State, &p.Eligible, &p.Refusal); err != nil {
			return AuditRetentionStatus{}, fmt.Errorf("store: scan audit partition: %w", err)
		}
		st.Partitions = append(st.Partitions, p)
	}
	if err := rows.Err(); err != nil {
		return AuditRetentionStatus{}, fmt.Errorf("store: iterate audit partitions: %w", err)
	}
	return st, nil
}
