// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// Capture generations and chunk offsets (migration 0459), against Postgres.

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// takeCaptures takes capture generations of run until its current one is at least gen.
func takeCaptures(t *testing.T, pg store.PG, run uuid.UUID, gen int64) {
	t.Helper()
	for {
		cur, err := pg.RunOutputCaptureGen(context.Background(), run)
		if err != nil {
			t.Fatal(err)
		}
		if cur >= gen {
			return
		}
		if _, err := pg.NextRunOutputCapture(context.Background(), run); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunOutputCaptures_AllocateMonotonicAcrossReplicas_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	a, b := store.NewPG(pool), store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if g, err := a.RunOutputCaptureGen(ctx, run); err != nil || g != 0 {
		t.Fatalf("gen before any capture = %d, %v, want 0", g, err)
	}
	var mu sync.Mutex
	seen := map[int64]bool{}
	var wg sync.WaitGroup
	for _, pg := range []store.PG{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			last := int64(0)
			for range 50 {
				g, err := pg.NextRunOutputCapture(ctx, run)
				if err != nil {
					t.Error(err)
					return
				}
				if g <= last {
					t.Errorf("generation %d after %d in one caller's order", g, last)
				}
				last = g
				mu.Lock()
				if seen[g] {
					t.Errorf("generation %d handed out twice", g)
				}
				seen[g] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for g := int64(1); g <= 100; g++ {
		if !seen[g] {
			t.Fatalf("generation %d never allocated", g)
		}
	}
}

func TestReadRunOutputChunksFrom_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	// Generation 1's chunks, then generation 2's: only the named generation is read. A capture's writer writes only
	// while its generation is the current one, so each is taken before its chunks.
	takeCaptures(t, pg, run, 1)
	for _, c := range []struct {
		gen, start int64
		b          string
	}{{1, 0, "aaaa"}, {1, 4, "bbbb"}, {1, 20, "cccc"}, {2, 0, "XY"}, {2, 2, "Z"}} {
		takeCaptures(t, pg, run, c.gen)
		if wrote, err := pg.AppendRunOutputChunk(ctx, run, "r", []byte(c.b), c.gen, c.start, 1<<20); err != nil || !wrote {
			t.Fatalf("append %+v: %v %v", c, wrote, err)
		}
	}
	got, err := pg.ReadRunOutputChunksFrom(ctx, run, 1, 0, 1<<20)
	if err != nil || !got.Found || got.Unaligned || len(got.Segments) != 2 ||
		got.Segments[0].Start != 0 || string(got.Segments[0].Bytes) != "aaaabbbb" || got.Segments[1].Start != 20 {
		t.Fatalf("gen 1 from 0 = %+v, %v, want two segments split at the dropped range", got, err)
	}
	got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 1, 6, 1<<20)
	if len(got.Segments) != 2 || got.Segments[0].Start != 6 || string(got.Segments[0].Bytes) != "bb" {
		t.Fatalf("gen 1 from 6 = %+v, want the first segment trimmed before the offset", got)
	}
	got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 1, 0, 5)
	if len(got.Segments) != 1 || string(got.Segments[0].Bytes) != "aaaab" {
		t.Fatalf("gen 1 limited to 5 = %+v", got)
	}
	// A read that resumes at a dropped range: the chunk before it is still kept, until a trim takes it.
	if got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 1, 8, 1<<20); len(got.Segments) != 1 || got.Segments[0].Start != 20 || !got.Preceded {
		t.Fatalf("gen 1 from 8 = %+v, want the segment at 20 with a chunk kept before it", got)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM run_output_chunks WHERE run_id = $1 AND capture_gen = 1 AND start_off < 20`, run); err != nil {
		t.Fatal(err)
	}
	if got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 1, 8, 1<<20); len(got.Segments) != 1 || got.Segments[0].Start != 20 || got.Preceded {
		t.Fatalf("gen 1 from 8 after a trim = %+v, want the segment at 20 with nothing kept before it", got)
	}
	got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 2, 0, 1<<20)
	if len(got.Segments) != 1 || string(got.Segments[0].Bytes) != "XYZ" {
		t.Fatalf("gen 2 = %+v, want its bytes only", got)
	}
	if got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 3, 0, 1<<20); got.Found {
		t.Fatalf("an unknown generation was found: %+v", got)
	}
	// A row with no generation after the capture's first chunk makes the read unaligned.
	// (A writer with no generation is refused once one exists, so the row an older release wrote is planted.)
	if _, err := pool.Exec(ctx, `INSERT INTO run_output_chunks (run_id, seq, replica, bytes_masked)
		SELECT $1, max(seq) + 1, 'r', 'old' FROM run_output_chunks WHERE run_id = $1`, run); err != nil {
		t.Fatal(err)
	}
	if got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 2, 0, 1<<20); !got.Unaligned {
		t.Fatalf("a NULL row after generation 2's first chunk read as aligned: %+v", got)
	}
}

func TestSaveFinalRunOutput_CaptureGenAndTotal_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	save := func(run uuid.UUID, gen, total int64) {
		t.Helper()
		if _, err := pg.SaveFinalRunOutput(ctx, store.RunOutput{RunID: run, Output: []byte("tail"), Source: "stdout", CaptureGen: &gen, TotalBytes: &total}); err != nil {
			t.Fatal(err)
		}
	}
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	g1, _ := pg.NextRunOutputCapture(ctx, run)
	save(run, g1, 40)
	row, _, err := pg.GetRunOutput(ctx, run)
	if err != nil || row.CaptureGen == nil || *row.CaptureGen != g1 || row.TotalBytes == nil || *row.TotalBytes != 40 {
		t.Fatalf("row = %+v, %v, want the current generation's offsets kept", row, err)
	}
	// A writer superseded by a later capture finishes: its offsets are not kept.
	stale := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	old, _ := pg.NextRunOutputCapture(ctx, stale)
	_, _ = pg.NextRunOutputCapture(ctx, stale)
	save(stale, old, 40)
	row, _, _ = pg.GetRunOutput(ctx, stale)
	if row.CaptureGen != nil || row.TotalBytes != nil {
		t.Fatalf("a superseded writer's row kept offsets: %+v", row)
	}
}

// gapAlignChunk is one stored chunk of a gap-row case.
type gapAlignChunk struct {
	gen, start int64
	b          string
}

// gapAlignCases are the chunk histories a gap row is built from, and whether its body is described as an offset
// range of the current capture. They run through the gap row and through the recording path's chunk fallback.
var gapAlignCases = map[string]struct {
	chunks    []gapAlignChunk
	current   int64
	aligned   bool
	wantTotal int64
}{
	"contiguous current":     {[]gapAlignChunk{{1, 0, "aa"}, {1, 2, "bb"}}, 1, true, 4},
	"mixed generations":      {[]gapAlignChunk{{1, 0, "aa"}, {2, 2, "bb"}}, 2, false, 0},
	"interior drop":          {[]gapAlignChunk{{1, 0, "aa"}, {1, 5, "bb"}}, 1, false, 0},
	"a NULL row":             {[]gapAlignChunk{{1, 0, "aa"}, {0, 0, "bb"}}, 1, false, 0},
	"older rows still there": {[]gapAlignChunk{{1, 0, "aa"}, {1, 2, "bb"}}, 2, false, 0},
}

// storeGapAlignChunk stores c as the run's next chunk. A writer with no generation is refused once the run has one,
// so a row with none, as an older release wrote it, is planted directly.
func storeGapAlignChunk(t *testing.T, ctx context.Context, pool *pgxpool.Pool, pg store.PG, run uuid.UUID, c gapAlignChunk) {
	t.Helper()
	if c.gen == 0 {
		if _, err := pool.Exec(ctx, `INSERT INTO run_output_chunks (run_id, seq, replica, bytes_masked)
			SELECT $1, COALESCE(max(seq), 0) + 1, 'gone', $2 FROM run_output_chunks WHERE run_id = $1`, run, []byte(c.b)); err != nil {
			t.Fatal(err)
		}
		return
	}
	takeCaptures(t, pg, run, c.gen)
	if _, err := pg.AppendRunOutputChunk(ctx, run, "gone", []byte(c.b), c.gen, c.start, 1<<20); err != nil {
		t.Fatal(err)
	}
}

// wantAligned fails unless row's offsets say what the case says.
func wantAligned(t *testing.T, row store.RunOutput, aligned bool, total int64) {
	t.Helper()
	if got := row.CaptureGen != nil && row.TotalBytes != nil && *row.TotalBytes == total; got != aligned {
		t.Fatalf("row offsets = %v / %v, want aligned=%v at %d", row.CaptureGen, row.TotalBytes, aligned, total)
	}
	if !aligned && (row.CaptureGen != nil || row.TotalBytes != nil) {
		t.Fatalf("an unaligned row kept offsets: %v / %v", row.CaptureGen, row.TotalBytes)
	}
}

// A gap row built from chunks carries offsets only for a consecutive suffix of the current capture.
func TestReadGapChunks_AlignmentOnlyForConsecutiveCurrentSuffix_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for name, tc := range gapAlignCases {
		t.Run(name, func(t *testing.T) {
			run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
			for _, c := range tc.chunks {
				storeGapAlignChunk(t, ctx, pool, pg, run, c)
			}
			takeCaptures(t, pg, run, tc.current)
			if _, err := pg.SaveGapRunOutput(ctx, run, "stdout", "", "run", 1<<20); err != nil {
				t.Fatal(err)
			}
			row, _, err := pg.GetRunOutput(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			wantAligned(t, row, tc.aligned, tc.wantTotal)
		})
	}
}

// The same table through the recording path: a recording with no bytes gives way to the run's live chunks, and
// the row it writes from them carries offsets under the same rule.
func TestReadGapChunks_AlignmentThroughTheRecordingPath_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for name, tc := range gapAlignCases {
		t.Run(name, func(t *testing.T) {
			run := persistRun(t, ctx, pool, newRun(types.RunCompleted)).ID
			for _, c := range tc.chunks {
				storeGapAlignChunk(t, ctx, pool, pg, run, c)
			}
			takeCaptures(t, pg, run, tc.current)
			claim := queuedRecordingClaim(t, pg, run)
			empty := store.RunOutput{RunID: run, Source: "recording", Incomplete: true}
			if saved, err := pg.SaveRecordingRunOutput(ctx, claim, empty, 0, "run", 1<<20); err != nil || saved != store.RecordingSavedChunks {
				t.Fatalf("SaveRecordingRunOutput = %v %v, want the chunks to become the row", saved, err)
			}
			row, _, err := pg.GetRunOutput(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			wantAligned(t, row, tc.aligned, tc.wantTotal)
		})
	}
}

// A body cut to the limit is still a suffix of the capture: its offsets name the cut body's range.
func TestSaveGapRunOutput_CaptureGenFromChunks(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	gen, err := pg.NextRunOutputCapture(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []gapAlignChunk{{gen, 0, "aaaa"}, {gen, 4, "bbbb"}} {
		if _, err := pg.AppendRunOutputChunk(ctx, run, "gone", []byte(c.b), c.gen, c.start, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := pg.SaveGapRunOutput(ctx, run, "stdout", "", "run", 6); err != nil || res != store.GapRowFromChunks {
		t.Fatalf("SaveGapRunOutput = %v %v", res, err)
	}
	row, _, err := pg.GetRunOutput(ctx, run)
	if err != nil || string(row.Output) != "aabbbb" || row.CaptureGen == nil || *row.CaptureGen != gen || row.TotalBytes == nil || *row.TotalBytes != 8 {
		t.Fatalf("row = %q gen %v total %v (%v), want the last 6 bytes of generation %d ending at 8", row.Output, row.CaptureGen, row.TotalBytes, err, gen)
	}
}

// A tail of generation 1 that finishes after generation 2 was allocated proposes its offsets, and the store keeps
// none: its row is a final row with NULL offsets, which a stream serves nothing from. A writer of the current
// generation keeps them.
func TestSaveFinalRunOutput_SupersededWriterNullOffsets_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	save := func(run uuid.UUID, gen, total int64) {
		t.Helper()
		if _, err := pg.SaveFinalRunOutput(ctx, store.RunOutput{RunID: run, Output: []byte("tail"), Source: "stdout", CaptureGen: &gen, TotalBytes: &total}); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct{ writer, current int64 }{"superseded": {1, 2}, "current": {2, 2}} {
		t.Run(name, func(t *testing.T) {
			run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
			takeCaptures(t, pg, run, tc.current)
			save(run, tc.writer, 40)
			row, found, err := pg.GetRunOutput(ctx, run)
			if err != nil || !found || row.CapturedAt == nil || string(row.Output) != "tail" {
				t.Fatalf("row = %+v found %v (%v), want the final row stored", row, found, err)
			}
			if kept := row.CaptureGen != nil || row.TotalBytes != nil; kept != (tc.writer == tc.current) {
				t.Fatalf("offsets kept = %v for a writer of generation %d at %d", kept, tc.writer, tc.current)
			}
		})
	}
}

// A writer of a superseded capture changes nothing: not the recovery's first append, which deletes the run's chunks,
// nor an ordinary append, whose trim could evict the current capture's bytes; and it is told to stop. A writer of
// generation 0 stays fail-soft and writes.
func TestAppendRunOutputChunk_SupersededWriterChangesNothing_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	takeCaptures(t, pg, run, 1)
	// Two captures on one replica: the first is superseded, and its delayed first recovery append comes last.
	takeCaptures(t, pg, run, 2)
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, run, "r", []byte("current"), 2, 0, 1<<20, true); err != nil || !wrote {
		t.Fatalf("the current capture's first recovery append = %v %v", wrote, err)
	}
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, run, "r", []byte("stale"), 1, 0, 1<<20, true); err != nil || wrote {
		t.Fatalf("a superseded capture's first recovery append = %v %v, want it refused and nothing changed", wrote, err)
	}
	if wrote, err := pg.AppendRunOutputChunk(ctx, run, "r", []byte("stale ordinary"), 1, 0, 1); err != nil || wrote {
		t.Fatalf("a superseded capture's ordinary append = %v %v, want it refused", wrote, err)
	}
	got, err := pg.ReadRunOutputChunksFrom(ctx, run, 2, 0, 1<<20)
	if err != nil || len(got.Segments) != 1 || string(got.Segments[0].Bytes) != "current" {
		t.Fatalf("generation 2 = %+v (%v), want its chunk untouched", got, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_output_chunks WHERE run_id = $1 AND capture_gen = 1`, run).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d chunks of the superseded capture were written (%v)", n, err)
	}
	other := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if wrote, err := pg.AppendRunOutputChunk(ctx, other, "r", []byte("no generation"), 0, 0, 1<<20); err != nil || !wrote {
		t.Fatalf("a writer with no generation = %v %v, want it to write", wrote, err)
	}
}

// A read reports a recovery's chunk, and a reader near the end of a large retained tail is served exactly the bytes
// it asked for.
func TestReadRunOutputChunksFrom_RecoveredAndNearTheEnd_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	takeCaptures(t, pg, run, 1)
	const chunk, n = 1 << 10, 300
	var all []byte
	for i := range n {
		b := []byte(strings.Repeat(string(rune('a'+i%26)), chunk))
		all = append(all, b...)
		if wrote, err := pg.AppendRunOutputChunk(ctx, run, "r", b, 1, int64(i*chunk), 1<<30); err != nil || !wrote {
			t.Fatalf("append %d: %v %v", i, wrote, err)
		}
	}
	from := int64(len(all) - 3000)
	got, err := pg.ReadRunOutputChunksFrom(ctx, run, 1, from, 2000)
	if err != nil || got.Recovered || len(got.Segments) != 1 || got.Segments[0].Start != from || string(got.Segments[0].Bytes) != string(all[from:from+2000]) {
		t.Fatalf("a read near the end = %+v (%v), want exactly [%d,%d) in one segment", got, err, from, from+2000)
	}
	other := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	takeCaptures(t, pg, other, 1)
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, other, "r", []byte("rec"), 1, 0, 1<<20, true); err != nil || !wrote {
		t.Fatalf("recovered append = %v %v", wrote, err)
	}
	if got, err := pg.ReadRunOutputChunksFrom(ctx, other, 1, 0, 1<<20); err != nil || !got.Recovered || !got.Found {
		t.Fatalf("a recovery's chunk read as %+v (%v), want Recovered", got, err)
	}
}

// A writer with no generation (its allocation failed) may change the run's chunks only while no generation exists:
// once one does, its first recovery append deletes nothing, its ordinary append trims nothing, and both are told to
// stop. With no generation at all it still writes, as it did before.
func TestAppendRunOutputChunk_GenerationZeroWriterCannotChangeEstablishedHistory_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	takeCaptures(t, pg, run, 1)
	if wrote, err := pg.AppendRunOutputChunk(ctx, run, "a", []byte("protected"), 1, 0, 1<<20); err != nil || !wrote {
		t.Fatalf("the capture's append = %v %v", wrote, err)
	}
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, run, "late", []byte("late recovery"), 0, 0, 1<<20, true); err != nil || wrote {
		t.Fatalf("a delayed generation-zero recovery = %v %v, want it refused", wrote, err)
	}
	if wrote, err := pg.AppendRunOutputChunk(ctx, run, "late", []byte("late ordinary append, long enough to trim"), 0, 0, 4); err != nil || wrote {
		t.Fatalf("a generation-zero append = %v %v, want it refused", wrote, err)
	}
	got, err := pg.ReadRunOutputChunksFrom(ctx, run, 1, 0, 1<<20)
	if err != nil || len(got.Segments) != 1 || string(got.Segments[0].Bytes) != "protected" || got.Recovered {
		t.Fatalf("chunks = %+v (%v), want only the capture's bytes", got, err)
	}
	other := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, other, "r", []byte("no generation exists"), 0, 0, 1<<20, true); err != nil || !wrote {
		t.Fatalf("a generation-zero recovery on a run with none = %v %v, want it written", wrote, err)
	}
}

// A first allocation racing a generation-zero recovery: whichever the database orders first, an append of the new
// capture that reported writing is still there afterwards, and the recovery wrote only if it came first.
func TestAppendRecoveredRunOutputChunk_GenerationZeroRacesFirstAllocation_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for i := range 25 {
		run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
		var wrote, recovered bool
		var gen int64
		var errs [2]error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if gen, errs[0] = pg.NextRunOutputCapture(ctx, run); errs[0] == nil {
				wrote, errs[0] = pg.AppendRunOutputChunk(ctx, run, "a", []byte("protected"), gen, 0, 1<<20)
			}
		}()
		go func() {
			defer wg.Done()
			recovered, errs[1] = pg.AppendRecoveredRunOutputChunk(ctx, run, "z", []byte("zero"), 0, 0, 1<<20, true)
		}()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v, %v", i, errs[0], errs[1])
		}
		var kept, zero int
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE capture_gen = $2), count(*) FILTER (WHERE capture_gen IS NULL)
			FROM run_output_chunks WHERE run_id = $1`, run, gen).Scan(&kept, &zero); err != nil {
			t.Fatal(err)
		}
		if wrote && kept != 1 {
			t.Fatalf("round %d: the capture's append reported writing and %d of its chunks remain", i, kept)
		}
		if recovered && wrote {
			t.Fatalf("round %d: both the recovery and the capture's append wrote", i)
		}
		if recovered != (zero == 1) {
			t.Fatalf("round %d: the recovery reported %v and %d of its chunks remain", i, recovered, zero)
		}
	}
}

// The row's metadata and a slice of its bytes can be read without the whole output: the metadata read returns the
// length and no bytes, a slice returns exactly what was asked for from the row it names, and a slice of a row a later
// write replaced finds nothing.
func TestGetRunOutputMeta_AndReadRunOutputSlice_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunCompleted)).ID
	gen, total := int64(1), int64(26)
	takeCaptures(t, pg, run, 1)
	if _, err := pg.SaveFinalRunOutput(ctx, store.RunOutput{RunID: run, Output: []byte("abcdefghijklmnopqrstuvwxyz"), Source: "stdout", CaptureGen: &gen, TotalBytes: &total}); err != nil {
		t.Fatal(err)
	}
	meta, found, err := pg.GetRunOutputMeta(ctx, run)
	if err != nil || !found || meta.Output != nil || meta.OutputLen != 26 || meta.CapturedAt == nil || meta.CaptureGen == nil || *meta.TotalBytes != 26 {
		t.Fatalf("meta = %+v found %v (%v), want the length and offsets without the bytes", meta, found, err)
	}
	full, _, err := pg.GetRunOutput(ctx, run)
	if err != nil || string(full.Output) != "abcdefghijklmnopqrstuvwxyz" || full.OutputLen != 26 {
		t.Fatalf("full = %+v (%v)", full, err)
	}
	for _, tc := range []struct {
		from, limit int
		want        string
	}{{0, 5, "abcde"}, {10, 4, "klmn"}, {22, 100, "wxyz"}, {26, 5, ""}} {
		if b, ok, err := pg.ReadRunOutputSlice(ctx, run, *meta.CapturedAt, tc.from, tc.limit); err != nil || !ok || string(b) != tc.want {
			t.Fatalf("slice [%d,+%d) = %q found %v (%v), want %q", tc.from, tc.limit, b, ok, err, tc.want)
		}
	}
	if _, ok, err := pg.ReadRunOutputSlice(ctx, run, meta.CapturedAt.Add(time.Second), 0, 5); err != nil || ok {
		t.Fatalf("a slice of a revision that is not the row's = found %v (%v), want none", ok, err)
	}
}
