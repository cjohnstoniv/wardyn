// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// racedScheduleStore runs race, a concurrent writer's change, just before the pause it delegates.
type racedScheduleStore struct {
	*fakeScheduleStore
	race func()
}

func (r racedScheduleStore) PauseRunSchedule(ctx context.Context, id uuid.UUID, reason string, at time.Time) (store.RunSchedule, bool, error) {
	r.race()
	return r.fakeScheduleStore.PauseRunSchedule(ctx, id, reason, at)
}

func pauseScheduleAs(st racedScheduleStore, sub string, id uuid.UUID) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	scheduleTestServer(st).handlePauseRunSchedule(w, scheduleRequest(memberCtxFor(sub), http.MethodPost,
		"/api/v1/run-schedules/"+id.String()+"/pause", id.String(), ""))
	return w
}

// A pause that changed nothing because another pause won answers with the row as it now is, not the one read first.
func TestRunSchedulePause_NoChangeAnswersTheCurrentRow(t *testing.T) {
	fake := newFakeScheduleStore()
	sc := fake.seed(time.Now().Add(time.Hour), false)
	st := racedScheduleStore{fakeScheduleStore: fake, race: func() {
		if _, ok, err := fake.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByAdmin, time.Now()); err != nil || !ok {
			t.Errorf("the concurrent pause = %v, %v", ok, err)
		}
	}}
	w := pauseScheduleAs(st, "sub-person", sc.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("pause = %d %s, want 200", w.Code, w.Body)
	}
	var v runScheduleView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Paused == nil || v.Paused.Reason != schedulePausedByAdmin {
		t.Errorf("the answer's pause = %+v, want the concurrent pause's reason %q", v.Paused, schedulePausedByAdmin)
	}
}

// A pause answers the booking a sweep committed after the handler read the schedule, not the run before it.
func TestRunSchedulePause_AnswersABookingCommittedMeanwhile(t *testing.T) {
	fake := newFakeScheduleStore()
	sc := fake.seed(time.Now().Add(time.Hour), false)
	booked := uuid.New()
	st := racedScheduleStore{fakeScheduleStore: fake, race: func() {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		row := fake.rows[sc.ID]
		row.LastDueAt, row.LastRunID, row.LastOutcome = &row.NextAt, &booked, store.RunScheduleBooked
		fake.rows[sc.ID] = row
	}}
	w := pauseScheduleAs(st, "sub-person", sc.ID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), booked.String()) {
		t.Fatalf("pause = %d %s, want 200 naming the booked run %s", w.Code, w.Body, booked)
	}
}

// A pause that changed nothing because the schedule was deleted is the 404 any read of a missing schedule gets.
func TestRunSchedulePause_DeletedMeanwhileIsNotFound(t *testing.T) {
	fake := newFakeScheduleStore()
	sc := fake.seed(time.Now().Add(time.Hour), false)
	st := racedScheduleStore{fakeScheduleStore: fake, race: func() {
		fake.mu.Lock()
		delete(fake.rows, sc.ID)
		fake.mu.Unlock()
	}}
	w := pauseScheduleAs(st, "sub-person", sc.ID)
	if w.Code != http.StatusNotFound || errorReason(w) != reasonRunScheduleNotFound {
		t.Fatalf("pause of a schedule deleted meanwhile = %d %s, want 404 %s", w.Code, w.Body, reasonRunScheduleNotFound)
	}
}

// runScheduleAfterNoChange, which the resume uses too, answers the row as it now stands and a missing one as 404.
func TestRunScheduleAfterNoChange(t *testing.T) {
	st := newFakeScheduleStore()
	sc := st.seed(time.Now().Add(time.Hour), true)
	req := scheduleRequest(memberCtxFor("sub-person"), http.MethodPost, "/", sc.ID.String(), "")
	w := httptest.NewRecorder()
	got, ok := runScheduleAfterNoChange(w, req, st, sc.ID)
	if !ok || got.PausedAt == nil {
		t.Fatalf("existing row = %+v, %v; want it, paused", got, ok)
	}
	st.mu.Lock()
	delete(st.rows, sc.ID)
	st.mu.Unlock()
	w = httptest.NewRecorder()
	if _, ok := runScheduleAfterNoChange(w, req, st, sc.ID); ok || w.Code != http.StatusNotFound || errorReason(w) != reasonRunScheduleNotFound {
		t.Errorf("missing row = ok %v, %d %s; want 404 %s", ok, w.Code, w.Body, reasonRunScheduleNotFound)
	}
}
