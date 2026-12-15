// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPersonErasureReachesADeletedRunsRecordingPG: the run history retention sweep deletes a run and keeps its
// recording. Erasing the run's creator still deletes that recording, found through the run's tombstone, as well
// as the recording of a run still kept, and then blanks the tombstone's creator while its unit stays.
func TestPersonErasureReachesADeletedRunsRecordingPG(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	dir := t.TempDir()
	fs, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{Store: pg, RecordingStore: fs})

	const person = "erase-me@example.com"
	unit := uuid.New()
	// A run insert refuses an unknown unit id, one with no governance_units row (runUnitFence).
	if _, err := pg.UpsertGovernanceUnit(ctx, types.GovernanceUnit{ID: unit, Name: "erasure-unit", Ceiling: govProfileSpec()}); err != nil {
		t.Fatalf("seed unit: %v", err)
	}
	mk := func(daysAgo int) uuid.UUID {
		t.Helper()
		now := time.Now().UTC()
		id := uuid.New()
		if _, err := pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: person, UnitID: &unit,
			Agent: "claude-code", Repo: "octocat/Hello-World", Task: "erasure", ConfinementClass: types.CC2, State: types.RunRunning,
			SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
			t.Fatalf("create run: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', sandbox_ref = '', ended_at = now() - make_interval(days => $2) WHERE id = $1`,
			id, daysAgo); err != nil {
			t.Fatal(err)
		}
		saveOutputCast(t, fs, id, `{"version":2}`+"\n")
		return id
	}
	gone, kept := mk(40), mk(1)
	if n, err := pg.DeleteExpiredRuns(ctx, 30*24*time.Hour, 100); err != nil || n != 1 {
		t.Fatalf("DeleteExpiredRuns = %d, %v; want 1", n, err)
	}

	detail, err := srv.eraseRecordingsOf(ctx, person)
	if err != nil {
		t.Fatalf("eraseRecordingsOf: %v", err)
	}
	got, _ := detail.(map[string]any)
	if got["recordings"] != 2 || got["tombstoned_runs"] != 1 || got["runs_fenced"] != 2 {
		t.Fatalf("erasure detail = %v, want 2 recordings, 1 tombstoned run, 2 runs fenced", detail)
	}
	// An erased run answers ErrErased (its fence, recording.Store), and no cast or log of its recording is left: the
	// fence would answer the same over one that survived. Its lock file is an empty control file and stays.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{gone, kept} {
		if _, err := fs.OpenCast(ctx, id.String()); !errors.Is(err, recording.ErrErased) {
			t.Errorf("run %s's recording after the erasure: %v, want erased", id, err)
		}
		for _, e := range entries {
			if ext := filepath.Ext(e.Name()); strings.HasPrefix(e.Name(), id.String()) && (ext == ".cast" || ext == ".log") {
				t.Errorf("run %s's recording file %s survived the erasure", id, e.Name())
			}
		}
	}
	var by string
	var gotUnit *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT created_by, unit_id FROM run_history_tombstones WHERE run_id = $1`, gone).Scan(&by, &gotUnit); err != nil ||
		by != "" || gotUnit == nil || *gotUnit != unit {
		t.Fatalf("tombstone after the erasure = %q, unit %v, %v; want no creator and the unit kept", by, gotUnit, err)
	}
}

// midPassRetentionStore is PG whose person run list is followed at once by afterList, as a retention sweep that
// commits during the erasure pass would follow it.
type midPassRetentionStore struct {
	PG        store.PG
	afterList func()
}

func (s midPassRetentionStore) PersonRunIDs(ctx context.Context, createdBy string) (kept, deleted []uuid.UUID, err error) {
	kept, deleted, err = s.PG.PersonRunIDs(ctx, createdBy)
	if err == nil && s.afterList != nil {
		s.afterList()
	}
	return kept, deleted, err
}

// TestPersonErasureBlanksARunTombstonedMidPassPG: a run the erasure listed as kept, which the retention sweep deletes
// before the pass ends, still has its creator blanked on the tombstone the sweep wrote, and the detail counts it.
func TestPersonErasureBlanksARunTombstonedMidPassPG(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	dir := t.TempDir()
	fs, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const person = "erase-me@example.com"
	now := time.Now().UTC()
	id := uuid.New()
	if _, err := pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: person,
		Agent: "claude-code", Repo: "octocat/Hello-World", Task: "erasure", ConfinementClass: types.CC2, State: types.RunRunning,
		SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', sandbox_ref = '', ended_at = now() - interval '1 day' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	saveOutputCast(t, fs, id, `{"version":2}`+"\n")
	sweep := func() {
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET ended_at = now() - interval '40 days' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if n, err := pg.DeleteExpiredRuns(ctx, 30*24*time.Hour, 100); err != nil || n != 1 {
			t.Fatalf("DeleteExpiredRuns during the pass = %d, %v; want 1", n, err)
		}
	}
	srv := New(Config{Store: overPG(midPassRetentionStore{PG: pg, afterList: sweep}), RecordingStore: fs})
	detail, err := srv.eraseRecordingsOf(ctx, person)
	if err != nil {
		t.Fatalf("eraseRecordingsOf: %v", err)
	}
	if got, _ := detail.(map[string]any); got["runs_fenced"] != 1 || got["tombstoned_runs"] != 1 {
		t.Fatalf("erasure detail = %v, want 1 run fenced and its tombstone blanked", detail)
	}
	var by string
	if err := pool.QueryRow(ctx, `SELECT created_by FROM run_history_tombstones WHERE run_id = $1`, id).Scan(&by); err != nil || by != "" {
		t.Fatalf("the tombstone the sweep wrote mid-pass names %q (%v), want no creator", by, err)
	}
}

// failingRunsDeleter is an FSStore whose DeleteRuns fails before it touches the directory, as a filesystem that cannot
// even open its root fails.
type failingRunsDeleter struct{ *recording.FSStore }

func (failingRunsDeleter) DeleteRuns(context.Context, []string) (int, error) {
	return 0, errors.New("recording root unavailable")
}

// TestPersonErasureRetryAfterFailedDeletionAndRetentionPG: an erasure marks a kept run's recording erased, then the
// filesystem deletion fails before it removes anything. The run history retention sweep then deletes the run. A
// retry of the erasure still finds the run through its tombstone, deletes the cast, and only then blanks the
// tombstone's creator.
func TestPersonErasureRetryAfterFailedDeletionAndRetentionPG(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	dir := t.TempDir()
	fs, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const person = "erase-me@example.com"
	now := time.Now().UTC()
	id := uuid.New()
	if _, err := pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: person,
		Agent: "claude-code", Repo: "octocat/Hello-World", Task: "erasure", ConfinementClass: types.CC2, State: types.RunRunning,
		SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', sandbox_ref = '', ended_at = now() - interval '1 day' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	saveOutputCast(t, fs, id, `{"version":2}`+"\n")

	failed := New(Config{Store: pg, RecordingStore: failingRunsDeleter{fs}})
	if _, err := failed.eraseRecordingsOf(ctx, person); err == nil {
		t.Fatal("eraseRecordingsOf with a failing recording store succeeded, want its error")
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET ended_at = now() - interval '40 days' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := pg.DeleteExpiredRuns(ctx, 30*24*time.Hour, 100); err != nil || n != 1 {
		t.Fatalf("DeleteExpiredRuns after the failed pass = %d, %v; want 1", n, err)
	}

	detail, err := New(Config{Store: pg, RecordingStore: fs}).eraseRecordingsOf(ctx, person)
	if err != nil {
		t.Fatalf("eraseRecordingsOf retry: %v", err)
	}
	if got, _ := detail.(map[string]any); got["recordings"] != 1 || got["runs_fenced"] != 1 || got["tombstoned_runs"] != 1 {
		t.Fatalf("retry detail = %v, want 1 recording, 1 run fenced and its tombstone blanked", detail)
	}
	if _, err := fs.OpenCast(ctx, id.String()); !errors.Is(err, recording.ErrErased) {
		t.Errorf("the recording after the retry: %v, want erased", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); strings.HasPrefix(e.Name(), id.String()) && (ext == ".cast" || ext == ".log") {
			t.Errorf("recording file %s survived the retry", e.Name())
		}
	}
	var by string
	if err := pool.QueryRow(ctx, `SELECT created_by FROM run_history_tombstones WHERE run_id = $1`, id).Scan(&by); err != nil || by != "" {
		t.Fatalf("tombstone after the retry names %q (%v), want no creator", by, err)
	}
	var owed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM recording_erasure_pending WHERE run_id = $1`, id).Scan(&owed); err != nil || owed != 0 {
		t.Fatalf("deletion still owed after the retry: %d rows, %v; want none", owed, err)
	}
}

// TestPersonErasureRetryAfterPreUpgradeFailedDeletionPG: an older release fenced a kept run's recording and its
// filesystem deletion then failed, leaving the cast and no record of the deletion owed. The upgrade's migration
// (0711) takes that fence as owed, so the retention sweep that follows keeps the creator on the run's tombstone and a
// retry of the erasure deletes the cast, then blanks it. A fence key that is no kept run's id gets no row.
func TestPersonErasureRetryAfterPreUpgradeFailedDeletionPG(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	upgrade, err := os.ReadFile("../db/migrations/0711_recording_erasure_pending.sql")
	if err != nil {
		t.Fatal(err)
	}
	// The database as an older release left it: no record of a deletion owed.
	if _, err := pool.Exec(ctx, `DROP TABLE recording_erasure_pending`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fs, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const person = "erase-me@example.com"
	now := time.Now().UTC()
	id := uuid.New()
	if _, err := pg.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: person,
		Agent: "claude-code", Repo: "octocat/Hello-World", Task: "erasure", ConfinementClass: types.CC2, State: types.RunRunning,
		SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(), RunnerTarget: "docker"}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = 'COMPLETED', sandbox_ref = '', ended_at = now() - interval '1 day' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	saveOutputCast(t, fs, id, `{"version":2}`+"\n")
	// The older release's erasure committed the fence, then its deletion failed: the cast stays. Beside it, fences
	// whose key is no kept run: a run already gone, and a key that is no run id.
	if _, err := pool.Exec(ctx, `INSERT INTO recording_erasures (run_id) VALUES ($1), ($2), ('not-a-run-id')`, id.String(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, string(upgrade)); err != nil {
		t.Fatalf("migration 0711 over an older database: %v", err)
	}
	var owed []uuid.UUID
	rows, err := pool.Query(ctx, `SELECT run_id FROM recording_erasure_pending`)
	if err != nil {
		t.Fatal(err)
	}
	if owed, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil || len(owed) != 1 || owed[0] != id {
		t.Fatalf("deletions owed after the migration = %v, %v; want only the kept run %s", owed, err, id)
	}

	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET ended_at = now() - interval '40 days' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := pg.DeleteExpiredRuns(ctx, 30*24*time.Hour, 100); err != nil || n != 1 {
		t.Fatalf("DeleteExpiredRuns after the upgrade = %d, %v; want 1", n, err)
	}
	var by string
	if err := pool.QueryRow(ctx, `SELECT created_by FROM run_history_tombstones WHERE run_id = $1`, id).Scan(&by); err != nil || by != person {
		t.Fatalf("tombstone before the retry names %q (%v), want %q: the deletion is still owed", by, err, person)
	}

	detail, err := New(Config{Store: pg, RecordingStore: fs}).eraseRecordingsOf(ctx, person)
	if err != nil {
		t.Fatalf("eraseRecordingsOf retry: %v", err)
	}
	if got, _ := detail.(map[string]any); got["recordings"] != 1 || got["runs_fenced"] != 1 || got["tombstoned_runs"] != 1 {
		t.Fatalf("retry detail = %v, want 1 recording, 1 run fenced and its tombstone blanked", detail)
	}
	if _, err := fs.OpenCast(ctx, id.String()); !errors.Is(err, recording.ErrErased) {
		t.Errorf("the recording after the retry: %v, want erased", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); strings.HasPrefix(e.Name(), id.String()) && (ext == ".cast" || ext == ".log") {
			t.Errorf("recording file %s survived the retry", e.Name())
		}
	}
	if err := pool.QueryRow(ctx, `SELECT created_by FROM run_history_tombstones WHERE run_id = $1`, id).Scan(&by); err != nil || by != "" {
		t.Fatalf("tombstone after the retry names %q (%v), want no creator", by, err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM recording_erasure_pending`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("deletions still owed after the retry: %d, %v; want none", left, err)
	}
}
