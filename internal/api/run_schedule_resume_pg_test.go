// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A booking against a schedule its owner pauses and resumes, against Postgres (#4597). Guarded by WARDYN_TEST_PG:
// skipped cleanly when unset, must PASS when set.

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

// A booking whose schedule its owner pauses and resumes after the sweep's checks and before the run is stored, keeping
// its next start, is refused at the queued insert under the schedule's row lock: no run, no create key, nothing
// recorded and no run.schedule.fire row. A resume by a server older than the authority generation, which drops it and
// takes a fresh authority time, is refused the same way. The next tick books the slot under the new authority, one run
// recorded booked. On the base the insert locked the schedule by its id alone: the run and its bound key were stored
// for the old authority, and the next tick replayed that key; and the older server's resume, which leaves the
// generation as it was, passed the generation fence alone.
func TestRunSchedule_StaleBookingLeavesNoRunOrKey_PG(t *testing.T) {
	for _, older := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed by an older server %v", older), func(t *testing.T) { staleBooking(t, older) })
	}
}

func staleBooking(t *testing.T, older bool) {
	e := newSchedEnv(t)
	ctx := context.Background()
	v := e.createAs(e.person, "")
	due := e.dueIn(v.ID, time.Minute)
	replaced := false
	e.srv.queueRace = func(point string) {
		if point != queueRaceEnqueueAfterFold || replaced {
			return
		}
		replaced = true
		if older {
			e.exec(`UPDATE run_schedules SET authority = authority - 'schedule_generation', authority_at = clock_timestamp() WHERE id = $1`, v.ID)
			return
		}
		sc := e.schedule(v.ID)
		if ok, err := e.pg.PauseRunSchedule(ctx, v.ID, schedulePausedByOwner, time.Now()); err != nil || !ok {
			t.Errorf("pause in the booking: %v, %v", ok, err)
		}
		keep := func(cur store.RunSchedule) time.Time { return cur.NextAt }
		if _, ok, err := e.pg.ResumeRunSchedule(ctx, v.ID, sc.Authority, time.Now(), keep); err != nil || !ok {
			t.Errorf("resume in the booking: %v, %v", ok, err)
		}
	}
	generation := int64(1)
	if older {
		generation = 0
	}
	e.tick()
	var keys int
	key := idempotencyKeySHA256(fmt.Sprintf("run-schedule:%s:%d", v.ID, due.Unix()))
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM run_create_keys WHERE key_sha256 = $1`, key).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if runs := e.bookedRuns(); !replaced || len(runs) != 0 || keys != 0 {
		t.Fatalf("pause and resume in the booking %v: %d runs, %d create keys; want none of either", replaced, len(runs), keys)
	}
	if sc := e.schedule(v.ID); sc.PausedAt != nil || !sc.NextAt.Equal(due) || sc.LastRunID != nil || sc.LastOutcome != "" || sc.Generation != generation {
		t.Errorf("the schedule after the refused booking = %+v; want it active at %s, generation %d, nothing recorded", sc, due, generation)
	}
	if fires := e.scheduleAudits(v.ID, "run.schedule.fire"); len(fires) != 0 {
		t.Errorf("run.schedule.fire rows for the refused booking = %+v; want none", fires)
	}
	e.tick()
	runs, sc := e.bookedRuns(), e.schedule(v.ID)
	if len(runs) != 1 || sc.LastRunID == nil || *sc.LastRunID != runs[0] || sc.LastOutcome != scheduleOutcomeBooked || !sc.NextAt.After(due) {
		t.Errorf("the next tick: runs %v, schedule %+v; want one run booked for %s under the new authority", runs, sc, due)
	}
	if fires := e.scheduleAudits(v.ID, "run.schedule.fire"); len(fires) != 1 || fires[0].Outcome != "success" {
		t.Errorf("run.schedule.fire rows = %+v; want one success", fires)
	}
}

// failOneRecord fails the sweep's next record, as a store fault after the booking's commit would.
type failOneRecord struct {
	store.PG
	fail bool
}

func (f *failOneRecord) RecordRunSchedule(ctx context.Context, r store.RunScheduleRecord) (bool, bool, error) {
	if f.fail {
		f.fail = false
		return false, false, errors.New("record failed")
	}
	return f.PG.RecordRunSchedule(ctx, r)
}

// A resume moves a schedule past no booking still unsettled and back onto no slot already recorded. A booking whose
// record failed is held on the schedule by its own insert, or, from a server before inserts held bookings, named by
// its slot's key alone; the owner's pause and a resume just before or just after the slot keep that slot, and the next
// tick records the run booked once. A slot booked ahead of its start, then paused and resumed before it, is not
// recorded twice: the resume picks up at the slot after it. On the base the failed record left the run on no row and
// the resume moved the schedule to the next day; a resume after the slot still did that to a booking its key alone
// named; and a resume before a booked slot put the schedule back on it, which the next tick recorded booked again with
// a second run.schedule.fire row.
func TestRunSchedule_ResumeKeepsAnUnsettledBooking_PG(t *testing.T) {
	for _, keyOnly := range []bool{false, true} {
		for _, off := range []time.Duration{-time.Second, time.Second} {
			t.Run(fmt.Sprintf("record failed, key only %v, resumed at the slot %+v", keyOnly, off), func(t *testing.T) {
				e := newSchedEnv(t)
				v := e.createAs(e.person, "")
				before := e.schedule(v.ID)
				due := e.dueIn(v.ID, time.Minute)
				e.srv.cfg.Store = &failOneRecord{PG: e.pg, fail: true}
				if err := e.srv.RunScheduleSweep(context.Background()); err == nil {
					t.Fatal("a tick whose record failed answered clean")
				}
				runs, sc := e.bookedRuns(), e.schedule(v.ID)
				if len(runs) != 1 || !scheduleBookingHeld(sc) || *sc.LastRunID != runs[0] {
					t.Fatalf("after the failed record: runs %v, schedule %+v; want the one run held on its slot by its insert", runs, sc)
				}
				if keyOnly { // the row as an older server left it: the run in its slot's key alone
					e.exec(`UPDATE run_schedules SET last_due_at = $2, last_run_id = $3, last_outcome = $4 WHERE id = $1`,
						v.ID, before.LastDueAt, before.LastRunID, before.LastOutcome)
				}
				if code, body := e.routeAs(e.person, http.MethodPost, v.ID, "pause"); code != http.StatusOK {
					t.Fatalf("pause = %d %s", code, body)
				}
				e.srv.cfg.Now = func() time.Time { return due.Add(off) }
				if code, body := e.routeAs(e.person, http.MethodPost, v.ID, "resume"); code != http.StatusOK {
					t.Fatalf("resume = %d %s", code, body)
				}
				if sc := e.schedule(v.ID); sc.PausedAt != nil || !sc.NextAt.Equal(due) || scheduleBookingHeld(sc) == keyOnly {
					t.Fatalf("after the resume the schedule is %+v; want it active at %s, its booking held as before", sc, due)
				}
				e.tick()
				sc = e.schedule(v.ID)
				if sc.LastRunID == nil || *sc.LastRunID != runs[0] || sc.LastOutcome != scheduleOutcomeBooked || !sc.NextAt.After(due) || len(e.bookedRuns()) != 1 {
					t.Errorf("the next tick: schedule %+v, %d runs; want run %s recorded booked for %s and nothing booked again", sc, len(e.bookedRuns()), runs[0], due)
				}
				if fires := e.scheduleAudits(v.ID, "run.schedule.fire"); len(fires) != 1 || fires[0].Outcome != "success" {
					t.Errorf("run.schedule.fire rows = %+v; want one success", fires)
				}
			})
		}
	}
	t.Run("booked slot, resumed before it", func(t *testing.T) {
		e := newSchedEnv(t)
		slot := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Minute)
		body := `{"name":"Daily","every":"daily","time":"` + slot.Format("15:04") + `","time_zone":"UTC","request":` +
			endBody("background", `"runner_pool_id":"`+e.runnerPool.ID.String()+`"`) + `}`
		w := e.call(e.person, http.MethodPost, "/api/v1/run-schedules", body)
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", w.Code, w.Body)
		}
		v := decodeJSON[runScheduleView](t, w)
		if !v.NextAt.Equal(slot) {
			t.Fatalf("first start %s; want %s", v.NextAt, slot)
		}
		e.tick()
		successor := slot.Add(24 * time.Hour)
		if sc := e.schedule(v.ID); len(e.bookedRuns()) != 1 || !sc.NextAt.Equal(successor) {
			t.Fatalf("after the booking: %d runs, schedule %+v; want one run and the schedule at %s", len(e.bookedRuns()), sc, successor)
		}
		for _, verb := range []string{"pause", "resume"} {
			if code, body := e.routeAs(e.person, http.MethodPost, v.ID, verb); code != http.StatusOK {
				t.Fatalf("%s = %d %s", verb, code, body)
			}
		}
		if sc := e.schedule(v.ID); sc.PausedAt != nil || !sc.NextAt.Equal(successor) {
			t.Fatalf("after a resume before the booked slot the schedule is %+v; want it active at %s", sc, successor)
		}
		e.tick()
		if fires := e.scheduleAudits(v.ID, "run.schedule.fire"); len(e.bookedRuns()) != 1 || len(fires) != 1 {
			t.Errorf("the tick after the resume: %d runs, run.schedule.fire rows %+v; want one of each", len(e.bookedRuns()), fires)
		}
	})
}

// pauseWhenShown is the owner's pause as soon as the schedule shows its booking: the sweep's read after its booking's
// insert finds the schedule paused.
type pauseWhenShown struct {
	store.PG
}

func (p *pauseWhenShown) GetRunSchedule(ctx context.Context, id uuid.UUID) (store.RunSchedule, error) {
	sc, err := p.PG.GetRunSchedule(ctx, id)
	if err != nil || !scheduleBookingHeld(sc) || sc.PausedAt != nil {
		return sc, err
	}
	if _, err := p.PG.PauseRunSchedule(ctx, id, schedulePausedByOwner, time.Now()); err != nil {
		return store.RunSchedule{}, err
	}
	return p.PG.GetRunSchedule(ctx, id)
}

// A booking the schedule already shows is kept when its owner pauses before the sweep reads the schedule again: the
// run stays queued, the slot is recorded booked with one success row, and the schedule stays paused. On the base the
// sweep cancelled that run and recorded the slot cancelled:schedule_paused.
func TestRunSchedule_PauseAfterTheBookingShowsKeepsIt_PG(t *testing.T) {
	e := newSchedEnv(t)
	v := e.createAs(e.person, "")
	due := e.dueIn(v.ID, time.Minute)
	e.srv.cfg.Store = &pauseWhenShown{PG: e.pg}
	e.tick()
	runs, sc := e.bookedRuns(), e.schedule(v.ID)
	if len(runs) != 1 || sc.PausedAt == nil || sc.LastRunID == nil || *sc.LastRunID != runs[0] || sc.LastOutcome != scheduleOutcomeBooked || !sc.NextAt.After(due) {
		t.Fatalf("after the pause: runs %v, schedule %+v; want the run recorded booked for %s and the schedule paused", runs, sc, due)
	}
	if run, err := e.pg.GetRun(context.Background(), runs[0]); err != nil || run.State != types.RunQueued {
		t.Errorf("the booked run is %s (%v); want it still queued", run.State, err)
	}
	if fires := e.scheduleAudits(v.ID, "run.schedule.fire"); len(fires) != 1 || fires[0].Outcome != "success" {
		t.Errorf("run.schedule.fire rows = %+v; want one success", fires)
	}
}
