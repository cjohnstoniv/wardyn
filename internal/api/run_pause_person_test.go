// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPausePerson_OnlyResumeResumes: a person's freeze is resumed only by Resume. Presence, a closed request, the
// sweep and a thawForExec door leave it paused, and the door answers run_paused_by_person.
func TestPausePerson_OnlyResumeResumes(t *testing.T) {
	f := newStopFixture(t)
	if w := f.post(t, "pause", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"method":"freeze"`) {
		t.Fatalf("pause = %d %s, want 200 method freeze", w.Code, w.Body.String())
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseManual || owed {
		t.Fatalf("after the pause: %q owed %v, want manual", reason, owed)
	}
	ctx := context.Background()
	_ = f.srv.markPresent(ctx, f.run.ID, types.ActorHuman, pauseOwner, "presence")
	f.srv.approvalClosed(ctx, f.run.ID)
	if err := f.srv.sweepRunPauses(ctx); err != nil {
		t.Fatal(err)
	}
	run, _ := f.ss.GetRun(ctx, f.run.ID)
	if err := f.srv.thawForExec(ctx, run, types.ActorHuman, pauseOwner, "attach"); !errors.Is(err, errRunPausedByPerson) {
		t.Fatalf("thawForExec = %v, want errRunPausedByPerson", err)
	}
	if _, reason, _ := f.ss.row(); reason != types.PauseManual || f.log.has("thaw") {
		t.Fatalf("row %q calls %v: a person's pause was resumed by something other than Resume", reason, f.log.snapshot())
	}
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body.String())
	}
	if at, _, _ := f.ss.row(); at != nil || !f.log.has("thaw") {
		t.Fatalf("after resume: paused at %v calls %v, want thawed and cleared", at, f.log.snapshot())
	}
}

// TestPausePerson_ViaOrgAway: a via_org stream of a run a person paused, frozen or stopped, is away.
func TestPausePerson_ViaOrgAway(t *testing.T) {
	mine := uuid.New()
	now := time.Now()
	for _, reason := range []types.PauseReason{types.PauseManual, types.PauseStopped, types.PauseResuming} {
		run := types.AgentRun{State: types.RunRunning, RunnerID: &mine, PausedAt: &now, PausedReason: reason}
		s := &Server{cfg: Config{Store: fixedRunStore{run: run}, BaseCtx: context.Background()}}
		if got := s.viaOrgRunState(&viaOrgRun{id: uuid.New(), runner: mine}); got != viaOrgRunAway {
			t.Errorf("%s: viaOrgRunState = %d, want away", reason, got)
		}
	}
}

// TestPausePerson_ResumeRacingStopRetries: a Resume routed to thawForExec that finds a stopped row under the lock
// answers 409 run_pause_changed, thaws nothing and writes no failure row; the next Resume reaches the stopped resume.
func TestPausePerson_ResumeRacingStopRetries(t *testing.T) {
	f := newStopFixture(t)
	stale, _ := f.ss.GetRun(context.Background(), f.run.ID) // read before the stop landed
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	err := f.srv.thawForExec(context.Background(), stale, types.ActorHuman, pauseOwner, "resume")
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusConflict || refused.ref.reason != reasonRunPauseChanged {
		t.Fatalf("thawForExec = %v, want 409 run_pause_changed", err)
	}
	if f.log.has("thaw") || len(f.audit.eventsFor(f.run.ID, "run.resume")) != 0 {
		t.Fatalf("calls %v: the racing Resume thawed or wrote a row", f.log.snapshot())
	}
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK || len(f.sr.starts()) != 1 {
		t.Fatalf("next resume = %d %s starts %v, want 200 and one start", w.Code, w.Body.String(), f.sr.starts())
	}
}

// signinOpenStore is stopStore with a desktop sign-in open in every run.
type signinOpenStore struct {
	*stopStore
	store.DesktopSigninStore
}

func (s signinOpenStore) RunsWithOpenDesktopSignin(context.Context) (map[uuid.UUID]bool, error) {
	return map[uuid.UUID]bool{s.run.ID: true}, nil
}

// TestPausePerson_RefusesBeforeAnyRunnerCall: every refusal comes before any freeze, flush, end or start.
func TestPausePerson_RefusesBeforeAnyRunnerCall(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		stop   bool
		set    func(f *stopFixture, run *types.AgentRun)
		reason string
	}{
		{"macos vm", false, func(_ *stopFixture, r *types.AgentRun) { r.MachineKind = types.MachineMacOSVM }, reasonRunPauseUnsupported},
		{"windows vm", false, func(_ *stopFixture, r *types.AgentRun) { r.MachineKind = types.MachineWindowsVM }, reasonRunPauseUnsupported},
		{"windows vm stop", true, func(_ *stopFixture, r *types.AgentRun) { r.MachineKind = types.MachineWindowsVM }, reasonRunPauseUnsupported},
		{"linux vm not freezable", false, func(f *stopFixture, r *types.AgentRun) {
			r.MachineKind = types.MachineLinuxVM
			f.sr.freeze = nil
		}, reasonRunPauseUnsupported},
		{"task run not freezable", false, func(f *stopFixture, r *types.AgentRun) { r.Interactive = false; f.sr.freeze = nil }, reasonRunPauseUnsupported},
		{"task run stop", true, func(_ *stopFixture, r *types.AgentRun) { r.Interactive = false }, reasonRunPauseUnsupported},
		{"kubernetes harness not kept", true, func(_ *stopFixture, r *types.AgentRun) { r.RunnerTarget, r.Agent = "k8s", "aider" }, reasonRunPauseUnsupported},
		{"sign-in", false, func(f *stopFixture, _ *types.AgentRun) {
			f.srv.cfg.DesktopSignins = true
			f.srv.cfg.Store = signinOpenStore{stopStore: f.ss}
		}, reasonRunPauseInSignin},
		{"not running", false, func(_ *stopFixture, r *types.AgentRun) { r.State = types.RunCompleted }, reasonRunPauseNotRunning},
		{"kept", true, func(_ *stopFixture, r *types.AgentRun) { r.LostAt, r.LostReason = &now, types.LostReboot }, reasonRunPauseNotRunning},
		{"already stopped", true, func(_ *stopFixture, r *types.AgentRun) { r.PausedAt, r.PausedReason = &now, types.PauseStopped }, reasonRunPauseAlreadyStopped},
	} {
		f := newStopFixture(t)
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		tc.set(f, &run)
		_, err := f.srv.pausePerson(context.Background(), run, types.ActorHuman, pauseOwner, tc.stop)
		var refused *errResumeRefused
		if !errors.As(err, &refused) || refused.ref.reason != tc.reason {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.reason)
		}
		if calls := f.log.snapshot(); len(calls) != 0 {
			t.Errorf("%s: calls %v, want none", tc.name, calls)
		}
	}
}

// TestPausePerson_Authz: only the run's owner or a super admin pauses it; a member who does not own it gets 404.
func TestPausePerson_Authz(t *testing.T) {
	f := newStopFixture(t)
	f.st.mu.Lock()
	f.st.run.CreatedBy = pauseOwner
	f.st.mu.Unlock()
	f.srv.cfg.OIDC = &oidc.Authenticator{}
	f.srv.router = f.srv.routes()
	path := "/api/v1/runs/" + f.run.ID.String() + "/pause"
	stranger := ssoSession(t, "sub-stranger", "stranger@corp.example", oidc.RoleUser)
	if w := doSSO(t, f.srv, http.MethodPost, path, stranger, ""); w.Code != http.StatusNotFound {
		t.Fatalf("foreign member pause = %d, want 404", w.Code)
	}
	if calls := f.log.snapshot(); len(calls) != 0 {
		t.Fatalf("calls %v after a refused pause, want none", calls)
	}
	owner := ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)
	if w := doSSO(t, f.srv, http.MethodPost, path, owner, ""); w.Code != http.StatusOK {
		t.Fatalf("owner pause = %d %s, want 200", w.Code, w.Body.String())
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.pause"); len(ev) != 1 || ev[0].Actor != pauseOwner {
		t.Fatalf("run.pause rows %+v, want one by the owner", ev)
	}
}

// TestOptionalStoreReadersMatchPG: each optional store reader the pause and resume read matches store.PG: if PG has
// the method, PG implements the interface, so a drifted signature cannot silently skip the check.
func TestOptionalStoreReadersMatchPG(t *testing.T) {
	pg := reflect.TypeOf(store.PG{})
	for name, iface := range map[string]reflect.Type{
		"RunLocallyContained": reflect.TypeOf((*runLocallyContainedReader)(nil)).Elem(),
		"RunMoveInFlight":     reflect.TypeOf((*runMoveInFlightReader)(nil)).Elem(),
	} {
		if _, has := pg.MethodByName(name); has && !pg.Implements(iface) {
			t.Errorf("store.PG has %s but does not implement %s", name, iface)
		}
	}
}

// noStopPauser is a pauser store with nothing of store.RunStopPauser.
type noStopPauser struct{ *pauseStore }

// TestPausePerson_StoreWithoutStopPauserRefuses: a store that cannot record a person's pause refuses both methods with
// 409 run_pause_unsupported and no runner call, and pauseStopRefusal names it.
func TestPausePerson_StoreWithoutStopPauserRefuses(t *testing.T) {
	f := newPauseFixture(t, time.Hour)
	f.srv.cfg.Store = noStopPauser{f.st}
	if _, ok := f.srv.cfg.Store.(store.RunStopPauser); ok {
		t.Fatal("fixture: the store records a person's pause")
	}
	for _, body := range []string{"", `{"stop":true}`} {
		w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/pause", adminToken, body)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunPauseUnsupported) {
			t.Fatalf("pause %q = %d %s, want 409 run_pause_unsupported", body, w.Code, w.Body.String())
		}
	}
	if freezes, thaws := f.rn.counts(); freezes != 0 || thaws != 0 {
		t.Fatalf("freezes %d thaws %d, want none", freezes, thaws)
	}
	if why := f.srv.pauseStopRefusal(context.Background(), f.run); why != pauseNoStopPauserMsg {
		t.Fatalf("pauseStopRefusal = %q, want %q", why, pauseNoStopPauserMsg)
	}
}

// pauseMoveStore is stopStore whose run a move holds, or whose move cannot be read.
type pauseMoveStore struct {
	*stopStore
	held bool
	err  error
}

func (s pauseMoveStore) RunMoveInFlight(context.Context, uuid.UUID) (bool, error) {
	return s.held, s.err
}

// TestResume_RefusesMoveInFlight: every resume path refuses while a move holds the run (503 when the move cannot be
// read); a store without the read resumes as before.
func TestResume_RefusesMoveInFlight(t *testing.T) {
	for _, reason := range []types.PauseReason{types.PauseManual, types.PauseStopped} {
		for _, tc := range []struct {
			ms     func(*stopStore) pauseMoveStore
			code   int
			reason string
		}{
			{func(s *stopStore) pauseMoveStore { return pauseMoveStore{stopStore: s, held: true} }, http.StatusConflict, reasonResumeMoveInFlight},
			{func(s *stopStore) pauseMoveStore { return pauseMoveStore{stopStore: s, err: errors.New("unreadable")} }, http.StatusServiceUnavailable, reasonRunResumeMoveUnreadable},
		} {
			f := newStopFixture(t)
			at := microNow()
			f.ss.setRow(&at, reason, reason == types.PauseStopped)
			f.srv.cfg.Store = tc.ms(f.ss)
			if w := f.post(t, "resume", ""); w.Code != tc.code || !strings.Contains(w.Body.String(), tc.reason) {
				t.Fatalf("%s: resume = %d %s, want %d %s", reason, w.Code, w.Body.String(), tc.code, tc.reason)
			}
			if calls := f.log.snapshot(); len(calls) != 0 {
				t.Fatalf("%s: calls %v, want none", reason, calls)
			}
		}
		f := newStopFixture(t)
		at := microNow()
		f.ss.setRow(&at, reason, reason == types.PauseStopped)
		if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
			t.Fatalf("%s: no move read: resume = %d %s, want 200", reason, w.Code, w.Body.String())
		}
	}
}
