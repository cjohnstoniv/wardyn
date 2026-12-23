// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
)

// ErrRecordingOutputErased refuses a new copy of an erased recording while
// leaving independently captured stdout and pane snapshots alone.
var ErrRecordingOutputErased = errors.New("store: recording-derived output was erased")

// ErrRecordingOutputUncovered refuses a historical read whose masking manifest
// was fenced or removed before the recovered row could commit.
var ErrRecordingOutputUncovered = errors.New("store: recording output lost masking coverage")

// RecordingOutputClaim identifies one read of a committed recording. Generation
// invalidates reads predating a new upload; Token also fences stale-lease owners.
type RecordingOutputClaim struct {
	RunID      uuid.UUID
	Generation int64
	Token      uuid.UUID
}

func recordingOutputErased(ctx context.Context, tx pgx.Tx, runID uuid.UUID) error {
	var erased bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM run_output_recording_recovery WHERE run_id=$1 AND erased_at IS NOT NULL
	)`, runID).Scan(&erased); err != nil {
		return err
	}
	if erased {
		return ErrRecordingOutputErased
	}
	return nil
}

// recordingOutputEligible is rechecked at commit: neither an old read nor a
// surviving cast can recreate expired output or replace a direct final capture
// that is complete. Direct stdout that came out incomplete may still be filled
// (saveRecordingOutputRow says when).
func recordingOutputEligible(ctx context.Context, tx pgx.Tx, runID uuid.UUID, retention time.Duration) (bool, error) {
	var eligible bool
	err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM agent_runs WHERE id=$1 AND NOT interactive
			AND ($2::double precision <= 0 OR ended_at IS NULL OR ended_at >= clock_timestamp() - make_interval(secs => $2)))
		AND NOT EXISTS (SELECT 1 FROM run_outputs WHERE run_id=$1 AND captured_at IS NOT NULL
			AND (source='pane_snapshot' OR (source='stdout' AND NOT capture_gap AND NOT incomplete)))`,
		runID, retention.Seconds()).Scan(&eligible)
	return eligible, err
}

// QueueRecordingRunOutput — see RunOutputStore.
func (s PG) QueueRecordingRunOutput(ctx context.Context, runID uuid.UUID, retention, retryAfter time.Duration, newRecording bool) error {
	return s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		if err := recordingOutputErased(ctx, tx, runID); err != nil {
			return err
		}
		eligible, err := recordingOutputEligible(ctx, tx, runID, retention)
		if err != nil || !eligible {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO run_output_recording_recovery (run_id, requested_generation)
			SELECT $1, 1 WHERE $2 OR NOT EXISTS (SELECT 1 FROM run_outputs
				WHERE run_id=$1 AND source='recording' AND captured_at IS NOT NULL AND NOT capture_gap)
			ON CONFLICT (run_id) DO UPDATE SET requested_generation = run_output_recording_recovery.requested_generation + 1
			WHERE $2 OR (run_output_recording_recovery.requested_generation = run_output_recording_recovery.completed_generation
				AND (run_output_recording_recovery.claimed_at IS NULL
					OR run_output_recording_recovery.claimed_at < now() - make_interval(secs => $3)))`,
			runID, newRecording, retryAfter.Seconds())
		return err
	})
}

// ClaimRecordingRunOutput — see RunOutputStore.
func (s PG) ClaimRecordingRunOutput(ctx context.Context, runID uuid.UUID, retention, staleAfter time.Duration) (RecordingOutputClaim, bool, error) {
	claim := RecordingOutputClaim{RunID: runID, Token: uuid.New()}
	claimed := false
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		if err := recordingOutputErased(ctx, tx, runID); err != nil {
			return err
		}
		eligible, err := recordingOutputEligible(ctx, tx, runID, retention)
		if err != nil {
			return err
		}
		if !eligible {
			_, err := tx.Exec(ctx, `UPDATE run_output_recording_recovery
				SET completed_generation=requested_generation, claim_token=NULL WHERE run_id=$1`, runID)
			return err
		}
		err = tx.QueryRow(ctx, `UPDATE run_output_recording_recovery SET claim_token=$2, claimed_at=now()
			WHERE run_id=$1 AND requested_generation > completed_generation AND erased_at IS NULL
				AND (claim_token IS NULL OR claimed_at < now() - make_interval(secs => $3))
				AND EXISTS (SELECT 1 FROM agent_runs WHERE id=$1 AND state NOT IN (`+nonTerminalRunStates+`))
			RETURNING requested_generation`, runID, claim.Token, staleAfter.Seconds()).Scan(&claim.Generation)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		claimed = err == nil
		return err
	})
	return claim, claimed, err
}

// SaveRecordingRunOutput — see RunOutputStore.
func (s PG) SaveRecordingRunOutput(ctx context.Context, claim RecordingOutputClaim, o RunOutput, retention time.Duration, chunkScope string, limit int) (RecordingSaved, error) {
	if claim.RunID != o.RunID || o.Source != "recording" || o.CaptureGap && len(o.Output) != 0 {
		return RecordingSavedNone, errors.New("store: invalid recording output result")
	}
	saved := RecordingSavedNone
	err := s.runOutputTx(ctx, claim.RunID, false, func(tx pgx.Tx) error {
		if err := recordingOutputErased(ctx, tx, claim.RunID); err != nil {
			return err
		}
		current, err := currentRecordingOutputClaim(ctx, tx, claim, retention)
		if err != nil || !current {
			return err
		}
		row, as := o, RecordingSavedRow
		if o.CaptureGap || len(o.Output) == 0 {
			// A recording that gave no bytes never takes the place of the run's ordinary live chunks: they are its
			// stdout. No recording finaliser holds a covered seal, so a recovery's chunks are never vouched for.
			body, truncated, found, align, err := readGapChunks(ctx, tx, claim.RunID, "", limit)
			if err != nil {
				return err
			}
			if found {
				row = RunOutput{RunID: o.RunID, Output: body, Truncated: truncated, Source: "stdout", CaptureGap: true, MaskScope: chunkScope,
					CaptureGen: alignGen(align), TotalBytes: alignTotal(align)}
				as = RecordingSavedChunks
			}
		}
		if as == RecordingSavedRow && !o.CaptureGap {
			if err := recordingOutputCovered(ctx, tx, o); err != nil {
				return err
			}
		}
		wrote, err := saveRecordingOutputRow(ctx, tx, row, retention)
		if err != nil {
			return err
		}
		if wrote {
			saved = as
		}
		_, err = tx.Exec(ctx, `UPDATE run_output_recording_recovery
			SET completed_generation=requested_generation, claim_token=NULL WHERE run_id=$1`, claim.RunID)
		return err
	})
	if err != nil {
		saved = RecordingSavedNone
	}
	return saved, err
}

func currentRecordingOutputClaim(ctx context.Context, tx pgx.Tx, claim RecordingOutputClaim, retention time.Duration) (bool, error) {
	var own, current bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(claim_token=$2, false), requested_generation=$3
		AND EXISTS (SELECT 1 FROM agent_runs WHERE id=$1 AND state NOT IN (`+nonTerminalRunStates+`))
		FROM run_output_recording_recovery WHERE run_id=$1`, claim.RunID, claim.Token, claim.Generation).Scan(&own, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || !own {
		return false, err
	}
	eligible, err := recordingOutputEligible(ctx, tx, claim.RunID, retention)
	if err != nil {
		return false, err
	}
	if !current || !eligible {
		_, err := tx.Exec(ctx, `UPDATE run_output_recording_recovery SET claim_token=NULL,
			completed_generation=CASE WHEN $2 THEN completed_generation ELSE requested_generation END
			WHERE run_id=$1`, claim.RunID, eligible)
		return false, err
	}
	return true, nil
}

func recordingOutputCovered(ctx context.Context, tx pgx.Tx, o RunOutput) error {
	if o.MaskScope == "" {
		return nil
	}
	if o.MaskScope != "run" {
		return ErrRecordingOutputUncovered
	}
	var covered bool
	// The row lock orders the final commit against FenceSubject and mask retention;
	// loading keys or refreshing the registry here would nest pool acquisitions.
	err := tx.QueryRow(ctx, `SELECT complete AND fenced_at IS NULL FROM run_mask_manifest WHERE run_id=$1 FOR SHARE`, o.RunID).Scan(&covered)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !covered {
		return ErrRecordingOutputUncovered
	}
	return err
}

// saveRecordingOutputRow writes o, with o's source: a recording's row, or, in place of a recording that gave no
// bytes, the run's chunks as stdout. A capture gap goes only over a pending row, and a row without bytes never
// replaces a stdout gap that holds some. Direct stdout that came out incomplete, and holds all it captured (not
// truncated), is replaced only by a recording row of its mask scope whose output was read to begin with every byte of
// it (o.Continues, its digest) and holds more: one truncated itself, or one longer that begins with it here too.
// Such a fill, and a recording row that replaces one, is marked fills_stdout: SaveFinalRunOutput's complete stdout
// replaces only a marked row, never one that took the place of no direct capture.
func saveRecordingOutputRow(ctx context.Context, tx pgx.Tx, o RunOutput, retention time.Duration) (bool, error) {
	if o.Output == nil {
		o.Output = []byte{}
	}
	// Advisory, manifest and conflicting-row locks can outlast retention.
	// Recheck wall time at both write branches, not the transaction's start.
	tag, err := tx.Exec(ctx, `INSERT INTO run_outputs
		(run_id, output, truncated, incomplete, capture_gap, source, mask_scope, captured_at, claimed_at, capture_gen, total_bytes,
			recording_seal)
		SELECT $1, $2, $3, true, $4, $7::text, NULLIF($5, ''), clock_timestamp(), clock_timestamp(), $8::bigint, $9::bigint, $11::uuid
		FROM agent_runs WHERE id=$1 AND NOT interactive
			AND ($6::double precision <= 0 OR ended_at IS NULL OR ended_at >= clock_timestamp() - make_interval(secs => $6))
		ON CONFLICT (run_id) DO UPDATE SET output=EXCLUDED.output, truncated=EXCLUDED.truncated,
			incomplete=true, capture_gap=EXCLUDED.capture_gap, source=EXCLUDED.source, mask_scope=EXCLUDED.mask_scope,
			captured_at=EXCLUDED.captured_at, claimed_at=EXCLUDED.claimed_at,
			capture_gen=EXCLUDED.capture_gen, total_bytes=EXCLUDED.total_bytes, recording_seal=EXCLUDED.recording_seal,
			fills_stdout = EXCLUDED.source='recording' AND NOT EXCLUDED.capture_gap AND run_outputs.captured_at IS NOT NULL
				AND (run_outputs.source='stdout' AND NOT run_outputs.capture_gap OR run_outputs.source='recording' AND run_outputs.fills_stdout)
		WHERE (run_outputs.captured_at IS NULL OR (NOT EXCLUDED.capture_gap
			AND (run_outputs.source='recording' OR (run_outputs.source='stdout' AND run_outputs.capture_gap
				AND (octet_length(run_outputs.output) = 0 OR octet_length(EXCLUDED.output) > 0))
				OR (EXCLUDED.source='recording' AND run_outputs.source='stdout' AND run_outputs.incomplete
					AND NOT run_outputs.capture_gap AND NOT run_outputs.truncated
					AND EXCLUDED.mask_scope IS NOT DISTINCT FROM run_outputs.mask_scope
					AND sha256(run_outputs.output) = $10::bytea
					AND (EXCLUDED.truncated OR octet_length(EXCLUDED.output) > octet_length(run_outputs.output)
						AND substring(EXCLUDED.output FROM 1 FOR octet_length(run_outputs.output)) = run_outputs.output)))))
			AND EXISTS (SELECT 1 FROM agent_runs WHERE id=$1 AND NOT interactive
				AND ($6::double precision <= 0 OR ended_at IS NULL OR ended_at >= clock_timestamp() - make_interval(secs => $6)))`,
		o.RunID, o.Output, o.Truncated, o.CaptureGap, o.MaskScope, retention.Seconds(), o.Source, o.CaptureGen, o.TotalBytes, o.Continues,
		o.ReadUnderSeal)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id=$1`, o.RunID)
	return true, err
}

// ListPendingRecordingRunOutputs — see RunOutputStore.
func (s PG) ListPendingRecordingRunOutputs(ctx context.Context, staleAfter time.Duration, limit int) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "list", "pending recording output", `
		SELECT p.run_id FROM run_output_recording_recovery p JOIN agent_runs r ON r.id=p.run_id
		WHERE p.erased_at IS NULL AND p.requested_generation > p.completed_generation
			AND (p.claim_token IS NULL OR p.claimed_at < now() - make_interval(secs => $1))
			AND r.state NOT IN (`+nonTerminalRunStates+`)
		ORDER BY p.claimed_at NULLS FIRST, p.run_id LIMIT $2`, []any{staleAfter.Seconds(), max(1, limit)},
		func(row pgx.Row) (uuid.UUID, error) {
			var id uuid.UUID
			err := row.Scan(&id)
			return id, err
		})
}

// RunEndedBefore reports whether runID ended (its ended_at, else its last update) longer ago than age, by the
// database's clock alone: the stamp and the compare come from one read, never from this process's clock. A run
// that is not there answers false.
func (s PG) RunEndedBefore(ctx context.Context, runID uuid.UUID, age time.Duration) (bool, error) {
	var ended bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runs
		WHERE id = $1 AND COALESCE(ended_at, updated_at) < now() - make_interval(secs => $2))`,
		runID, age.Seconds()).Scan(&ended)
	return ended, err
}

// EraseRecordingRunOutputs — see RunOutputStore.
func (s PG) EraseRecordingRunOutputs(ctx context.Context, runIDs []uuid.UUID) (int, error) {
	if len(runIDs) == 0 {
		return 0, nil
	}
	ids := slices.Clone(runIDs)
	slices.SortFunc(ids, func(a, b uuid.UUID) int {
		return cmp.Compare(runOutputLockKey(a), runOutputLockKey(b))
	})
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer db.Rollback(ctx, tx) // no-op after commit
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, db.RunOutputLockClass, runOutputLockKey(id)); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO run_output_recording_recovery (run_id, erased_at)
		SELECT DISTINCT unnest($1::uuid[]), now() ON CONFLICT (run_id) DO UPDATE
		SET erased_at=COALESCE(run_output_recording_recovery.erased_at, EXCLUDED.erased_at), claim_token=NULL,
			completed_generation=run_output_recording_recovery.requested_generation`, ids); err != nil {
		return 0, fmt.Errorf("store: fence recording output: %w", err)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM run_outputs WHERE run_id=ANY($1) AND source='recording'`, ids)
	if err != nil {
		return 0, err
	}
	// The seal describes the recording that is being erased.
	if _, err := tx.Exec(ctx, `DELETE FROM run_recording_seals WHERE run_id=ANY($1)`, ids); err != nil {
		return 0, fmt.Errorf("store: erase recording seals: %w", err)
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}

// RecordingSeal is the state of a run's recording seal (run_recording_seals, 0713).
type RecordingSeal struct {
	// Part is the part the run's recorder marked as the last of its cast; 0 while the cast is open.
	Part int
	// Epoch names this state. Every seal and every reopening takes a new one, so a state once left never stands again.
	Epoch uuid.UUID
}

// RecordingSealer keeps a run's recording seal. Optional like RunOutputStore: the api layer type-asserts, and a store
// without it keeps no seal, so no recording row it serves reads flushed. q, where a method takes one, is a transaction
// that holds the run's recording lock (recording.SaveGuard, recording.RunFence); nil runs the statement on the pool.
type RecordingSealer interface {
	// RecordingSeal reads runID's seal; found is false when it has none. Read in a transaction q, the row stays locked
	// to the end of q.
	RecordingSeal(ctx context.Context, q Querier, runID uuid.UUID) (seal RecordingSeal, found bool, err error)
	// MoveRecordingSeal moves runID's seal from was (nil: none) to part (0: open) under a new epoch, and returns the new
	// state. moved is false, and nothing is written, when the seal is no longer was.
	MoveRecordingSeal(ctx context.Context, q Querier, runID uuid.UUID, was *RecordingSeal, part int) (seal RecordingSeal, moved bool, err error)
	// UnsealRecording opens runID's cast under a new epoch, whatever its seal: the run's agent is about to start, and
	// its recorder begins a new cast.
	UnsealRecording(ctx context.Context, q Querier, runID uuid.UUID) error
}

var _ RecordingSealer = PG{}

// sealQuerier is q, or the pool when q is nil.
func (s PG) sealQuerier(q Querier) Querier {
	if q == nil {
		return s.Pool
	}
	return q
}

// RecordingSeal — see RecordingSealer.
func (s PG) RecordingSeal(ctx context.Context, q Querier, runID uuid.UUID) (RecordingSeal, bool, error) {
	lock := ""
	if q != nil {
		lock = " FOR UPDATE"
	}
	var seal RecordingSeal
	var part *int
	err := s.sealQuerier(q).QueryRow(ctx, `SELECT final_part, epoch FROM run_recording_seals WHERE run_id = $1`+lock, runID).
		Scan(&part, &seal.Epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecordingSeal{}, false, nil
	}
	if err != nil {
		return RecordingSeal{}, false, fmt.Errorf("store: read recording seal: %w", err)
	}
	if part != nil {
		seal.Part = *part
	}
	return seal, true, nil
}

// MoveRecordingSeal — see RecordingSealer.
func (s PG) MoveRecordingSeal(ctx context.Context, q Querier, runID uuid.UUID, was *RecordingSeal, part int) (RecordingSeal, bool, error) {
	next := RecordingSeal{Part: part, Epoch: uuid.New()}
	var tag pgconn.CommandTag
	var err error
	if was == nil {
		tag, err = s.sealQuerier(q).Exec(ctx, `INSERT INTO run_recording_seals (run_id, final_part, epoch)
			VALUES ($1, NULLIF($2::integer, 0), $3) ON CONFLICT (run_id) DO NOTHING`, runID, part, next.Epoch)
	} else {
		tag, err = s.sealQuerier(q).Exec(ctx, `UPDATE run_recording_seals SET final_part = NULLIF($2::integer, 0), epoch = $3,
			changed_at = now() WHERE run_id = $1 AND epoch = $4`, runID, part, next.Epoch, was.Epoch)
	}
	if err != nil {
		return RecordingSeal{}, false, fmt.Errorf("store: move recording seal: %w", err)
	}
	return next, tag.RowsAffected() == 1, nil
}

// UnsealRecording — see RecordingSealer.
func (s PG) UnsealRecording(ctx context.Context, q Querier, runID uuid.UUID) error {
	if _, err := s.sealQuerier(q).Exec(ctx, `INSERT INTO run_recording_seals (run_id, final_part, epoch) VALUES ($1, NULL, $2)
		ON CONFLICT (run_id) DO UPDATE SET final_part = NULL, epoch = EXCLUDED.epoch, changed_at = now()`, runID, uuid.New()); err != nil {
		return fmt.Errorf("store: unseal recording: %w", err)
	}
	return nil
}
