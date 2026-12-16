// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A seal keeps the first part it names: a repeat returns it unchanged, the output read carries it beside the
// row's parts read, an unseal removes it, and a recording erasure removes it with the recording's rows.
func TestPG_RecordingSealKeepsItsPartAndGoesWithTheRecording(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	id := persistRun(t, t.Context(), pool, newRun(types.RunCompleted)).ID

	if _, found, err := pg.RecordingSealedPart(t.Context(), id); err != nil || found {
		t.Fatalf("unsealed run reads a seal: %v %v", found, err)
	}
	if final, err := pg.SealRecording(t.Context(), id, 3); err != nil || final != 3 {
		t.Fatalf("seal at 3: %d %v", final, err)
	}
	if final, err := pg.SealRecording(t.Context(), id, 3); err != nil || final != 3 {
		t.Fatalf("repeat seal at 3: %d %v", final, err)
	}
	if final, err := pg.SealRecording(t.Context(), id, 5); err != nil || final != 3 {
		t.Fatalf("a later seal moved the part: %d %v", final, err)
	}

	row := recordingRow(id, "joined")
	parts := 2
	row.RecordingPartsRead = &parts
	if wrote, err := savedRecording(pg.SaveRecordingRunOutput(t.Context(), queuedRecordingClaim(t, pg, id), row, 0, "", 1<<20)); err != nil || !wrote {
		t.Fatalf("save recording row: %v %v", wrote, err)
	}
	got, found, err := pg.GetRunOutput(t.Context(), id)
	if err != nil || !found || got.RecordingPartsRead == nil || *got.RecordingPartsRead != 2 || got.SealedPart == nil || *got.SealedPart != 3 {
		t.Fatalf("read: %+v found=%v err=%v", got, found, err)
	}
	if got.FillsStdout {
		t.Fatal("a row that filled nothing reads as a stdout fill")
	}
	if _, err := pool.Exec(t.Context(), `UPDATE run_outputs SET fills_stdout=true WHERE run_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	meta, found, err := pg.GetRunOutputMeta(t.Context(), id)
	if err != nil || !found || meta.RecordingPartsRead == nil || *meta.RecordingPartsRead != 2 || meta.SealedPart == nil || *meta.SealedPart != 3 || !meta.FillsStdout {
		t.Fatalf("meta read: %+v found=%v err=%v", meta, found, err)
	}

	if err := pg.UnsealRecording(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if got, _, err := pg.GetRunOutput(t.Context(), id); err != nil || got.SealedPart != nil {
		t.Fatalf("unsealed read still names a seal: %+v %v", got, err)
	}
	if final, err := pg.SealRecording(t.Context(), id, 1); err != nil || final != 1 {
		t.Fatalf("seal after unseal: %d %v", final, err)
	}

	if _, err := pg.EraseRecordingRunOutputs(t.Context(), []uuid.UUID{id}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := pg.RecordingSealedPart(t.Context(), id); err != nil || found {
		t.Fatalf("erasure left the seal: %v %v", found, err)
	}
}
