// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// Capture generations and chunk offsets (migration 0459), against Postgres.

import (
	"context"
	"sync"
	"testing"

	"github.com/google/uuid"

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
	got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 2, 0, 1<<20)
	if len(got.Segments) != 1 || string(got.Segments[0].Bytes) != "XYZ" {
		t.Fatalf("gen 2 = %+v, want its bytes only", got)
	}
	if got, _ = pg.ReadRunOutputChunksFrom(ctx, run, 3, 0, 1<<20); got.Found {
		t.Fatalf("an unknown generation was found: %+v", got)
	}
	// A row with no generation after the capture's first chunk makes the read unaligned.
	if _, err := pg.AppendRunOutputChunk(ctx, run, "r", []byte("old"), 0, 0, 1<<20); err != nil {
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

// A gap row built from chunks carries offsets only for a consecutive suffix of the current capture.
func TestReadGapChunks_AlignmentOnlyForConsecutiveCurrentSuffix_pg(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	type chunk struct {
		gen, start int64
		b          string
	}
	for name, tc := range map[string]struct {
		chunks    []chunk
		current   int64
		aligned   bool
		wantTotal int64
	}{
		"contiguous current":     {[]chunk{{1, 0, "aa"}, {1, 2, "bb"}}, 1, true, 4},
		"mixed generations":      {[]chunk{{1, 0, "aa"}, {2, 2, "bb"}}, 2, false, 0},
		"interior drop":          {[]chunk{{1, 0, "aa"}, {1, 5, "bb"}}, 1, false, 0},
		"a NULL row":             {[]chunk{{1, 0, "aa"}, {0, 0, "bb"}}, 1, false, 0},
		"older rows still there": {[]chunk{{1, 0, "aa"}, {1, 2, "bb"}}, 2, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			run := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
			for _, c := range tc.chunks {
				takeCaptures(t, pg, run, c.gen)
				if _, err := pg.AppendRunOutputChunk(ctx, run, "gone", []byte(c.b), c.gen, c.start, 1<<20); err != nil {
					t.Fatal(err)
				}
			}
			takeCaptures(t, pg, run, tc.current)
			if _, err := pg.SaveGapRunOutput(ctx, run, "stdout", "", "run", 1<<20); err != nil {
				t.Fatal(err)
			}
			row, _, err := pg.GetRunOutput(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			if got := row.CaptureGen != nil && row.TotalBytes != nil && *row.TotalBytes == tc.wantTotal; got != tc.aligned {
				t.Fatalf("row offsets = %v / %v, want aligned=%v at %d", row.CaptureGen, row.TotalBytes, tc.aligned, tc.wantTotal)
			}
			if !tc.aligned && (row.CaptureGen != nil || row.TotalBytes != nil) {
				t.Fatalf("an unaligned row kept offsets: %v / %v", row.CaptureGen, row.TotalBytes)
			}
		})
	}
}
