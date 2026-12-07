// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func queuedRecordingClaim(t *testing.T, pg store.RunOutputStore, id uuid.UUID) store.RecordingOutputClaim {
	t.Helper()
	if err := pg.QueueRecordingRunOutput(t.Context(), id, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	c, ok, err := pg.ClaimRecordingRunOutput(t.Context(), id, 0, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %+v %v %v", c, ok, err)
	}
	return c
}

// savedRecording is SaveRecordingRunOutput's answer as whether it stored a row, for the call sites that ask only that.
func savedRecording(saved store.RecordingSaved, err error) (bool, error) {
	return saved != store.RecordingSavedNone, err
}

func recordingRow(id uuid.UUID, text string) store.RunOutput {
	return store.RunOutput{RunID: id, Source: "recording", Output: []byte(text), Incomplete: true}
}

func TestPG_RecordingOutputGenerationAndClaimFence(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
	old := queuedRecordingClaim(t, pg, id)
	if err := pg.QueueRecordingRunOutput(t.Context(), id, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := pg.ClaimRecordingRunOutput(t.Context(), id, 0, time.Minute); err != nil || ok {
		t.Fatalf("second upload started parallel read: %v %v", ok, err)
	}
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), old, recordingRow(id, "old"), 0, "run", 1<<20)); err != nil || wrote {
		t.Fatalf("stale generation wrote: %v %v", wrote, err)
	}
	current, ok, err := pg.ClaimRecordingRunOutput(t.Context(), id, 0, time.Minute)
	if err != nil || !ok || current.Generation <= old.Generation {
		t.Fatalf("new generation: %+v %v %v", current, ok, err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE run_output_recording_recovery SET claimed_at=now()-interval '2 minutes' WHERE run_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	successor, ok, err := pg.ClaimRecordingRunOutput(t.Context(), id, 0, time.Minute)
	if err != nil || !ok || successor.Generation != current.Generation || successor.Token == current.Token {
		t.Fatalf("takeover: %+v %v %v", successor, ok, err)
	}
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), current, recordingRow(id, "stale lease"), 0, "run", 1<<20)); err != nil || wrote {
		t.Fatalf("stale lease wrote: %v %v", wrote, err)
	}
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), successor, recordingRow(id, "latest"), 0, "run", 1<<20)); err != nil || !wrote {
		t.Fatalf("successor lost claim: %v %v", wrote, err)
	}
	row, found, err := pg.GetRunOutput(t.Context(), id)
	if err != nil || !found || string(row.Output) != "latest" || !row.Incomplete {
		t.Fatalf("stored %+v %v %v", row, found, err)
	}
	if pending, err := pg.ListPendingRecordingRunOutputs(t.Context(), time.Minute, 10); err != nil || len(pending) != 0 {
		t.Fatalf("completed backlog %v %v", pending, err)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE run_output_recording_recovery SET claimed_at=now()-interval '2 minutes' WHERE run_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueueRecordingRunOutput(t.Context(), id, 0, time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := pg.ClaimRecordingRunOutput(t.Context(), id, 0, time.Minute); err != nil || ok {
		t.Fatalf("finalization reread an unchanged good result: %v %v", ok, err)
	}
}

func TestPG_RecordingOutputCannotReplaceIndependentFinalOrLoseBetterRecording(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for _, source := range []string{"stdout", "pane_snapshot"} {
		id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
		claim := queuedRecordingClaim(t, pg, id)
		if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: source, Output: []byte("direct")}); err != nil {
			t.Fatal(err)
		}
		if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, recordingRow(id, "recorded"), 0, "run", 1<<20)); err != nil || wrote {
			t.Fatalf("replaced %s: %v %v", source, wrote, err)
		}
		if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: "stdout", Output: []byte("late finalizer")}); err != nil {
			t.Fatal(err)
		}
		row, _, err := pg.GetRunOutput(t.Context(), id)
		if err != nil || string(row.Output) != "direct" || row.Source != source {
			t.Fatalf("changed final row %+v %v", row, err)
		}
	}
	id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
	claim := queuedRecordingClaim(t, pg, id)
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, recordingRow(id, "kept recording"), 0, "run", 1<<20)); err != nil || !wrote {
		t.Fatalf("initial row: %v %v", wrote, err)
	}
	claim = queuedRecordingClaim(t, pg, id)
	gap := store.RunOutput{RunID: id, Source: "recording", CaptureGap: true}
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, gap, 0, "run", 1<<20)); err != nil || wrote {
		t.Fatalf("gap replaced prior result: %v %v", wrote, err)
	}
	if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: "stdout", Output: []byte("obsolete stdout")}); err != nil {
		t.Fatal(err)
	}
	if row, _, err := pg.GetRunOutput(t.Context(), id); err != nil || string(row.Output) != "kept recording" {
		t.Fatalf("kept row %+v %v", row, err)
	}
}

// Direct stdout that came out incomplete is filled from the recording only by a row of its mask scope that continues
// it (Continues, the digest of the stdout the recording's output was read to begin with) and holds more: a longer row
// that begins with it, or one truncated itself. A row that does not continue it, a shorter row, one of other bytes or
// of another scope, a gap, or any row over truncated stdout leaves it; a complete stdout that lands while the
// recording is read is never replaced; and a complete stdout that lands after the fill replaces the recording row, or
// a recording row read again over it, but never a recording row that filled no stdout.
func TestPG_RecordingOutputFillsIncompleteStdoutOnlyWithMore(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	stdout := []byte("before\n")
	sum := sha256.Sum256(stdout)
	other := sha256.Sum256([]byte("other\n"))
	row := func(text string, truncated bool, continues []byte) func(uuid.UUID) store.RunOutput {
		return func(id uuid.UUID) store.RunOutput {
			r := recordingRow(id, text)
			r.Truncated, r.Continues = truncated, continues
			return r
		}
	}
	long := strings.Repeat("the answer\n", 1<<10) // above the output limit given below: kept as its last 64 bytes
	for _, tc := range []struct {
		name                  string
		incomplete, truncated bool
		scope                 string
		row                   func(uuid.UUID) store.RunOutput
		want, source          string
	}{
		{"a recording that goes on", true, false, "", row("before\nthe answer\n", false, sum[:]), "before\nthe answer\n", "recording"},
		{"a truncated recording that continues it", true, false, "", row(long[len(long)-64:], true, sum[:]), long[len(long)-64:], "recording"},
		{"a truncated recording that does not", true, false, "", row(long[len(long)-64:], true, other[:]), "before\n", "stdout"},
		{"a truncated recording read to no stdout", true, false, "", row(long[len(long)-64:], true, nil), "before\n", "stdout"},
		{"a shorter recording", true, false, "", row("befo", false, sum[:]), "before\n", "stdout"},
		{"a recording of other bytes", true, false, "", row("other bytes, and more\n", false, sum[:]), "before\n", "stdout"},
		{"a recording of another mask scope", true, false, "run", row("before\nthe answer\n", false, sum[:]), "before\n", "stdout"},
		{"a recording gap", true, false, "", func(id uuid.UUID) store.RunOutput {
			return store.RunOutput{RunID: id, Source: "recording", CaptureGap: true, Incomplete: true}
		}, "before\n", "stdout"},
		{"truncated stdout", true, true, "", row("before\nthe answer\n", false, sum[:]), "before\n", "stdout"},
		{"complete stdout", false, false, "", row("before\nthe answer\n", false, sum[:]), "before\n", "stdout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
			claim := queuedRecordingClaim(t, pg, id)
			if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: "stdout", Output: stdout,
				Incomplete: tc.incomplete, Truncated: tc.truncated, MaskScope: tc.scope}); err != nil {
				t.Fatal(err)
			}
			if _, err := pg.SaveRecordingRunOutput(t.Context(), claim, tc.row(id), 0, "run", 64); err != nil {
				t.Fatal(err)
			}
			row, _, err := pg.GetRunOutput(t.Context(), id)
			if err != nil || string(row.Output) != tc.want || row.Source != tc.source {
				t.Fatalf("row %+v %v, want %q from %s", row, err, tc.want, tc.source)
			}
			if tc.source == "recording" && !row.Incomplete {
				t.Fatalf("row %+v, want a recording row incomplete", row)
			}
		})
	}
	t.Run("a complete capture after the fill", func(t *testing.T) {
		for _, scope := range []string{"", "run"} {
			id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
			claim := queuedRecordingClaim(t, pg, id)
			if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: "stdout", Output: stdout, Incomplete: true}); err != nil {
				t.Fatal(err)
			}
			if saved, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, row("before\nthe answer\n", false, sum[:])(id), 0, "run", 1<<20)); err != nil || !saved {
				t.Fatalf("fill: saved=%v err=%v", saved, err)
			}
			wctx, rep := store.WithReplacedIncomplete(t.Context())
			stored, err := pg.SaveFinalRunOutput(wctx, store.RunOutput{RunID: id, Source: "stdout", Output: []byte("before\nthe answer\n"), MaskScope: scope})
			got, _, gerr := pg.GetRunOutput(t.Context(), id)
			if replaces := scope == ""; err != nil || gerr != nil || stored != replaces || rep.Replaced != replaces ||
				(got.Source == "stdout") != replaces || got.Incomplete == replaces {
				t.Fatalf("scope %q: stored=%v replaced=%v err=%v, row %+v %v; want the complete row only over a recording row of its scope", scope, stored, rep.Replaced, err, got, gerr)
			}
		}
	})
	t.Run("a complete capture after a recording read again", func(t *testing.T) {
		for _, before := range []string{"a fill", "no row", "a stdout gap", "a pending row"} {
			id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
			claim := queuedRecordingClaim(t, pg, id)
			switch before {
			case "a fill":
				if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: "stdout", Output: stdout, Incomplete: true}); err != nil {
					t.Fatal(err)
				}
				if saved, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, row("before\nthe answer\n", false, sum[:])(id), 0, "run", 1<<20)); err != nil || !saved {
					t.Fatalf("fill: saved=%v err=%v", saved, err)
				}
				claim = queuedRecordingClaim(t, pg, id)
			case "a stdout gap":
				if gap, err := pg.SaveGapRunOutput(t.Context(), id, "stdout", "", "", 1<<20); err != nil || gap != store.GapRowEmpty {
					t.Fatalf("gap: %v %v", gap, err)
				}
			case "a pending row":
				// The recording is written over a row that was never captured: it filled no stdout, so no mark.
				if err := pg.InsertPendingRunOutput(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			if saved, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, recordingRow(id, "read again\n"), 0, "run", 1<<20)); err != nil || !saved {
				t.Fatalf("%s: recording saved=%v err=%v", before, saved, err)
			}
			wctx, rep := store.WithReplacedIncomplete(t.Context())
			stored, err := pg.SaveFinalRunOutput(wctx, store.RunOutput{RunID: id, Source: "stdout", Output: []byte("the whole answer\n")})
			got, _, gerr := pg.GetRunOutput(t.Context(), id)
			if replaces := before == "a fill"; err != nil || gerr != nil || stored != replaces || rep.Replaced != replaces ||
				(got.Source == "stdout") != replaces {
				t.Fatalf("after %s: stored=%v replaced=%v err=%v, row %+v %v; want the complete row only where a fill stood", before, stored, rep.Replaced, err, got, gerr)
			}
		}
	})
}

func TestPG_RecordingOutputErasureIsSourceSpecificAndSurvivesRetentionAndRunDeletion(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	run := persistRun(t, t.Context(), pool, newRun(types.RunCompleted))
	claim := queuedRecordingClaim(t, pg, run.ID)
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, recordingRow(run.ID, "recording"), 0, "run", 1<<20)); err != nil || !wrote {
		t.Fatalf("setup %v %v", wrote, err)
	}
	late := queuedRecordingClaim(t, pg, run.ID)
	ids := []uuid.UUID{run.ID, run.ID}
	for _, source := range []string{"stdout", "pane_snapshot"} {
		id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
		ids = append(ids, id)
		if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: source, Output: []byte(source)}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := pg.EraseRecordingRunOutputs(t.Context(), ids); err != nil || n != 1 {
		t.Fatalf("erased %d %v", n, err)
	}
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), late, recordingRow(run.ID, "open reader"), 0, "run", 1<<20)); !errors.Is(err, store.ErrRecordingOutputErased) || wrote {
		t.Fatalf("late read resurrected: %v %v", wrote, err)
	}
	if err := pg.QueueRecordingRunOutput(t.Context(), run.ID, 0, 0, true); !errors.Is(err, store.ErrRecordingOutputErased) {
		t.Fatalf("late queue: %v", err)
	}
	for _, id := range ids[2:] {
		row, found, err := pg.GetRunOutput(t.Context(), id)
		if err != nil || !found || !row.RecordingErased || string(row.Output) != row.Source {
			t.Fatalf("independent source erased: %+v %v %v", row, found, err)
		}
	}
	if _, err := pg.DeleteRunOutputsOlderThan(t.Context(), time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `DELETE FROM agent_runs WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.CreateRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	row, found, err := pg.GetRunOutput(t.Context(), run.ID)
	if err != nil || found || !row.RecordingErased {
		t.Fatalf("durable fence lost: %+v %v %v", row, found, err)
	}
	if _, ok, err := pg.ClaimRecordingRunOutput(t.Context(), run.ID, 0, 0); ok || !errors.Is(err, store.ErrRecordingOutputErased) {
		t.Fatalf("reused ID claim %v %v", ok, err)
	}
}

func TestPG_RecordingOutputRetentionAndGeneralErasureRecheckedAtCommit(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	for _, mode := range []string{"expired", "general erasure"} {
		id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
		claim := queuedRecordingClaim(t, pg, id)
		if mode == "expired" {
			if _, err := pool.Exec(t.Context(), `UPDATE agent_runs SET ended_at=now()-interval '2 days' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
		} else if err := pg.EraseRunOutputs(t.Context(), []uuid.UUID{id}); err != nil {
			t.Fatal(err)
		}
		wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), claim, recordingRow(id, "too late"), 24*time.Hour, "run", 1<<20))
		if wrote || mode == "expired" && err != nil || mode == "general erasure" && !errors.Is(err, store.ErrRunOutputErased) {
			t.Fatalf("%s wrote=%v err=%v", mode, wrote, err)
		}
		var n int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM run_outputs WHERE run_id=$1`, id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s kept %d %v", mode, n, err)
		}
		if ids, err := pg.ListPendingRecordingRunOutputs(t.Context(), time.Minute, 10); err != nil || len(ids) != 0 {
			t.Fatalf("%s still crowds the backlog: %v %v", mode, ids, err)
		}
	}
}

func TestPG_RecordingOutputOnlyTerminalBacklogIsBounded(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	live := persistRun(t, t.Context(), pool, newRun(types.RunRunning)).ID
	for _, state := range []types.RunState{types.RunCompleted, types.RunFailed} {
		id := persistRun(t, t.Context(), pool, newRun(state)).ID
		if err := pg.QueueRecordingRunOutput(t.Context(), id, 0, time.Minute, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.QueueRecordingRunOutput(t.Context(), live, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := pg.ClaimRecordingRunOutput(t.Context(), live, 0, time.Minute); err != nil || claimed {
		t.Fatalf("live capture claimed: %v %v", claimed, err)
	}
	ids, err := pg.ListPendingRecordingRunOutputs(t.Context(), time.Minute, 1)
	if err != nil || len(ids) != 1 || ids[0] == live {
		t.Fatalf("bounded terminal page %v %v", ids, err)
	}
}

// The stale-pending list takes its age in seconds, like the retention delete:
// Go prints a sub-millisecond duration in units a Postgres interval refuses.
func TestPG_RecordingOutputStalePendingAgeBelowAMillisecond(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	stale := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
	claimedLater := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID
	if _, err := pool.Exec(t.Context(), `INSERT INTO run_outputs (run_id, source, claimed_at)
		VALUES ($1, 'stdout', now() - interval '1 hour'), ($2, 'stdout', now() + interval '1 hour')`, stale, claimedLater); err != nil {
		t.Fatal(err)
	}
	ids, _, err := pg.ListStalePendingRunOutputs(t.Context(), 500*time.Microsecond, nil, 10)
	if err != nil || len(ids) != 1 || ids[0] != stale {
		t.Fatalf("stale pending at a 500-microsecond age = %v, %v; want only the row claimed an hour ago", ids, err)
	}
}

// A recording that gave no bytes, a capture gap or a valid cast with no output, never takes the place of the run's
// ordinary stdout: live chunks become the row, as a stdout gap, and a stdout gap already stored with bytes stays. A
// recording with bytes still wins, and with no stdout at all the empty recording is kept. Every claim completes.
func TestPG_RecordingEmptyOutcomeKeepsStdout(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	ctx := t.Context()
	const keep = 1 << 20
	chunk := func(t *testing.T, id uuid.UUID, b string) {
		t.Helper()
		if wrote, err := pg.AppendRunOutputChunk(ctx, id, "a", []byte(b), 0, 0, keep); err != nil || !wrote {
			t.Fatalf("append %q: %v %v", b, wrote, err)
		}
	}
	pending := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		if err := pg.InsertPendingRunOutput(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	stdoutGap := func(t *testing.T, id uuid.UUID, b string) {
		t.Helper()
		want := store.GapRowEmpty
		if b == "" {
			pending(t, id)
		} else {
			chunk(t, id, b)
			want = store.GapRowFromChunks
		}
		if res, err := pg.SaveGapRunOutput(ctx, id, "stdout", "", "run", keep); err != nil || res != want {
			t.Fatalf("stdout gap: %v %v, want %v", res, err, want)
		}
	}
	gap := func(id uuid.UUID) store.RunOutput {
		return store.RunOutput{RunID: id, Source: "recording", Incomplete: true, CaptureGap: true}
	}
	empty := func(id uuid.UUID) store.RunOutput {
		return store.RunOutput{RunID: id, Source: "recording", Incomplete: true}
	}
	withBytes := func(id uuid.UUID) store.RunOutput { return recordingRow(id, "r") }
	for _, tc := range []struct {
		name   string
		plant  func(t *testing.T, id uuid.UUID)
		row    func(id uuid.UUID) store.RunOutput
		want   store.RecordingSaved
		source string // the stored row's
		out    string
		isGap  bool
		chunks int
	}{
		{"chunks beat a recording gap", func(t *testing.T, id uuid.UUID) { chunk(t, id, "a1") }, gap,
			store.RecordingSavedChunks, "stdout", "a1", true, 0},
		{"chunks beat a recording with no bytes", func(t *testing.T, id uuid.UUID) { chunk(t, id, "a1") }, empty,
			store.RecordingSavedChunks, "stdout", "a1", true, 0},
		{"a recording with no bytes and no stdout is kept", pending, empty,
			store.RecordingSavedRow, "recording", "", false, 0},
		{"a recording gap with no stdout is kept", pending, gap,
			store.RecordingSavedRow, "recording", "", true, 0},
		{"an unsealed recovery is never the row", func(t *testing.T, id uuid.UUID) {
			if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, id, "b", []byte("b1"), 0, 0, keep, true); err != nil || !wrote {
				t.Fatalf("recovered append: %v %v", wrote, err)
			}
		}, gap, store.RecordingSavedRow, "recording", "", true, 0},
		{"stored stdout outlives a recording with no bytes", func(t *testing.T, id uuid.UUID) { stdoutGap(t, id, "a1") }, empty,
			store.RecordingSavedNone, "stdout", "a1", true, 0},
		{"a chunk under a final row is left alone", func(t *testing.T, id uuid.UUID) {
			stdoutGap(t, id, "a1")
			if _, err := pool.Exec(ctx, `INSERT INTO run_output_chunks (run_id, seq, replica, bytes_masked) VALUES ($1, 2, 'a', 'a2')`, id); err != nil {
				t.Fatal(err)
			}
		}, gap, store.RecordingSavedNone, "stdout", "a1", true, 1},
		{"an empty stdout gap gives way to a recording with no bytes", func(t *testing.T, id uuid.UUID) { stdoutGap(t, id, "") }, empty,
			store.RecordingSavedRow, "recording", "", false, 0},
		{"a recording with bytes replaces stored stdout", func(t *testing.T, id uuid.UUID) { stdoutGap(t, id, "a1") }, withBytes,
			store.RecordingSavedRow, "recording", "r", false, 0},
		{"a recording with bytes beats live chunks", func(t *testing.T, id uuid.UUID) { chunk(t, id, "a1") }, withBytes,
			store.RecordingSavedRow, "recording", "r", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := persistRun(t, ctx, pool, newRun(types.RunCompleted)).ID
			tc.plant(t, id)
			claim := queuedRecordingClaim(t, pg, id)
			if saved, err := pg.SaveRecordingRunOutput(ctx, claim, tc.row(id), 0, "run", keep); err != nil || saved != tc.want {
				t.Fatalf("SaveRecordingRunOutput = %v %v, want %v", saved, err, tc.want)
			}
			var source, scope string
			var out []byte
			var isGap, completed bool
			if err := pool.QueryRow(ctx, `SELECT o.source, COALESCE(o.mask_scope, ''), o.output, o.capture_gap,
				r.completed_generation = r.requested_generation FROM run_outputs o JOIN run_output_recording_recovery r USING (run_id)
				WHERE o.run_id = $1 AND o.captured_at IS NOT NULL`, id).Scan(&source, &scope, &out, &isGap, &completed); err != nil {
				t.Fatal(err)
			}
			if source != tc.source || string(out) != tc.out || isGap != tc.isGap || !completed {
				t.Fatalf("row %s %q gap=%v, claim completed %v; want %s %q gap=%v and the claim completed",
					source, out, isGap, completed, tc.source, tc.out, tc.isGap)
			}
			if tc.want == store.RecordingSavedChunks && scope != "run" {
				t.Fatalf("the chunks' row has mask scope %q, want run", scope)
			}
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_output_chunks WHERE run_id = $1`, id).Scan(&n); err != nil || n != tc.chunks {
				t.Fatalf("chunks = %d (%v), want %d", n, err, tc.chunks)
			}
		})
	}
}
