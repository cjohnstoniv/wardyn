// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Live output chunks and the run_outputs row they owe, against a real Postgres: what reaches the tables
// is read with SQL. Guarded by WARDYN_TEST_PG (throwawayPGPool); skipped cleanly when unset.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// faultyOutputPG is the run-output store over Postgres as a server meets it before it stops: the first
// pending-row insert fails, as a dispatch-time insert does in a database blip, and every final write
// and claim refresh fails, so its retries reach nothing.
type faultyOutputPG struct {
	PG            store.PG
	pendingFailed atomic.Bool
}

func (f *faultyOutputPG) InsertPendingRunOutput(ctx context.Context, id uuid.UUID) error {
	if f.pendingFailed.CompareAndSwap(false, true) {
		return errors.New("postgres is down")
	}
	return f.PG.InsertPendingRunOutput(ctx, id)
}

func (f *faultyOutputPG) SaveFinalRunOutput(context.Context, store.RunOutput) (bool, error) {
	return false, errors.New("postgres is down")
}

func (f *faultyOutputPG) RefreshRunOutputClaim(context.Context, uuid.UUID) error {
	return errors.New("postgres is down")
}

// adoptsBeforeChunkSave is the run-output store over Postgres with an adoption that lands while a finaliser writes a
// row from the chunks: just before the gap write's transaction, a replica that took the run over makes its first
// recovered append, which replaces the chunks the finaliser meant to save.
type adoptsBeforeChunkSave struct {
	PG     store.PG
	landed atomic.Bool
}

func (a *adoptsBeforeChunkSave) SaveGapRunOutput(ctx context.Context, runID uuid.UUID, source, mine, scope string, limit int) (store.GapRow, error) {
	if a.landed.CompareAndSwap(false, true) {
		if _, err := a.PG.AppendRecoveredRunOutputChunk(ctx, runID, "adopting-replica", []byte("unsealed recovery bytes\n"), 0, 0, 1<<20, true); err != nil {
			return store.GapRowNone, err
		}
	}
	return a.PG.SaveGapRunOutput(ctx, runID, source, mine, scope, limit)
}

// appendsBeforeGap is the run-output store over Postgres with a launcher's chunk that commits once a finaliser has
// decided on a gap row, just before the gap write's transaction: where a separate read of the chunks would have
// found none.
type appendsBeforeGap struct {
	PG     store.PG
	landed atomic.Bool
}

func (a *appendsBeforeGap) SaveGapRunOutput(ctx context.Context, runID uuid.UUID, source, mine, scope string, limit int) (store.GapRow, error) {
	if a.landed.CompareAndSwap(false, true) {
		// The launcher's chunk is a write of the run's current capture (none here: a writer of no generation).
		gen, err := a.PG.RunOutputCaptureGen(ctx, runID)
		if err != nil {
			return store.GapRowNone, err
		}
		if _, err := a.PG.AppendRunOutputChunk(ctx, runID, "launching-replica", []byte("launcher bytes\n"), gen, 0, 1<<20); err != nil {
			return store.GapRowNone, err
		}
	}
	return a.PG.SaveGapRunOutput(ctx, runID, source, mine, scope, limit)
}

// fromChunksCount counts the lab's run.output.finalize rows that say the row came from the chunks, with reason.
func (l *maskLab) fromChunksCount(reason string) int {
	n := 0
	for _, ev := range l.recEvents("run.output.finalize") {
		if d := string(ev.Data); strings.Contains(d, `"from_chunks":true`) && strings.Contains(d, `"reason":"`+reason+`"`) {
			n++
		}
	}
	return n
}

// A launcher's chunk that commits after a finaliser decided on a gap row, and before the gap is written, is the row:
// the gap write reads the chunks in its own transaction, so it never deletes bytes it has not read.
func TestRunOutputPG_ChunkAppendedBeforeTheGapIsKept(t *testing.T) {
	l := newMaskLab(t)
	ctx := t.Context()
	a := l.replica()
	run := l.run()
	st := &appendsBeforeGap{PG: store.NewPG(l.pool)}
	if err := st.PG.InsertPendingRunOutput(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	a.srv.cfg.Store = overPG(st)

	a.srv.writeGapRow(ctx, overPG(st), run.ID, "replica_gone")
	if !st.landed.Load() {
		t.Fatal("setup: the finaliser never reached the gap write")
	}
	row, found, err := st.PG.GetRunOutput(ctx, run.ID)
	if err != nil || !found || row.CapturedAt == nil || string(row.Output) != "launcher bytes\n" || row.Source != "stdout" || !row.CaptureGap || !row.Incomplete {
		t.Fatalf("row = %+v found=%v err=%v, want the launcher's bytes as an incomplete stdout capture gap", row, found, err)
	}
	if n := l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run.ID); n != 0 {
		t.Fatalf("%d chunks outlived the row written from them", n)
	}
	if n := l.fromChunksCount("replica_gone"); n != 1 {
		t.Fatalf("run.output.finalize rows from the chunks with reason replica_gone = %d, want 1", n)
	}
}

// A finaliser that writes a gone launcher's chunks as the row, while an adoption replaces them, writes a plain gap:
// whose chunks they are is checked in the save's own transaction, so the recovery's unsealed bytes never become the
// row the terminal read serves.
func TestRunOutputPG_AdoptionDuringTheChunkSaveIsNeverTheRow(t *testing.T) {
	l := newMaskLab(t)
	ctx := t.Context()
	a := l.replica()
	run := l.run()
	st := &adoptsBeforeChunkSave{PG: store.NewPG(l.pool)}
	if _, err := st.PG.AppendRunOutputChunk(ctx, run.ID, "launching-replica", []byte("launcher bytes\n"), 0, 0, 1<<20); err != nil {
		t.Fatal(err)
	}
	a.srv.cfg.Store = overPG(st)

	a.srv.writeGapRow(ctx, overPG(st), run.ID, "replica_gone")
	if !st.landed.Load() {
		t.Fatal("setup: the finaliser never reached the chunk save")
	}
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND captured_at IS NOT NULL AND capture_gap AND octet_length(output) = 0`, run.ID); n != 1 {
		t.Fatalf("%d empty capture-gap rows, want the plain gap and none of the recovery's bytes", n)
	}
	if n := l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run.ID); n != 0 {
		t.Fatalf("%d chunks outlived the gap row", n)
	}
	l.endRunAgo(run.ID, "0 seconds")
	if code, _, body := l.readOutput(a, run.ID); strings.Contains(body, "unsealed recovery") {
		t.Fatalf("the terminal read = %d %s, served the recovery's unsealed bytes", code, body)
	}
	for _, ev := range l.rec.snapshot() {
		if ev.Action == "run.output.finalize" && ev.RunID != nil && *ev.RunID == run.ID && strings.Contains(string(ev.Data), "from_chunks") {
			t.Fatalf("an audit row says the row came from the chunks: %s", ev.Data)
		}
	}
}

// orphanChunks leaves runID as a server whose chunk append wrote no pending row left it after a failed
// dispatch-time insert: chunks holding b, and no run_outputs row at all.
func (l *maskLab) orphanChunks(runID uuid.UUID, b string) {
	l.t.Helper()
	ctx := context.Background()
	if _, err := store.NewPG(l.pool).AppendRunOutputChunk(ctx, runID, "older-server", []byte(b), 0, 0, 1<<20); err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.pool.Exec(ctx, `DELETE FROM run_outputs WHERE run_id=$1`, runID); err != nil {
		l.t.Fatal(err)
	}
}

// endRunAgo marks runID COMPLETED with its sandbox gone, ended ago (a Postgres interval).
func (l *maskLab) endRunAgo(runID uuid.UUID, ago string) {
	l.t.Helper()
	if _, err := l.pool.Exec(context.Background(),
		`UPDATE agent_runs SET state='COMPLETED', sandbox_ref='', ended_at = now() - $2::interval WHERE id=$1`, runID, ago); err != nil {
		l.t.Fatal(err)
	}
}

// The faults in a row: the dispatch-time pending insert fails, the chunks still land, the run ends and
// its teardown clears the sandbox, and every final write fails while the server's retries reach nothing,
// as when it stops. The chunks owe their row through all of it: the next server's sweep recovers the run
// from them (the sandbox is gone, so they are all that is left), and once the run is past the retention
// window the read returns nothing.
func TestRunOutputPG_ChunksOweTheirRowThroughEveryFault(t *testing.T) {
	l := newMaskLab(t)
	ctx := t.Context()
	a := l.replica()
	run := l.run()
	a.dispatch(t, run, "pg-secret-value-123")
	faulty := &faultyOutputPG{PG: store.NewPG(l.pool)}
	a.srv.cfg.Store = overPG(faulty)
	a.srv.runOutputRetryBaseOverride = time.Millisecond

	w := a.srv.openExecOutput(run, false)
	if !faulty.pendingFailed.Load() {
		t.Fatal("setup: no dispatch-time pending insert was made")
	}
	const printed = "printed before the faults\n"
	writeExecOutput(t, w, printed)
	haWait(t, 5*time.Second, "the chunks", func() bool { return l.storedChunks(run.ID) == printed })
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND captured_at IS NULL`, run.ID); n != 1 {
		t.Fatalf("%d pending rows beside the chunks, want the one their append wrote", n)
	}

	l.endRunAgo(run.ID, "0 seconds")
	a.srv.FinishRunOutput(ctx, run.ID)
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND captured_at IS NOT NULL`, run.ID); n != 0 {
		t.Fatal("setup: a final row was written although every final write failed")
	}

	b := l.replica()
	if _, err := l.pool.Exec(ctx, `UPDATE run_outputs SET claimed_at = now() - interval '10 minutes' WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if out, gap, incomplete, _ := l.storedRow(run.ID); out != printed || !gap || !incomplete {
		t.Fatalf("the recovered row = %q gap=%v incomplete=%v, want the chunks as an incomplete capture gap", out, gap, incomplete)
	}
	if n := l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run.ID); n != 0 {
		t.Fatalf("%d chunks outlived the row written from them", n)
	}

	b.srv.cfg.RunOutputRetention = 30 * 24 * time.Hour
	l.endRunAgo(run.ID, "40 days")
	if _, err := l.pool.Exec(ctx, `UPDATE run_outputs SET captured_at = now() - interval '35 days' WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if code, _, body := l.readOutput(b, run.ID); code != http.StatusGone || !strings.Contains(body, reasonRunOutputExpired) || strings.Contains(body, "printed before") {
		t.Fatalf("read past the window = %d %s, want 410 %s and nothing of the output", code, body, reasonRunOutputExpired)
	}
}

// Chunks a server left with no row are found and aged by the sweep without touching live output. A run
// that ended past the retention window reads 410 with none of its chunks, before the sweep and after it,
// and the sweep deletes them without writing a row; a run that ended inside the window gets the pending
// row it was owed, and once that row's claim is stale the next pass writes its row from the chunks; a
// live run's chunks are left as they are; an erased run keeps its tombstone and its 404.
func TestRunOutputPG_OrphanChunksAreAgedOrRecovered(t *testing.T) {
	l := newMaskLab(t)
	ctx := t.Context()
	a := l.replica()
	a.srv.cfg.RunOutputRetention = 30 * 24 * time.Hour
	expired, young, live, erased := l.run(), l.run(), l.run(), l.run()
	a.dispatch(t, young, "young-secret-value") // a run that was dispatched has its manifest, which a read of its chunks needs
	l.orphanChunks(expired.ID, "expired output\n")
	l.orphanChunks(young.ID, "young output\n")
	l.orphanChunks(live.ID, "live output\n")
	l.endRunAgo(expired.ID, "40 days")
	l.endRunAgo(young.ID, "1 day")
	if err := a.srv.EraseRunOutputs(ctx, []uuid.UUID{erased.ID}); err != nil {
		t.Fatal(err)
	}
	l.endRunAgo(erased.ID, "40 days")
	chunks := func(id uuid.UUID) int { return l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, id) }
	rows := func(id uuid.UUID) int { return l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1`, id) }
	expiredRead := func(when string) {
		t.Helper()
		if code, _, body := l.readOutput(a, expired.ID); code != http.StatusGone || !strings.Contains(body, reasonRunOutputExpired) || strings.Contains(body, "expired output") {
			t.Fatalf("read of the expired run %s = %d %s, want 410 %s and none of its chunks", when, code, body, reasonRunOutputExpired)
		}
	}

	expiredRead("before the sweep")
	if code, got, body := l.readOutput(a, young.ID); code != http.StatusOK || got.Output != "young output\n" {
		t.Fatalf("read of a run inside the window = %d %s, want its chunks", code, body)
	}

	if err := a.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if chunks(expired.ID) != 0 || rows(expired.ID) != 0 {
		t.Errorf("expired run: %d chunks, %d rows after the sweep; want both 0", chunks(expired.ID), rows(expired.ID))
	}
	expiredRead("after the sweep")
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND captured_at IS NULL`, young.ID); n != 1 || chunks(young.ID) == 0 {
		t.Errorf("run inside the window: %d pending rows, %d chunks; want the owed pending row and its chunks kept", n, chunks(young.ID))
	}
	if rows(live.ID) != 0 || chunks(live.ID) == 0 {
		t.Errorf("live run: %d rows, %d chunks; want its output untouched", rows(live.ID), chunks(live.ID))
	}
	if n := l.count(`SELECT count(*) FROM run_output_erasures WHERE run_id=$1`, erased.ID); n != 1 {
		t.Errorf("%d tombstones for the erased run, want it kept", n)
	}
	if code, _, body := l.readOutput(a, erased.ID); code != http.StatusNotFound || !strings.Contains(body, reasonRunOutputErased) {
		t.Errorf("read of the erased run = %d %s, want 404 %s", code, body, reasonRunOutputErased)
	}

	if _, err := l.pool.Exec(ctx, `UPDATE run_outputs SET claimed_at = now() - interval '10 minutes' WHERE run_id=$1`, young.ID); err != nil {
		t.Fatal(err)
	}
	if err := a.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if out, gap, incomplete, _ := l.storedRow(young.ID); out != "young output\n" || !gap || !incomplete || chunks(young.ID) != 0 {
		t.Errorf("run inside the window: row %q gap=%v incomplete=%v, %d chunks; want its chunks as an incomplete capture gap", out, gap, incomplete, chunks(young.ID))
	}
}
