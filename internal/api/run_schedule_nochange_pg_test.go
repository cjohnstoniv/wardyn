// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A pause or resume of a schedule that finds nothing to change answers with the schedule as it now is (#4689).
// Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// racedScheduleResumeStore runs race, another request's change, just before the resume it delegates, so the resume
// finds nothing to change and reports false.
type racedScheduleResumeStore struct {
	PG   store.PG
	race func()
}

func (r racedScheduleResumeStore) ResumeRunSchedule(ctx context.Context, id uuid.UUID, authority json.RawMessage, at time.Time,
	next func(cur store.RunSchedule) time.Time) (store.RunSchedule, bool, error) {
	r.race()
	return r.PG.ResumeRunSchedule(ctx, id, authority, at, next)
}

// The owner's resume loses to a delete: the answer is the 404 any read of a missing schedule gets, not a 200 with
// the paused row read first.
func TestRunScheduleResume_DeletedMeanwhileIsNotFound_PG(t *testing.T) {
	e := newSchedEnv(t)
	v := e.createAs(e.person, "")
	if code, body := e.routeAs(e.person, http.MethodPost, v.ID, "pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	e.srv.cfg.Store = overPG(racedScheduleResumeStore{PG: e.pg, race: func() {
		if gone, err := e.pg.DeleteRunSchedule(context.Background(), v.ID); err != nil || gone == nil {
			t.Errorf("the concurrent delete = %v, %v", gone, err)
		}
	}})
	w := e.call(e.person, http.MethodPost, "/api/v1/run-schedules/"+v.ID.String()+"/resume", "")
	if w.Code != http.StatusNotFound || errorReason(w) != reasonRunScheduleNotFound {
		t.Fatalf("resume of a schedule deleted meanwhile = %d %s, want 404 %s", w.Code, w.Body, reasonRunScheduleNotFound)
	}
}

// The owner's resume loses to another resume: the answer is the schedule as that resume left it, active, not the
// paused row read first.
func TestRunScheduleResume_ResumedMeanwhileAnswersTheCurrentRow_PG(t *testing.T) {
	e := newSchedEnv(t)
	v := e.createAs(e.person, "")
	if code, body := e.routeAs(e.person, http.MethodPost, v.ID, "pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	e.srv.cfg.Store = overPG(racedScheduleResumeStore{PG: e.pg, race: func() {
		sc := e.schedule(v.ID)
		if _, ok, err := e.pg.ResumeRunSchedule(context.Background(), v.ID, sc.Authority, time.Now(),
			func(cur store.RunSchedule) time.Time { return cur.NextAt }); err != nil || !ok {
			t.Errorf("the concurrent resume = %v, %v", ok, err)
		}
	}})
	w := e.call(e.person, http.MethodPost, "/api/v1/run-schedules/"+v.ID.String()+"/resume", "")
	if w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body)
	}
	if got := decodeJSON[runScheduleView](t, w); got.Paused != nil {
		t.Errorf("the answer still shows a pause %+v after another resume won", got.Paused)
	}
}
