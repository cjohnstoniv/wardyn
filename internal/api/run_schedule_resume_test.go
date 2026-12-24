// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// insertBooking is a booking's create as the queued insert answers it: for a schedule still active at the slot under
// the authority read, runID stored with its key bound and held on the row as the slot's booking; for one paused,
// moved or resumed since, the answer its sweep records nothing on (store.ErrScheduleBookingStale).
func insertBooking(st *fakeScheduleStore, runID uuid.UUID) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b := scheduleBookingFrom(r.Context())
		st.mu.Lock()
		sc, ok := st.rows[b.Schedule]
		stale := ok && (sc.PausedAt != nil || !sc.NextAt.Equal(b.Slot) || sc.Generation != b.Generation || !sc.AuthorityAt.Equal(b.AuthorityAt))
		if ok && !stale {
			slot, id := b.Slot, runID
			sc.LastDueAt, sc.LastRunID, sc.LastOutcome = &slot, &id, scheduleOutcomeBooked
			st.rows[b.Schedule] = sc
		}
		st.mu.Unlock()
		if stale {
			writeRunCreateKeyInFlight(w)
			return
		}
		st.bindKey(r, runID)
		booking201(runID, false, nil)(w, r)
	}
}

// pauseAndResume is the owner's pause of sc and their resume at at, as the resume handler asks the store for it.
func pauseAndResume(t *testing.T, st *fakeScheduleStore, sc store.RunSchedule, at time.Time) store.RunSchedule {
	t.Helper()
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, at.Add(-time.Second)); err != nil || !ok {
		t.Fatalf("pause: %v, %v", ok, err)
	}
	got, ok, err := st.ResumeRunSchedule(context.Background(), sc.ID, sc.Authority, at, func(cur store.RunSchedule) time.Time {
		return resumeNext(rule, cur, at)
	})
	if err != nil || !ok {
		t.Fatalf("resume: %v, %v", ok, err)
	}
	return got
}

// A booking its sweep has not settled, held on the schedule because a read after it failed, or recorded only by its
// insert because the sweep's own record failed, whose owner pauses the schedule and resumes it just after the slot,
// keeps its slot (resumeNext). The owner can no longer act, so the run's cancel is owed and recorded on that slot,
// whether the resume lands before the next tick or while that tick settles the booking; a cancel that fails stays
// pending, and the tick after it settles the slot cancelled with one run.schedule.fire row for the run. On the base the
// resume moved the schedule to the next day: the booking was no longer held, the owed record lost its compare-and-set,
// and the run was never cancelled or recorded.
func TestRunScheduleSweep_ResumeAfterTheSlotKeepsAnUnsettledBooking(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, stop := range []string{"held after a failed read", "record failed"} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, resumed during the settle %v", stop, during), func(t *testing.T) {
				now := time.Now()
				st := newFakeScheduleStore()
				sc := st.seed(now.Add(2*time.Minute).Truncate(time.Minute), false)
				rule, err := scheduleRuleOf(sc)
				if err != nil {
					t.Fatal(err)
				}
				runID := uuid.New()
				st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
				srv := scheduleTestServer(st)
				sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
				if stop == "record failed" {
					st.advanceErr = errors.New("fake: write failed")
				} else {
					reads := 0
					sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
						if reads++; reads == 2 { // the re-check after the booking
							return false, errors.New("fake: standing read failed")
						}
						return true, nil
					}
				}
				if err := sw.run(context.Background()); err == nil {
					t.Fatal("a tick that could not settle its booking answered clean")
				}
				st.advanceErr = nil
				if got := st.row(t, sc.ID); !scheduleBookingHeld(got) || *got.LastRunID != runID {
					t.Fatalf("after the tick the schedule is %+v; want run %s held for its slot", got, runID)
				}
				late := sc.NextAt.Add(time.Minute)
				at := now
				if !during {
					if got := pauseAndResume(t, st, sc, late); !got.NextAt.Equal(sc.NextAt) {
						t.Fatalf("the resume moved the schedule to %s; want the held slot %s", got.NextAt, sc.NextAt)
					}
					at = late.Add(time.Second)
				}
				sw2, creates := testSweep(srv, st, at, insertBooking(st, uuid.New()), false) // the owner can no longer act
				cancels := 0
				sw2.cancel = func(_ context.Context, id uuid.UUID, _ string) (bool, error) {
					cancels++
					return false, errors.New("fake: kill failed")
				}
				resumed := false
				sw2.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
					if during && !resumed {
						resumed = true
						pauseAndResume(t, st, sc, late) // after the due read, before the owed record
					}
					return false, nil
				}
				if err := sw2.run(context.Background()); err == nil {
					t.Fatal("a tick whose cancel failed answered clean")
				}
				got := st.row(t, sc.ID)
				pending := scheduleOutcomeCancelPending + schedulePausedIdentity
				if *creates != 0 || cancels != 1 || got.LastOutcome != pending || got.LastRunID == nil || *got.LastRunID != runID ||
					!got.LastDueAt.Equal(sc.NextAt) || !got.NextAt.Equal(rule.nextOccurrence(sc.NextAt)) {
					t.Fatalf("after the resume: %d creates, %d cancels, schedule %+v; want run %s recorded %s on its slot and the slot moved on",
						*creates, cancels, got, runID, pending)
				}
				if paused := got.PausedAt != nil; paused == during {
					t.Errorf("paused %v (%q); want the pause written only by a decision under the resumed authority", paused, got.PausedReason)
				}
				if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 0 {
					t.Errorf("fire rows naming %s while the cancel is pending = %v; want none", schedulePausedIdentity, rows)
				}
				sw3, creates3 := testSweep(srv, st, late.Add(2*time.Second), insertBooking(st, uuid.New()), false)
				if err := sw3.run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := st.row(t, sc.ID); *creates3 != 0 || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity {
					t.Errorf("the retry: %d creates, schedule %+v; want the slot settled %s%s", *creates3, got, scheduleOutcomeCancelled, schedulePausedIdentity)
				}
				if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
					t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
				}
			})
		}
	}
}

// A slot booked ahead of its start and recorded booked, whose owner pauses and resumes the schedule before that start,
// is not settled again: the resume picks up after the last slot recorded (resumeNext), so the next tick books nothing
// and writes no second run.schedule.fire row for that run, and the slot after it is booked when it is due. On the base
// the resume put next_at back on the booked slot, which then read as a held booking and was recorded booked again.
func TestRunScheduleSweep_ResumeBeforeABookedSlotFiresOnce(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(2*time.Minute).Truncate(time.Minute), false)
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		t.Fatal(err)
	}
	runID, nextRun := uuid.New(), uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}, nextRun: {ID: nextRun, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
	if err := sw.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	successor := rule.nextOccurrence(sc.NextAt)
	if got := st.row(t, sc.ID); !got.NextAt.Equal(successor) || fireRowsBooked(srv, runID) != 1 {
		t.Fatalf("after the booking: schedule %+v, %d success rows; want it moved to %s with one", got, fireRowsBooked(srv, runID), successor)
	}
	if got := pauseAndResume(t, st, sc, now.Add(20*time.Second)); !got.NextAt.Equal(successor) {
		t.Fatalf("the resume before the booked slot put the schedule at %s; want the slot after it, %s", got.NextAt, successor)
	}
	sw2, creates := testSweep(srv, st, now.Add(30*time.Second), insertBooking(st, uuid.New()), true)
	if err := sw2.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if *creates != 0 || fireRowsBooked(srv, runID) != 1 {
		t.Errorf("the tick after the resume: %d creates, %d success rows for run %s; want none and still one", *creates, fireRowsBooked(srv, runID), runID)
	}
	sw3, creates3 := testSweep(srv, st, successor.Add(-time.Minute), insertBooking(st, nextRun), true)
	if err := sw3.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if *creates3 != 1 || got.LastRunID == nil || *got.LastRunID != nextRun || !got.LastDueAt.Equal(successor) || fireRowsBooked(srv, nextRun) != 1 {
		t.Errorf("at the slot after it: %d creates, schedule %+v; want run %s booked for %s with one success row", *creates3, got, nextRun, successor)
	}
}

// A held booking whose schedule stays paused longer than one period, then is resumed, is settled at its kept slot and
// moves to the first start after the resume, so no start that fell during the pause is booked or recorded missed. On
// the base the settle moved the schedule to the start after the slot, already passed, and the next tick wrote a
// failure row for it.
func TestRunScheduleSweep_ALongPauseBooksNoStartFromThePause(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute).Truncate(time.Minute), false)
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
	st.advanceErr = errors.New("fake: write failed")
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a tick whose record failed answered clean")
	}
	st.advanceErr = nil
	resumedAt := sc.NextAt.Add(25 * time.Hour) // a daily schedule paused past its next start
	if got := pauseAndResume(t, st, sc, resumedAt); !got.NextAt.Equal(sc.NextAt) || !scheduleBookingHeld(got) {
		t.Fatalf("after the resume the schedule is %+v; want its held slot %s kept", got, sc.NextAt)
	}
	for range 2 {
		next, creates := testSweep(srv, st, resumedAt.Add(time.Second), answers(http.StatusUnprocessableEntity), true)
		if err := next.run(context.Background()); err != nil || *creates != 0 {
			t.Fatalf("a tick after the resume: %v, %d creates; want no booking", err, *creates)
		}
	}
	got := st.row(t, sc.ID)
	if got.LastRunID == nil || *got.LastRunID != runID || got.LastOutcome != scheduleOutcomeBooked || !got.NextAt.Equal(rule.nextOccurrence(resumedAt)) {
		t.Errorf("the schedule after the ticks = %+v; want run %s recorded booked and the first start after the resume", got, runID)
	}
	fires := 0
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.schedule.fire" {
			fires++
		}
	}
	if fires != 1 || fireRowsBooked(srv, runID) != 1 {
		t.Errorf("run.schedule.fire rows = %d (%d for the run); want the run's one success row only", fires, fireRowsBooked(srv, runID))
	}
}

// A held booking whose schedule stays paused for days, is resumed, and whose owner the next tick finds no longer live,
// has its cancel owed on the kept slot while a second resume lands in that tick: the owed record moves the schedule to
// the first start after the resume it was read under, so once the cancel settles no start from the pause is recorded
// missed. On the base the owed record moved it to the day after the held slot, days in the past, and the next tick
// recorded that start missed.
func TestRunScheduleSweep_AnOwedCancelAfterALongPauseMovesPastThePause(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute).Truncate(time.Minute), false)
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
	st.advanceErr = errors.New("fake: write failed")
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a tick whose record failed answered clean")
	}
	st.advanceErr = nil
	resumedAt := sc.NextAt.Add(3*24*time.Hour + time.Hour)
	if got := pauseAndResume(t, st, sc, resumedAt); !got.NextAt.Equal(sc.NextAt) || !scheduleBookingHeld(got) {
		t.Fatalf("after the resume the schedule is %+v; want its held slot %s kept", got, sc.NextAt)
	}
	at := resumedAt.Add(time.Second)
	owed, _ := testSweep(srv, st, at, nil, false)
	again := false
	owed.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		if !again {
			again = true
			pauseAndResume(t, st, sc, at.Add(time.Second)) // after the due read, before the owed record
		}
		return false, nil
	}
	_ = owed.run(context.Background())
	next, creates := testSweep(srv, st, at.Add(2*time.Second), answers(http.StatusUnprocessableEntity), true)
	if err := next.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if *creates != 0 || got.PausedAt != nil || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity ||
		!got.NextAt.Equal(rule.nextOccurrence(resumedAt)) {
		t.Errorf("%d creates, schedule %+v; want the cancel settled, the schedule active at the first start after the resume", *creates, got)
	}
}

// A held booking on a schedule paused for days, read paused by the sweep, whose owner resumes it more than a day after
// the authority that sweep read, and whom the sweep then finds no longer live: the owed cancel is recorded on the kept
// slot and moves the schedule to the first start after that resume, the authority the row holds under the write's
// lock, so no start from the pause is recorded missed and nothing is booked. On the base the owed record took its next
// start from the paused row as read, the day after the slot, inside the pause, and the next tick recorded it missed.
func TestRunScheduleSweep_AnOwedCancelFollowsAResumeAfterThePausedRead(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute).Truncate(time.Minute), false)
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
	st.advanceErr = errors.New("fake: write failed")
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a tick whose record failed answered clean")
	}
	st.advanceErr = nil
	if _, ok, err := st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now); err != nil || !ok {
		t.Fatalf("pause: %v, %v", ok, err)
	}
	read := st.row(t, sc.ID)
	resumedAt := sc.NextAt.Add(3*24*time.Hour + time.Hour)
	if resumedAt.Sub(read.AuthorityAt) <= 24*time.Hour {
		t.Fatalf("the resume at %s is within a day of the authority read, %s", resumedAt, read.AuthorityAt)
	}
	owed, _ := testSweep(srv, st, resumedAt.Add(-time.Second), nil, false)
	resumed := false
	owed.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		if !resumed { // after the paused-holds read, before the owed record
			resumed = true
			if _, ok, err := st.ResumeRunSchedule(context.Background(), sc.ID, sc.Authority, resumedAt, func(cur store.RunSchedule) time.Time {
				return resumeNext(rule, cur, resumedAt)
			}); err != nil || !ok {
				t.Fatalf("resume: %v, %v", ok, err)
			}
		}
		return false, nil
	}
	_ = owed.run(context.Background())
	if !resumed {
		t.Fatal("the sweep never read the owner's standing for the paused held booking")
	}
	next, creates := testSweep(srv, st, resumedAt.Add(time.Second), answers(http.StatusUnprocessableEntity), true)
	if err := next.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if *creates != 0 || got.PausedAt != nil || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity ||
		!got.NextAt.Equal(rule.nextOccurrence(resumedAt)) {
		t.Errorf("%d creates, schedule %+v; want the cancel settled, the schedule active at the first start after the resume %s",
			*creates, got, rule.nextOccurrence(resumedAt))
	}
}
