// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// heldCasts is a recording store whose first save waits, before it reaches the store, until release is closed: an
// upload that passed its check and is on its way to its commit while the test moves the run's seal. Every later save
// passes straight through.
type heldCasts struct {
	recording.Store
	ready, release chan struct{}
	once           sync.Once
}

func (h *heldCasts) hold() {
	first := false
	h.once.Do(func() { first = true; close(h.ready) })
	if first {
		<-h.release
	}
}

func (h *heldCasts) SaveCast(ctx context.Context, key string, r io.Reader) error {
	h.hold()
	return h.Store.SaveCast(ctx, key, r)
}

func (h *heldCasts) SaveCastNamed(ctx context.Context, runID, suffix string, r io.Reader) error {
	h.hold()
	return h.Store.SaveCastNamed(ctx, runID, suffix, r)
}

// FenceRun passes a start's fence to the store it holds, so a start through this double takes the run's lock as it
// would without it.
func (h *heldCasts) FenceRun(ctx context.Context, runID string, fn func(pgx.Tx) error) error {
	return h.Store.(recording.RunFence).FenceRun(ctx, runID, fn)
}

// sealHold is a store double whose second seal read waits until release is closed. An upload reads the seal first at
// its check, then in its guard's Admit, inside the save's hold on the run's recording lock (PGStore's transaction,
// FSStore's file lock): the second read so holds the upload between its guard's read and its commit.
type sealHold struct {
	PG             store.PG
	ready, release chan struct{}
	mu             sync.Mutex
	reads          int
}

func (h *sealHold) RecordingSeal(ctx context.Context, q store.Querier, runID uuid.UUID) (store.RecordingSeal, bool, error) {
	seal, found, err := h.PG.RecordingSeal(ctx, q, runID)
	h.mu.Lock()
	h.reads++
	second := h.reads == 2
	h.mu.Unlock()
	if second {
		close(h.ready)
		<-h.release
	}
	return seal, found, err
}

// awaitRecordingLockWaiter waits until a transaction in the lab's database waits for a run's recording lock.
func (l *maskLab) awaitRecordingLockWaiter() {
	l.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if l.count(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND classid::bigint = $1
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, int64(db.RecordingLockClass)) > 0 {
			return
		}
	}
	l.t.Fatal("nothing waited for the run's recording lock")
}

// uploadHeld sends an upload through a store that holds it after its check, and returns the store and the answer to
// come once the store is released.
func (l *maskLab) uploadHeld(rp replica, run types.AgentRun, part int, body, final string) (*heldCasts, <-chan *httptest.ResponseRecorder) {
	l.t.Helper()
	h := &heldCasts{Store: rp.srv.cfg.RecordingStore, ready: make(chan struct{}), release: make(chan struct{})}
	rp.srv.cfg.RecordingStore = h
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- l.uploadSealPart(rp, run, part, body, final) }()
	awaitRecordingSignal(l.t, h.ready)
	return h, done
}

func (l *maskLab) seal(runID uuid.UUID) store.RecordingSeal {
	l.t.Helper()
	seal, _, err := store.NewPG(l.pool).RecordingSeal(l.t.Context(), nil, runID)
	if err != nil {
		l.t.Fatal(err)
	}
	return seal
}

// storedFlushed is whether the run's stored row reads flushed now, read from the store alone.
func (l *maskLab) storedFlushed(runID uuid.UUID) bool {
	l.t.Helper()
	row, found, err := store.NewPG(l.pool).GetRunOutput(l.t.Context(), runID)
	if err != nil || !found {
		l.t.Fatalf("stored row: found=%v err=%v", found, err)
	}
	return runOutputFlushed(row)
}

func (l *maskLab) wantFlushedOutput(rp replica, runID uuid.UUID, want string) {
	l.t.Helper()
	if code, got, raw := l.readOutput(rp, runID); code != http.StatusOK || got.Source != recordingOutputSource || got.Output != want || !got.Flushed {
		l.t.Fatalf("read %d %s, want %q flushed", code, raw, want)
	}
}

// uploadRows is the data of each recording.upload row of runID.
func (l *maskLab) uploadRows(runID uuid.UUID) []map[string]any {
	var rows []map[string]any
	for _, ev := range l.rec.snapshot() {
		if ev.Action != "recording.upload" || ev.RunID == nil || *ev.RunID != runID {
			continue
		}
		data := map[string]any{"outcome": ev.Outcome}
		_ = json.Unmarshal(ev.Data, &data)
		rows = append(rows, data)
	}
	return rows
}

func (l *maskLab) lateWrites(runID uuid.UUID) int {
	n := 0
	for _, row := range l.uploadRows(runID) {
		if row["late_write"] == true {
			n++
		}
	}
	return n
}

func wantUploadRefused(t *testing.T, w *httptest.ResponseRecorder, reason string) {
	t.Helper()
	var body errorBody
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Reason != reason {
		t.Fatalf("answer %d %s, want 409 %s", w.Code, w.Body, reason)
	}
}

// A final one-part cast sent again after a lost reply stores nothing and leaves the seal alone: a read while the retry
// is between its check and its commit, and every read after it, finds the output flushed under the first seal.
func TestRecordingSealPG_OnePartRetryKeepsTheSeal(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "retry-pg-secret-value")
	run = l.recordingRunEnded(run)
	cast := partsHeader + `[0,"o","only retry-pg-secret-value\n"]` + "\n"
	const want = "only <secret-hidden>\n"
	if w := l.uploadSealPart(a, run, 1, cast, "1"); w.Code != http.StatusNoContent {
		t.Fatalf("marked part 1: %d %s", w.Code, w.Body)
	}
	l.wantFlushedOutput(a, run.ID, want)
	before := l.seal(run.ID)

	h, done := l.uploadHeld(a, run, 1, cast, "1")
	l.wantFlushedOutput(a, run.ID, want)
	close(h.release)
	if w := <-done; w.Code != http.StatusNoContent {
		t.Fatalf("the retry: %d %s", w.Code, w.Body)
	}
	l.wantFlushedOutput(a, run.ID, want)
	if after := l.seal(run.ID); after != before {
		t.Fatalf("the retry moved the seal: %+v, was %+v", after, before)
	}
	if n := l.count(`SELECT count(*) FROM run_outputs WHERE run_id=$1 AND recording_seal=$2`, run.ID, before.Epoch); n != 1 {
		t.Fatalf("rows read under the first seal: %d, want 1", n)
	}
	if n := l.lateWrites(run.ID); n != 0 {
		t.Fatalf("late writes audited: %d", n)
	}
}

// A new one-part cast sent after the run's recording was sealed at part 1 (its agent restarted with no start by this
// server) is stored, not taken for a retry: the old seal goes in the same commit as the new bytes, so the old row reads
// flushed false before any read of them, the upload's row says late_write, and the new cast is sealed and read.
func TestRecordingSealPG_NewOnePartCastReplacesTheSeal(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "recast-pg-secret-value")
	run = l.recordingRunEnded(run)
	if w := l.uploadSealPart(a, run, 1, partsHeader+`[0,"o","first cast\n"]`+"\n", "1"); w.Code != http.StatusNoContent {
		t.Fatalf("first cast: %d %s", w.Code, w.Body)
	}
	l.wantFlushedOutput(a, run.ID, "first cast\n")
	before := l.seal(run.ID)

	// Hold the new cast's read after its commit, so the row is still the first cast's.
	gate := &heldRecordingCommit{PG: store.NewPG(l.pool), ready: make(chan struct{}), release: make(chan struct{})}
	a.srv.cfg.Store = overPG(gate)
	second := strings.Replace(partsHeader, "1700000000", "1700000500", 1) + `[0,"o","second cast\n"]` + "\n"
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- l.uploadSealPart(a, run, 1, second, "1") }()
	awaitRecordingSignal(t, gate.ready)
	if l.storedFlushed(run.ID) {
		t.Fatal("the first cast's row reads flushed after the new cast's bytes were committed")
	}
	close(gate.release)
	if w := <-done; w.Code != http.StatusNoContent {
		t.Fatalf("second cast: %d %s", w.Code, w.Body)
	}
	after := l.seal(run.ID)
	if after.Part != 1 || after.Epoch == before.Epoch {
		t.Fatalf("seal %+v after the new cast, was %+v", after, before)
	}
	l.wantFlushedOutput(a, run.ID, "second cast\n")
	if n := l.lateWrites(run.ID); n != 1 {
		t.Fatalf("late writes audited: %d, want 1", n)
	}
}

// An upload checked before the cast was sealed that reaches its commit after the seal cannot change what the seal
// covers: other bytes for the sealed part are refused 409 and leave the output flushed, the same bytes (an overlapping
// duplicate of the final upload) store nothing and keep the seal, and a part above the seal is refused.
func TestRecordingSealPG_UploadInFlightAcrossTheSeal(t *testing.T) {
	part1 := partsHeader + `[0,"o","one\n"]` + "\n"
	final := partsHeader + `[1,"o","two\n"]` + "\n"
	for _, tc := range []struct {
		name   string
		part   int
		body   string
		marked string
		want   int
	}{
		{"other bytes for the sealed part", 2, partsHeader + `[1,"o","an earlier try\n"]` + "\n", "", http.StatusConflict},
		{"the final upload again", 2, final, "2", http.StatusNoContent},
		{"other bytes for an earlier part", 1, partsHeader + `[0,"o","an earlier one\n"]` + "\n", "", http.StatusConflict},
		{"a part above the seal", 3, partsHeader + `[2,"o","late\n"]` + "\n", "", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newMaskLab(t)
			a := l.recordingReplica()
			run := l.run()
			a.dispatch(t, run, "inflight-pg-secret-value")
			run = l.recordingRunEnded(run)
			if w := l.uploadSealPart(a, run, 1, part1, ""); w.Code != http.StatusNoContent {
				t.Fatalf("part 1: %d %s", w.Code, w.Body)
			}
			h, done := l.uploadHeld(a, run, tc.part, tc.body, tc.marked)
			if w := l.uploadSealPart(a, run, 2, final, "2"); w.Code != http.StatusNoContent {
				t.Fatalf("the final upload: %d %s", w.Code, w.Body)
			}
			l.wantFlushedOutput(a, run.ID, "one\ntwo\n")
			sealed := l.seal(run.ID)
			close(h.release)
			w := <-done
			if tc.want == http.StatusConflict {
				wantUploadRefused(t, w, reasonRecordingSealed)
			} else if w.Code != tc.want {
				t.Fatalf("the held upload: %d %s, want %d", w.Code, w.Body, tc.want)
			}
			l.wantFlushedOutput(a, run.ID, "one\ntwo\n")
			if got := l.seal(run.ID); got != sealed {
				t.Fatalf("the held upload moved the seal: %+v, was %+v", got, sealed)
			}
			rs := recording.NewPGStore(l.pool)
			if got := castAt(t, rs, recording.CastKey(run.ID.String(), recording.PartSuffix(2))); got != final {
				t.Fatalf("part 2 holds %q", got)
			}
			if got := castAt(t, rs, run.ID.String()); got != part1 {
				t.Fatalf("part 1 holds %q", got)
			}
			if _, err := rs.OpenCast(t.Context(), recording.CastKey(run.ID.String(), recording.PartSuffix(3))); !errors.Is(err, recording.ErrNotFound) {
				t.Fatalf("part 3 was stored: %v", err)
			}
		})
	}
}

func castAt(t *testing.T, rs recording.Store, key string) string {
	t.Helper()
	rc, err := rs.OpenCast(t.Context(), key)
	if err != nil {
		t.Fatalf("open %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// An upload checked before the server started the run's agent again belongs to the cast that start replaced: it is
// refused 409 as it commits, and nothing of it is stored.
func TestRecordingSealPG_UploadFromBeforeAStartIsRefused(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "restart-pg-secret-value")
	h, done := l.uploadHeld(a, run, 1, partsHeader+`[0,"o","the stopped agent\n"]`+"\n", "1")
	if err := a.srv.unsealRunRecording(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	close(h.release)
	wantUploadRefused(t, <-done, reasonRecordingSuperseded)
	if _, err := recording.NewPGStore(l.pool).OpenCast(t.Context(), run.ID.String()); !errors.Is(err, recording.ErrNotFound) {
		t.Fatalf("the refused upload was stored: %v", err)
	}
	if seal := l.seal(run.ID); seal.Part != 0 {
		t.Fatalf("the refused upload sealed the cast: %+v", seal)
	}
	rows := l.uploadRows(run.ID)
	if len(rows) == 0 || rows[len(rows)-1]["outcome"] != "failure" || rows[len(rows)-1]["reason"] != reasonRecordingSuperseded {
		t.Fatalf("upload rows %v", rows)
	}
}

// A cast whose marked last upload is exactly the part limit is sealed there, and its output, read from every part, is
// flushed; a marked upload beyond the limit is refused 413 and changes nothing.
func TestRecordingSealPG_FinalUploadAtThePartLimit(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	a.srv.runOutputRecoverWaitOverride = 2 * time.Minute
	run := l.run()
	a.dispatch(t, run, "limit-pg-secret-value")
	run = l.recordingRunEnded(run)
	if w := l.uploadSealPart(a, run, 1, partsHeader+`[0,"o","first\n"]`+"\n", ""); w.Code != http.StatusNoContent {
		t.Fatalf("part 1: %d %s", w.Code, w.Body)
	}
	// Parts 2 to the limit's last but one, each the header line alone, written straight into the store.
	if _, err := l.pool.Exec(t.Context(), `INSERT INTO recordings (cast_key, payload, size_bytes, tail, stat_updated_at)
		SELECT $1 || '~part-' || n, $2::bytea, octet_length($2::bytea), $2::bytea, now() FROM generate_series(2, $3::int) n`,
		run.ID.String(), []byte(partsHeader), types.RecordingMaxParts-1); err != nil {
		t.Fatal(err)
	}
	if w := l.uploadSealPart(a, run, types.RecordingMaxParts+1, partsHeader+`[9,"o","beyond\n"]`+"\n",
		strconv.Itoa(types.RecordingMaxParts+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a marked upload beyond the limit: %d %s, want 413", w.Code, w.Body)
	}
	if seal := l.seal(run.ID); seal.Part != 0 {
		t.Fatalf("the refused upload sealed the cast: %+v", seal)
	}
	last := partsHeader + `[2,"o","last\n"]` + "\n"
	if w := l.uploadSealPart(a, run, types.RecordingMaxParts, last, strconv.Itoa(types.RecordingMaxParts)); w.Code != http.StatusNoContent {
		t.Fatalf("the marked upload at the limit: %d %s", w.Code, w.Body)
	}
	if seal := l.seal(run.ID); seal.Part != types.RecordingMaxParts {
		t.Fatalf("seal %+v, want part %d", seal, types.RecordingMaxParts)
	}
	l.wantFlushedOutput(a, run.ID, "first\nlast\n")
}

// A start of the run's agent waits for an upload that is between its guard's read and its commit, on either recording
// store, with or without a seal row: the upload commits first, as if the start came after it, and the start then opens
// a new cast over it, so the upload's seal never stands for the new cast. On PGStore the two are transactions on the
// run's advisory lock at once, and the start's is seen waiting.
func TestRecordingSealPG_StartWaitsForAnUploadInItsCommit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fs, open bool
	}{{"pg, no seal row", false, false}, {"pg, open cast", false, true}, {"fs, no seal row", true, false}, {"fs, open cast", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			l := newMaskLab(t)
			a := l.recordingReplica()
			run := l.run()
			a.dispatch(t, run, "fence-pg-secret-value")
			if tc.fs {
				fs, err := recording.NewFSStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				a.srv.cfg.RecordingStore = fs
			}
			if tc.open {
				if err := a.srv.unsealRunRecording(t.Context(), run); err != nil {
					t.Fatal(err)
				}
			}
			run = l.recordingRunEnded(run)
			hold := &sealHold{PG: store.NewPG(l.pool), ready: make(chan struct{}), release: make(chan struct{})}
			a.srv.cfg.Store = overPG(hold)
			cast := partsHeader + `[0,"o","before the start\n"]` + "\n"
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- l.uploadSealPart(a, run, 1, cast, "1") }()
			awaitRecordingSignal(t, hold.ready)
			started := make(chan error, 1)
			go func() { started <- a.srv.unsealRunRecording(context.WithoutCancel(t.Context()), run) }()
			if tc.fs {
				time.Sleep(300 * time.Millisecond)
			} else {
				l.awaitRecordingLockWaiter()
			}
			select {
			case err := <-started:
				t.Fatalf("the start did not wait for the upload's commit: %v", err)
			default:
			}
			close(hold.release)
			if w := <-done; w.Code != http.StatusNoContent {
				t.Fatalf("the upload: %d %s", w.Code, w.Body)
			}
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			if seal := l.seal(run.ID); seal.Part != 0 {
				t.Fatalf("the upload's seal stands after the start: %+v", seal)
			}
			if got := castAt(t, a.srv.cfg.RecordingStore, run.ID.String()); got != cast {
				t.Fatalf("part 1 holds %q", got)
			}
			if code, got, raw := l.readOutput(a, run.ID); code != http.StatusOK || got.Flushed {
				t.Fatalf("read after the start: %d %s, want not flushed", code, raw)
			}
		})
	}
}

// lockHolder is a recording.SaveGuard that keeps the run's recording lock held: its Admit waits for release, then the
// save stores nothing.
type lockHolder struct{ admitted, release chan struct{} }

func (g *lockHolder) Admit(context.Context, pgx.Tx, func(bool) (bool, error)) (bool, error) {
	close(g.admitted)
	<-g.release
	return false, nil
}

func (g *lockHolder) Placed() {}

func (g *lockHolder) Written(context.Context, pgx.Tx) error { return nil }

// A start whose run's recording lock stays held (a save stuck in its commit, or another process using the file store's
// directory) fails within its bound, with nothing written and the lock's step named, though its context never ends;
// once the lock is free the start goes through.
func TestRecordingSealPG_StartGivesUpOnAHeldRunLock(t *testing.T) {
	for _, fsStore := range []bool{false, true} {
		t.Run(map[bool]string{false: "pg", true: "fs"}[fsStore], func(t *testing.T) {
			l := newMaskLab(t)
			a := l.recordingReplica()
			run := l.run()
			a.dispatch(t, run, "stuck-pg-secret-value")
			if fsStore {
				fs, err := recording.NewFSStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				a.srv.cfg.RecordingStore = fs
			}
			a.srv.recordingStartFenceWaitOverride = 300 * time.Millisecond
			hold := &lockHolder{admitted: make(chan struct{}), release: make(chan struct{})}
			saved := make(chan error, 1)
			go func() {
				saved <- a.srv.cfg.RecordingStore.SaveCastNamed(recording.WithSaveGuard(context.Background(), hold),
					run.ID.String(), recording.PartSuffix(2), strings.NewReader("held"))
			}()
			awaitRecordingSignal(t, hold.admitted)
			ctx := context.WithoutCancel(t.Context())
			began := time.Now()
			err := a.srv.unsealRunRecording(ctx, run)
			if took := time.Since(began); !errors.Is(err, recording.ErrRunLock) || !errors.Is(err, context.DeadlineExceeded) ||
				!strings.Contains(err.Error(), "timed out after 300ms waiting for the run's recording lock") || took > 10*time.Second {
				t.Fatalf("a start on a held lock: %v after %s", err, took)
			}
			if _, found, err := store.NewPG(l.pool).RecordingSeal(t.Context(), nil, run.ID); err != nil || found {
				t.Fatalf("the failed start wrote a seal: %v %v", found, err)
			}
			close(hold.release)
			if err := <-saved; err != nil {
				t.Fatal(err)
			}
			if err := a.srv.unsealRunRecording(ctx, run); err != nil {
				t.Fatal(err)
			}
			if seal := l.seal(run.ID); seal.Part != 0 || seal.Epoch == uuid.Nil {
				t.Fatalf("seal after the start: %+v, want an open cast", seal)
			}
		})
	}
}

// stagedDrop is a store double whose move of the run's seal to open (a new cast's part 1 over a sealed recording, in
// its upload's Admit) first removes the upload's staged file in dir, so the file store's rename after it fails.
type stagedDrop struct {
	PG  store.PG
	dir string
}

func (d *stagedDrop) MoveRecordingSeal(ctx context.Context, q store.Querier, runID uuid.UUID, was *store.RecordingSeal, part int) (store.RecordingSeal, bool, error) {
	if was != nil && part == 0 {
		staged, _ := filepath.Glob(filepath.Join(d.dir, ".tmp-cast-"+runID.String()+"*"))
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}
	return d.PG.MoveRecordingSeal(ctx, q, runID, was, part)
}

// On the file store a new cast's part 1 that opened a sealed recording and then failed before its rename leaves the
// old cast and an open seal behind, which no transaction undoes: its recording.upload failure row says seal_opened,
// not late_write, and the old cast's output no longer reads flushed.
func TestRecordingSealPG_FSOpeningWithoutItsBytesIsAudited(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "opened-pg-secret-value")
	dir := t.TempDir()
	fs, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.srv.cfg.RecordingStore = fs
	run = l.recordingRunEnded(run)
	if w := l.uploadSealPart(a, run, 1, partsHeader+`[0,"o","first cast\n"]`+"\n", "1"); w.Code != http.StatusNoContent {
		t.Fatalf("first cast: %d %s", w.Code, w.Body)
	}
	l.wantFlushedOutput(a, run.ID, "first cast\n")
	before := l.seal(run.ID)
	a.srv.cfg.Store = overPG(&stagedDrop{PG: store.NewPG(l.pool), dir: dir})
	second := strings.Replace(partsHeader, "1700000000", "1700000500", 1) + `[0,"o","second cast\n"]` + "\n"
	if w := l.uploadSealPart(a, run, 1, second, "1"); w.Code == http.StatusNoContent {
		t.Fatal("an upload whose rename failed was acknowledged")
	}
	rows := l.uploadRows(run.ID)
	last := rows[len(rows)-1]
	if last["outcome"] != "failure" || last["seal_opened"] != true || last["late_write"] != nil {
		t.Fatalf("the failed upload's row: %v, want a failure saying seal_opened and no late_write", last)
	}
	if seal := l.seal(run.ID); seal.Part != 0 || seal.Epoch == before.Epoch {
		t.Fatalf("seal %+v after the failed upload, was %+v; want it opened", seal, before)
	}
	if l.storedFlushed(run.ID) {
		t.Fatal("the old cast's row reads flushed after its seal was opened")
	}
	if rc, err := fs.OpenCast(t.Context(), run.ID.String()); err != nil {
		t.Fatal(err)
	} else {
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !strings.Contains(string(got), "first cast") {
			t.Fatalf("stored %q, want the first cast", got)
		}
	}
}

// queueFails is a store double whose queueing of a run's recording output fails.
type queueFails struct{ PG store.PG }

func (queueFails) QueueRecordingRunOutput(context.Context, uuid.UUID, time.Duration, time.Duration, bool) error {
	return errors.New("queue recording output: injected failure")
}

// A new cast's part 1 over a marked recording whose save committed, followed by a step after the save that failed
// (queueing the run's output recovery), is answered as a failure whose recording.upload row still says late_write: the
// bytes replaced the recording and its new mark stands.
func TestRecordingSealPG_LateWriteOnAFailureAfterTheSave(t *testing.T) {
	l := newMaskLab(t)
	a := l.recordingReplica()
	run := l.run()
	a.dispatch(t, run, "late-failure-pg-secret-value")
	run = l.recordingRunEnded(run)
	if w := l.uploadSealPart(a, run, 1, partsHeader+`[0,"o","first cast\n"]`+"\n", "1"); w.Code != http.StatusNoContent {
		t.Fatalf("first cast: %d %s", w.Code, w.Body)
	}
	l.wantFlushedOutput(a, run.ID, "first cast\n")
	before := l.seal(run.ID)
	a.srv.cfg.Store = overPG(queueFails{PG: store.NewPG(l.pool)})
	second := strings.Replace(partsHeader, "1700000000", "1700000500", 1) + `[0,"o","second cast\n"]` + "\n"
	if w := l.uploadSealPart(a, run, 1, second, "1"); w.Code != http.StatusInternalServerError {
		t.Fatalf("an upload whose step after the save failed answered %d, want 500", w.Code)
	}
	rows := l.uploadRows(run.ID)
	last := rows[len(rows)-1]
	if last["outcome"] != "failure" || last["late_write"] != true || last["seal_opened"] != nil {
		t.Fatalf("the upload's row: %v, want a failure saying late_write and no seal_opened", last)
	}
	if seal := l.seal(run.ID); seal.Part != 1 || seal.Epoch == before.Epoch {
		t.Fatalf("seal %+v after the upload, was %+v; want the new cast marked", seal, before)
	}
}
