// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// uploadPart PUTs body as part (1: the bare route) of runID's cast, with the final-part header set to each of finals.
func uploadPart(t *testing.T, h *harness, runID uuid.UUID, part int, body string, finals ...string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/v1/internal/recordings/" + runID.String()
	if part > 1 {
		path += "/parts/" + strconv.Itoa(part)
	}
	r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+h.mintRunToken(t, runID))
	for _, v := range finals {
		r.Header.Add(recording.FinalHeader, v)
	}
	r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(t, h.srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// A final-part header that does not name the upload's own part, in canonical decimal, is refused 400 before the body
// is stored, with a recording.upload failure row naming the reason; one that does is stored.
func TestUploadRecording_FinalHeaderMustNameThePart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		part   int
		finals []string
		want   int
	}{
		{"bare route names 1", 1, []string{"1"}, http.StatusNoContent},
		{"part names itself", 3, []string{"3"}, http.StatusNoContent},
		{"no header", 2, nil, http.StatusNoContent},
		{"bare route names 2", 1, []string{"2"}, http.StatusBadRequest},
		{"leading zero", 1, []string{"01"}, http.StatusBadRequest},
		{"part names another", 2, []string{"1"}, http.StatusBadRequest},
		{"not a number", 2, []string{"x"}, http.StatusBadRequest},
		{"empty", 1, []string{""}, http.StatusBadRequest},
		{"two values", 2, []string{"2", "2"}, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := &fakeRecordingStore{}
			h := newRecordingHarness(t, rs, nil)
			runID := uuid.New()
			w := uploadPart(t, h, runID, tc.part, partsHeader+`[0.5,"o","x"]`+"\n", tc.finals...)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == http.StatusNoContent {
				return
			}
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Reason != reasonRecordingFinalInvalid {
				t.Fatalf("body %s, want reason %q", w.Body.String(), reasonRecordingFinalInvalid)
			}
			if rs.saved != nil {
				t.Errorf("a refused upload was stored: %q", rs.saved)
			}
			ev := lastAuditEvent(t, h.audit.snapshot(), "recording.upload")
			var data map[string]any
			_ = json.Unmarshal(ev.Data, &data)
			if ev.Outcome != "failure" || data["reason"] != reasonRecordingFinalInvalid || data["part"] != float64(tc.part) {
				t.Errorf("audit row %s %s, want failure with reason %q and part %d", ev.Outcome, ev.Data, reasonRecordingFinalInvalid, tc.part)
			}
		})
	}
}

// fakeSealer is a RecordingSealer in memory. It ignores q: its moves are compare-and-set, as PG's are.
type fakeSealer struct {
	seal  *store.RecordingSeal
	moves int
	// beforeMove, when set, runs before move n (from 1) and fails it with its error.
	beforeMove func(n int) error
}

func (f *fakeSealer) RecordingSeal(context.Context, store.Querier, uuid.UUID) (store.RecordingSeal, bool, error) {
	if f.seal == nil {
		return store.RecordingSeal{}, false, nil
	}
	return *f.seal, true, nil
}

func (f *fakeSealer) MoveRecordingSeal(_ context.Context, _ store.Querier, _ uuid.UUID, was *store.RecordingSeal, part int) (store.RecordingSeal, bool, error) {
	next := store.RecordingSeal{Part: part, Epoch: uuid.New()}
	if f.beforeMove != nil {
		if err := f.beforeMove(f.moves + 1); err != nil {
			return store.RecordingSeal{}, false, err
		}
	}
	if epochOf(f.seal) != epochOf(was) || (was == nil) != (f.seal == nil) {
		return next, false, nil
	}
	f.seal = &next
	f.moves++
	return next, true, nil
}

func (f *fakeSealer) UnsealRecording(context.Context, store.Querier, uuid.UUID) error {
	f.seal = &store.RecordingSeal{Epoch: uuid.New()}
	return nil
}

var _ store.RecordingSealer = (*fakeSealer)(nil)

// What the upload guard makes of an upload as it commits, by the seal its check read (seen) and the seal it finds: an
// open cast takes the upload unless a start moved it meanwhile; a sealed one refuses a part above it, keeps bytes it
// already holds without a write or a move, refuses other bytes from an upload in flight across the seal, and takes
// other bytes for part 1 sent under the seal as a new cast, moving the seal with them. A marked upload that wrote seals
// the cast at its part.
func TestUploadSeal_DecidesAtTheCommit(t *testing.T) {
	ctx, id := context.Background(), uuid.New()
	open := store.RecordingSeal{Epoch: uuid.New()}
	sealed := store.RecordingSeal{Part: 2, Epoch: uuid.New()}
	sealedOne := store.RecordingSeal{Part: 1, Epoch: uuid.New()}
	ptr := func(s store.RecordingSeal) *store.RecordingSeal { return &s }
	for _, tc := range []struct {
		name       string
		cur, seen  *store.RecordingSeal
		part       int
		final      bool
		same       bool
		begins     bool // the stored part begins with the upload
		write      bool
		err        error
		sealedErr  int
		late       bool
		resultPart int // the seal's part after the save; -1: no seal
	}{
		{name: "no seal", part: 1, write: true, resultPart: -1},
		{name: "no seal, marked", part: 1, final: true, write: true, resultPart: 1},
		{name: "open, read at the check", cur: &open, seen: &open, part: 3, final: true, write: true, resultPart: 3},
		{name: "opened by a start since the check", cur: &open, part: 1, err: errUploadSuperseded, resultPart: 0},
		{name: "started again since the check", cur: ptr(store.RecordingSeal{Epoch: uuid.New()}), seen: &open, part: 2, err: errUploadSuperseded, resultPart: 0},
		{name: "a part above the seal", cur: &sealed, seen: &open, part: 3, sealedErr: 2, resultPart: 2},
		{name: "the sealed part again, same bytes, in flight", cur: &sealed, seen: &open, part: 2, final: true, same: true, resultPart: 2},
		{name: "an earlier part, same bytes, in flight", cur: &sealed, part: 1, same: true, resultPart: 2},
		{name: "the sealed part, other bytes, in flight", cur: &sealed, seen: &open, part: 2, final: true, sealedErr: 2, resultPart: 2},
		{name: "an earlier part, other bytes, in flight", cur: &sealed, seen: &open, part: 1, sealedErr: 2, resultPart: 2},
		{name: "a marked one-part retry after the seal", cur: &sealedOne, seen: &sealedOne, part: 1, final: true, same: true, resultPart: 1},
		{name: "a new single-part cast after the seal", cur: &sealedOne, seen: &sealedOne, part: 1, final: true, write: true, late: true, resultPart: 1},
		{name: "a new cast's unmarked first part after the seal", cur: &sealed, seen: &sealed, part: 1, write: true, late: true, resultPart: 0},
		{name: "an unmarked first part, same bytes, after the seal", cur: &sealed, seen: &sealed, part: 1, same: true, resultPart: 2},
		{name: "an interim first part that arrives after the seal", cur: &sealed, seen: &sealed, part: 1, begins: true, resultPart: 2},
		{name: "a marked first part the stored one begins with", cur: &sealedOne, seen: &sealedOne, part: 1, final: true, begins: true, write: true, late: true, resultPart: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSealer{}
			if tc.cur != nil {
				c := *tc.cur
				f.seal = &c
			}
			u := &uploadSeal{sealer: f, runID: id, part: tc.part, final: tc.final, seen: tc.seen}
			asked := false
			write, err := u.Admit(ctx, nil, func(earlier bool) (bool, error) {
				asked = true
				return tc.same || earlier && tc.begins, nil
			})
			var se recordingSealedError
			switch {
			case tc.sealedErr != 0:
				if !errors.As(err, &se) || se.part != tc.sealedErr {
					t.Fatalf("err %v, want sealed at %d", err, tc.sealedErr)
				}
			case err != tc.err:
				t.Fatalf("err %v, want %v", err, tc.err)
			}
			if write != tc.write || u.lateWrite != tc.late {
				t.Fatalf("write %v late %v, want %v %v", write, u.lateWrite, tc.write, tc.late)
			}
			if asked && (tc.cur == nil || tc.cur.Part == 0 || tc.part > tc.cur.Part) {
				t.Fatal("compared bytes the seal does not cover")
			}
			if write {
				if err := u.Written(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			switch {
			case tc.resultPart < 0 && f.seal != nil:
				t.Fatalf("seal %+v, want none", f.seal)
			case tc.resultPart >= 0 && (f.seal == nil || f.seal.Part != tc.resultPart):
				t.Fatalf("seal %+v, want part %d", f.seal, tc.resultPart)
			}
			if tc.cur != nil && !write && f.seal.Epoch != tc.cur.Epoch {
				t.Fatal("an upload that wrote nothing moved the seal")
			}
		})
	}
}

// A seal that moved between Admit and Written (only an erasure can, since a start waits for the run's lock) fails the
// save, which PGStore rolls back, rather than answering success for bytes the seal no longer describes.
func TestUploadSeal_WrittenFailsWhenTheSealMoved(t *testing.T) {
	ctx := context.Background()
	open := store.RecordingSeal{Epoch: uuid.New()}
	f := &fakeSealer{seal: &open}
	u := &uploadSeal{sealer: f, runID: uuid.New(), part: 2, final: true, seen: &open}
	if write, err := u.Admit(ctx, nil, func(bool) (bool, error) { return false, nil }); err != nil || !write {
		t.Fatalf("admit: %v %v", write, err)
	}
	f.seal = nil
	if err := u.Written(ctx, nil); err == nil {
		t.Fatal("Written succeeded over a seal that moved")
	}
	if f.seal != nil {
		t.Fatalf("Written wrote a seal: %+v", f.seal)
	}
}

// What a recording.upload row says of a late write, by how the save ended: a stored one, or an FSStore save that failed
// after its rename, replaced the recording (late_write); an FSStore save that failed before its bytes were in place
// lifted the seal only (seal_opened); a failed PGStore save rolled both back and says neither.
func TestUploadSeal_LateWriteAudit(t *testing.T) {
	var none *uploadSeal
	if late, opened := none.lateWriteAudit(false); late || opened {
		t.Fatal("no guard said something")
	}
	for _, tc := range []struct {
		name                     string
		u                        uploadSeal
		stored, late, sealOpened bool
	}{
		{name: "no late write", u: uploadSeal{placed: true}, stored: true},
		{name: "stored", u: uploadSeal{lateWrite: true, inTx: true}, stored: true, late: true},
		{name: "fs, failed after the rename", u: uploadSeal{lateWrite: true, placed: true}, late: true},
		{name: "fs, failed before the rename", u: uploadSeal{lateWrite: true}, sealOpened: true},
		{name: "pg, rolled back", u: uploadSeal{lateWrite: true, inTx: true}},
	} {
		if late, opened := tc.u.lateWriteAudit(tc.stored); late != tc.late || opened != tc.sealOpened {
			t.Errorf("%s: late_write %v seal_opened %v, want %v %v", tc.name, late, opened, tc.late, tc.sealOpened)
		}
	}
}

// sealTestTx is a transaction no call reaches: what a PGStore save hands its guard, to a guard over fakeSealer.
type sealTestTx struct{ pgx.Tx }

// The guard's own steps decide what its row says of a new cast's part 1 over a sealed recording that then failed: an
// opening inside the save's transaction (PGStore) went with it; one outside (FSStore) stands, as seal_opened until
// Placed reports that the bytes replaced the recording.
func TestUploadSeal_StepsDecideTheAudit(t *testing.T) {
	differ := func(bool) (bool, error) { return false, nil }
	for _, tc := range []struct {
		name         string
		tx           pgx.Tx
		placed       bool
		late, opened bool
	}{
		{name: "pg, before its commit", tx: sealTestTx{}},
		{name: "fs, before its rename", opened: true},
		{name: "fs, after its rename", placed: true, late: true},
	} {
		sealed := store.RecordingSeal{Part: 1, Epoch: uuid.New()}
		u := &uploadSeal{sealer: &fakeSealer{seal: &sealed}, runID: uuid.New(), part: 1, final: true, seen: &sealed}
		if write, err := u.Admit(context.Background(), tc.tx, differ); err != nil || !write {
			t.Fatalf("%s: Admit = %v %v, want the opening", tc.name, write, err)
		}
		if tc.placed {
			u.Placed()
		}
		if late, opened := u.lateWriteAudit(false); late != tc.late || opened != tc.opened {
			t.Errorf("%s: late_write %v seal_opened %v, want %v %v", tc.name, late, opened, tc.late, tc.opened)
		}
	}
}

// sealerOnly is a store whose only working methods are fakeSealer's.
type sealerOnly struct {
	store.Store
	*fakeSealer
}

// A start on a recording store with no run lock opens the run's cast all the same and logs an error saying so; with
// recording off it opens it without a word.
func TestUnsealRunRecording_StoreWithoutARunLock(t *testing.T) {
	for name, rs := range map[string]recording.Store{"recording off": nil, "store without a lock": &fakeRecordingStore{}} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			f := &fakeSealer{}
			s := &Server{cfg: Config{Store: sealerOnly{fakeSealer: f}, RecordingStore: rs}}
			if err := s.unsealRunRecording(context.Background(), types.AgentRun{ID: uuid.New()}); err != nil || f.seal == nil || f.seal.Part != 0 {
				t.Fatalf("start: %v, seal %+v; want an open cast", err, f.seal)
			}
			if logged := strings.Contains(logs.String(), "has no run lock"); logged != (rs != nil) {
				t.Fatalf("logged %v, want %v: %q", logged, rs != nil, logs.String())
			}
		})
	}
}

// blockingSealer is a RecordingSealer whose UnsealRecording answers only when its context ends: a database that does not
// answer.
type blockingSealer struct{ fakeSealer }

func (*blockingSealer) UnsealRecording(ctx context.Context, _ store.Querier, _ uuid.UUID) error {
	<-ctx.Done()
	return ctx.Err()
}

// A start whose context never ends, as dispatch's does not, fails within the bound when the database does not answer,
// with recording off and on a recording store without a run lock alike.
func TestUnsealRunRecording_BoundedWithoutARunLock(t *testing.T) {
	for name, rs := range map[string]recording.Store{"recording off": nil, "store without a lock": &fakeRecordingStore{}} {
		t.Run(name, func(t *testing.T) {
			captureSlog(t)
			st := struct {
				store.Store
				*blockingSealer
			}{blockingSealer: &blockingSealer{}}
			s := &Server{cfg: Config{Store: st, RecordingStore: rs}, recordingStartFenceWaitOverride: 50 * time.Millisecond}
			done := make(chan error, 1)
			go func() {
				done <- s.unsealRunRecording(context.WithoutCancel(context.Background()), types.AgentRun{ID: uuid.New()})
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after 50ms") {
					t.Fatalf("start: %v; want the bound's timeout", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("start still waiting on the database 10s past a 50ms bound")
			}
		})
	}
}

// fencedRecordingStore is a recording store with a run fence. It runs fn at once; with lockErr set it waits instead for
// its context to end and fails with lockErr's error, as a lock step that never got the lock.
type fencedRecordingStore struct {
	fakeRecordingStore
	lockErr func(ctx context.Context) error
	fences  int
}

func (f *fencedRecordingStore) FenceRun(ctx context.Context, _ string, fn func(pgx.Tx) error) error {
	f.fences++
	if f.lockErr != nil {
		<-ctx.Done()
		return f.lockErr(ctx)
	}
	return fn(nil)
}

// A run whose recording level resolved to off opens its cast without the store's run lock, so its start never
// depends on that lock (FSStore's is a file in the recordings directory); a run with any other level, or none, opens
// it under the lock.
func TestUnsealRunRecording_RecordingOffTakesNoLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		run   types.AgentRun
		fence bool
	}{
		{"level off", types.AgentRun{RecordingLevel: types.RecordingOff}, false},
		{"marked policy_off", types.AgentRun{NotRecorded: types.NotRecordedPolicyOff}, false},
		{"level terminal", types.AgentRun{RecordingLevel: types.RecordingTerminal}, true},
		{"level screen_actions", types.AgentRun{RecordingLevel: types.RecordingScreenActions}, true},
		{"no level", types.AgentRun{}, true},
		{"runner declined", types.AgentRun{NotRecorded: types.NotRecordedRunnerDeclined}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSealer{seal: &store.RecordingSeal{Part: 2, Epoch: uuid.New()}}
			rs := &fencedRecordingStore{}
			s := &Server{cfg: Config{Store: sealerOnly{fakeSealer: f}, RecordingStore: rs}}
			tc.run.ID = uuid.New()
			if err := s.unsealRunRecording(context.Background(), tc.run); err != nil || f.seal == nil || f.seal.Part != 0 {
				t.Fatalf("start: %v, seal %+v; want an open cast", err, f.seal)
			}
			if (rs.fences == 1) != tc.fence || rs.fences > 1 {
				t.Fatalf("FenceRun called %d times, want the lock %v", rs.fences, tc.fence)
			}
		})
	}
}

// A start's bounded opening of the cast names the step its timeout ended: the run's lock, the database before the lock,
// or neither when the write under the lock was what waited. A start whose own context ended first gets that context's
// error as it is, with no timeout named.
func TestUnsealRunRecording_TimeoutNamesItsStep(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lockErr func(ctx context.Context) error
		want    string
	}{
		{"the write under the lock", nil, "timed out after 50ms: "},
		{"the run's lock", func(ctx context.Context) error {
			return fmt.Errorf("%w: waiting for the run's lock: %w", recording.ErrRunLock, ctx.Err())
		}, "timed out after 50ms waiting for the run's recording lock: "},
		{"the database before the lock", func(ctx context.Context) error {
			return fmt.Errorf("%w: %w: %w", recording.ErrRunLock, recording.ErrRunLockDatabase, ctx.Err())
		}, "timed out after 50ms before the run's recording lock was taken: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := struct {
				store.Store
				*blockingSealer
			}{blockingSealer: &blockingSealer{}}
			s := &Server{cfg: Config{Store: st, RecordingStore: &fencedRecordingStore{lockErr: tc.lockErr}},
				recordingStartFenceWaitOverride: 50 * time.Millisecond}
			err := s.unsealRunRecording(context.WithoutCancel(context.Background()), types.AgentRun{ID: uuid.New()})
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("start: %v; want %q", err, tc.want)
			}
			if tc.lockErr == nil && strings.Contains(err.Error(), "waiting for") {
				t.Fatalf("start: %v; a timeout of the write names a wait it did not have", err)
			}
		})
	}
	t.Run("the start's own context cancelled", func(t *testing.T) {
		st := struct {
			store.Store
			*blockingSealer
		}{blockingSealer: &blockingSealer{}}
		s := &Server{cfg: Config{Store: st, RecordingStore: &fencedRecordingStore{}}, recordingStartFenceWaitOverride: time.Minute}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(50*time.Millisecond, cancel)
		err := s.unsealRunRecording(ctx, types.AgentRun{ID: uuid.New()})
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
			t.Fatalf("start: %v; want its own context's error, with no bound named", err)
		}
	})
}

// A new cast's part 1 over a sealed recording on FSStore, whose seal moves are not undone with a failed save: a failure
// before the rename leaves the bytes and reports the opened seal; one after it (the final seal fails) leaves the new
// bytes and reports the late write, and the replaced part, which a failure row carries.
func TestUploadSeal_FSFailuresAroundTheRename(t *testing.T) {
	for _, after := range []bool{false, true} {
		ctx, id := context.Background(), uuid.New()
		dir := t.TempDir()
		fs, err := recording.NewFSStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := fs.SaveCast(ctx, id.String(), strings.NewReader("old cast")); err != nil {
			t.Fatal(err)
		}
		sealed := store.RecordingSeal{Part: 1, Epoch: uuid.New()}
		f := &fakeSealer{seal: &sealed}
		f.beforeMove = func(n int) error {
			switch {
			case n == 1 && !after: // the opening, in Admit: take the staged file away so its rename fails
				staged, _ := filepath.Glob(filepath.Join(dir, ".tmp-cast-"+id.String()+"*"))
				for _, p := range staged {
					_ = os.Remove(p)
				}
			case n == 2 && after: // the final seal, in Written, after the rename
				return errors.New("seal write failed")
			}
			return nil
		}
		u := &uploadSeal{sealer: f, runID: id, part: 1, final: true, seen: &sealed}
		var rep recording.SaveReport
		if err := fs.SaveCast(recording.WithSaveReport(recording.WithSaveGuard(ctx, u), &rep), id.String(), strings.NewReader("new cast")); err == nil {
			t.Fatalf("after=%v: the save succeeded", after)
		}
		late, opened := u.lateWriteAudit(false)
		if wantRep := (recording.SaveReport{Replaced: after, PrevBytes: 8, Bytes: 8}); after && rep != wantRep || !after && rep.Replaced {
			t.Fatalf("after=%v: report %+v", after, rep)
		}
		want := "old cast"
		if after {
			want = "new cast"
		}
		rc, err := fs.OpenCast(ctx, id.String())
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != want || late != after || opened == after {
			t.Fatalf("after=%v: stored %q, late_write %v, seal_opened %v", after, got, late, opened)
		}
		if f.seal == nil || f.seal.Part != 0 || f.seal.Epoch == sealed.Epoch {
			t.Fatalf("after=%v: seal %+v, want the opened cast", after, f.seal)
		}
	}
}

// A new cast's part 1 over a seal on FSStore is a late write whether or not part 1 was stored: a marked part 2 can seal
// a cast with no part 1. It reports a replacement only when other bytes were stored for part 1.
func TestUploadSeal_LateWriteReportsAReplacementOnlyOverStoredBytes(t *testing.T) {
	for _, stored := range []bool{false, true} {
		ctx, id := context.Background(), uuid.New()
		fs, err := recording.NewFSStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if stored {
			if err := fs.SaveCast(ctx, id.String(), strings.NewReader("old cast")); err != nil {
				t.Fatal(err)
			}
		}
		sealed := store.RecordingSeal{Part: 2, Epoch: uuid.New()}
		u := &uploadSeal{sealer: &fakeSealer{seal: &sealed}, runID: id, part: 1, final: true, seen: &sealed}
		var rep recording.SaveReport
		if err := fs.SaveCast(recording.WithSaveReport(recording.WithSaveGuard(ctx, u), &rep), id.String(), strings.NewReader("new cast")); err != nil {
			t.Fatalf("stored=%v: %v", stored, err)
		}
		late, _ := u.lateWriteAudit(true)
		want := recording.SaveReport{}
		if stored {
			want = recording.SaveReport{Replaced: true, PrevBytes: 8, Bytes: 8}
		}
		if !late || rep != want {
			t.Fatalf("stored=%v: late_write %v, report %+v, want true and %+v", stored, late, rep, want)
		}
	}
}

// flushed follows the row's source: final stdout neither incomplete nor a gap, a pane snapshot that is not a gap,
// and recording output read under the seal that stands now.
func TestRunOutputFlushed(t *testing.T) {
	at := time.Now()
	e, other := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name string
		row  store.RunOutput
		want bool
	}{
		{"pending", store.RunOutput{Source: "stdout"}, false},
		{"stdout", store.RunOutput{Source: "stdout", CapturedAt: &at}, true},
		{"stdout truncated", store.RunOutput{Source: "stdout", CapturedAt: &at, Truncated: true}, true},
		{"stdout incomplete", store.RunOutput{Source: "stdout", CapturedAt: &at, Incomplete: true}, false},
		{"stdout gap", store.RunOutput{Source: "stdout", CapturedAt: &at, CaptureGap: true}, false},
		{"pane", store.RunOutput{Source: paneSnapshotSource, CapturedAt: &at}, true},
		{"pane gap", store.RunOutput{Source: paneSnapshotSource, CapturedAt: &at, CaptureGap: true}, false},
		{"recording unsealed", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, ReadUnderSeal: &e}, false},
		{"recording read before the seal", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, Seal: &e}, false},
		{"recording read under the seal", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, ReadUnderSeal: &e, Seal: &e}, true},
		{"recording read under a replaced seal", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, ReadUnderSeal: &e, Seal: &other}, false},
		{"recording that filled stdout", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, ReadUnderSeal: &e, Seal: &e, FillsStdout: true}, false},
		{"recording gap", store.RunOutput{Source: recordingOutputSource, CapturedAt: &at, Incomplete: true, CaptureGap: true, ReadUnderSeal: &e, Seal: &e}, false},
		{"unknown source", store.RunOutput{Source: "other", CapturedAt: &at}, false},
	} {
		if got := runOutputFlushed(tc.row); got != tc.want {
			t.Errorf("%s: flushed %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The parts counter counts the parts OpenJoined joins: a header-only last part counts and adds no bytes, and a part
// of an earlier cast (another header) ends the count where the join ends.
func TestPartCounter_CountsThePartsJoined(t *testing.T) {
	ctx := context.Background()
	rs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New().String()
	other := strings.Replace(partsHeader, "1700000000", "1600000000", 1)
	save := func(part int, body string) {
		t.Helper()
		if part == 1 {
			err = rs.SaveCast(ctx, id, strings.NewReader(body))
		} else {
			err = rs.SaveCastNamed(ctx, id, recording.PartSuffix(part), strings.NewReader(body))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() (string, int) {
		t.Helper()
		c := &partCounter{Store: rs}
		rc, err := recording.OpenJoined(ctx, c, id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		return string(b), c.joined()
	}
	save(1, partsHeader+`[0.5,"o","one"]`+"\n")
	save(2, partsHeader+`[1.5,"o","two"]`+"\n")
	before, n := read()
	if n != 2 {
		t.Fatalf("two parts joined, counted %d", n)
	}
	save(3, partsHeader)
	after, n := read()
	if n != 3 || after != before {
		t.Fatalf("header-only part 3: counted %d, bytes %q, want 3 and %q", n, after, before)
	}
	save(4, other+`[9,"o","earlier cast"]`+"\n")
	if got, n := read(); n != 3 || got != before {
		t.Fatalf("a part of an earlier cast: counted %d, bytes %q", n, got)
	}
	// A seal leaves every part above the sealed one out of the join, and the join that reached the sealed part names it.
	seal := store.RecordingSeal{Part: 1, Epoch: uuid.New()}
	limited := &partCounter{Store: rs, seal: &seal}
	lrc, err := recording.OpenJoined(ctx, limited, id)
	if err != nil {
		t.Fatal(err)
	}
	lb, err := io.ReadAll(lrc)
	_ = lrc.Close()
	if err != nil || string(lb) != partsHeader+`[0.5,"o","one"]`+"\n" || limited.joined() != 1 {
		t.Fatalf("seal at 1: counted %d, bytes %q, err %v", limited.joined(), lb, err)
	}
	if got := limited.sealRead(); got == nil || *got != seal.Epoch {
		t.Fatalf("a join up to the sealed part: sealRead %v", got)
	}
	below := &partCounter{Store: rs, seal: &store.RecordingSeal{Part: 4, Epoch: uuid.New()}}
	src, err := recording.OpenJoined(ctx, below, id)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(src)
	_ = src.Close()
	if below.joined() != 3 || below.sealRead() != nil {
		t.Fatalf("a join that stopped below the sealed part: counted %d, sealRead %v", below.joined(), below.sealRead())
	}

	short := uuid.New().String()
	if err := rs.SaveCast(ctx, short, strings.NewReader(`{"version":2}`)); err != nil {
		t.Fatal(err)
	}
	c := &partCounter{Store: rs}
	rc, err := recording.OpenJoined(ctx, c, short)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(rc)
	_ = rc.Close()
	if n := c.joined(); n != 1 {
		t.Fatalf("a cast with no complete header line: counted %d, want 1", n)
	}
}
