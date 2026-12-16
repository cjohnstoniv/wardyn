// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A seal moves only from the state the mover read, each move under a new epoch; the output read carries the epoch of a
// sealed recording beside the one the row was read under; an unseal opens the cast under a new epoch whatever it was;
// and a recording erasure removes the seal with the recording's rows.
func TestPG_RecordingSealMovesOnlyFromTheStateRead(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	ctx := t.Context()
	id := persistRun(t, ctx, pool, newRun(types.RunCompleted)).ID

	if _, found, err := pg.RecordingSeal(ctx, nil, id); err != nil || found {
		t.Fatalf("a run never sealed reads a seal: %v %v", found, err)
	}
	sealed, moved, err := pg.MoveRecordingSeal(ctx, nil, id, nil, 3)
	if err != nil || !moved || sealed.Part != 3 || sealed.Epoch == uuid.Nil {
		t.Fatalf("seal at 3: %+v %v %v", sealed, moved, err)
	}
	// A mover that read no seal, or a seal since replaced, writes nothing.
	if _, moved, err := pg.MoveRecordingSeal(ctx, nil, id, nil, 5); err != nil || moved {
		t.Fatalf("a second first seal moved: %v %v", moved, err)
	}
	stale := store.RecordingSeal{Part: 3, Epoch: uuid.New()}
	if _, moved, err := pg.MoveRecordingSeal(ctx, nil, id, &stale, 0); err != nil || moved {
		t.Fatalf("a move from a state never read moved: %v %v", moved, err)
	}
	if got, found, err := pg.RecordingSeal(ctx, nil, id); err != nil || !found || got != sealed {
		t.Fatalf("seal after the refused moves: %+v %v %v, want %+v", got, found, err, sealed)
	}

	row := recordingRow(id, "joined")
	row.ReadUnderSeal = &sealed.Epoch
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(ctx, queuedRecordingClaim(t, pg, id), row, 0, "", 1<<20)); err != nil || !wrote {
		t.Fatalf("save recording row: %v %v", wrote, err)
	}
	got, found, err := pg.GetRunOutput(ctx, id)
	if err != nil || !found || got.ReadUnderSeal == nil || *got.ReadUnderSeal != sealed.Epoch || got.Seal == nil || *got.Seal != sealed.Epoch {
		t.Fatalf("read: %+v found=%v err=%v", got, found, err)
	}
	if got.FillsStdout {
		t.Fatal("a row that filled nothing reads as a stdout fill")
	}
	if _, err := pool.Exec(ctx, `UPDATE run_outputs SET fills_stdout=true WHERE run_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	meta, found, err := pg.GetRunOutputMeta(ctx, id)
	if err != nil || !found || meta.ReadUnderSeal == nil || *meta.ReadUnderSeal != sealed.Epoch || meta.Seal == nil || !meta.FillsStdout {
		t.Fatalf("meta read: %+v found=%v err=%v", meta, found, err)
	}

	// Opened again (a late write's first part, as the upload guard moves it): the row's epoch no longer stands.
	opened, moved, err := pg.MoveRecordingSeal(ctx, nil, id, &sealed, 0)
	if err != nil || !moved || opened.Part != 0 || opened.Epoch == sealed.Epoch {
		t.Fatalf("open the sealed cast: %+v %v %v", opened, moved, err)
	}
	if got, _, err := pg.GetRunOutput(ctx, id); err != nil || got.Seal != nil {
		t.Fatalf("an open cast's read still names a seal: %+v %v", got, err)
	}
	resealed, moved, err := pg.MoveRecordingSeal(ctx, nil, id, &opened, 1)
	if err != nil || !moved || resealed.Part != 1 || resealed.Epoch == sealed.Epoch {
		t.Fatalf("seal the new cast: %+v %v %v", resealed, moved, err)
	}
	if got, _, err := pg.GetRunOutput(ctx, id); err != nil || got.Seal == nil || got.ReadUnderSeal == nil || *got.Seal == *got.ReadUnderSeal {
		t.Fatalf("a row read under the replaced seal matches the new one: %+v %v", got, err)
	}

	// A start opens the cast whatever its state, under a new epoch, and creates the state when there is none.
	if err := pg.UnsealRecording(ctx, nil, id); err != nil {
		t.Fatal(err)
	}
	if got, found, err := pg.RecordingSeal(ctx, nil, id); err != nil || !found || got.Part != 0 || got.Epoch == resealed.Epoch {
		t.Fatalf("after the start: %+v %v %v", got, found, err)
	}
	other := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if err := pg.UnsealRecording(ctx, nil, other); err != nil {
		t.Fatal(err)
	}
	if got, found, err := pg.RecordingSeal(ctx, nil, other); err != nil || !found || got.Part != 0 {
		t.Fatalf("a first start: %+v %v %v", got, found, err)
	}

	if _, err := pg.EraseRecordingRunOutputs(ctx, []uuid.UUID{id}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := pg.RecordingSeal(ctx, nil, id); err != nil || found {
		t.Fatalf("erasure left the seal: %v %v", found, err)
	}
}

// Read in a transaction, the seal row stays locked to its end: a start waits for the save that read it, then opens
// the cast over whatever that save left.
func TestPG_RecordingSealReadInATransactionHoldsTheRow(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	ctx := t.Context()
	id := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if err := pg.UnsealRecording(ctx, nil, id); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	open, found, err := pg.RecordingSeal(ctx, tx, id)
	if err != nil || !found {
		t.Fatalf("read in the transaction: %v %v", found, err)
	}
	started := make(chan error, 1)
	go func() { started <- pg.UnsealRecording(ctx, nil, id) }()
	sealed, moved, err := pg.MoveRecordingSeal(ctx, tx, id, &open, 2)
	if err != nil || !moved {
		t.Fatalf("seal in the transaction: %v %v", moved, err)
	}
	select {
	case err := <-started:
		t.Fatalf("the start did not wait for the transaction holding the seal: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if got, _, err := pg.RecordingSeal(ctx, nil, id); err != nil || got.Part != 0 || got.Epoch == sealed.Epoch {
		t.Fatalf("after the start: %+v %v", got, err)
	}
}
