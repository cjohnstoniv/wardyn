// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// diesAfterFreeze runs one pause sweep on a server that dies once its freeze has landed: nothing after the freeze
// runs (runtime.Goexit ends the sweep's goroutine as the process's end would, and the run's lock goes with it). The
// run's request then closes, and the server that comes back has nothing of the dead one in memory.
func diesAfterFreeze(t *testing.T) (*pauseFixture, *Server) {
	t.Helper()
	f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
	f.st.open, f.st.waiting = true, true
	f.rn.onFreeze = runtime.Goexit
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.srv.sweepRunPauses(context.Background())
	}()
	<-done
	f.rn.onFreeze = nil
	if freezes, _ := f.rn.counts(); freezes != 1 {
		t.Fatalf("freezes = %d, want the one freeze that landed before the server died", freezes)
	}
	if at, _ := f.st.paused(); at != nil {
		t.Fatal("the run was marked paused, but the server died before its mark")
	}
	f.st.mu.Lock()
	f.st.open, f.st.waiting = false, false
	f.st.mu.Unlock()
	restarted := New(f.srv.cfg)
	restarted.approvalClosed(context.Background(), f.run.ID)
	return f, restarted
}

// TestRunPause_AFreezeThatNeverReachedItsMarkIsThawed: a server that dies between a pause's freeze and its mark leaves
// a frozen agent under a row that is not paused. Nothing that reads the row finds it: the request's close resumes
// nothing, and Resume answered 200 {"paused": false} over the frozen sandbox. The pause records its intent before the
// freeze, so the restarted server's Resume, or its pause sweep once the record is due, thaws the sandbox to its row.
// Resume keeps the record: a freeze still in flight can land after its thaw, and the sweep's settle is what follows it.
func TestRunPause_AFreezeThatNeverReachedItsMarkIsThawed(t *testing.T) {
	t.Run("Resume", func(t *testing.T) {
		f, srv := diesAfterFreeze(t)
		owner := ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)
		w := doSSO(t, srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/resume", owner, "")
		_, thaws := f.rn.counts()
		if w.Code != http.StatusOK || thaws != 1 || f.st.owing() != 1 {
			t.Fatalf("Resume = %d %s, thaws %d, settle records %d; want the frozen sandbox thawed before the answer and its record kept for the sweep",
				w.Code, w.Body.String(), thaws, f.st.owing())
		}
		f.st.settleDue()
		if err := srv.sweepRunPauses(context.Background()); err != nil {
			t.Fatalf("sweepRunPauses: %v", err)
		}
		if at, _ := f.st.paused(); at != nil || f.st.owing() != 0 {
			t.Fatalf("paused %v, settle records %d; want the sweep to leave the resumed run running and clear its record", at != nil, f.st.owing())
		}
	})
	t.Run("the pause sweep", func(t *testing.T) {
		f, srv := diesAfterFreeze(t)
		f.st.settleDue()
		if err := srv.sweepRunPauses(context.Background()); err != nil {
			t.Fatalf("sweepRunPauses: %v", err)
		}
		if _, thaws := f.rn.counts(); thaws != 1 || f.st.owing() != 0 {
			t.Fatalf("thaws %d, settle records %d; want the sweep to thaw the unmarked freeze and clear its record", thaws, f.st.owing())
		}
	})
	t.Run("a Resume whose thaw fails keeps the record", func(t *testing.T) {
		old := pauseRuntimeCallTimeout
		pauseRuntimeCallTimeout = 50 * time.Millisecond
		t.Cleanup(func() { pauseRuntimeCallTimeout = old })
		f, srv := diesAfterFreeze(t)
		srv.cfg.Runner = &hungRuntime{pauseRunner: f.rn}
		owner := ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)
		if w := doSSO(t, srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/resume", owner, ""); w.Code != http.StatusBadGateway || f.st.owing() != 1 {
			t.Fatalf("Resume = %d %s, settle records %d; want 502 with the record kept for the sweep", w.Code, w.Body.String(), f.st.owing())
		}
	})
}

// intentFailingStore is pauseStore whose pause intent cannot be written.
type intentFailingStore struct{ *pauseStore }

func (intentFailingStore) NotePauseIntent(context.Context, uuid.UUID, time.Duration) (time.Time, bool, error) {
	return time.Time{}, false, errors.New("database unavailable")
}

// TestRunPause_NoIntentNoFreeze: a pause whose intent cannot be recorded freezes nothing, so no freeze can outlive a
// server that dies before its mark with nothing to say it happened.
func TestRunPause_NoIntentNoFreeze(t *testing.T) {
	f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
	f.st.open, f.st.waiting = true, true
	f.srv.cfg.Store = intentFailingStore{f.st}
	f.sweep(t)
	freezes, _ := f.rn.counts()
	if at, _ := f.st.paused(); freezes != 0 || at != nil {
		t.Fatalf("freezes %d, paused %v; want nothing frozen without its intent recorded", freezes, at != nil)
	}
}

// TestRunPause_AnIntentIsClearedOnlyByThePauseThatWroteIt: a pause whose mark lands deletes the record it wrote. A
// freeze that fails leaves its record to the sweep, since the error can hide a freeze that landed (a reply lost on
// its way back). A record already held when the pause began is another settle's and is kept, moved forward at most.
func TestRunPause_AnIntentIsClearedOnlyByThePauseThatWroteIt(t *testing.T) {
	waiting := func(t *testing.T) *pauseFixture {
		f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
		f.st.open, f.st.waiting = true, true
		return f
	}
	t.Run("a pause that lands its mark", func(t *testing.T) {
		f := waiting(t)
		f.sweep(t)
		if at, _ := f.st.paused(); at == nil || f.st.owing() != 0 {
			t.Fatalf("paused %v, settle records %d; want the run paused and no record left", at != nil, f.st.owing())
		}
	})
	t.Run("a freeze the runtime refuses is left to the sweep", func(t *testing.T) {
		f := waiting(t)
		rn := &frozenRunner{pauseRunner: f.rn}
		rn.failFreezes.Store(1)
		f.srv.cfg.Runner = rn
		f.sweep(t)
		if at, _ := f.st.paused(); at != nil || f.st.owing() != 1 {
			t.Fatalf("paused %v, settle records %d; want the run left unmarked and its record kept", at != nil, f.st.owing())
		}
		f.st.mu.Lock()
		f.st.open, f.st.waiting = false, false
		f.st.mu.Unlock()
		f.st.settleDue()
		f.sweep(t)
		if _, thaws := rn.counts(); thaws != 1 || f.st.owing() != 0 {
			t.Fatalf("thaws %d, settle records %d; want the sweep to thaw the sandbox to its row once due and clear the record", thaws, f.st.owing())
		}
	})
	t.Run("a record held before the pause", func(t *testing.T) {
		f := waiting(t)
		due, err := f.st.NotePauseSettle(context.Background(), f.run.ID, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		f.sweep(t)
		if at, _ := f.st.paused(); at == nil {
			t.Fatal("the pause did not mark the run")
		}
		if got, _ := f.st.PauseSettleFor(context.Background(), f.run.ID); !got.Truncate(time.Millisecond).Equal(due.Truncate(time.Millisecond)) {
			t.Fatalf("the record held before the pause reads due %v, want %v kept", got, due)
		}
	})
}

// clearRaceStore runs onClear once, after a sweep's settle has given the run's lock back and before its delete of the
// record, and never clears a pause, as a server that stops right after its thaw does not.
type clearRaceStore struct {
	*pauseStore
	onClear func()
}

func (s *clearRaceStore) ClearPauseSettle(ctx context.Context, id uuid.UUID, due time.Time) error {
	if f := s.onClear; f != nil {
		s.onClear = nil
		f()
	}
	return s.pauseStore.ClearPauseSettle(ctx, id, due)
}

func (s *clearRaceStore) ClearRunPaused(context.Context, uuid.UUID) (bool, error) {
	return false, errors.New("the server stopped")
}

// TestRunPause_AResumeKeepsItsRecordFromAnEarlierSettlesClear: a sweep's last settle of an old record gives the run's
// lock back before it deletes the record. A Resume that thaws in between and never clears the pause keeps a record, so
// the next sweep freezes the sandbox to its paused row again.
func TestRunPause_AResumeKeepsItsRecordFromAnEarlierSettlesClear(t *testing.T) {
	f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
	f.st.open, f.st.waiting = true, true
	f.sweep(t)
	if _, err := f.st.NotePauseSettle(context.Background(), f.run.ID, 0); err != nil {
		t.Fatal(err)
	}
	f.st.settleDue()
	st := &clearRaceStore{pauseStore: f.st}
	st.onClear = func() {
		ctx, unlock, ok := f.srv.tryLockRunOp(context.Background(), f.run.ID)
		if !ok {
			t.Fatal("the run's lock was still held at the clear")
		}
		defer unlock()
		run, err := st.GetRun(ctx, f.run.ID)
		if err != nil || run.PausedAt == nil {
			t.Fatalf("paused %v, %v; want a paused run to resume", run.PausedAt != nil, err)
		}
		if err := f.srv.resumeRun(ctx, st, run, types.ActorSystem, "wardynd", "request_closed"); err == nil {
			t.Fatal("the resume reported success with its pause never cleared")
		}
	}
	f.srv.cfg.Store = st
	f.sweep(t)
	if _, thaws := f.rn.counts(); st.onClear != nil || thaws != 1 || f.st.owing() != 1 {
		t.Fatalf("raced %v, thaws %d, settle records %d; want the resume's record kept", st.onClear == nil, thaws, f.st.owing())
	}
	before, _ := f.rn.counts()
	f.st.settleDue()
	f.sweep(t)
	if freezes, _ := f.rn.counts(); freezes != before+1 || f.st.owing() != 0 {
		t.Fatalf("freezes %d, settle records %d; want the sandbox frozen to its row once more and the record cleared", freezes-before, f.st.owing())
	}
}

// TestRunPause_ACompensationDeletesOnlyItsOwnRecord: a pause that lost its lock can compensate after a Resume took the
// run and renewed the pause's record for its own thaw. The compensation then leaves that record to the sweep, whatever
// the row reads, and one that finds the run marked paused moves nothing and deletes nothing.
func TestRunPause_ACompensationDeletesOnlyItsOwnRecord(t *testing.T) {
	for _, tc := range []struct {
		name            string
		renewed, paused bool
		thaws, owing    int
	}{
		{"its own record, the run not paused", false, false, 1, 0},
		{"its own record, the run marked paused", false, true, 0, 1},
		{"a resume renewed the record, the run not paused", true, false, 1, 1},
		{"a resume renewed the record, the run marked paused", true, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPauseFixture(t, time.Hour)
			ctx, unlock, ok := f.srv.tryLockRunOp(context.Background(), f.run.ID)
			if !ok {
				t.Fatal("the run's lock was held")
			}
			defer unlock()
			due, wrote, ok := f.srv.notePauseIntent(ctx, f.run.ID)
			if !ok || !wrote {
				t.Fatalf("the pause's intent: wrote %v, ok %v", wrote, ok)
			}
			if tc.renewed {
				if _, wrote, ok := f.srv.notePauseIntent(ctx, f.run.ID); !ok || wrote {
					t.Fatalf("the resume's intent: wrote %v, ok %v; want the held record renewed", wrote, ok)
				}
			}
			if tc.paused {
				at := time.Now()
				f.st.mu.Lock()
				f.st.run.PausedAt, f.st.run.PausedReason = &at, types.PauseIdle
				f.st.mu.Unlock()
			}
			f.srv.undoFreeze(context.Background(), ctx, f.rn, f.run, types.PauseIdle, due, wrote)
			if _, thaws := f.rn.counts(); thaws != tc.thaws || f.st.owing() != tc.owing {
				t.Fatalf("thaws %d, settle records %d; want %d and %d", thaws, f.st.owing(), tc.thaws, tc.owing)
			}
		})
	}
}

// TestRunPause_AnIntentComesDueAfterTheFreezeAndTheMark: the record a pause writes before its freeze is not due until
// the freeze's bound and the mark's have passed, so the sweep does not settle it while that pause may still be
// freezing or marking.
func TestRunPause_AnIntentComesDueAfterTheFreezeAndTheMark(t *testing.T) {
	began := time.Now()
	f, srv := diesAfterFreeze(t)
	due, err := f.st.PauseSettleFor(context.Background(), f.run.ID)
	if want := began.Add(pauseRuntimeCallTimeout + heldWriteBound); err != nil || due.Before(want) {
		t.Fatalf("the intent is due %v (%v); want no sooner than %v", due, err, want)
	}
	if err := srv.sweepRunPauses(context.Background()); err != nil {
		t.Fatalf("sweepRunPauses: %v", err)
	}
	if _, thaws := f.rn.counts(); thaws != 0 || f.st.owing() != 1 {
		t.Fatalf("thaws %d, settle records %d; want an intent that is not yet due left alone by the sweep", thaws, f.st.owing())
	}
}

// hungIntentStore is pauseStore whose pause intent write and settle record read never answer: each waits for its
// context to end.
type hungIntentStore struct{ *pauseStore }

func (hungIntentStore) NotePauseIntent(ctx context.Context, _ uuid.UUID, _ time.Duration) (time.Time, bool, error) {
	<-ctx.Done()
	return time.Time{}, false, ctx.Err()
}

func (hungIntentStore) PauseSettleFor(ctx context.Context, _ uuid.UUID) (time.Time, error) {
	<-ctx.Done()
	return time.Time{}, ctx.Err()
}

// TestRunPause_AHungIntentCallFreesTheRunLock: the pause writes its intent, and a person's thaw reads the run's settle
// record, under the run's lock on a context with no deadline. A call that never answers ends at heldStoreCallBound:
// the pause freezes nothing, the thaw answers an error rather than a run that is not paused, and the run's lock is
// free again.
func TestRunPause_AHungIntentCallFreesTheRunLock(t *testing.T) {
	old := heldStoreCallBound
	heldStoreCallBound = 50 * time.Millisecond
	t.Cleanup(func() { heldStoreCallBound = old })
	t.Run("the pause's intent", func(t *testing.T) {
		f := newPauseFixture(t, pauseWaitingAfter+time.Minute)
		f.st.open, f.st.waiting = true, true
		f.srv.cfg.Store = hungIntentStore{f.st}
		lockFreesWithin(t, f.srv, f.run.ID, "the pause's intent write", func(ctx context.Context) { _ = f.srv.sweepRunPauses(ctx) })
		if freezes, _ := f.rn.counts(); freezes != 0 {
			t.Fatalf("freezes %d; want nothing frozen without its intent recorded", freezes)
		}
	})
	t.Run("a thaw's read of the settle record", func(t *testing.T) {
		f := newPauseFixture(t, time.Minute)
		f.srv.cfg.Store = hungIntentStore{f.st}
		var err error
		lockFreesWithin(t, f.srv, f.run.ID, "a thaw's settle record read", func(ctx context.Context) {
			err = f.srv.thawForExec(ctx, f.run, types.ActorHuman, pauseOwner, "presence")
		})
		if err == nil {
			t.Fatal("a settle record read that never answered was taken as no record held")
		}
	})
}

// TestResumeRun_AThawThatNeverReachedItsClearIsFrozenAgain: a resume that stops between its thaw and its clear, the
// server gone or the clear refused, leaves a running agent under a row that still reads paused. The resume records its
// intent before the thaw, so the pause sweep freezes the sandbox back to its row once the record is due. A resume that
// lands clears the record, and one that cannot record it thaws nothing.
func TestResumeRun_AThawThatNeverReachedItsClearIsFrozenAgain(t *testing.T) {
	resume := func(f *pauseFixture, st store.RunPauser) error {
		return f.srv.resumeRun(context.Background(), st, f.st.run, types.ActorHuman, pauseOwner, "resume")
	}
	settles := func(t *testing.T, f *pauseFixture) {
		t.Helper()
		if _, thaws := f.rn.counts(); thaws != 1 || f.st.owing() != 1 {
			t.Fatalf("thaws %d, settle records %d; want the thaw made under a record", thaws, f.st.owing())
		}
		f.st.settleDue()
		f.sweep(t)
		if freezes, _ := f.rn.counts(); freezes != 1 || f.st.owing() != 0 {
			t.Fatalf("freezes %d, settle records %d; want the paused run frozen again and its record cleared", freezes, f.st.owing())
		}
		if at, _ := f.st.paused(); at == nil {
			t.Fatal("the settle resumed a run whose row reads paused")
		}
	}
	t.Run("the server dies", func(t *testing.T) {
		f, _, _ := pausedRunClock(t, 0)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = resume(f, clearHook{f.st, func() error { runtime.Goexit(); return nil }})
		}()
		<-done
		settles(t, f)
	})
	t.Run("the clear fails", func(t *testing.T) {
		f, _, _ := pausedRunClock(t, 0)
		if err := resume(f, clearHook{f.st, func() error { return errors.New("database unavailable") }}); err == nil {
			t.Fatal("a resume whose clear failed was reported as a resume")
		}
		settles(t, f)
	})
	t.Run("a resume that lands", func(t *testing.T) {
		f, _, _ := pausedRunClock(t, 0)
		if err := resume(f, f.st); err != nil {
			t.Fatal(err)
		}
		if at, _ := f.st.paused(); at != nil || f.st.owing() != 0 {
			t.Fatalf("paused %v, settle records %d; want the run resumed and no record left", at != nil, f.st.owing())
		}
	})
	t.Run("no intent, no thaw", func(t *testing.T) {
		f, _, _ := pausedRunClock(t, 0)
		f.srv.cfg.Store = intentFailingStore{f.st}
		err := resume(f, f.st)
		_, thaws := f.rn.counts()
		if at, _ := f.st.paused(); !errors.Is(err, errPauseIntentUnwritten) || thaws != 0 || at == nil {
			t.Fatalf("resume = %v, thaws %d, paused %v; want it refused with the run left frozen", err, thaws, at != nil)
		}
	})
}

// clearHook is pauseStore whose ClearRunPaused runs before in place of the write.
type clearHook struct {
	*pauseStore
	before func() error
}

func (s clearHook) ClearRunPaused(context.Context, uuid.UUID) (bool, error) { return false, s.before() }
