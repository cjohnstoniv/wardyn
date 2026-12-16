// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The persisted run output (migration 0119): one masked final row per run, the
// pending row that records a capture is owed, and the erasure tombstones that
// keep an erased run's output erased. Kept out of store.go for the same size
// reason as store_watcher.go.
package store

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrRunOutputErased is every writer's and reader's answer for a run whose
// output was erased: the tombstone is checked in the same transaction as the
// write or read, under the run's lock, so no replica can recreate or serve it.
var ErrRunOutputErased = errors.New("store: the run's output was erased")

// RunOutput is one row of run_outputs. CapturedAt is nil while the row is
// pending (a capture is owed); MaskScope is "" when the row carries none.
type RunOutput struct {
	RunID  uuid.UUID
	Output []byte
	// OutputLen is the stored output's length in bytes, set by every read; GetRunOutputMeta leaves Output nil.
	OutputLen  int
	Truncated  bool
	Incomplete bool
	CaptureGap bool
	// CaptureGen and TotalBytes name the capture a stdout row came from and the masked bytes it held in all, so
	// Output is that capture's [TotalBytes-len(Output), TotalBytes). Both nil when no offsets are known: a
	// SaveFinalRunOutput caller proposes them and the store keeps them only for the run's current generation.
	CaptureGen *int64
	TotalBytes *int64
	Source     string // "stdout", "pane_snapshot" or "recording"
	MaskScope  string // "run", "globals_only" or ""
	CapturedAt *time.Time
	ClaimedAt  time.Time
	// RecordingErased is independent of found: its durable source fence remains
	// after the derived row is deleted, without hiding unrelated stdout/panes.
	RecordingErased bool
	// Continues, on a recording row, is the sha256 of the incomplete direct stdout the recording's output was read to
	// begin with, byte for byte: SaveRecordingRunOutput replaces only that stdout. Never stored.
	Continues []byte
	// RecordingPartsRead, on a recording row, is how many parts of the run's recording its output was read from
	// (SaveRecordingRunOutput stores it); nil on any other row, and on a row written before it was kept.
	RecordingPartsRead *int
	// SealedPart is the part the run's recorder marked as the last of its cast (RecordingSealer), set by every read;
	// nil when the recording has no seal. Never stored with the row.
	SealedPart *int
	// FillsStdout, set by every read, is the row's fills_stdout (0468): a recording row that filled incomplete direct
	// stdout, which a later complete stdout capture may still replace (SaveFinalRunOutput). Never written from here.
	FillsStdout bool
}

// RunOutputStore is the run-output record. Optional like RunWatcherLeaser: the
// ~30 test doubles that embed Store would route these to a nil interface, so
// the api layer type-asserts and keeps output in memory only when a store lacks
// it. Production is always PG. Capture and read transactions check the general
// erasure tombstone; erasure and housekeeping remain permitted afterwards.
type RunOutputStore interface {
	// InsertPendingRunOutput records that a capture is owed for runID. A row
	// that already exists is left as it is.
	InsertPendingRunOutput(ctx context.Context, runID uuid.UUID) error
	// RefreshRunOutputClaim stamps a pending row's claimed_at: the final write
	// is being retried, so the sweeper must not resolve it yet.
	RefreshRunOutputClaim(ctx context.Context, runID uuid.UUID) error
	// SaveFinalRunOutput writes the run's final row (output, flags and
	// mask_scope as given), replacing a pending or stdout capture-gap row, or an
	// incomplete stdout row, or a recording row that stands in for one (it filled
	// that incomplete stdout, or replaced a row that did: fills_stdout, 0468),
	// when this one is a complete stdout capture of the same mask scope; that
	// replacement owes the repair audit. A recording row that filled nothing
	// stays. The database stamps captured_at, later than the replaced row's, so
	// each write's stamp names it. It reports whether it stored the row: false,
	// with a nil error, when the run's row is already final and this write may
	// not replace it, so nothing changed.
	SaveFinalRunOutput(ctx context.Context, o RunOutput) (bool, error)
	// SaveGapRunOutput writes runID's row as a capture gap, only over a pending
	// row or none (a final row already committed is never overwritten), and
	// deletes the run's chunks, in one transaction under the run's lock. When the
	// run holds chunks that mine covers, the row holds their last limit bytes:
	// stdout whatever source is, incomplete, with maskScope (GapRowFromChunks).
	// mine is the replica whose chunks the caller vouches for: "" for the ordinary
	// chunks a gone replica left, or a replica name for that replica's own
	// recovery's chunks (RunOutputChunkReplacer). With no chunks, or one mine does
	// not cover (with "" a recovery's, with a name any other), the row has no
	// bytes (GapRowEmpty), and source is the capture that left the gap ("stdout",
	// or "recording" for a recovery from the run's recording, whose row is also
	// incomplete). The read shares the write's lock, so a chunk appended first is
	// in the row, and an adoption's unsealed bytes never are.
	SaveGapRunOutput(ctx context.Context, runID uuid.UUID, source, mine, maskScope string, limit int) (GapRow, error)
	// MarkRunOutputIncomplete sets incomplete on runID's final row if it is still
	// the one written with captured_at (the capture's revision, which
	// SaveFinalRunOutput reports), reporting whether it marked. A row a later
	// write replaced is left as it is.
	MarkRunOutputIncomplete(ctx context.Context, runID uuid.UUID, capturedAt time.Time) (bool, error)
	// GetRunOutput returns runID's row, pending or final. found is false when
	// there is none. An empty stdout gap on a run whose output was ever queued
	// for recovery from its recording reads as a recording gap.
	GetRunOutput(ctx context.Context, runID uuid.UUID) (o RunOutput, found bool, err error)
	// EraseRunOutputs writes a tombstone for each run and deletes its rows, in
	// one transaction: all of it or none of it.
	EraseRunOutputs(ctx context.Context, runIDs []uuid.UUID) error
	// DeleteRunOutputsOlderThan deletes final rows captured longer ago than age
	// (the database's clock), returning how many went.
	DeleteRunOutputsOlderThan(ctx context.Context, age time.Duration) (int, error)
	// ListStalePendingRunOutputs returns up to limit runs whose pending row was claimed longer ago than age
	// and which are terminal, oldest claim first (the run id breaks a tie), after the cursor when one is
	// given. The returned cursor is the last row's, and nil when the page was short: the caller then starts
	// again from the oldest.
	ListStalePendingRunOutputs(ctx context.Context, age time.Duration, after *SweepCursor, limit int) ([]uuid.UUID, *SweepCursor, error)
	// QueueRecordingRunOutput records recovery work after a committed upload.
	// newRecording also invalidates a running claim; false is bounded read repair.
	QueueRecordingRunOutput(ctx context.Context, runID uuid.UUID, retention, retryAfter time.Duration, newRecording bool) error
	// ClaimRecordingRunOutput reserves one eligible terminal run; source reads
	// happen after this transaction releases its connection.
	ClaimRecordingRunOutput(ctx context.Context, runID uuid.UUID, retention, staleAfter time.Duration) (RecordingOutputClaim, bool, error)
	// SaveRecordingRunOutput accepts only the current claim/generation and never
	// replaces complete direct stdout or a pane snapshot; direct stdout that came
	// out incomplete, not truncated, gives way only to a recording row of the same
	// mask scope that continues it (o.Continues) and holds more (truncated itself,
	// or longer). It consumes the claim.
	// When o has no bytes (a capture gap, or a recording that held none), the
	// run's ordinary chunks are stored in its place, in the same transaction, as
	// an incomplete stdout capture gap with chunkScope and their last limit bytes
	// (RecordingSavedChunks); and a row without bytes never replaces a stdout
	// capture gap that holds some. It reports what it stored.
	SaveRecordingRunOutput(ctx context.Context, claim RecordingOutputClaim, o RunOutput, retention time.Duration, chunkScope string, limit int) (RecordingSaved, error)
	// ListPendingRecordingRunOutputs bounds one elected recovery pass.
	ListPendingRecordingRunOutputs(ctx context.Context, staleAfter time.Duration, limit int) ([]uuid.UUID, error)
	// EraseRecordingRunOutputs fences future recording-derived rows and deletes
	// only that source, independently of the currently configured recording store.
	EraseRecordingRunOutputs(ctx context.Context, runIDs []uuid.UUID) (int, error)
}

var _ RunOutputStore = PG{}

// runOutputTx runs fn in a transaction that holds runID's lock (shared for a
// read, exclusive for a write) and has found no tombstone for it, so a write
// can never commit after an erasure and a read can never serve what one removed.
func (s PG) runOutputTx(ctx context.Context, runID uuid.UUID, shared bool, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: run output: %w", err)
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	lock := `SELECT pg_advisory_xact_lock($1, $2)`
	if shared {
		lock = `SELECT pg_advisory_xact_lock_shared($1, $2)`
	}
	if _, err := tx.Exec(ctx, lock, db.RunOutputLockClass, runOutputLockKey(runID)); err != nil {
		return fmt.Errorf("store: run output lock: %w", err)
	}
	var erased bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_output_erasures WHERE run_id = $1)`, runID).Scan(&erased); err != nil {
		return fmt.Errorf("store: run output tombstone: %w", err)
	}
	if erased {
		return ErrRunOutputErased
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// runOutputLockKey is the objid half of runID's lock. A crc32 collision only
// serializes two runs.
func runOutputLockKey(runID uuid.UUID) int32 { return int32(crc32.ChecksumIEEE(runID[:])) }

// InsertPendingRunOutput — see RunOutputStore.
func (s PG) InsertPendingRunOutput(ctx context.Context, runID uuid.UUID) error {
	return s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO run_outputs (run_id, source) VALUES ($1, 'stdout') ON CONFLICT (run_id) DO NOTHING`, runID)
		return err
	})
}

// RefreshRunOutputClaim — see RunOutputStore.
func (s PG) RefreshRunOutputClaim(ctx context.Context, runID uuid.UUID) error {
	return s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE run_outputs SET claimed_at = now() WHERE run_id = $1 AND captured_at IS NULL`, runID)
		return err
	})
}

// SaveFinalRunOutput — see RunOutputStore.
func (s PG) SaveFinalRunOutput(ctx context.Context, o RunOutput) (bool, error) {
	if o.Source == "recording" {
		return false, errors.New("store: recording output requires a recovery claim")
	}
	stored := false
	err := s.runOutputTx(ctx, o.RunID, false, func(tx pgx.Tx) error {
		body := o.Output
		if body == nil {
			body = []byte{}
		}
		// The run's lock keeps every writer out, and FOR UPDATE the retention delete, so the row this reads is the
		// one the upsert meets.
		var partial bool
		switch err := tx.QueryRow(ctx, `SELECT captured_at IS NOT NULL AND incomplete AND NOT capture_gap FROM run_outputs WHERE run_id = $1 FOR UPDATE`, o.RunID).Scan(&partial); {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO run_outputs (run_id, output, truncated, incomplete, capture_gap, source, mask_scope, captured_at, claimed_at,
				capture_gen, total_bytes)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), now(), now(),
				CASE WHEN $8::bigint > 0 AND $8::bigint = (SELECT gen FROM run_output_captures WHERE run_id = $1) THEN $8::bigint END,
				CASE WHEN $8::bigint > 0 AND $8::bigint = (SELECT gen FROM run_output_captures WHERE run_id = $1) THEN $9::bigint END)
			ON CONFLICT (run_id) DO UPDATE SET
				output = EXCLUDED.output, truncated = EXCLUDED.truncated, incomplete = EXCLUDED.incomplete,
				capture_gap = EXCLUDED.capture_gap, source = EXCLUDED.source, mask_scope = EXCLUDED.mask_scope,
				capture_gen = EXCLUDED.capture_gen, total_bytes = EXCLUDED.total_bytes, fills_stdout = false, recording_parts_read = NULL,
				captured_at = GREATEST(EXCLUDED.captured_at, run_outputs.captured_at + interval '1 microsecond'), claimed_at = EXCLUDED.claimed_at
			WHERE run_outputs.captured_at IS NULL
			   OR (run_outputs.capture_gap AND run_outputs.source = 'stdout')
			   OR (run_outputs.source='stdout' AND run_outputs.incomplete AND NOT run_outputs.capture_gap AND EXCLUDED.source='stdout' AND NOT EXCLUDED.incomplete AND NOT EXCLUDED.capture_gap AND EXCLUDED.mask_scope IS NOT DISTINCT FROM run_outputs.mask_scope)
			   OR (run_outputs.source='recording' AND run_outputs.fills_stdout AND NOT run_outputs.capture_gap AND EXCLUDED.source='stdout' AND NOT EXCLUDED.incomplete AND NOT EXCLUDED.capture_gap AND EXCLUDED.mask_scope IS NOT DISTINCT FROM run_outputs.mask_scope)
			RETURNING captured_at`,
			o.RunID, body, o.Truncated, o.Incomplete, o.CaptureGap, o.Source, o.MaskScope, deref(o.CaptureGen), deref(o.TotalBytes))
		var capturedAt time.Time
		switch err := row.Scan(&capturedAt); {
		case errors.Is(err, pgx.ErrNoRows):
			return nil // the final row stands as it is
		case err != nil:
			return err
		}
		stored = true
		if rep, ok := ctx.Value(replacedIncompleteKey{}).(*ReplacedIncomplete); ok {
			rep.CapturedAt = capturedAt
		}
		// The live chunks (0129) were the tail's stand-in until this row: they go in the transaction that writes it.
		if _, err := tx.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id = $1`, o.RunID); err != nil {
			return err
		}
		if !partial {
			return nil
		}
		// Only the complete-over-incomplete arm matches a final row that was incomplete. Its audit event is owed in
		// the same transaction, under a fixed id and time, so a stop after the commit cannot lose it.
		owed := RunOutputRepairAudit{EventID: uuid.New(), RunID: o.RunID}
		if err := tx.QueryRow(ctx, `INSERT INTO run_output_repair_audits (event_id, run_id, event_at) VALUES ($1, $2, now()) RETURNING event_at`,
			owed.EventID, owed.RunID).Scan(&owed.EventAt); err != nil {
			return err
		}
		if rep, ok := ctx.Value(replacedIncompleteKey{}).(*ReplacedIncomplete); ok {
			rep.Replaced, rep.Owed = true, owed
		}
		return nil
	})
	return stored && err == nil, err
}

// RunOutputRepairAudit is the run.output.finalize event a replacement of an incomplete row owes: its id and time
// are fixed when the replacement commits, so every delivery of it is the same event.
type RunOutputRepairAudit struct {
	EventID uuid.UUID
	RunID   uuid.UUID
	EventAt time.Time
}

// OwedRunOutputRepairAudits returns up to limit owed repair events, oldest first.
func (s PG) OwedRunOutputRepairAudits(ctx context.Context, limit int) ([]RunOutputRepairAudit, error) {
	rows, err := s.Pool.Query(ctx, `SELECT event_id, run_id, event_at FROM run_output_repair_audits ORDER BY event_at, event_id LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (RunOutputRepairAudit, error) {
		var a RunOutputRepairAudit
		err := r.Scan(&a.EventID, &a.RunID, &a.EventAt)
		return a, err
	})
}

// SettleRunOutputRepairAudit removes an owed repair event once its audit row is durably accepted.
func (s PG) SettleRunOutputRepairAudit(ctx context.Context, eventID uuid.UUID) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM run_output_repair_audits WHERE event_id = $1`, eventID)
	return err
}

// ReplacedIncomplete is set by SaveFinalRunOutput when its write replaced an incomplete stdout row an earlier
// finaliser of the run wrote; Owed is the audit event that replacement owes. CapturedAt is the stamp of the row it
// wrote (zero when it wrote none): the revision a later MarkRunOutputIncomplete for this capture names.
type ReplacedIncomplete struct {
	Replaced   bool
	Owed       RunOutputRepairAudit
	CapturedAt time.Time
}

type replacedIncompleteKey struct{}

// WithReplacedIncomplete returns a context whose SaveFinalRunOutput reports a replaced incomplete row in the
// returned value. A transaction that does not commit leaves it set, so read it only after a nil error.
func WithReplacedIncomplete(ctx context.Context) (context.Context, *ReplacedIncomplete) {
	rep := &ReplacedIncomplete{}
	return context.WithValue(ctx, replacedIncompleteKey{}, rep), rep
}

// deref is *p, or 0 for nil: the SQL treats a generation of 0 as none.
func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// alignGen and alignTotal are a gap row's capture_gen and total_bytes: NULL unless its chunks were aligned.
func alignGen(a *gapAlign) *int64 {
	if a == nil {
		return nil
	}
	return &a.Gen
}

func alignTotal(a *gapAlign) *int64 {
	if a == nil {
		return nil
	}
	return &a.Total
}

// GapRow is how SaveGapRunOutput ended.
type GapRow int

const (
	// GapRowNone: the run's row was already final, so nothing was written or deleted.
	GapRowNone GapRow = iota
	// GapRowFromChunks: the row holds the run's chunks, as stdout, incomplete and a capture gap.
	GapRowFromChunks
	// GapRowEmpty: the row is a capture gap of the caller's source, with no bytes.
	GapRowEmpty
)

// RecordingSaved is what SaveRecordingRunOutput stored.
type RecordingSaved int

const (
	// RecordingSavedNone: nothing, for a stale claim, an ineligible run, or a row it may not replace.
	RecordingSavedNone RecordingSaved = iota
	// RecordingSavedRow: the row it was given.
	RecordingSavedRow
	// RecordingSavedChunks: the row had no bytes, and the run's chunks were stored instead, as stdout.
	RecordingSavedChunks
)

// SaveGapRunOutput — see RunOutputStore.
func (s PG) SaveGapRunOutput(ctx context.Context, runID uuid.UUID, source, mine, maskScope string, limit int) (GapRow, error) {
	res := GapRowNone
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		body, truncated, found, align, err := readGapChunks(ctx, tx, runID, mine, limit)
		if err != nil {
			return err
		}
		stmt, args, outcome := `
			INSERT INTO run_outputs (run_id, source, incomplete, capture_gap, captured_at)
			VALUES ($1, $2::text, $2::text = 'recording', true, now())
			ON CONFLICT (run_id) DO UPDATE SET source = EXCLUDED.source,
				incomplete = run_outputs.incomplete OR EXCLUDED.incomplete,
				capture_gap = true, captured_at = now(), claimed_at = now()
			WHERE run_outputs.captured_at IS NULL`, []any{runID, source}, GapRowEmpty
		if found {
			stmt, args, outcome = `
			INSERT INTO run_outputs (run_id, output, truncated, incomplete, capture_gap, source, mask_scope, captured_at, claimed_at,
				capture_gen, total_bytes)
			VALUES ($1, $2, $3, true, true, 'stdout', NULLIF($4, ''), now(), now(), $5, $6)
			ON CONFLICT (run_id) DO UPDATE SET output = EXCLUDED.output, truncated = EXCLUDED.truncated,
				incomplete = true, capture_gap = true, source = 'stdout', mask_scope = EXCLUDED.mask_scope,
				capture_gen = EXCLUDED.capture_gen, total_bytes = EXCLUDED.total_bytes,
				captured_at = now(), claimed_at = now()
			WHERE run_outputs.captured_at IS NULL`, []any{runID, body, truncated, maskScope, alignGen(align), alignTotal(align)}, GapRowFromChunks
		}
		tag, err := tx.Exec(ctx, stmt, args...)
		if err != nil || tag.RowsAffected() != 1 {
			return err // a final row: nothing written, so nothing deleted
		}
		if _, err := tx.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id = $1`, runID); err != nil {
			return err
		}
		res = outcome
		return nil
	})
	if err != nil {
		res = GapRowNone
		if !errors.Is(err, ErrRunOutputErased) {
			err = fmt.Errorf("store: save a run's gap row: %w", err)
		}
	}
	return res, err
}

// MarkRunOutputIncomplete — see RunOutputStore.
func (s PG) MarkRunOutputIncomplete(ctx context.Context, runID uuid.UUID, capturedAt time.Time) (bool, error) {
	marked := false
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE run_outputs SET incomplete = true WHERE run_id = $1 AND captured_at = $2`, runID, capturedAt)
		marked = err == nil && tag.RowsAffected() == 1
		return err
	})
	return marked, err
}

// RunOutputRowReader reads a final row without fetching all of its bytes. Optional like RunOutputStore: the api
// layer type-asserts and falls back to GetRunOutput.
type RunOutputRowReader interface {
	// GetRunOutputMeta is GetRunOutput with Output left nil and OutputLen set: the row's metadata and nothing more.
	GetRunOutputMeta(ctx context.Context, runID uuid.UUID) (o RunOutput, found bool, err error)
	// ReadRunOutputSlice returns up to limit bytes of the row's Output from byte offset from, taken in the database,
	// of the row captured at capturedAt. found is false when the row is gone or a later write replaced it.
	ReadRunOutputSlice(ctx context.Context, runID uuid.UUID, capturedAt time.Time, from, limit int) (b []byte, found bool, err error)
}

var _ RunOutputRowReader = PG{}

// GetRunOutput — see RunOutputStore.
func (s PG) GetRunOutput(ctx context.Context, runID uuid.UUID) (RunOutput, bool, error) {
	return s.getRunOutput(ctx, runID, true)
}

// GetRunOutputMeta — see RunOutputRowReader.
func (s PG) GetRunOutputMeta(ctx context.Context, runID uuid.UUID) (RunOutput, bool, error) {
	return s.getRunOutput(ctx, runID, false)
}

// ReadRunOutputSlice — see RunOutputRowReader.
func (s PG) ReadRunOutputSlice(ctx context.Context, runID uuid.UUID, capturedAt time.Time, from, limit int) ([]byte, bool, error) {
	var b []byte
	found := false
	err := s.runOutputTx(ctx, runID, true, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT COALESCE(substring(output FROM $3::int + 1 FOR $4::int), ''::bytea) FROM run_outputs
			WHERE run_id = $1 AND captured_at = $2`, runID, capturedAt, from, limit).Scan(&b)
		found = err == nil
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return b, found, err
}

// getRunOutput reads runID's row, with its bytes or without them.
func (s PG) getRunOutput(ctx context.Context, runID uuid.UUID, withOutput bool) (RunOutput, bool, error) {
	var o RunOutput
	found := false
	err := s.runOutputTx(ctx, runID, true, func(tx pgx.Tx) error {
		// owed is the durable record that the run's output was ever queued for recovery from its recording, which
		// only a run whose runner keeps no stdout of its own is.
		var owed bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(erased_at IS NOT NULL), false), COALESCE(bool_or(requested_generation > 0), false)
			FROM run_output_recording_recovery WHERE run_id=$1`, runID).Scan(&o.RecordingErased, &owed); err != nil {
			return err
		}
		var scope *string
		err := tx.QueryRow(ctx, `
			SELECT run_id, CASE WHEN $2::bool THEN output END, octet_length(output), truncated, incomplete, capture_gap, source, mask_scope, captured_at, claimed_at,
				capture_gen, total_bytes, recording_parts_read, (SELECT final_part FROM run_recording_seals WHERE run_id = $1), fills_stdout
			FROM run_outputs WHERE run_id = $1`, runID, withOutput).
			Scan(&o.RunID, &o.Output, &o.OutputLen, &o.Truncated, &o.Incomplete, &o.CaptureGap, &o.Source, &scope, &o.CapturedAt, &o.ClaimedAt,
				&o.CaptureGen, &o.TotalBytes, &o.RecordingPartsRead, &o.SealedPart, &o.FillsStdout)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if scope != nil {
			o.MaskScope = *scope
		}
		// An empty stdout gap on such a run is what a recovery that gave up wrote before it kept the recording as
		// the gap's source: it reads as the recording gap it stands for.
		if owed && o.Source == "stdout" && o.CaptureGap && o.CapturedAt != nil && o.OutputLen == 0 {
			o.Source, o.Incomplete = "recording", true
		}
		if o.RecordingErased && o.Source == "recording" {
			o = RunOutput{RunID: runID, RecordingErased: true}
			return nil
		}
		found = true
		return nil
	})
	return o, found, err
}

// EraseRunOutputs — see RunOutputStore. The locks are taken in key order, so
// two overlapping erasures cannot each hold what the other waits for.
func (s PG) EraseRunOutputs(ctx context.Context, runIDs []uuid.UUID) error {
	if len(runIDs) == 0 {
		return nil
	}
	ids := slices.Clone(runIDs)
	slices.SortFunc(ids, func(a, b uuid.UUID) int {
		ka, kb := runOutputLockKey(a), runOutputLockKey(b)
		switch {
		case ka < kb:
			return -1
		case ka > kb:
			return 1
		}
		return 0
	})
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: erase run outputs: %w", err)
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, db.RunOutputLockClass, runOutputLockKey(id)); err != nil {
			return fmt.Errorf("store: erase run outputs: lock: %w", err)
		}
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `INSERT INTO run_output_erasures (run_id) VALUES ($1) ON CONFLICT (run_id) DO NOTHING`, id); err != nil {
			return fmt.Errorf("store: erase run outputs: tombstone: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM run_outputs WHERE run_id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("store: erase run outputs: delete: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("store: erase run outputs: delete chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE run_output_recording_recovery
		SET completed_generation=requested_generation, claim_token=NULL WHERE run_id=ANY($1)`, ids); err != nil {
		return fmt.Errorf("store: erase run outputs: finish recording work: %w", err)
	}
	return tx.Commit(ctx)
}

// DeleteRunOutputsOlderThan — see RunOutputStore.
func (s PG) DeleteRunOutputsOlderThan(ctx context.Context, age time.Duration) (int, error) {
	// Seconds, not age.String(): Go prints sub-millisecond ages in units Postgres intervals do not parse.
	tag, err := s.Pool.Exec(ctx,
		`DELETE FROM run_outputs WHERE captured_at IS NOT NULL AND captured_at < now() - make_interval(secs => $1)`, age.Seconds())
	if err != nil {
		return 0, fmt.Errorf("store: delete old run outputs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ListStalePendingRunOutputs — see RunOutputStore.
func (s PG) ListStalePendingRunOutputs(ctx context.Context, age time.Duration, after *SweepCursor, limit int) ([]uuid.UUID, *SweepCursor, error) {
	nonTerminal := make([]string, len(types.NonTerminalRunStates))
	for i, st := range types.NonTerminalRunStates {
		nonTerminal[i] = string(st)
	}
	const head = `SELECT o.run_id, o.claimed_at FROM run_outputs o JOIN agent_runs r ON r.id = o.run_id
		WHERE o.captured_at IS NULL AND o.claimed_at < now() - make_interval(secs => $1) AND r.state <> ALL($2)`
	const tail = ` ORDER BY o.claimed_at, o.run_id LIMIT `
	var rows pgx.Rows
	var err error
	if after != nil {
		rows, err = s.Pool.Query(ctx, head+` AND (o.claimed_at, o.run_id) > ($3, $4)`+tail+`$5`,
			age.Seconds(), nonTerminal, after.At, after.ID, limit)
	} else {
		rows, err = s.Pool.Query(ctx, head+tail+`$3`, age.Seconds(), nonTerminal, limit)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("store: list stale pending run outputs: %w", err)
	}
	return scanSweepPage(rows, limit, "stale pending run outputs")
}
