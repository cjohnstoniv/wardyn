// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
						_, _, _ = st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now)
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
	if _, ok, err := st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now); err != nil || !ok {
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

// A delete of a schedule whose booked run's cancel is still owed finishes that cancel first, since the row is its only
// retry. While the kill still fails the delete is refused 409 run_schedule_cancel_pending with its sentence and the
// schedule stays, pending, with no fire row; the next healthy sweep settles the cancel with its one fire row, and the
// delete after that removes the schedule. A delete
// when the kill works settles the cancel itself, then removes the schedule. On the base the delete removed the row and
// the owed cancel with it: no later sweep retried it and no fire row was written.
func TestRunScheduleDelete_KeepsAnOwedCancel(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, killFails := range []bool{true, false} {
		t.Run(fmt.Sprintf("kill fails %v", killFails), func(t *testing.T) {
			st := newFakeScheduleStore()
			sc := st.seed(time.Now().Add(time.Hour), false)
			runID, due := uuid.New(), time.Now().Add(-time.Minute)
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			srv := scheduleTestServer(st)
			sw, _ := testSweep(srv, st, time.Now(), nil, true)
			sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { return false, errors.New("fake: kill failed") }
			rule, err := scheduleRuleOf(sc)
			if err != nil {
				t.Fatal(err)
			}
			sc.NextAt, sc.LastDueAt = due, nil // the slot read due, its booking settled as the owner found no longer live
			st.rows[sc.ID] = sc
			sw.dropInactive(context.Background(), sc, rule, runID)
			if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelPending+schedulePausedIdentity {
				t.Fatalf("after the failed kill the schedule is %+v; want its cancel pending", got)
			}
			delete(st.runs, runID) // the next kill finds the run gone: stopped
			if killFails {
				st.getRunErr = errors.New("fake: run read failed")
			}
			del := func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				srv.handleDeleteRunSchedule(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodDelete,
					"/api/v1/run-schedules/"+sc.ID.String(), sc.ID.String(), ""))
				return w
			}
			if killFails {
				if w := del(); w.Code != http.StatusConflict || errorReason(w) != reasonRunScheduleCancelPending ||
					!strings.Contains(w.Body.String(), runScheduleCancelPendingMsg) {
					t.Fatalf("delete while the kill fails = %d %s; want 409 %s with its sentence", w.Code, w.Body, reasonRunScheduleCancelPending)
				}
				if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelPending+schedulePausedIdentity ||
					len(fireRowsNaming(srv, schedulePausedIdentity)) != 0 {
					t.Fatalf("after the refused delete the schedule is %+v; want it kept, its cancel pending, no fire row", got)
				}
				st.getRunErr = nil
				if err := srv.RunScheduleSweep(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity {
					t.Fatalf("after the healthy sweep the schedule is %+v; want its cancel settled", got)
				}
			}
			if w := del(); w.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s; want 204", w.Code, w.Body)
			}
			if _, ok := st.rows[sc.ID]; ok {
				t.Error("the schedule is still there after the delete")
			}
			if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
				t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
			}
		})
	}
}

// A paused schedule holding a booking whose stored rule this server cannot read keeps that booking held and says so
// in the log each tick, naming the schedule, while a readable one beside it is recorded. On the base the unreadable
// one was skipped without a word.
func TestRunScheduleSweep_AnUnreadablePausedHoldIsLogged(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	now := time.Now()
	st := newFakeScheduleStore()
	st.runs = map[uuid.UUID]types.AgentRun{}
	srv := scheduleTestServer(st)
	held := map[uuid.UUID]uuid.UUID{}
	for range 2 {
		sc := st.seed(now.Add(time.Minute), false)
		runID := uuid.New()
		st.runs[runID] = types.AgentRun{ID: runID, State: types.RunQueued}
		sw, _ := testSweep(srv, st, now, insertBooking(st, runID), true)
		st.advanceErr = errors.New("fake: write failed")
		_ = sw.run(context.Background())
		st.advanceErr = nil
		if _, ok, err := st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, now); err != nil || !ok {
			t.Fatalf("pause: %v, %v", ok, err)
		}
		held[sc.ID] = runID
	}
	var bad, good uuid.UUID
	for id := range held {
		if bad == uuid.Nil {
			bad = id
		} else {
			good = id
		}
	}
	st.mu.Lock()
	row := st.rows[bad]
	row.TimeZone = "Nowhere/Unknown"
	st.rows[bad] = row
	st.mu.Unlock()
	next, _ := testSweep(srv, st, now, nil, true)
	_ = next.run(context.Background())
	if got := st.row(t, bad); !scheduleBookingHeld(got) || !strings.Contains(logs.String(), "rule or authority is unreadable") ||
		!strings.Contains(logs.String(), bad.String()) {
		t.Errorf("the unreadable schedule is %+v, logs %q; want its booking still held and a log line naming it", got, logs.String())
	}
	if got := st.row(t, good); got.LastOutcome != scheduleOutcomeBooked || scheduleBookingHeld(got) || fireRowsBooked(srv, held[good]) != 1 {
		t.Errorf("the readable schedule is %+v; want its booking recorded with one success row", got)
	}
}

// holdAfterRead commits change to the fake store just after the delete handler's read of the schedule, as another
// sweep's booking or record committing between that read and the delete would.
type holdAfterRead struct {
	*fakeScheduleStore
	change func()
}

func (h *holdAfterRead) GetRunSchedule(ctx context.Context, id uuid.UUID) (store.RunSchedule, error) {
	sc, err := h.fakeScheduleStore.GetRunSchedule(ctx, id)
	if h.change != nil {
		h.change()
		h.change = nil
	}
	return sc, err
}

// The run.schedule.delete row names the booking the deleted row held, not yet recorded, with its run and start: a
// booking held after the handler's read is named, and one held at that read but recorded before the delete is not,
// since its run.schedule.fire row names it. On the base the row followed the handler's read: it missed the first and
// named the second.
func TestRunScheduleDelete_NamesTheBookingItDeleted(t *testing.T) {
	for _, heldAtRead := range []bool{false, true} {
		t.Run(fmt.Sprintf("held at the read %v", heldAtRead), func(t *testing.T) {
			fake := newFakeScheduleStore()
			sc := fake.seed(time.Now().Add(time.Minute), false)
			runID := uuid.New()
			slot := sc.NextAt
			held := sc
			held.LastDueAt, held.LastRunID, held.LastOutcome = &slot, &runID, scheduleOutcomeBooked
			recorded := held
			recorded.NextAt = slot.Add(24 * time.Hour)
			st := &holdAfterRead{fakeScheduleStore: fake, change: func() { fake.rows[sc.ID] = held }}
			if heldAtRead {
				fake.rows[sc.ID] = held
				st.change = func() { fake.rows[sc.ID] = recorded }
			}
			srv := scheduleTestServer(st)
			w := httptest.NewRecorder()
			srv.handleDeleteRunSchedule(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodDelete,
				"/api/v1/run-schedules/"+sc.ID.String(), sc.ID.String(), ""))
			if w.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s; want 204", w.Code, w.Body)
			}
			var rows []map[string]any
			for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
				if ev.Action == "run.schedule.delete" {
					var data map[string]any
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, data)
				}
			}
			if len(rows) != 1 || rows[0]["owner"] != "sub-person" {
				t.Fatalf("run.schedule.delete rows = %v; want one naming the owner", rows)
			}
			_, named := rows[0]["run_id"]
			due, _ := time.Parse(time.RFC3339Nano, fmt.Sprint(rows[0]["due_at"]))
			if want := !heldAtRead; named != want || (want && (rows[0]["run_id"] != runID.String() || !due.Equal(slot))) {
				t.Errorf("run.schedule.delete row = %v; want run %s and its start %s named %v", rows[0], runID, slot, want)
			}
		})
	}
}

// A cancel the sweep comes to owe between the delete handler's read, which found none, and the guarded delete is not
// dropped: the delete is refused 409 run_schedule_cancel_pending and the schedule stays with its cancel pending; once
// the sweep settles it, with its one fire row, the retried delete removes the schedule. On the base the store's
// refusal was answered 500, as a server fault.
func TestRunScheduleDelete_ACancelOwedAfterTheReadIsRefusedThenRetried(t *testing.T) {
	t.Setenv(envScheduledRuns, "")
	fake := newFakeScheduleStore()
	sc := fake.seed(time.Now().Add(time.Hour), false)
	runID, due := uuid.New(), time.Now().Add(-time.Minute)
	owed := sc
	owed.LastRunID, owed.LastDueAt, owed.LastOutcome = &runID, &due, scheduleOutcomeCancelPending+schedulePausedIdentity
	st := &holdAfterRead{fakeScheduleStore: fake, change: func() { fake.rows[sc.ID] = owed }}
	srv := scheduleTestServer(st)
	del := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handleDeleteRunSchedule(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodDelete,
			"/api/v1/run-schedules/"+sc.ID.String(), sc.ID.String(), ""))
		return w
	}
	if w := del(); w.Code != http.StatusConflict || errorReason(w) != reasonRunScheduleCancelPending {
		t.Fatalf("delete with a cancel owed since its read = %d %s; want 409 %s", w.Code, w.Body, reasonRunScheduleCancelPending)
	}
	if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelPending+schedulePausedIdentity {
		t.Fatalf("after the refused delete the schedule is %+v; want it kept with its cancel pending", got)
	}
	if err := srv.RunScheduleSweep(context.Background()); err != nil { // the run is gone: the cancel settles stopped
		t.Fatal(err)
	}
	if w := del(); w.Code != http.StatusNoContent {
		t.Fatalf("the retried delete = %d %s; want 204", w.Code, w.Body)
	}
	if _, ok := fake.rows[sc.ID]; ok {
		t.Error("the schedule is still there after the retried delete")
	}
	if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
		t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
	}
}
