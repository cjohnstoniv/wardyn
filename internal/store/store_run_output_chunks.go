// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The live exec tail (migration 0129): the masked bytes a run's dispatching replica has
// printed so far, readable from any replica. One final row per run is run_outputs' (0122);
// these chunks are what stands in for it until that row is written, and what a recovery falls
// back to when the substrate cannot be re-read.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// RunOutputChunks is a run's live tail as stored: the chunks' bytes in order, ending at the
// newest. Found is false when no chunk is held. Truncated says bytes older than Bytes were
// printed: chunks were trimmed, or the read cut the front.
type RunOutputChunks struct {
	Bytes     []byte
	Truncated bool
	Found     bool
	Recovered bool // a recovery's chunk is among them (RunOutputChunkReplacer)
}

// RunOutputChunkStore is the live-chunk record. Optional like RunOutputStore: the api layer
// type-asserts, and a store without it keeps the tail in the writing process only. Every method
// checks the run's erasure tombstone in its own transaction and answers ErrRunOutputErased.
type RunOutputChunkStore interface {
	// AppendRunOutputChunk adds b, which the caller's masker has already passed, as runID's next
	// chunk, then deletes the oldest chunks until what is left is the fewest that still hold
	// keep bytes. It reports false, and writes nothing, once the run's final row exists: a
	// writer that was slower than the finisher never recreates what the final row replaced.
	// A chunk it writes comes with the run's pending row, in the same transaction, when the run
	// has no row yet: every stored chunk has the row that recovery and retention go by. It also
	// reports false, writing and trimming nothing, once a recovery's chunk is stored for the run
	// (RunOutputChunkReplacer): the replica that took the run over owns its chunks from then on.
	// gen is the capture generation (RunOutputCaptureStore) and start the offset of b's first byte within that
	// capture; a gen of 0 stores both NULL.
	AppendRunOutputChunk(ctx context.Context, runID uuid.UUID, replica string, b []byte, gen, start int64, keep int) (bool, error)
	// ReadRunOutputChunks returns the last limit bytes of runID's chunks.
	ReadRunOutputChunks(ctx context.Context, runID uuid.UUID, limit int) (RunOutputChunks, error)
}

// RunOutputChunkReplacer is a chunk store a live adoption's recovery tail writes into, replacing the chunks the
// run's launcher wrote. Optional: the api layer type-asserts, and a store without it keeps v0.10.2's recovery tail,
// which writes no chunks. A recovery's chunk is stored under recoveredChunkMark plus the replica name it is given,
// a mark no real replica name (a uuid string) can hold.
type RunOutputChunkReplacer interface {
	// AppendRecoveredRunOutputChunk is AppendRunOutputChunk for a recovery tail. With first it deletes every chunk
	// of the run before it writes, since the re-read starts at the runner's first byte; otherwise it deletes the
	// chunks another replica appended meanwhile. Without first it writes nothing, and reports false, while another
	// recovery's chunk is present, so a later adoption supersedes an earlier one.
	AppendRecoveredRunOutputChunk(ctx context.Context, runID uuid.UUID, replica string, b []byte, gen, start int64, keep int, first bool) (bool, error)
}

// RunOutputSegment is a contiguous run of chunk bytes.
type RunOutputSegment struct {
	Start int64
	Bytes []byte
}

// RunOutputChunkRange is one capture's chunks at or after an offset, split where they are not contiguous.
type RunOutputChunkRange struct {
	Segments  []RunOutputSegment // ordered; a jump from one End to the next Start is bytes the queue dropped
	Found     bool
	Unaligned bool // a chunk of this run since the capture began has no capture_gen or start_off
	Recovered bool // a recovery's chunk is among the run's chunks, of any capture (RunOutputChunkReplacer)
	// Preceded is whether a chunk of the capture older than the first segment is still kept. Only the oldest
	// chunks are ever trimmed, so bytes missing before the segment were then dropped, not trimmed.
	Preceded bool
}

// RunOutputCaptureStore is the durable capture generation of a run's live output, which orders captures across
// replicas whatever their clocks (migration 0459). Optional like RunOutputChunkReplacer: the api layer
// type-asserts, and a store without it keeps the stream's offsets in the writing process only.
type RunOutputCaptureStore interface {
	// NextRunOutputCapture takes runID's next capture generation (1, 2, ...), under the row's lock.
	NextRunOutputCapture(ctx context.Context, runID uuid.UUID) (int64, error)
	// RunOutputCaptureGen is runID's current capture generation; 0 when none was ever taken.
	RunOutputCaptureGen(ctx context.Context, runID uuid.UUID) (int64, error)
	// ReadRunOutputChunksFrom reads capture gen of runID at or after from, at most limit bytes.
	ReadRunOutputChunksFrom(ctx context.Context, runID uuid.UUID, gen, from int64, limit int) (RunOutputChunkRange, error)
}

var (
	_ RunOutputChunkStore    = PG{}
	_ RunOutputChunkReplacer = PG{}
	_ RunOutputCaptureStore  = PG{}
)

// recoveredChunkMark prefixes the replica of a recovery's chunk.
const recoveredChunkMark = "recovered:"

// AppendRunOutputChunk — see RunOutputChunkStore.
func (s PG) AppendRunOutputChunk(ctx context.Context, runID uuid.UUID, replica string, b []byte, gen, start int64, keep int) (bool, error) {
	if len(b) == 0 {
		return false, nil
	}
	wrote := false
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		if current, err := writerCurrent(ctx, tx, runID, gen); err != nil || !current {
			return err // a superseded capture's writer changes nothing
		}
		var recovered bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_output_chunks WHERE run_id = $1 AND replica LIKE 'recovered:%')`,
			runID).Scan(&recovered); err != nil || recovered {
			return err // a recovery owns the chunks: this append's trim would evict its bytes
		}
		var err error
		wrote, err = appendRunOutputChunk(ctx, tx, runID, replica, b, gen, start, keep)
		return err
	})
	if err != nil && !errors.Is(err, ErrRunOutputErased) {
		err = fmt.Errorf("store: append a run output chunk: %w", err)
	}
	return wrote, err
}

// AppendRecoveredRunOutputChunk — see RunOutputChunkReplacer.
func (s PG) AppendRecoveredRunOutputChunk(ctx context.Context, runID uuid.UUID, replica string, b []byte, gen, start int64, keep int, first bool) (bool, error) {
	if len(b) == 0 {
		return false, nil
	}
	mark := recoveredChunkMark + replica
	wrote := false
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		if current, err := writerCurrent(ctx, tx, runID, gen); err != nil || !current {
			return err // a superseded capture's writer deletes and trims nothing
		}
		if !first {
			var other bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_output_chunks WHERE run_id = $1 AND replica LIKE 'recovered:%' AND replica <> $2)`,
				runID, mark).Scan(&other); err != nil || other {
				return err // another recovery's chunk: a later adoption's queue supersedes this one
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id = $1 AND (replica <> $2 OR $3)`, runID, mark, first); err != nil {
			return err
		}
		var err error
		wrote, err = appendRunOutputChunk(ctx, tx, runID, mark, b, gen, start, keep)
		return err
	})
	if err != nil && !errors.Is(err, ErrRunOutputErased) {
		err = fmt.Errorf("store: append a recovered run output chunk: %w", err)
	}
	return wrote, err
}

// writerCurrent is whether a writer of capture gen may still change runID's chunks: a positive gen only while it is
// the run's current generation, and a gen of 0 (no generation could be taken: its chunks store no offsets) only while
// the run has no generation at all, since it could otherwise delete or trim a capture it knows nothing about. The
// caller holds the run's output lock, which NextRunOutputCapture takes too, so the decision cannot interleave with a
// first allocation, whether or not the run's capture row exists yet. The row is also read FOR SHARE, so no allocation
// commits between this read and the writer's commit: a capture taken later waits for this write, and a write after
// it finds it superseded.
func writerCurrent(ctx context.Context, tx pgx.Tx, runID uuid.UUID, gen int64) (bool, error) {
	if gen <= 0 {
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_output_captures WHERE run_id = $1)`, runID).Scan(&taken); err != nil {
			return false, err
		}
		return !taken, nil
	}
	var cur int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT gen FROM run_output_captures WHERE run_id = $1 FOR SHARE), 0)`, runID).Scan(&cur); err != nil {
		return false, err
	}
	return cur == gen, nil
}

// appendRunOutputChunk writes b as runID's next chunk under replica, inside the caller's transaction, and trims the
// oldest chunks to keep bytes. gen and start name its capture and offset (a gen of 0 stores neither). It reports false, writing nothing, once the run's final row exists.
func appendRunOutputChunk(ctx context.Context, tx pgx.Tx, runID uuid.UUID, replica string, b []byte, gen, start int64, keep int) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO run_output_chunks (run_id, seq, replica, bytes_masked, capture_gen, start_off)
		SELECT $1, COALESCE((SELECT max(seq) FROM run_output_chunks WHERE run_id = $1), 0) + 1, $2, $3,
			CASE WHEN $4::bigint > 0 THEN $4::bigint END, CASE WHEN $4::bigint > 0 THEN $5::bigint END
		WHERE NOT EXISTS (SELECT 1 FROM run_outputs WHERE run_id = $1 AND captured_at IS NOT NULL)`,
		runID, replica, b, gen, start)
	if err != nil || tag.RowsAffected() != 1 {
		return false, err
	}
	// The owed row InsertPendingRunOutput writes, for a run whose dispatch-time insert failed.
	if _, err = tx.Exec(ctx, `INSERT INTO run_outputs (run_id, source) VALUES ($1, 'stdout') ON CONFLICT (run_id) DO NOTHING`, runID); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `
		DELETE FROM run_output_chunks WHERE run_id = $1 AND seq < COALESCE((
			SELECT seq FROM (
				SELECT seq, sum(octet_length(bytes_masked)) OVER (ORDER BY seq DESC) AS cum
				FROM run_output_chunks WHERE run_id = $1) t
			WHERE cum >= $2 ORDER BY seq DESC LIMIT 1), 0)`, runID, keep)
	return err == nil, err
}

// ReadRunOutputChunks — see RunOutputChunkStore.
func (s PG) ReadRunOutputChunks(ctx context.Context, runID uuid.UUID, limit int) (RunOutputChunks, error) {
	var out RunOutputChunks
	err := s.runOutputTx(ctx, runID, true, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT seq, bytes_masked, replica LIKE 'recovered:%' FROM run_output_chunks WHERE run_id = $1 ORDER BY seq`, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		first := int64(0)
		for rows.Next() {
			var seq int64
			var b []byte
			var recovered bool
			if err := rows.Scan(&seq, &b, &recovered); err != nil {
				return err
			}
			out.Recovered = out.Recovered || recovered
			if !out.Found {
				first = seq
			}
			out.Found = true
			out.Bytes = append(out.Bytes, b...)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out.Truncated = first > 1
		if len(out.Bytes) > limit {
			out.Bytes, out.Truncated = out.Bytes[len(out.Bytes)-limit:], true
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrRunOutputErased) {
		err = fmt.Errorf("store: read run output chunks: %w", err)
	}
	return out, err
}

// gapAlign says a gap row's joined chunks are one consecutive suffix of the run's current capture: the row then
// holds [Total-len(body), Total) of capture Gen.
type gapAlign struct{ Gen, Total int64 }

// readGapChunks reads, in the caller's transaction and under its lock, the chunks a gap row for runID may hold: the
// last limit bytes of them, and whether older bytes were cut. found is false when there are none, or when one is a
// chunk mine does not cover (with "" any recovery's, with a replica name any other replica's): only a recovery's own
// covered seal makes its chunks the row. align is non-nil only when every joined chunk carries capture_gen and
// start_off, every capture_gen is the run's current generation, and each chunk starts where the one before ended:
// only then can the body be described as an offset range of that capture.
func readGapChunks(ctx context.Context, tx pgx.Tx, runID uuid.UUID, mine string, limit int) (body []byte, truncated, found bool, align *gapAlign, err error) {
	mark := ""
	if mine != "" {
		mark = recoveredChunkMark + mine
	}
	var uncovered bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_output_chunks WHERE run_id = $1
		AND CASE WHEN $2::text = '' THEN replica LIKE 'recovered:%' ELSE replica <> $2::text END)`,
		runID, mark).Scan(&uncovered); err != nil || uncovered {
		return nil, false, false, nil, err
	}
	var cur int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT gen FROM run_output_captures WHERE run_id = $1), 0)`, runID).Scan(&cur); err != nil {
		return nil, false, false, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT seq, bytes_masked, capture_gen, start_off FROM run_output_chunks WHERE run_id = $1 ORDER BY seq`, runID)
	if err != nil {
		return nil, false, false, nil, err
	}
	first, end, aligned := int64(0), int64(0), cur > 0
	for rows.Next() {
		var seq int64
		var b []byte
		var gen, start *int64
		if err := rows.Scan(&seq, &b, &gen, &start); err != nil {
			rows.Close()
			return nil, false, false, nil, err
		}
		switch {
		case gen == nil || start == nil || *gen != cur:
			aligned = false
		case found && *start != end:
			aligned = false
		default:
			end = *start + int64(len(b))
		}
		if !found {
			first, found = seq, true
		}
		body = append(body, b...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, false, nil, err
	}
	truncated = first > 1
	if len(body) > limit {
		body, truncated = body[len(body)-limit:], true
	}
	if found && aligned {
		align = &gapAlign{Gen: cur, Total: end}
	}
	return body, truncated, found, align, nil
}

// NextRunOutputCapture — see RunOutputCaptureStore. The allocation holds the run's output lock, the one every chunk write
// holds, and the upsert serialises on the run's row, so every replica sees one strictly increasing integer per run and a
// write sees either none of an allocation or all of it.
func (s PG) NextRunOutputCapture(ctx context.Context, runID uuid.UUID) (int64, error) {
	var gen int64
	err := s.runOutputTx(ctx, runID, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `INSERT INTO run_output_captures (run_id, gen) VALUES ($1, 1)
			ON CONFLICT (run_id) DO UPDATE SET gen = run_output_captures.gen + 1 RETURNING gen`, runID).Scan(&gen)
	})
	if err != nil {
		if errors.Is(err, ErrRunOutputErased) {
			return 0, err
		}
		return 0, fmt.Errorf("store: take a run output capture generation: %w", err)
	}
	return gen, nil
}

// RunOutputCaptureGen — see RunOutputCaptureStore.
func (s PG) RunOutputCaptureGen(ctx context.Context, runID uuid.UUID) (int64, error) {
	var gen int64
	err := s.runOutputTx(ctx, runID, true, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE((SELECT gen FROM run_output_captures WHERE run_id = $1), 0)`, runID).Scan(&gen)
	})
	if err != nil && !errors.Is(err, ErrRunOutputErased) {
		err = fmt.Errorf("store: read a run output capture generation: %w", err)
	}
	return gen, err
}

// ReadRunOutputChunksFrom — see RunOutputCaptureStore. The rows read are bounded by limit: the database stops at the
// first row that starts past it, whatever the retained tail's size.
func (s PG) ReadRunOutputChunksFrom(ctx context.Context, runID uuid.UUID, gen, from int64, limit int) (RunOutputChunkRange, error) {
	var out RunOutputChunkRange
	err := s.runOutputTx(ctx, runID, true, func(tx pgx.Tx) error {
		// What the whole run holds, without its bytes: a recovery's chunk, the capture's first row, and the last row
		// whose place in the offsets is unknown (an older release's, or one whose generation allocation failed), which
		// matters only when it came after the capture's first row.
		var firstGen, lastNull int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(bool_or(replica LIKE 'recovered:%'), false),
				COALESCE(min(seq) FILTER (WHERE capture_gen = $2 AND start_off IS NOT NULL), 0),
				COALESCE(max(seq) FILTER (WHERE capture_gen IS NULL OR start_off IS NULL), 0)
			FROM run_output_chunks WHERE run_id = $1`, runID, gen).Scan(&out.Recovered, &firstGen, &lastNull); err != nil {
			return err
		}
		out.Found = firstGen > 0
		out.Unaligned = lastNull > 0 && (!out.Found || lastNull > firstGen)
		if !out.Found || out.Unaligned || limit <= 0 {
			return nil
		}
		// The window runs over the rows' lengths alone, and the database cuts each row to the bytes the read may take, so
		// no more than limit bytes of chunk data leave it however large the retained tail is.
		rows, err := tx.Query(ctx, `WITH w AS (
				SELECT seq, start_off, GREATEST(0::bigint, $3 - start_off) AS skip,
					COALESCE(sum(octet_length(bytes_masked) - GREATEST(0::bigint, $3 - start_off))
						OVER (ORDER BY seq ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS before
				FROM run_output_chunks
				WHERE run_id = $1 AND capture_gen = $2 AND start_off IS NOT NULL AND start_off + octet_length(bytes_masked) > $3)
			SELECT w.seq, w.start_off + w.skip, substring(c.bytes_masked FROM w.skip::int + 1 FOR ($4::bigint - w.before)::int)
			FROM w JOIN run_output_chunks c ON c.run_id = $1 AND c.seq = w.seq
			WHERE w.before < $4 ORDER BY w.seq`, runID, gen, from, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		budget := limit
		for rows.Next() {
			var seq, start int64
			var b []byte
			if err := rows.Scan(&seq, &start, &b); err != nil {
				return err
			}
			if budget <= 0 {
				break
			}
			if len(out.Segments) == 0 {
				out.Preceded = seq > firstGen
			}
			if len(b) > budget {
				b = b[:budget]
			}
			budget -= len(b)
			if n := len(out.Segments); n > 0 && out.Segments[n-1].Start+int64(len(out.Segments[n-1].Bytes)) == start {
				out.Segments[n-1].Bytes = append(out.Segments[n-1].Bytes, b...)
			} else {
				out.Segments = append(out.Segments, RunOutputSegment{Start: start, Bytes: append([]byte(nil), b...)})
			}
		}
		return rows.Err()
	})
	if err != nil && !errors.Is(err, ErrRunOutputErased) {
		err = fmt.Errorf("store: read run output chunks from an offset: %w", err)
	}
	return out, err
}
