// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Erasing a person ends their live session with an end row that names no one, leaves an already-ended one with
// no second row, and their session answers 404 to them afterwards.
func TestAssistantErasureEndsTheSessionAndNamesNoOne(t *testing.T) {
	site, bind := assistantTwoProviders()
	f := newAssistantFake(site)
	srv, h := assistantSessionServer(t, f)
	person := "sub-erase-" + uuid.NewString()
	live := assistantLiveSession(person, nil, bind)
	ended := assistantLiveSession(person, nil, bind)
	ended.Purpose, ended.State, ended.EndReason = types.AssistantReview, types.AssistantSessionEnded, types.AssistantEndPerson
	f.seed(live)
	f.seed(ended)
	n, err := srv.eraseAssistantSessions(context.Background(), f, []string{person})
	if err != nil || n != 2 {
		t.Fatalf("erase = %d, %v; want 2 sessions", n, err)
	}
	rows := govCovAudits(h, assistantSessionEndAction)
	if len(rows) != 1 || rows[0].Target != live.ID.String() {
		t.Fatalf("end rows = %+v, want one for the live session", rows)
	}
	var data map[string]any
	if err := json.Unmarshal(rows[0].Data, &data); err != nil || data["end_reason"] != types.AssistantEndErased {
		t.Errorf("end row data = %s, want end_reason erased", rows[0].Data)
	}
	if rows[0].ActorType != types.ActorSystem || rows[0].Actor != "wardynd" || string(rows[0].Data) == "" ||
		containsAny(string(rows[0].Data)+rows[0].Actor, person) {
		t.Errorf("end row = %s %s %s, want the system actor and no person", rows[0].ActorType, rows[0].Actor, rows[0].Data)
	}
	if got := f.session(live.ID); got.Live() || got.EndReason != types.AssistantEndErased {
		t.Errorf("live session = %s/%s, want ended as erased", got.State, got.EndReason)
	}
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	wantReason(t, doSSO(t, srv, http.MethodPost, assistantPath(live.ID, "/messages"), cookie, `{"text":"hi"}`), http.StatusNotFound, reasonAssistantSessionNotFound)
}

// The sweep takes ended sessions older than the run-output window, and none when the window is zero.
func TestAssistantSweepWindow(t *testing.T) {
	f := newAssistantFake(types.SiteConfig{})
	srv, _ := assistantSessionServer(t, f)
	now := time.Now().UTC().Truncate(time.Second)
	srv.cfg.Now = func() time.Time { return now }
	if err := srv.sweepAssistantSessions(context.Background()); err != nil || f.sweptBefore != nil {
		t.Fatalf("a zero window swept before %v (%v)", f.sweptBefore, err)
	}
	srv.cfg.RunOutputRetention = 72 * time.Hour
	if err := srv.sweepAssistantSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.sweptBefore == nil || !f.sweptBefore.Equal(now.Add(-72*time.Hour)) {
		t.Errorf("swept before %v, want %v", f.sweptBefore, now.Add(-72*time.Hour))
	}
}

// assistantEndedRun stores a run of person that ended at end, an hour after it began.
func (f *assistantFake) assistantEndedRun(t *testing.T, person string, end time.Time) uuid.UUID {
	t.Helper()
	run, err := f.CreateRun(context.Background(), types.AgentRun{ID: uuid.New(), CreatedBy: person, State: types.RunCompleted,
		CreatedAt: end.Add(-time.Hour), EndedAt: &end})
	if err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// A chat whose run ended outside it, and whose person never comes back, is ended by the sweep with the run's end
// time and an end row, then cleaned once that time is past the window; a session on a live run is left alone.
func TestAssistantSweepEndsAbandonedSessionsFromTheRunsEnd(t *testing.T) {
	f := newAssistantFake(types.SiteConfig{})
	srv, h := assistantSessionServer(t, f)
	now := time.Now().UTC().Truncate(time.Second)
	srv.cfg.Now = func() time.Time { return now }
	srv.cfg.RunOutputRetention = 72 * time.Hour
	person := "sub-abandon-" + uuid.NewString()
	msg := types.AssistantEvent{Seq: 1, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)}

	oldEnd, recentEnd := now.Add(-100*time.Hour), now.Add(-10*time.Hour)
	oldRun, recentRun, liveRun := f.assistantEndedRun(t, person, oldEnd), f.assistantEndedRun(t, person, recentEnd), f.seedRun(t, person)
	old := assistantLiveSession(person, &oldRun, types.AssistantBinding{})
	recent := assistantLiveSession(person, &recentRun, types.AssistantBinding{})
	recent.Purpose = types.AssistantReview
	live := assistantLiveSession(person+"-live", &liveRun, types.AssistantBinding{})
	f.seed(old, msg)
	f.seed(recent, msg)
	f.seed(live, msg)

	if err := srv.sweepAssistantSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		s   types.AssistantSession
		end time.Time
	}{{old, oldEnd}, {recent, recentEnd}} {
		got := f.session(c.s.ID)
		if got.Live() || got.EndReason != types.AssistantEndRunEnded || got.EndedAt == nil || !got.EndedAt.Equal(c.end) {
			t.Errorf("session on a run that ended at %v = %s/%s ended %v, want ended as run_ended at the run's end", c.end, got.State, got.EndReason, got.EndedAt)
		}
	}
	if n := len(f.eventsOf(old.ID)); n != 0 {
		t.Errorf("the abandoned session past the window kept %d events", n)
	}
	if n := len(f.eventsOf(recent.ID)); n != 1 {
		t.Errorf("the session inside the window kept %d events, want 1", n)
	}
	if got := f.session(live.ID); !got.Live() || len(f.eventsOf(live.ID)) != 1 {
		t.Errorf("the session on a live run = %s with %d events, want live and untouched", got.State, len(f.eventsOf(live.ID)))
	}
	ends := auditActions(h, assistantSessionEndAction)
	if len(ends) != 2 {
		t.Fatalf("%d end rows, want one per abandoned session", len(ends))
	}
}

// A first read after the window has passed ends the session from its run's end, not from the read, so the next
// sweep cleans it instead of starting the window again.
func TestAssistantLateReadKeepsTheRunsEnd(t *testing.T) {
	f := newAssistantFake(types.SiteConfig{})
	srv, _ := assistantSessionServer(t, f)
	srv.cfg.RunOutputRetention = 72 * time.Hour
	person := "sub-late-" + uuid.NewString()
	end := time.Now().UTC().Add(-100 * time.Hour).Truncate(time.Second)
	run := f.assistantEndedRun(t, person, end)
	s := assistantLiveSession(person, &run, types.AssistantBinding{})
	f.seed(s, types.AssistantEvent{Seq: 1, Kind: types.AssistantEventUserMessage, Payload: json.RawMessage(`{"turn":"hi"}`)})
	cookie := ssoSession(t, person, person+"@corp.example", oidc.RoleUser)
	if w := doSSO(t, srv, http.MethodGet, assistantPath(s.ID, "/events"), cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("the late read = %d %s", w.Code, w.Body)
	}
	if got := f.session(s.ID); got.Live() || got.EndedAt == nil || !got.EndedAt.Equal(end) {
		t.Fatalf("after the late read the session = %s ended %v, want ended at the run's end %v", got.State, got.EndedAt, end)
	}
	if err := srv.sweepAssistantSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(f.eventsOf(s.ID)); n != 0 || !slices.Contains(f.swept, s.ID) {
		t.Errorf("the sweep after a late read left %d events (swept %v)", n, f.swept)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && len(s) >= len(sub) && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
