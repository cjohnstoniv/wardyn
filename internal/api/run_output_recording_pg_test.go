// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/erasure"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func (l *maskLab) recordingReplica() replica {
	l.t.Helper()
	rp := l.replica()
	rp.srv.cfg.Runner = &outputRunner{fakeRunner: &fakeRunner{execOutputUncaptured: true}}
	rp.srv.cfg.RecordingStore = recording.NewPGStore(l.pool)
	return rp
}

func (l *maskLab) recordingRunEnded(run types.AgentRun) types.AgentRun {
	l.t.Helper()
	if _, err := l.pool.Exec(l.t.Context(), `UPDATE agent_runs SET state='COMPLETED', ended_at=now(), updated_at=now() WHERE id=$1`, run.ID); err != nil {
		l.t.Fatal(err)
	}
	r, err := store.NewPG(l.pool).GetRun(l.t.Context(), run.ID)
	if err != nil {
		l.t.Fatal(err)
	}
	return r
}

func TestRecordingOutputPG_CommittedUploadRestartAndSingleConnection(t *testing.T) {
	lab := newMaskLab(t)
	cfg := lab.pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	l := *lab
	l.pool = one
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "split-pg-secret-value")
	cast := partsHeader + `[0,"o","before split-pg-"]` + "\n" + `[1,"o","secret-value after\n"]` + "\n"
	if w := l.upload(a, run, cast); w.Code != http.StatusNoContent {
		t.Fatalf("live upload %d %s", w.Code, w.Body)
	}
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1 AND requested_generation>completed_generation`, run.ID) != 1 {
		t.Fatal("acknowledged upload has no durable work")
	}
	if l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1`, run.ID) != 0 {
		t.Fatal("live recording was mislabeled as final stdout")
	}
	run = l.recordingRunEnded(run)
	// No original process participates: the elected sweep finds durable work.
	b := l.recordingReplica()
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, final := l.storedOutput(run.ID)
	if string(raw) != "before <secret-hidden> after\n" || !final {
		t.Fatalf("unmasked/incomplete column %q final=%v", raw, final)
	}
	if _, err := l.pool.Exec(t.Context(), `DELETE FROM run_mask_manifest WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	c := l.recordingReplica()
	c.srv.cfg.RecordingStore = nil
	if code, got, body := l.readOutput(c, run.ID); code != http.StatusOK || got.Source != recordingOutputSource || got.Output != string(raw) || !got.Complete || !got.Incomplete || got.MaskScope != "run" {
		t.Fatalf("fresh/off backend read %d %s", code, body)
	}
}

type failRecordingQueue struct{ PG store.PG }

func (failRecordingQueue) QueueRecordingRunOutput(context.Context, uuid.UUID, time.Duration, time.Duration, bool) error {
	return errors.New("output work commit unavailable")
}

func TestRecordingOutputPG_UploadReceiptRequiresDurableWorkAndReadRepairsGap(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "receipt-secret-value")
	run = l.recordingRunEnded(run)
	a.srv.cfg.Store = overPG(failRecordingQueue{PG: store.NewPG(l.pool)})
	if w := l.upload(a, run, partsHeader+`[0,"o","kept receipt-secret-value\n"]`+"\n"); w.Code != http.StatusInternalServerError {
		t.Fatalf("work failure was acknowledged: %d %s", w.Code, w.Body)
	}
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1`, run.ID) != 0 {
		t.Fatal("work unexpectedly committed")
	}
	rc, err := a.srv.cfg.RecordingStore.OpenCast(t.Context(), run.ID.String())
	if err != nil {
		t.Fatalf("source must already be committed: %v", err)
	}
	_ = rc.Close()
	b := l.recordingReplica()
	if code, got, body := l.readOutput(b, run.ID); code != http.StatusOK || got.Output != "kept <secret-hidden>\n" {
		t.Fatalf("authorized read repair %d %s", code, body)
	}
	// A failed source save never claims it left durable recovery work.
	other := l.run()
	b.dispatch(t, other, "other-secret-value")
	b.srv.cfg.RecordingStore = &fakeRecordingStore{saveErr: errors.New("source failed")}
	if w := l.upload(b, other, partsHeader); w.Code != http.StatusInternalServerError {
		t.Fatalf("source failure %d %s", w.Code, w.Body)
	}
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1`, other.ID) != 0 {
		t.Fatal("failed upload queued recovery")
	}
}

type heldRecordingCommit struct {
	PG             store.PG
	ready, release chan struct{}
	once           sync.Once
}

func (s *heldRecordingCommit) SaveRecordingRunOutput(ctx context.Context, claim store.RecordingOutputClaim, row store.RunOutput, retention time.Duration, scope string, limit int) (store.RecordingSaved, error) {
	s.once.Do(func() { close(s.ready) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return store.RecordingSavedNone, ctx.Err()
	}
	return s.PG.SaveRecordingRunOutput(ctx, claim, row, retention, scope, limit)
}

func awaitRecordingSignal(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("recording recovery did not reach the test barrier")
	}
}

func TestRecordingOutputPG_ErasureAndRetentionFenceAlreadyDecodedBytes(t *testing.T) {
	for _, mode := range []string{"recordings", "recordings disabled", "general output", "mask fence", "retention"} {
		t.Run(mode, func(t *testing.T) {
			l := newMaskLab(t)
			a, b := l.recordingReplica(), l.recordingReplica()
			run := l.run()
			a.dispatch(t, run, "fence-secret-value")
			run = l.recordingRunEnded(run)
			saveOutputCast(t, a.srv.cfg.RecordingStore, run.ID, partsHeader+`[0,"o","fence-secret-value kept\n"]`+"\n")
			gate := &heldRecordingCommit{PG: store.NewPG(l.pool), ready: make(chan struct{}), release: make(chan struct{})}
			a.srv.cfg.Store = overPG(gate)
			a.srv.cfg.RunOutputRetention = 24 * time.Hour
			done := make(chan struct{})
			go func() { defer close(done); a.srv.FinishRunOutput(t.Context(), run.ID) }()
			awaitRecordingSignal(t, gate.ready)
			switch mode {
			case "recordings", "recordings disabled":
				if mode == "recordings disabled" {
					b.srv.cfg.RecordingStore = nil
					b.srv.cfg.RunOutputPersistOff = true
					b.srv.cfg.ExecOutputTailOff = true
				}
				if _, err := b.srv.eraseRecordingsOf(t.Context(), maskOwner); err != nil {
					t.Fatal(err)
				}
			case "general output":
				if err := b.srv.EraseRunOutputs(t.Context(), []uuid.UUID{run.ID}); err != nil {
					t.Fatal(err)
				}
			case "mask fence":
				if _, err := b.srv.cfg.MaskManifests.FenceSubject(t.Context(), maskOwner); err != nil {
					t.Fatal(err)
				}
			case "retention":
				if _, err := l.pool.Exec(t.Context(), `UPDATE agent_runs SET ended_at=now()-interval '2 days' WHERE id=$1`, run.ID); err != nil {
					t.Fatal(err)
				}
			}
			close(gate.release)
			awaitRecordingSignal(t, done)
			if mode == "mask fence" {
				out, gap, incomplete, scope := l.storedRow(run.ID)
				if out != "" || !gap || !incomplete || scope != nil {
					t.Fatalf("mask fence row %q gap=%v incomplete=%v scope=%v", out, gap, incomplete, scope)
				}
			} else if l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1`, run.ID) != 0 {
				t.Fatal("decoded bytes persisted after fence/expiry")
			}
			if strings.HasPrefix(mode, "recordings") && l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1 AND erased_at IS NOT NULL`, run.ID) != 1 {
				t.Fatal("source fence missing")
			}
		})
	}
}

func TestRecordingOutputPG_UncoveredNeverReadsSource(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.recordingRunEnded(l.run())
	spy := &outputRecordingStore{Store: a.srv.cfg.RecordingStore, open: func(context.Context, string) (io.ReadCloser, error) {
		t.Error("uncovered recovery touched source")
		return nil, recording.ErrNotFound
	}}
	a.srv.cfg.RecordingStore = spy
	a.srv.FinishRunOutput(t.Context(), run.ID)
	out, gap, incomplete, scope := l.storedRow(run.ID)
	if out != "" || !gap || !incomplete || scope != nil || spy.opens.Load() != 0 {
		t.Fatalf("uncovered row %q gap=%v incomplete=%v scope=%v", out, gap, incomplete, scope)
	}
}

func TestRecordingOutputPG_BackendChangesDoNotWidenErasureClaims(t *testing.T) {
	for _, backend := range []string{"off", "reconfigured", "unsupported"} {
		t.Run(backend, func(t *testing.T) {
			l := newMaskLab(t)
			a := l.recordingReplica()
			fs, err := recording.NewFSStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a.srv.cfg.RecordingStore = fs
			run := l.run()
			a.dispatch(t, run)
			run = l.recordingRunEnded(run)
			saveOutputCast(t, fs, run.ID, partsHeader+`[0,"o","old backend marker"]`+"\n")
			a.srv.FinishRunOutput(t.Context(), run.ID)
			pg := store.NewPG(l.pool)
			independent := map[uuid.UUID]string{}
			for _, source := range []string{"stdout", paneSnapshotSource} {
				id := l.run().ID
				independent[id] = source
				if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: id, Source: source, Output: []byte(source)}); err != nil {
					t.Fatal(err)
				}
			}
			b := l.recordingReplica()
			switch backend {
			case "off":
				b.srv.cfg.RecordingStore = nil
				b.srv.cfg.RunOutputPersistOff = true
				b.srv.cfg.ExecOutputTailOff = true
			case "unsupported":
				b.srv.cfg.RecordingStore = &fakeRecordingStore{}
			}
			detail, err := b.srv.eraseRecordingsOf(t.Context(), maskOwner)
			if backend == "unsupported" {
				if !errors.Is(err, erasure.ErrNotAvailable) {
					t.Fatalf("unsupported backend claimed erasure: %v", err)
				}
			} else if err != nil || detail.(map[string]any)["recordings"] != 0 {
				t.Fatalf("claimed old backend erasure: %v %v", detail, err)
			}
			if row, found, err := pg.GetRunOutput(t.Context(), run.ID); err != nil || found || !row.RecordingErased {
				t.Fatalf("derived copy still present: %+v %v %v", row, found, err)
			}
			for id, source := range independent {
				if row, found, err := pg.GetRunOutput(t.Context(), id); err != nil || !found || row.Source != source || string(row.Output) != source {
					t.Fatalf("independent output changed: %+v %v %v", row, found, err)
				}
			}
			rc, err := fs.OpenCast(t.Context(), run.ID.String())
			if err != nil {
				t.Fatalf("disconnected backend was claimed/deleted: %v", err)
			}
			_ = rc.Close()
		})
	}
}

func TestRecordingOutputPG_FreshnessLostBetweenPartsDropsWholeResult(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "part-boundary-secret-value")
	run = l.recordingRunEnded(run)
	source := a.srv.cfg.RecordingStore
	// The next event forces a full masked batch before part 2 loses freshness.
	saveOutputCast(t, source, run.ID, partsHeader+`[0,"o","`+strings.Repeat("x", maskPipeMax)+`"]`+"\n"+
		`[1,"o","part-boundary-"]`+"\n")
	if err := source.SaveCastNamed(t.Context(), run.ID.String(), recording.PartSuffix(2), strings.NewReader(partsHeader+`[1,"o","secret-value"]`+"\n")); err != nil {
		t.Fatal(err)
	}
	maskPool, err := pgxpool.NewWithConfig(t.Context(), l.pool.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(maskPool.Close)
	b := l.replicaMasking(maskPool)
	b.srv.cfg.Runner = a.srv.cfg.Runner
	opened, release := make(chan struct{}), make(chan struct{})
	b.srv.cfg.RecordingStore = &outputRecordingStore{Store: source, open: func(ctx context.Context, key string) (io.ReadCloser, error) {
		rc, err := source.OpenCast(ctx, key)
		if key == recording.CastKey(run.ID.String(), recording.PartSuffix(2)) && err == nil {
			close(opened)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return rc, err
	}}
	done := make(chan struct{})
	go func() { defer close(done); b.srv.FinishRunOutput(t.Context(), run.ID) }()
	awaitRecordingSignal(t, opened)
	maskPool.Close()
	close(release)
	awaitRecordingSignal(t, done)
	out, gap, incomplete, scope := l.storedRow(run.ID)
	if out != "" || !gap || !incomplete || scope != nil {
		t.Fatalf("lost freshness kept %q gap=%v incomplete=%v scope=%v", out, gap, incomplete, scope)
	}
}

// The receipt says the cast is kept. Whether its output is owed is the runner's
// to say, and a runner that cannot be asked fails no upload and queues nothing:
// the run's end asks again.
func TestRecordingOutputPG_UploadReceiptDoesNotNeedRunnerCapabilities(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "caps-secret-value")
	a.srv.cfg.Runner = &outputRunner{fakeRunner: &fakeRunner{capsErr: errors.New("substrate unreachable")}}
	if w := l.upload(a, run, partsHeader+`[0,"o","kept caps-secret-value\n"]`+"\n"); w.Code != http.StatusNoContent {
		t.Fatalf("a stored cast was refused its receipt: %d %s", w.Code, w.Body)
	}
	if evs := l.recEvents("recording.upload"); len(evs) != 1 || evs[0].Outcome != "success" {
		t.Fatalf("upload audit = %+v, want one success", evs)
	}
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1`, run.ID) != 0 {
		t.Fatal("an unreadable capability queued recovery that may not be owed")
	}
	run = l.recordingRunEnded(run)
	b := l.recordingReplica()
	b.srv.FinishRunOutput(t.Context(), run.ID)
	if raw, final := l.storedOutput(run.ID); string(raw) != "kept <secret-hidden>\n" || !final {
		t.Fatalf("the run's end did not recover the kept cast: %q final=%v", raw, final)
	}
}

// In a leader pass the pass's own deadline is what ends a slow read, and the
// coverage read that closes a recovery cannot answer on an expired context.
// That is still a read over its budget: not an uncovered run, not a failed pass.
func TestRecordingOutputPG_SweepDeadlineInsideAReadIsNotAGapOrAFailedPass(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "slow-secret-value")
	run = l.recordingRunEnded(run)
	source := a.srv.cfg.RecordingStore
	saveOutputCast(t, source, run.ID, partsHeader+`[0,"o","slow marker\n"]`+"\n")
	if err := store.NewPG(l.pool).QueueRecordingRunOutput(t.Context(), run.ID, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	a.srv.cfg.RecordingStore = &outputRecordingStore{Store: source, open: func(ctx context.Context, _ string) (io.ReadCloser, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := a.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatalf("the pass's deadline inside one read failed the pass: %v", err)
	}
	if l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1`, run.ID) != 0 {
		t.Fatal("a read over its budget was finalized")
	}
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1 AND requested_generation>completed_generation`, run.ID) != 1 {
		t.Fatal("a read over its budget lost its durable work")
	}
}

// finalizeReasonCount is how many run.output.finalize rows the lab recorded with reason.
func (l *maskLab) finalizeReasonCount(reason string) int {
	n := 0
	for _, ev := range l.recEvents("run.output.finalize") {
		if strings.Contains(string(ev.Data), `"reason":"`+reason+`"`) {
			n++
		}
	}
	return n
}

// stalePendingRecordingRun is an ended recording run with a stdout pending row claimed ten minutes ago (stale for
// the sweep) and its recording recovery queued, as a run whose finalisation never settled leaves it.
func (l *maskLab) stalePendingRecordingRun(secret string) types.AgentRun {
	l.t.Helper()
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(l.t, run, secret)
	run = l.recordingRunEnded(run)
	if _, err := l.pool.Exec(l.t.Context(), `INSERT INTO run_outputs (run_id, source, claimed_at)
		VALUES ($1, 'stdout', now() - interval '10 minutes')`, run.ID); err != nil {
		l.t.Fatal(err)
	}
	if err := store.NewPG(l.pool).QueueRecordingRunOutput(l.t.Context(), run.ID, 0, time.Minute, true); err != nil {
		l.t.Fatal(err)
	}
	return run
}

const staleRecordingGapRows = `SELECT count(*) FROM run_outputs
	WHERE run_id=$1 AND source='stdout' AND capture_gap AND captured_at IS NOT NULL`

// settledRecordingGapRows counts run's captured, empty recording gap: what a stale pending row settles to when its
// recording can never give the output.
const settledRecordingGapRows = `SELECT count(*) FROM run_outputs WHERE run_id=$1 AND source='recording' AND capture_gap
	AND incomplete AND captured_at IS NOT NULL AND output = ''::bytea`

// wantSettledRecordingGap fails unless run's stale pending row settled as a recording gap, not a stdout gap.
func (l *maskLab) wantSettledRecordingGap(run uuid.UUID) {
	l.t.Helper()
	if n := l.count(staleRecordingGapRows, run); n != 0 {
		l.t.Fatalf("stdout gap rows = %d, want none: a gap the recording left is the recording's", n)
	}
	if n := l.count(settledRecordingGapRows, run); n != 1 {
		l.t.Fatalf("recording gap rows = %d, want one", n)
	}
}

// erasedRecordingReplica is a recording replica whose recording store answers every read as erased.
func (l *maskLab) erasedRecordingReplica() replica {
	rp := l.recordingReplica()
	rp.srv.cfg.RecordingStore = &outputRecordingStore{Store: rp.srv.cfg.RecordingStore, open: func(context.Context, string) (io.ReadCloser, error) {
		return nil, recording.ErrErased
	}}
	return rp
}

// headerOnlyRecordingReplica is a recording replica whose store holds, for run, a valid cast with no output: the
// header alone, and no part after it.
func (l *maskLab) headerOnlyRecordingReplica(run types.AgentRun) replica {
	rp := l.recordingReplica()
	rp.srv.cfg.RecordingStore = &outputRecordingStore{Store: rp.srv.cfg.RecordingStore, open: func(_ context.Context, key string) (io.ReadCloser, error) {
		if key != run.ID.String() {
			return nil, recording.ErrNotFound
		}
		return io.NopCloser(strings.NewReader(partsHeader)), nil
	}}
	return rp
}

// wantErasedRecordingGap fails unless run's output is the recording gap an erasure settles to: no stdout gap, one
// captured recording gap, read through the fence as no row, and one run.output.finalize row with reason
// recording_erased.
func (l *maskLab) wantErasedRecordingGap(run uuid.UUID) {
	l.t.Helper()
	l.wantSettledRecordingGap(run)
	if l.count(`SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1 AND erased_at IS NOT NULL`, run) != 1 {
		l.t.Fatal("the erased recording was not fenced")
	}
	if row, found, err := store.NewPG(l.pool).GetRunOutput(l.t.Context(), run); err != nil || found || !row.RecordingErased {
		l.t.Fatalf("stored row = %+v found=%v err=%v, want no row and the recording erased", row, found, err)
	}
	if n := l.finalizeReasonCount("recording_erased"); n != 1 {
		l.t.Fatalf("run.output.finalize rows with reason recording_erased = %d, want 1", n)
	}
}

// A stale pending row whose recording was erased ends on the next sweep as a recording gap, with its reason on the
// run.output.finalize row, instead of staying pending for good. The gap keeps the recording as its source, so the
// fence reads it as no row and a reader of the recording is told it was erased (410), as for a recovered row
// erased after its recovery; an empty stdout gap would be served as a 200 capture gap.
func TestRecordingOutputPG_StalePendingOnAnErasedRecordingEndsAsAGap(t *testing.T) {
	l := newMaskLab(t)
	run := l.stalePendingRecordingRun("erased-stale-secret-value")
	b := l.erasedRecordingReplica()
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.wantErasedRecordingGap(run.ID)
	if code, _, body := l.readOutput(b, run.ID); code != http.StatusGone || !strings.Contains(body, `"reason":"`+reasonRecordingErased+`"`) {
		t.Fatalf("read after the sweep = %d %s, want 410 %s", code, body, reasonRecordingErased)
	}
}

// A pending row the sweep has not reached yet, on an erased recording, settles at the read door as the sweep
// settles it: the first read already gets the answer every later read gets, a later sweep changes nothing, and the
// read is never told the output is still being captured.
func TestRecordingOutputPG_PendingRowOnAnErasedRecordingAnswersTheSameBeforeAndAfterTheSweep(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(l.t, run, "erased-pending-secret-value")
	run = l.recordingRunEnded(run)
	if _, err := l.pool.Exec(t.Context(), `INSERT INTO run_outputs (run_id, source, claimed_at) VALUES ($1, 'stdout', now())`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.NewPG(l.pool).QueueRecordingRunOutput(t.Context(), run.ID, 0, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	b := l.erasedRecordingReplica()
	code, _, first := l.readOutput(b, run.ID)
	if code != http.StatusGone || !strings.Contains(first, `"reason":"`+reasonRecordingErased+`"`) || strings.Contains(first, "still being captured") {
		t.Fatalf("first read of the pending row = %d %s, want 410 %s", code, first, reasonRecordingErased)
	}
	l.wantErasedRecordingGap(run.ID)
	if _, err := l.pool.Exec(t.Context(), `UPDATE run_outputs SET claimed_at = now() - interval '10 minutes' WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code2, _, again := l.readOutput(b, run.ID); code2 != code || again != first {
		t.Fatalf("read after the sweep = %d %s, want the first read's %d %s", code2, again, code, first)
	}
	l.wantErasedRecordingGap(run.ID)
}

// The control: stdout a gone replica left as live chunks is genuine output, and an erased recording does not hide
// it. The sweep writes the row from the chunks, and the read serves those bytes.
func TestRecordingOutputPG_StdoutChunksOutliveAnErasedRecording(t *testing.T) {
	l := newMaskLab(t)
	run := l.stalePendingRecordingRun("erased-chunks-secret-value")
	if _, err := store.NewPG(l.pool).AppendRunOutputChunk(t.Context(), run.ID, "gone-replica", []byte("genuine stdout\n"), 0, 0, 1<<20); err != nil {
		t.Fatal(err)
	}
	b := l.erasedRecordingReplica()
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND source='recording'`, run.ID); n != 0 {
		t.Fatalf("recording rows = %d, want none: the chunks are the run's output", n)
	}
	code, got, body := l.readOutput(b, run.ID)
	if code != http.StatusOK || got.Source != "stdout" || got.Output != "genuine stdout\n" {
		t.Fatalf("read = %d %s, want 200 with the chunks' stdout", code, body)
	}
}

// The same on the race: a launcher's chunk that commits after the sweep decided on the erased recording's gap, and
// before the gap is written, is the row, as stdout, and the read serves it.
func TestRecordingOutputPG_ChunkAppendedBeforeARecordingGapIsKept(t *testing.T) {
	l := newMaskLab(t)
	run := l.stalePendingRecordingRun("appended-chunk-secret-value")
	b := l.erasedRecordingReplica()
	st := &appendsBeforeGap{PG: store.NewPG(l.pool)}
	b.srv.cfg.Store = overPG(st)
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !st.landed.Load() {
		t.Fatal("setup: the sweep never reached the gap write")
	}
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND source='recording'`, run.ID); n != 0 {
		t.Fatalf("recording rows = %d, want none: the chunk is the run's output", n)
	}
	code, got, body := l.readOutput(b, run.ID)
	if code != http.StatusOK || got.Source != "stdout" || got.Output != "launcher bytes\n" {
		t.Fatalf("read = %d %s, want 200 with the launcher's stdout", code, body)
	}
	if n := l.fromChunksCount("recording_erased"); n != 1 {
		t.Fatalf("run.output.finalize rows from the chunks with reason recording_erased = %d, want 1", n)
	}
}

// A row an earlier release left, an empty stdout gap written the old way as a recovery's give-up on a run whose
// output was queued for its recording, reads after the recording's erasure as the erased recording's gap: no row,
// and 410 recording_erased to a reader of the recording. Captured stdout beside the same erasure keeps its 200.
func TestRecordingOutputPG_LegacyStdoutGapOnAnErasedRecordingReadsAsNoRow(t *testing.T) {
	l := newMaskLab(t)
	b := l.erasedRecordingReplica()
	pg := store.NewPG(l.pool)
	erasedRun := func() uuid.UUID {
		run := l.recordingRunEnded(l.run())
		if _, err := l.pool.Exec(t.Context(), `INSERT INTO run_output_recording_recovery
			(run_id, requested_generation, completed_generation, erased_at) VALUES ($1, 1, 1, now())`, run.ID); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	legacy := erasedRun()
	// The statement the gap write ran before this release: the row's source stays stdout.
	if _, err := l.pool.Exec(t.Context(), `INSERT INTO run_outputs (run_id, source, capture_gap, captured_at)
		VALUES ($1, 'stdout', true, now())`, legacy); err != nil {
		t.Fatal(err)
	}
	if row, found, err := pg.GetRunOutput(t.Context(), legacy); err != nil || found || !row.RecordingErased {
		t.Fatalf("legacy gap = %+v found=%v err=%v, want no row and the recording erased", row, found, err)
	}
	if code, _, body := l.readOutput(b, legacy); code != http.StatusGone || !strings.Contains(body, `"reason":"`+reasonRecordingErased+`"`) {
		t.Fatalf("read of the legacy gap = %d %s, want 410 %s", code, body, reasonRecordingErased)
	}
	captured := erasedRun()
	if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: captured, Output: []byte("captured stdout\n"), Source: "stdout"}); err != nil {
		t.Fatal(err)
	}
	if code, got, body := l.readOutput(b, captured); code != http.StatusOK || got.Source != "stdout" || got.Output != "captured stdout\n" {
		t.Fatalf("read of captured stdout = %d %s, want 200 with its bytes", code, body)
	}
}

// A stale pending row whose recording read runs over its budget stays pending while the run ended recently, and
// becomes a recording gap, reason recording_over_budget, once the run ended longer ago than the give-up.
func TestRecordingOutputPG_StalePendingOverBudgetEndsAsAGapAfterTheGiveUp(t *testing.T) {
	l := newMaskLab(t)
	run := l.stalePendingRecordingRun("slow-stale-secret-value")
	b := l.recordingReplica()
	b.srv.runOutputRecoverWaitOverride = 50 * time.Millisecond
	b.srv.cfg.RecordingStore = &outputRecordingStore{Store: b.srv.cfg.RecordingStore, open: func(ctx context.Context, _ string) (io.ReadCloser, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	if l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND captured_at IS NULL`, run.ID) != 1 ||
		l.finalizeReasonCount("recording_over_budget") != 0 {
		t.Fatal("a read over its budget just after the run ended was settled; it must stay pending for a later try")
	}
	if _, err := l.pool.Exec(t.Context(), `UPDATE agent_runs SET ended_at = now() - interval '1 hour' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	// Past the claim's cooldown, so the next sweep may read again.
	if _, err := l.pool.Exec(t.Context(), `UPDATE run_output_recording_recovery SET claimed_at = now() - interval '10 minutes' WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.srv.SweepRunOutputs(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.wantSettledRecordingGap(run.ID)
	if n := l.finalizeReasonCount("recording_over_budget"); n != 1 {
		t.Fatalf("run.output.finalize rows with reason recording_over_budget = %d, want 1", n)
	}
}

// The give-up is answered on the database's clock: a run whose stored end is 31 minutes old by now() has given up,
// one whose end is 29 minutes old has not, whatever this process's clock says; ended_at absent falls back to
// updated_at, and a run that is not there has not given up.
func TestRecordingOutputPG_GiveUpReadsTheDatabaseClock(t *testing.T) {
	l := newMaskLab(t)
	b := l.recordingReplica()
	b.srv.cfg.Now = func() time.Time { return time.Now().Add(24 * time.Hour) } // a far-ahead process clock is ignored
	st := b.srv.runOutputStore()
	set := func(run types.AgentRun, q string) {
		t.Helper()
		if _, err := l.pool.Exec(t.Context(), q, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	old, recent, noEnd := l.run(), l.run(), l.run()
	set(old, `UPDATE agent_runs SET state='COMPLETED', ended_at = now() - interval '31 minutes' WHERE id=$1`)
	set(recent, `UPDATE agent_runs SET state='COMPLETED', ended_at = now() - interval '29 minutes' WHERE id=$1`)
	set(noEnd, `UPDATE agent_runs SET state='COMPLETED', ended_at = NULL, updated_at = now() - interval '31 minutes' WHERE id=$1`)
	for _, c := range []struct {
		name string
		id   uuid.UUID
		want bool
	}{{"ended 31 minutes ago", old.ID, true}, {"ended 29 minutes ago", recent.ID, false},
		{"no ended_at, updated 31 minutes ago", noEnd.ID, true}, {"no such run", uuid.New(), false}} {
		if got := b.srv.recordingReadGaveUp(t.Context(), st, c.id); got != c.want {
			t.Errorf("%s: gave up = %v, want %v", c.name, got, c.want)
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if b.srv.recordingReadGaveUp(cancelled, st, old.ID) {
		t.Error("a failed read gave up; it must leave the row pending")
	}
}

// runFinalizeRows is the run.output.finalize rows the lab recorded for run.
func (l *maskLab) runFinalizeRows(run uuid.UUID) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range l.recEvents("run.output.finalize") {
		if ev.RunID != nil && *ev.RunID == run {
			out = append(out, ev)
		}
	}
	return out
}

// A recording that holds no output never takes the place of stdout the run already has. Recording first, the sweep
// stores a gone replica's live chunks as the row, as stdout, whether the recording is a header alone, missing or
// invalid. The gap writer first, a read that re-runs the recovery keeps the stdout row it wrote from those chunks.
// With no stdout the empty recording is still the row, and a recovery's unsealed chunks are never served.
func TestRecordingOutputPG_EmptyRecordingKeepsCommittedStdout(t *testing.T) {
	l := newMaskLab(t)
	pg := store.NewPG(l.pool)
	ctx := t.Context()
	opening := func(err error) replica {
		rp := l.recordingReplica()
		rp.srv.cfg.RecordingStore = &outputRecordingStore{Store: rp.srv.cfg.RecordingStore, open: func(context.Context, string) (io.ReadCloser, error) {
			return nil, err
		}}
		return rp
	}
	withChunk := func(secret string) types.AgentRun {
		t.Helper()
		run := l.stalePendingRecordingRun(secret)
		if wrote, err := pg.AppendRunOutputChunk(ctx, run.ID, "gone-replica", []byte("genuine stdout\n"), 0, 0, 1<<20); err != nil || !wrote {
			t.Fatalf("append: %v %v", wrote, err)
		}
		return run
	}
	const completed = `SELECT count(*) FROM run_output_recording_recovery WHERE run_id=$1 AND completed_generation=requested_generation`
	wantStdout := func(name string, b replica, run uuid.UUID) {
		t.Helper()
		if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND source='recording'`, run); n != 0 {
			t.Fatalf("%s: recording rows = %d, want none: the chunks are the run's output", name, n)
		}
		if code, got, body := l.readOutput(b, run); code != http.StatusOK || got.Source != "stdout" || got.Output != "genuine stdout\n" {
			t.Fatalf("%s: read = %d %s, want 200 with the chunks' stdout", name, code, body)
		}
		if n := l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run); n != 0 {
			t.Fatalf("%s: chunks = %d, want none once the row holds them", name, n)
		}
		if l.count(completed, run) != 1 {
			t.Fatalf("%s: the recording claim was not completed", name)
		}
	}
	fromChunks := func(rows []types.AuditEvent, reason string) int {
		n := 0
		for _, ev := range rows {
			if d := string(ev.Data); strings.Contains(d, `"from_chunks":true`) && strings.Contains(d, `"reason":"`+reason+`"`) {
				n++
			}
		}
		return n
	}

	// Recording first. Each case has its own run, set up just before its own sweep: a sweep takes every stale pending run.
	for _, tc := range []struct {
		name, reason string
		replica      func(types.AgentRun) replica
	}{
		{"header only", "recording_empty", l.headerOnlyRecordingReplica},
		{"missing", "recording_missing", func(types.AgentRun) replica { return opening(recording.ErrNotFound) }},
		{"invalid", "recording_invalid", func(types.AgentRun) replica { return opening(recording.ErrInvalidCast) }},
	} {
		run := withChunk(tc.reason + "-secret-value")
		b := tc.replica(run)
		if err := b.srv.SweepRunOutputs(ctx); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		wantStdout(tc.name, b, run.ID)
		if rows := l.runFinalizeRows(run.ID); len(rows) != 1 || fromChunks(rows, tc.reason) != 1 || rows[0].Outcome != "failure" {
			t.Fatalf("%s: finalize rows = %+v, want one failure from the chunks with reason %s", tc.name, rows, tc.reason)
		}
	}

	// No stdout: the header-only recording is the row, as before, and its recovery is audited as a success.
	run := l.stalePendingRecordingRun("empty-alone-secret-value")
	b := l.headerOnlyRecordingReplica(run)
	if err := b.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND source='recording' AND NOT capture_gap AND incomplete
		AND captured_at IS NOT NULL AND output = ''::bytea`, run.ID); n != 1 {
		t.Fatalf("empty recording rows = %d, want one", n)
	}
	if rows := l.runFinalizeRows(run.ID); len(rows) != 1 || rows[0].Outcome != "success" || !strings.Contains(string(rows[0].Data), `"source":"recording"`) {
		t.Fatalf("finalize rows = %+v, want one recording success", rows)
	}

	// A recovery's unsealed chunks: the missing recording's gap is the row, and the read never serves them.
	run = l.stalePendingRecordingRun("unsealed-secret-value")
	if wrote, err := pg.AppendRecoveredRunOutputChunk(ctx, run.ID, "adopting-replica", []byte("unsealed recovery\n"), 0, 0, 1<<20, true); err != nil || !wrote {
		t.Fatalf("recovered append: %v %v", wrote, err)
	}
	b = opening(recording.ErrNotFound)
	if err := b.srv.SweepRunOutputs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := l.count(settledRecordingGapRows, run.ID); n != 1 {
		t.Fatalf("recording gap rows = %d, want one", n)
	}
	if n := l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run.ID); n != 0 {
		t.Fatalf("chunks = %d, want none", n)
	}
	if _, _, body := l.readOutput(b, run.ID); strings.Contains(body, "unsealed recovery") {
		t.Fatalf("read served a recovery's unsealed chunks: %s", body)
	}
	if n := fromChunks(l.runFinalizeRows(run.ID), "recording_missing"); n != 0 {
		t.Fatalf("finalize rows from the chunks = %d, want none", n)
	}

	// The gap writer first: it stores the chunks as the run's stdout row, and a read that re-runs the recovery from
	// the header-only recording leaves that row as it is. Last, so that no later sweep takes this run's recovery.
	run = withChunk("gap-first-secret-value")
	b = l.headerOnlyRecordingReplica(run)
	b.srv.writeGapRow(ctx, b.srv.runOutputStore(), run.ID, "replica_gone")
	wantStdout("gap first", b, run.ID)
	rows := l.runFinalizeRows(run.ID)
	if fromChunks(rows, "replica_gone") != 1 {
		t.Fatalf("finalize rows = %+v, want one from the chunks with reason replica_gone", rows)
	}
	for _, ev := range rows {
		if strings.Contains(string(ev.Data), `"source":"recording"`) {
			t.Fatalf("finalize row %s: an empty recording was audited over the stdout row", ev.Data)
		}
	}
}
