// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A fresh booking is shown booked on its schedule from its insert's commit, so a pause, or a failed read, after the 201
// keeps its run: the sweep cancels nothing and the slot is recorded booked once with one success row, whether this
// sweep records it or another sweep settled the held booking first. On the base the sweep cancelled the run, even one
// another sweep had already recorded booked with its success row.
func TestRunScheduleSweep_AFreshBookingIsKeptOnceShown(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, then := range []string{"paused", "unread"} {
		for _, overlap := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, settled by another sweep first %v", then, overlap), func(t *testing.T) {
				now := time.Now()
				st := newFakeScheduleStore()
				sc := st.seed(now.Add(time.Minute), false)
				rule, err := scheduleRuleOf(sc)
				if err != nil {
					t.Fatal(err)
				}
				runID := uuid.New()
				st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
				srv := scheduleTestServer(st)
				cancels := 0
				kill := func(context.Context, uuid.UUID, string) (bool, error) {
					cancels++
					return true, nil
				}
				other, _ := testSweep(srv, st, now, nil, true)
				other.cancel = kill
				insert := insertBooking(st, runID)
				sw, _ := testSweep(srv, st, now, func(w http.ResponseWriter, r *http.Request) {
					insert(w, r)
					if overlap {
						if err := other.run(context.Background()); err != nil {
							t.Error(err)
						}
					}
					if then == "paused" {
						_, _ = st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now)
					} else {
						st.getErr = errors.New("fake: read failed")
					}
				}, true)
				sw.cancel = kill
				if err := sw.run(context.Background()); (err != nil) != (then == "unread") {
					t.Fatalf("the tick answered %v; want a fault only for the failed read", err)
				}
				st.getErr = nil
				if then == "unread" { // the booking stays held, for the next tick to settle
					next, _ := testSweep(srv, st, now, nil, true)
					next.cancel = kill
					if err := next.run(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				got := st.row(t, sc.ID)
				if cancels != 0 || got.LastRunID == nil || *got.LastRunID != runID || got.LastOutcome != scheduleOutcomeBooked ||
					!got.NextAt.Equal(rule.nextOccurrence(sc.NextAt)) || (got.PausedAt != nil) != (then == "paused") {
					t.Errorf("%d cancels, schedule %+v; want none, run %s recorded booked, the slot moved on and the pause kept", cancels, got, runID)
				}
				if n := fireRowsBooked(srv, runID); n != 1 {
					t.Errorf("success fire rows for the run = %d, want 1", n)
				}
			})
		}
	}
}

// oldResume is a pause and resume by a server older than the authority generation: it stores a fresh authority
// without one, taken at at, so the generation reads as it did.
func oldResume(st *fakeScheduleStore, id uuid.UUID, at time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	sc := st.rows[id]
	sc.PausedAt, sc.PausedReason, sc.AuthorityAt = nil, "", at
	st.rows[id] = sc
}

// A decision the sweep made under the authority it read loses once an older server's resume has replaced that
// authority, though the generation reads the same: the booking's insert stores no run, and a skip or a pause is not
// written. On the base the sweep's writes were fenced on the generation alone, which that resume leaves as it was.
func TestRunScheduleSweep_AnOlderServersResumeVoidsADecision(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []string{"booking", "skip", "pause"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			srv := scheduleTestServer(st)
			resume := func() { oldResume(st, sc.ID, now) }
			create := insertBooking(st, uuid.New())
			if tc == "skip" {
				create = answers(http.StatusUnprocessableEntity)
			}
			sw, _ := testSweep(srv, st, now, func(w http.ResponseWriter, r *http.Request) {
				resume()
				create(w, r)
			}, true)
			if tc == "pause" {
				sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
					resume()
					return false, nil
				}
			}
			_ = sw.run(context.Background())
			got := st.row(t, sc.ID)
			if got.PausedAt != nil || !got.NextAt.Equal(sc.NextAt) || got.LastRunID != nil || got.LastOutcome != "" || st.kills != 0 {
				t.Errorf("the schedule after the older resume = %+v; want it active at %s with nothing recorded", got, sc.NextAt)
			}
			for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
				if ev.Action == "run.schedule.fire" || ev.Action == "run.schedule.pause" {
					t.Errorf("%s row %s written for a decision the resume replaced", ev.Action, ev.Data)
				}
			}
		})
	}
}

// A fresh booking whose schedule its owner deletes before the sweep reads it again keeps its run: no cancel, no blank,
// no failure row, whether another sweep had already recorded it booked with its one success row or not. Only a run
// marked erased, as a person's erasure marks it, is blanked and cancelled. On the base the sweep's failed read alone
// marked, blanked and cancelled the run, and wrote a second, failed row after the success.
func TestRunScheduleSweep_ADeleteAfterTheBookingKeepsTheRun(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		name             string
		overlap, erasure bool
	}{
		{"owner's delete after another sweep's success", true, false},
		{"owner's delete before any record", false, false},
		{"erasure after another sweep's success", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			srv := scheduleTestServer(st)
			cancels := 0
			kill := func(context.Context, uuid.UUID, string) (bool, error) {
				cancels++
				return true, nil
			}
			other, _ := testSweep(srv, st, now, nil, true)
			other.cancel = kill
			insert := insertBooking(st, runID)
			sw, _ := testSweep(srv, st, now, func(w http.ResponseWriter, r *http.Request) {
				insert(w, r)
				if tc.overlap {
					if err := other.run(context.Background()); err != nil {
						t.Error(err)
					}
				}
				_, _ = st.DeleteRunSchedule(context.Background(), sc.ID)
				if tc.erasure {
					st.markErased(runID)
				}
			}, true)
			sw.cancel = kill
			if err := sw.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantSuccess := 0
			if tc.overlap {
				wantSuccess = 1
			}
			gone := fireRowsNaming(srv, scheduleCancelGone)
			st.mu.Lock()
			blanked := slices.Contains(st.blanked, runID)
			st.mu.Unlock()
			if tc.erasure {
				if cancels != 1 || !blanked || len(gone) != 1 || fireRowsBooked(srv, runID) != wantSuccess {
					t.Errorf("%d cancels, blanked %v, gone rows %v, %d success rows; want the erased run blanked and cancelled",
						cancels, blanked, gone, fireRowsBooked(srv, runID))
				}
				return
			}
			if cancels != 0 || blanked || len(gone) != 0 || fireRowsBooked(srv, runID) != wantSuccess {
				t.Errorf("%d cancels, blanked %v, gone rows %v, %d success rows; want the run kept with %d success rows",
					cancels, blanked, gone, fireRowsBooked(srv, runID), wantSuccess)
			}
		})
	}
}

// A booking held on a schedule its owner then pauses is recorded by the next tick, which books nothing: the slot is
// recorded booked with one success row and the pause is kept. On the base the due list, of active schedules only,
// never read it, so it stayed unrecorded until a resume.
func TestRunScheduleSweep_AHeldBookingOnAPausedScheduleIsRecorded(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute), false)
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
	if ok, err := st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now); err != nil || !ok {
		t.Fatalf("pause: %v, %v", ok, err)
	}
	next, creates := testSweep(srv, st, now, nil, true)
	if err := next.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if *creates != 0 || got.PausedAt == nil || got.LastRunID == nil || *got.LastRunID != runID || got.LastOutcome != scheduleOutcomeBooked ||
		!got.NextAt.Equal(rule.nextOccurrence(sc.NextAt)) || fireRowsBooked(srv, runID) != 1 {
		t.Errorf("%d creates, schedule %+v, %d success rows; want run %s recorded booked once, the pause kept", *creates, got, fireRowsBooked(srv, runID), runID)
	}
}
