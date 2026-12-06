// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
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

// A resume keeps a passed slot whose key alone names its run, as a server before the insert held its bookings left
// one whose record failed, while that key is within the 24 hours the sweep replays it in; the next tick replays the
// key and records that run booked once. Without the key, or past those hours, the resume moves to the next start. On
// the base the resume moved past the slot and its run was never recorded.
func TestRunScheduleResume_KeepsAPassedSlotItsKeyAloneBooked(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	ctx := context.Background()
	now := time.Now()
	for _, tc := range []struct {
		name  string
		ago   time.Duration
		keyed bool
	}{
		{"key bound", time.Hour, true},
		{"no key", time.Hour, false},
		{"key past its 24 hours", scheduleReplayWindow + time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(-tc.ago).Truncate(time.Minute), true)
			rule, err := scheduleRuleOf(sc)
			if err != nil {
				t.Fatal(err)
			}
			var a queueAuthority
			if err := json.Unmarshal(sc.Authority, &a); err != nil {
				t.Fatal(err)
			}
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			if tc.keyed {
				r, err := bookingRequest(ctx, sc, a, nil)
				if err != nil {
					t.Fatal(err)
				}
				st.bindKey(r, runID)
			}
			// The resume handler's steps.
			keyed, err := slotKeyBooked(ctx, st, sc, a, now)
			if err != nil {
				t.Fatal(err)
			}
			got, ok, err := st.ResumeRunSchedule(ctx, sc.ID, sc.Authority, now, func(cur store.RunSchedule) time.Time {
				return resumeNext(rule, cur, now, keyed && cur.NextAt.Equal(sc.NextAt))
			})
			if err != nil || !ok {
				t.Fatalf("resume: %v, %v", ok, err)
			}
			want := tc.keyed && tc.ago < scheduleReplayWindow
			if got.NextAt.Equal(sc.NextAt) != want {
				t.Fatalf("the resume moved the schedule to %s; want the slot %s kept %v", got.NextAt, sc.NextAt, want)
			}
			if !want {
				return
			}
			srv := scheduleTestServer(st)
			sw, _ := testSweep(srv, st, now, booking201(runID, true, nil), true)
			if err := sw.run(ctx); err != nil {
				t.Fatal(err)
			}
			if got := st.row(t, sc.ID); got.LastRunID == nil || *got.LastRunID != runID || got.LastOutcome != scheduleOutcomeBooked ||
				!got.NextAt.Equal(rule.nextOccurrence(sc.NextAt)) || fireRowsBooked(srv, runID) != 1 {
				t.Errorf("the tick after the resume: schedule %+v, %d success rows; want run %s recorded booked once", got, fireRowsBooked(srv, runID), runID)
			}
		})
	}
}
