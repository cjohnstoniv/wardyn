// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// svcEndStore is the SCIM fake with service identities: what a suspend, a retire and a sponsor's
// suspension ask of them.
type svcEndStore struct {
	*scimCovStore
	store.ServiceIdentityStore // only Get, List, Update and Retire are asked
	mu                         sync.Mutex
	sis                        map[string]*types.ServiceIdentity
	// listErr, when set, is what every ListServiceIdentities answers.
	listErr error
	// runsErr is what ListNonTerminalRunsBy answers for a creator, when set.
	runsErr map[string]error
}

func (s *svcEndStore) ListNonTerminalRunsBy(ctx context.Context, createdBy string) ([]types.AgentRun, error) {
	s.mu.Lock()
	err := s.runsErr[createdBy]
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.scimCovStore.ListNonTerminalRunsBy(ctx, createdBy)
}

func newSvcEndStore(sis ...types.ServiceIdentity) *svcEndStore {
	s := &svcEndStore{scimCovStore: newSCIMCovStore(), sis: map[string]*types.ServiceIdentity{}}
	for _, si := range sis {
		s.sis[si.Name] = &si
	}
	return s
}

func (s *svcEndStore) GetServiceIdentity(_ context.Context, name string) (types.ServiceIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	si, ok := s.sis[name]
	if !ok {
		return types.ServiceIdentity{}, store.ErrNotFound
	}
	return *si, nil
}

func (s *svcEndStore) ListServiceIdentities(_ context.Context, sponsor string, _ store.Page) ([]types.ServiceIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []types.ServiceIdentity
	for _, si := range s.sis {
		if sponsor == "" || si.Sponsor == sponsor {
			out = append(out, *si)
		}
	}
	slices.SortFunc(out, func(a, b types.ServiceIdentity) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (s *svcEndStore) UpdateServiceIdentity(_ context.Context, name string, ch store.ServiceIdentityChange) (store.ServiceIdentityChanged, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	si, ok := s.sis[name]
	switch {
	case !ok:
		return store.ServiceIdentityChanged{}, store.ErrNotFound
	case si.RetiredAt != nil:
		return store.ServiceIdentityChanged{}, store.ErrServiceIdentityInactive
	}
	before := *si
	if ch.Suspended != nil && *ch.Suspended && si.SuspendedAt == nil {
		at := scimCovNow
		si.SuspendedAt, si.SuspendedBy = &at, ch.By
	}
	moving := ch.Sponsor != nil && *ch.Sponsor != si.Sponsor
	if ch.Sponsor != nil {
		si.Sponsor = *ch.Sponsor
	}
	out := store.ServiceIdentityChanged{Before: before, After: *si}
	// As the store does, a suspension or a hand-over captures the identity's live runs in its own change.
	if (ch.Suspended != nil && *ch.Suspended) || moving {
		out.RunsCapturedAt = scimCovNow
		s.scimCovStore.mu.Lock()
		for _, r := range s.scimCovStore.runs {
			if r.CreatedBy == si.Principal() && !r.State.IsTerminal() {
				out.RunsToEnd = append(out.RunsToEnd, r.ID)
			}
		}
		s.scimCovStore.mu.Unlock()
	}
	return out, nil
}

func (s *svcEndStore) RetireServiceIdentity(_ context.Context, name, by string) (store.ServiceIdentityChanged, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	si, ok := s.sis[name]
	switch {
	case !ok:
		return store.ServiceIdentityChanged{}, store.ErrNotFound
	case si.RetiredAt != nil:
		return store.ServiceIdentityChanged{Before: *si, After: *si}, store.ErrServiceIdentityInactive
	}
	before := *si
	at := scimCovNow
	si.RetiredAt, si.RetiredBy = &at, by
	return store.ServiceIdentityChanged{Before: before, After: *si}, nil
}

// svcEndCall calls a service identity handler for name as the security admin, its route already matched.
func svcEndCall(e *scimCovEnv, h http.HandlerFunc, method, name, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, "/api/v1/service-identities/"+name, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", name)
	r = r.WithContext(context.WithValue(withOIDCHuman(r.Context(), "sub-secadmin"), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// svcEndRuns seeds a live and an ended run of ops-bot and a live run of another identity.
func svcEndRuns(st *svcEndStore) (live, ended, bystander uuid.UUID) {
	return st.addRun("service:ops-bot", types.RunRunning, "sbx-ops"),
		st.addRun("service:ops-bot", types.RunCompleted, "sbx-ops-ended"),
		st.addRun("service:other-bot", types.RunRunning, "sbx-other")
}

// svcEndWant asserts ops-bot's live run is KILLED with one run.kill row naming reason, and nothing else moved.
func svcEndWant(t *testing.T, e *scimCovEnv, live, ended, bystander uuid.UUID, reason, killer string) {
	t.Helper()
	if got := e.st.runState(live); got != types.RunKilled {
		t.Errorf("the identity's live run = %s, want KILLED", got)
	}
	if e.st.runState(ended) != types.RunCompleted || e.st.runState(bystander) != types.RunRunning {
		t.Errorf("an ended run or another identity's run was touched: %s %s", e.st.runState(ended), e.st.runState(bystander))
	}
	var rows []types.AuditEvent
	for _, ev := range e.auditRows("run.kill") {
		if ev.RunID != nil && *ev.RunID == live {
			rows = append(rows, ev)
		}
	}
	if len(rows) != 1 || e.auditData(rows[0])["reason"] != reason || rows[0].Actor != killer || rows[0].Outcome != "success" {
		t.Errorf("run.kill rows for the live run = %+v, want one success by %s naming %s", rows, killer, reason)
	}
}

func svcEndOpsBot() types.ServiceIdentity {
	return types.ServiceIdentity{Name: "ops-bot", Sponsor: "sub-pat"}
}

func svcEndEnv(t *testing.T, st *svcEndStore) *scimCovEnv {
	t.Helper()
	return newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })
}

// Suspending a service identity ends its live runs, as a SCIM suspension ends a person's, and a second
// suspend finds none left.
func TestServiceIdentitySuspendEndsItsRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)

	w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH suspended = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSuspended, "sub-secadmin")

	kills := e.runner.killCount()
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("second PATCH suspended = %d %s", w.Code, w.Body.String())
	}
	if e.runner.killCount() != kills {
		t.Error("a repeated suspend killed a sandbox again")
	}
}

// svcAdmitRace is svcEndStore where, once a suspension or hand-over has captured the identity's live runs and before
// the handler ends them, a new run is admitted, created at createdAt: after a resume when resume is set, else while
// the change still stands. With readErr, every read of the identity after the change fails with it.
type svcAdmitRace struct {
	*svcEndStore
	resume    bool
	readErr   error
	failRead  bool
	createdAt time.Time
	admitted  uuid.UUID
}

func (s *svcAdmitRace) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	if s.failRead {
		return types.ServiceIdentity{}, s.readErr
	}
	return s.svcEndStore.GetServiceIdentity(ctx, name)
}

func (s *svcAdmitRace) UpdateServiceIdentity(ctx context.Context, name string, ch store.ServiceIdentityChange) (store.ServiceIdentityChanged, error) {
	changed, err := s.svcEndStore.UpdateServiceIdentity(ctx, name, ch)
	if err != nil || changed.RunsCapturedAt.IsZero() {
		return changed, err
	}
	if s.resume {
		s.svcEndStore.mu.Lock()
		s.sis[name].SuspendedAt, s.sis[name].SuspendedBy = nil, ""
		s.svcEndStore.mu.Unlock()
	}
	s.admitted = s.addRun(changed.After.Principal(), types.RunRunning, "sbx-admitted")
	s.scimCovStore.mu.Lock()
	for _, r := range s.scimCovStore.runs {
		if r.ID == s.admitted {
			r.CreatedAt = s.createdAt
		}
	}
	s.scimCovStore.mu.Unlock()
	s.failRead = s.readErr != nil
	return changed, nil
}

// A suspension ends the runs it captured. A run admitted after a resume that came before the teardown is not the
// suspension's and goes on; one admitted while the suspension still stands is ended with the rest.
func TestServiceSuspensionEndsOnlyItsOwnRuns(t *testing.T) {
	for _, c := range []struct {
		name   string
		resume bool
		want   types.RunState
	}{
		{"resumed before the teardown", true, types.RunRunning},
		{"still suspended at the teardown", false, types.RunKilled},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &svcAdmitRace{svcEndStore: newSvcEndStore(svcEndOpsBot()), resume: c.resume}
			live, ended, bystander := svcEndRuns(st.svcEndStore)
			e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })
			if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusOK {
				t.Fatalf("PATCH suspended = %d %s", w.Code, w.Body.String())
			}
			svcEndWant(t, e, live, ended, bystander, killReasonServiceSuspended, "sub-secadmin")
			if got := e.st.runState(st.admitted); got != c.want {
				t.Errorf("the run admitted before the teardown = %s, want %s", got, c.want)
			}
		})
	}
}

// When the identity cannot be read to tell whether a run admitted after a resume is the suspension's, that run is
// left and the PATCH answers the 500 naming the remedy; the runs the suspension captured are still ended.
func TestServiceSuspensionLeavesAnUncapturedRunWhenTheIdentityCannotBeRead(t *testing.T) {
	st := &svcAdmitRace{svcEndStore: newSvcEndStore(svcEndOpsBot()), resume: true, readErr: errSCIMCovBoom}
	live, ended, bystander := svcEndRuns(st.svcEndStore)
	e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })
	w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`)
	var body errorBody
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != serviceRunsNotEnded {
		t.Fatalf("PATCH suspended with the identity unreadable = %d %s, want 500 %q", w.Code, w.Body.String(), serviceRunsNotEnded)
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSuspended, "sub-secadmin")
	if got := e.st.runState(st.admitted); got != types.RunRunning {
		t.Errorf("the run admitted after the resume = %s with the identity unreadable, want RUNNING", got)
	}
}

// A hand-over ends the work that existed before it: the runs it captured, and a run created before the capture that
// it missed. A run the incoming sponsor admitted after the hand-over goes on.
func TestServiceHandoverEndsOnlyTheWorkBeforeIt(t *testing.T) {
	for _, c := range []struct {
		name    string
		created time.Time
		want    types.RunState
	}{
		{"admitted after the hand-over", scimCovNow.Add(time.Second), types.RunRunning},
		{"created before the capture, listed after it", scimCovNow.Add(-time.Second), types.RunKilled},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &svcAdmitRace{svcEndStore: newSvcEndStore(svcEndOpsBot()), createdAt: c.created}
			live, ended, bystander := svcEndRuns(st.svcEndStore)
			e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })
			if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"sponsor":"sub-next"}`); w.Code != http.StatusOK {
				t.Fatalf("hand-over = %d %s", w.Code, w.Body.String())
			}
			svcEndWant(t, e, live, ended, bystander, killReasonServiceSponsorChanged, "sub-secadmin")
			if got := e.st.runState(st.admitted); got != c.want {
				t.Errorf("the run listed after the hand-over = %s, want %s", got, c.want)
			}
		})
	}
}

// A PATCH that does not suspend leaves the identity's runs alone.
func TestServiceIdentityDescriptionChangeLeavesItsRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)

	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"description":"nightly"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH description = %d %s", w.Code, w.Body.String())
	}
	if got := e.st.runState(live); got != types.RunRunning {
		t.Errorf("the identity's run = %s after a description change, want RUNNING", got)
	}
}

// Retiring a service identity ends its live runs.
func TestServiceIdentityRetireEndsItsRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)

	if w := svcEndCall(e, e.srv.handleRetireServiceIdentity, http.MethodDelete, "ops-bot", ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, queueCancelServiceRetired, "sub-secadmin")
}

// A kill that fails answers 5xx, and the same DELETE run again ends the run.
func TestServiceIdentityRetireRetriesAFailedKill(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)

	st.failNext("ListNonTerminalRunsBy", errSCIMCovBoom, 1)
	if w := svcEndCall(e, e.srv.handleRetireServiceIdentity, http.MethodDelete, "ops-bot", ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("DELETE with the run list failing = %d, want 500", w.Code)
	}
	if got := e.st.runState(live); got != types.RunRunning {
		t.Fatalf("run = %s before the retry, want RUNNING", got)
	}
	if w := svcEndCall(e, e.srv.handleRetireServiceIdentity, http.MethodDelete, "ops-bot", ""); w.Code != http.StatusOK {
		t.Fatalf("retried DELETE = %d %s", w.Code, w.Body.String())
	}
	if got := e.st.runState(live); got != types.RunKilled {
		t.Errorf("run = %s after the retry, want KILLED", got)
	}
}

// A SCIM suspension of the sponsor ends the runs of the identities they sponsor in the same kill step, on
// the same ledger, and person.deprovision counts them.
func TestSCIMSuspensionOfTheSponsorEndsTheServiceRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	l := scimCovSeedLeaver(st.scimCovStore)
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)

	w := e.scim(http.MethodPatch, "/scim/v2/Users/"+l.id.String(), scimCovPatch(scimCovReplace("active", "false")))
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH active=false = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSponsorInactive, scimActor)
	if got := e.st.runState(l.runSub); got != types.RunKilled {
		t.Errorf("the sponsor's own run = %s, want KILLED", got)
	}
	if !slices.ContainsFunc(st.ledger(l.id, store.JobKindSuspend), func(j store.DeprovisionJob) bool {
		return j.Step == jobStepKillRun && j.Target == live.String() && j.Done
	}) {
		t.Error("the service run is not a done kill_run row on the sponsor's ledger")
	}
	deprov := e.auditRows("person.deprovision")
	if len(deprov) != 1 || e.auditData(deprov[0])["runs_killed"] != float64(3) {
		t.Errorf("person.deprovision = %+v, want runs_killed 3 (two of the person's, one of the service's)", deprov)
	}
}

// A suspend whose kill failed leaves the identity suspended with its run live; a later PATCH with suspended
// true on the already-suspended identity ends the run the first kill left.
func TestServiceIdentityRepeatSuspendEndsARunTheFirstLeft(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)

	st.failNext("ListNonTerminalRunsBy", errSCIMCovBoom, 1)
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("PATCH suspended with the run list failing = %d, want 500", w.Code)
	}
	if si, _ := st.GetServiceIdentity(context.Background(), "ops-bot"); si.SuspendedAt == nil || e.st.runState(live) != types.RunRunning {
		t.Fatalf("after the failed kill: suspended_at %v, run %s; want suspended with the run still RUNNING", si.SuspendedAt, e.st.runState(live))
	}
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("repeat PATCH suspended = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSuspended, "sub-secadmin")
}

// A hand-over ends the identity's live runs as service_sponsor_changed. One whose kill failed answers 500 naming the
// remedy: the same hand-over again moves nothing and ends nothing, and a PATCH with suspended true ends the run.
func TestServiceIdentityHandoverEndsItsRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)
	handover := `{"sponsor":"sub-next"}`

	st.failNext("ListNonTerminalRunsBy", errSCIMCovBoom, 1)
	w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", handover)
	var body errorBody
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != serviceRunsNotEnded {
		t.Fatalf("hand-over with the run list failing = %d %s, want 500 %q", w.Code, w.Body.String(), serviceRunsNotEnded)
	}
	if si, _ := st.GetServiceIdentity(context.Background(), "ops-bot"); si.Sponsor != "sub-next" || e.st.runState(live) != types.RunRunning {
		t.Fatalf("after the failed kill: sponsor %q, run %s; want sub-next with the run still RUNNING", si.Sponsor, e.st.runState(live))
	}
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", handover); w.Code != http.StatusOK || e.st.runState(live) != types.RunRunning {
		t.Fatalf("repeat hand-over = %d, run %s; want 200 with the run still RUNNING (it moves nothing)", w.Code, e.st.runState(live))
	}
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH suspended = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSuspended, "sub-secadmin")

	st2 := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander = svcEndRuns(st2)
	e = svcEndEnv(t, st2)
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", handover); w.Code != http.StatusOK {
		t.Fatalf("hand-over = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, killReasonServiceSponsorChanged, "sub-secadmin")
}

// Retiring an identity already suspended, whose suspend left a run live, ends that run.
func TestServiceIdentityRetireOfASuspendedIdentityEndsItsRuns(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, ended, bystander := svcEndRuns(st)
	e := svcEndEnv(t, st)

	st.failNext("ListNonTerminalRunsBy", errSCIMCovBoom, 1)
	if w := svcEndCall(e, e.srv.handleUpdateServiceIdentity, http.MethodPatch, "ops-bot", `{"suspended":true}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("PATCH suspended with the run list failing = %d, want 500", w.Code)
	}
	if w := svcEndCall(e, e.srv.handleRetireServiceIdentity, http.MethodDelete, "ops-bot", ""); w.Code != http.StatusOK {
		t.Fatalf("DELETE of the suspended identity = %d %s", w.Code, w.Body.String())
	}
	svcEndWant(t, e, live, ended, bystander, queueCancelServiceRetired, "sub-secadmin")
}

// A sponsor's suspension that cannot read the identities they sponsor still ends the person's own runs; the
// step stays pending, the request answers a retry, and the retry ends the service's run.
func TestSCIMSuspensionEndsThePersonsRunsWhenTheSponsoredListFails(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	l := scimCovSeedLeaver(st.scimCovStore)
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)
	path, body := "/scim/v2/Users/"+l.id.String(), scimCovPatch(scimCovReplace("active", "false"))

	st.mu.Lock()
	st.listErr = errSCIMCovBoom
	st.mu.Unlock()
	scimCovWantRetry(t, e.scim(http.MethodPatch, path, body), "secret-dsn")
	for name, id := range map[string]uuid.UUID{"sub": l.runSub, "email": l.runEmail} {
		if got := e.st.runState(id); got != types.RunKilled {
			t.Errorf("the person's run under the %s = %s with the sponsored list failing, want KILLED", name, got)
		}
	}
	if got := e.st.runState(live); got != types.RunRunning {
		t.Fatalf("the service's run = %s before the retry, want RUNNING", got)
	}
	if n := len(e.auditRows("person.deprovision")); n != 0 {
		t.Errorf("%d person.deprovision rows before the step finished, want none", n)
	}

	st.mu.Lock()
	st.listErr = nil
	st.mu.Unlock()
	if w := e.scim(http.MethodPatch, path, body); w.Code != http.StatusOK {
		t.Fatalf("retried PATCH active=false = %d %s", w.Code, w.Body.String())
	}
	if got := e.st.runState(live); got != types.RunKilled {
		t.Errorf("the service's run = %s after the retry, want KILLED", got)
	}
}

// An approved suspension whose kill fails returns data naming the failure and the runs still live, which
// the approval's service_identity.update row and answer carry; one that ends every run adds nothing.
func TestApprovedSuspendRunsDataNamesTheRunsLeft(t *testing.T) {
	change := uuid.New()
	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/governance/changes/"+change.String()+"/approve", nil)
		return r.WithContext(withOIDCHuman(r.Context(), "sub-approver"))
	}

	st := newSvcEndStore(svcEndOpsBot())
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)
	st.scimCovStore.mu.Lock()
	st.casLost = 10 // every kill loses its compare-and-swap
	st.scimCovStore.mu.Unlock()
	data := e.srv.approvedSuspendRunsData(req(), "service:ops-bot", change, killReasonServiceSuspended, nil)
	if data["runs_end_failed"] != true || !slices.Equal(data["runs_left"].([]string), []string{live.String()}) {
		t.Errorf("data = %v, want runs_end_failed and the live run", data)
	}

	st.scimCovStore.mu.Lock()
	st.casLost = 0
	st.scimCovStore.mu.Unlock()
	if data := e.srv.approvedSuspendRunsData(req(), "service:ops-bot", change, killReasonServiceSuspended, nil); data != nil || e.st.runState(live) != types.RunKilled {
		t.Errorf("data = %v, run %s; want nothing added and the run KILLED", data, e.st.runState(live))
	}

	st.failNext("ListNonTerminalRunsBy", errSCIMCovBoom, 1)
	if data := e.srv.approvedSuspendRunsData(req(), "service:ops-bot", change, killReasonServiceSuspended, nil); data["runs_end_failed"] != true || len(data["runs_left"].([]string)) != 0 {
		t.Errorf("data with the run list failing = %v, want runs_end_failed and no run named", data)
	}

	// A hand-over's failed kill takes the same held path, and its log line says hand-over, not suspension.
	handoverStore := newSvcEndStore(svcEndOpsBot())
	handoverLive, _, _ := svcEndRuns(handoverStore)
	he := svcEndEnv(t, handoverStore)
	handoverStore.scimCovStore.mu.Lock()
	handoverStore.casLost = 10
	handoverStore.scimCovStore.mu.Unlock()
	logs := captureSlog(t)
	data = he.srv.approvedSuspendRunsData(req(), "service:ops-bot", change, killReasonServiceSponsorChanged, nil)
	if data["runs_end_failed"] != true || !slices.Equal(data["runs_left"].([]string), []string{handoverLive.String()}) {
		t.Errorf("hand-over data = %v, want runs_end_failed and the live run", data)
	}
	const handoverLog = "api: an approved sponsor hand-over left service identity runs live; PATCH suspended true to end them"
	if got := logs.String(); !strings.Contains(got, handoverLog) || strings.Contains(got, "an approved suspension") {
		t.Errorf("log = %q, want the %q line and no suspension line", got, handoverLog)
	}
}

// auditDecision reports an applied change's runs_end_failed, and the target's row carries it beside the change id.
func TestAuditDecisionReportsRunsNotEnded(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	e := svcEndEnv(t, st)
	out := types.GovernanceChange{ID: uuid.New(), TargetKind: govKindServiceIdentity, TargetKey: "ops-bot", ProposedBy: "sub-proposer"}
	left := uuid.New().String()
	applied := govApplied{action: "service_identity.update", target: "service:ops-bot", data: map[string]any{"tokens_revoked": 0},
		afterCommit: func() map[string]any {
			return map[string]any{"state": "suspended", "runs_end_failed": true, "runs_left": []string{left}}
		}}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/governance/changes/"+out.ID.String()+"/approve", nil)
	r = r.WithContext(withOIDCHuman(r.Context(), "sub-approver"))

	tokens, runs, named := e.srv.auditDecision(r, out, applied, true, false, types.ActorHuman, "sub-approver", "", "")
	if tokens || !runs || !named {
		t.Errorf("auditDecision = tokens %v, runs %v, named %v; want runs not ended and named only", tokens, runs, named)
	}
	rows := e.auditRows("service_identity.update")
	if len(rows) != 1 {
		t.Fatalf("service_identity.update rows = %+v, want one", rows)
	}
	d := e.auditData(rows[0])
	if d["runs_end_failed"] != true || d["change_id"] != out.ID.String() || !slices.Equal(anyStrings(d["runs_left"]), []string{left}) {
		t.Errorf("row data = %v, want runs_end_failed, the change id and the run left", d)
	}
}

// With the run list unreadable no run is left to name: runs_end_failed is set and the third return is false.
func TestAuditDecisionDoesNotNameRunsWhenTheListIsUnreadable(t *testing.T) {
	e := svcEndEnv(t, newSvcEndStore(svcEndOpsBot()))
	out := types.GovernanceChange{ID: uuid.New(), TargetKind: govKindServiceIdentity, TargetKey: "ops-bot", ProposedBy: "sub-proposer"}
	applied := govApplied{action: "service_identity.update", target: "service:ops-bot", data: map[string]any{"tokens_revoked": 0},
		afterCommit: func() map[string]any {
			return map[string]any{"state": "suspended", "runs_end_failed": true, "runs_left": []string{}}
		}}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/governance/changes/"+out.ID.String()+"/approve", nil)
	r = r.WithContext(withOIDCHuman(r.Context(), "sub-approver"))

	tokens, runs, named := e.srv.auditDecision(r, out, applied, true, false, types.ActorHuman, "sub-approver", "", "")
	if tokens || !runs || named {
		t.Errorf("auditDecision = tokens %v, runs %v, named %v; want runs not ended, none named", tokens, runs, named)
	}
}

// A sponsor's suspension that cannot read one sponsored identity's runs still ends the person's own runs; the
// step stays pending, and the retry ends the service's run.
func TestSCIMSuspensionEndsThePersonsRunsWhenAServiceRunListFails(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	l := scimCovSeedLeaver(st.scimCovStore)
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)
	path, body := "/scim/v2/Users/"+l.id.String(), scimCovPatch(scimCovReplace("active", "false"))

	st.mu.Lock()
	st.runsErr = map[string]error{"service:ops-bot": errSCIMCovBoom}
	st.mu.Unlock()
	scimCovWantRetry(t, e.scim(http.MethodPatch, path, body), "secret-dsn")
	for name, id := range map[string]uuid.UUID{"sub": l.runSub, "email": l.runEmail} {
		if got := e.st.runState(id); got != types.RunKilled {
			t.Errorf("the person's run under the %s = %s with the service's run list failing, want KILLED", name, got)
		}
	}
	if got := e.st.runState(live); got != types.RunRunning {
		t.Fatalf("the service's run = %s before the retry, want RUNNING", got)
	}
	if n := len(e.auditRows("person.deprovision")); n != 0 {
		t.Errorf("%d person.deprovision rows before the step finished, want none", n)
	}

	st.mu.Lock()
	st.runsErr = nil
	st.mu.Unlock()
	if w := e.scim(http.MethodPatch, path, body); w.Code != http.StatusOK {
		t.Fatalf("retried PATCH active=false = %d %s", w.Code, w.Body.String())
	}
	if got := e.st.runState(live); got != types.RunKilled {
		t.Errorf("the service's run = %s after the retry, want KILLED", got)
	}
}

// svcEndTx is the approval transaction applyServiceIdentityChange runs on: every read of the identity
// answers si, the suspend's UPDATE marks it suspended, and the suspension's capture of its runs reads runs.
type svcEndTx struct {
	si types.ServiceIdentity
	// runs is what the suspension's capture of the identity's runs reads.
	runs []string
}

func (q *svcEndTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "suspended_at = clock_timestamp()") {
		at := scimCovNow
		q.si.SuspendedAt, q.si.SuspendedBy = &at, "sub-proposer"
	}
	return pgconn.CommandTag{}, nil
}

func (q *svcEndTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errSCIMCovBoom
}

func (q *svcEndTx) QueryRow(context.Context, string, ...any) pgx.Row { return svcEndRow{q.si, q.runs} }

type svcEndRow struct {
	si   types.ServiceIdentity
	runs []string
}

// Scan answers the run capture's clock and list with scimCovNow and runs. Otherwise it fills the columns a service identity read scans,
// in their order: serviceIdentityDests' fifteen, and the co-sponsors as JSON (none) when the read asks for them too.
func (r svcEndRow) Scan(dest ...any) error {
	if len(dest) == 2 {
		at, aok := dest[0].(*time.Time)
		ids, iok := dest[1].(*[]string)
		if aok && iok {
			*at, *ids = scimCovNow, r.runs
			return nil
		}
	}
	si := r.si
	vals := []any{si.Name, si.Description, si.Sponsor, si.SponsorSince, si.UserType, si.SponsorCap, si.CreatedBy, si.CreatedAt,
		si.SuspendedAt, si.SuspendedBy, si.RetiredAt, si.RetiredBy, si.PrewrappedPrefix, si.Controller, si.PrimarySince}
	if len(dest) == len(vals)+1 {
		vals = append(vals, []byte("[]"))
	}
	if len(dest) != len(vals) {
		return errSCIMCovBoom
	}
	for i, d := range dest {
		reflect.ValueOf(d).Elem().Set(reflect.ValueOf(vals[i]))
	}
	return nil
}

// An approved suspension's after-commit work ends the identity's runs, and when it cannot, the data it adds to
// the approval's row (and so its answer) says runs_end_failed and names the run left.
func TestApprovedServiceSuspensionCarriesRunsEndFailed(t *testing.T) {
	st := newSvcEndStore(svcEndOpsBot())
	live, _, _ := svcEndRuns(st)
	e := svcEndEnv(t, st)
	cur := types.ServiceIdentity{Name: "ops-bot", Sponsor: "sub-pat", UserType: "member", CreatedAt: scimCovNow.Add(-time.Hour)}
	ch := types.GovernanceChange{ID: uuid.New(), TargetKind: govKindServiceIdentity, TargetKey: "ops-bot", Op: "update",
		ProposedBy: "sub-proposer", Payload: json.RawMessage(`{"suspended":true}`), BaseHash: computeETag(serviceIdentityBaseOf(cur))}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", nil)
	r = r.WithContext(withOIDCHuman(r.Context(), "sub-approver"))

	applied, err := applyServiceIdentityChange(e.srv, r, &svcEndTx{si: cur, runs: []string{live.String()}}, ch)
	if err != nil || applied.afterCommit == nil {
		t.Fatalf("apply = %+v, %v; want an applied change with after-commit work", applied, err)
	}
	st.scimCovStore.mu.Lock()
	st.casLost = 10 // every kill loses its compare-and-swap
	st.scimCovStore.mu.Unlock()
	data := applied.afterCommit()
	if data["state"] != types.ServiceIdentitySuspended || data["runs_end_failed"] != true ||
		!slices.Equal(data["runs_left"].([]string), []string{live.String()}) {
		t.Errorf("after-commit data = %v, want suspended with runs_end_failed and the live run", data)
	}
}

// A held PATCH that resumes the identity is reviewed against who made the suspension as well as when: a person's
// take-over of a controller's suspension after the proposal (suspended_at kept) makes the approval stale, and so
// does a resume held before its base named who suspended. A change that does not resume hashes as before.
func TestHeldResumeStaleAfterSuspensionTakenOver(t *testing.T) {
	e := svcEndEnv(t, newSvcEndStore(svcEndOpsBot()))
	at := scimCovNow.Add(-time.Minute)
	proposed := types.ServiceIdentity{Name: "ops-bot", Sponsor: "sub-pat", UserType: "member", CreatedAt: scimCovNow.Add(-time.Hour),
		SuspendedAt: &at, SuspendedBy: types.ServicePrincipalPrefix + "ctl"}
	resume, takenOver := false, proposed
	takenOver.SuspendedBy = "sub-person"
	req := updateServiceIdentityRequest{Suspended: &resume}
	if computeETag(serviceUpdateBaseOf(proposed, updateServiceIdentityRequest{})) != computeETag(serviceIdentityBaseOf(proposed)) {
		t.Fatal("a held change that does not resume hashes differently")
	}
	apply := func(cur types.ServiceIdentity, base string) error {
		ch := types.GovernanceChange{ID: uuid.New(), TargetKind: govKindServiceIdentity, TargetKey: "ops-bot", Op: "update",
			ProposedBy: "sub-proposer", Payload: json.RawMessage(`{"suspended":false}`), BaseHash: base}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", nil)
		r = r.WithContext(withOIDCHuman(r.Context(), "sub-approver"))
		_, err := applyServiceIdentityChange(e.srv, r, &svcEndTx{si: cur}, ch)
		return err
	}
	if err := apply(takenOver, computeETag(serviceUpdateBaseOf(proposed, req))); !errors.Is(err, store.ErrGovernanceChangeStale) {
		t.Errorf("resume after a take-over = %v, want stale", err)
	}
	if err := apply(proposed, computeETag(serviceIdentityBaseOf(proposed))); !errors.Is(err, store.ErrGovernanceChangeStale) {
		t.Errorf("resume held without the suspension's author = %v, want stale", err)
	}
}

// svcOwedStore is svcEndStore with the teardown owed mark (store.TeardownOwed) the database carries.
type svcOwedStore struct {
	*svcEndStore
	owed map[uuid.UUID]bool
	// markErr, when set, is what every MarkTeardownOwed answers.
	markErr error
}

func (s *svcOwedStore) MarkTeardownOwed(_ context.Context, id uuid.UUID) error {
	s.scimCovStore.mu.Lock()
	defer s.scimCovStore.mu.Unlock()
	if s.markErr != nil {
		return s.markErr
	}
	s.owed[id] = true
	return nil
}

func (s *svcOwedStore) ClearTeardownOwed(_ context.Context, id uuid.UUID) error {
	s.scimCovStore.mu.Lock()
	defer s.scimCovStore.mu.Unlock()
	delete(s.owed, id)
	return nil
}

func (s *svcOwedStore) ListRunsToEndBy(_ context.Context, createdBy string) ([]types.AgentRun, error) {
	s.scimCovStore.mu.Lock()
	defer s.scimCovStore.mu.Unlock()
	var out []types.AgentRun
	for _, r := range s.runs {
		if r.CreatedBy == createdBy && (!r.State.IsTerminal() || s.owed[r.ID]) {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (s *svcOwedStore) isOwed(id uuid.UUID) bool {
	s.scimCovStore.mu.Lock()
	defer s.scimCovStore.mu.Unlock()
	return s.owed[id]
}

// A suspend or retire whose kill made the run KILLED but whose teardown failed answers 500. The run is no longer live,
// so only its teardown owed mark puts it on the repeat's list: the repeat tears it down again, answers 500 while the
// teardown still fails and 200 once it is done, and a later repeat finds nothing owed.
func TestServiceIdentityRepeatFinishesAFailedTeardown(t *testing.T) {
	for _, c := range []struct {
		name, method, body string
		handler            func(*Server) http.HandlerFunc
	}{
		{"suspend", http.MethodPatch, `{"suspended":true}`, func(s *Server) http.HandlerFunc { return s.handleUpdateServiceIdentity }},
		{"retire", http.MethodDelete, "", func(s *Server) http.HandlerFunc { return s.handleRetireServiceIdentity }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &svcOwedStore{svcEndStore: newSvcEndStore(svcEndOpsBot()), owed: map[uuid.UUID]bool{}}
			live, ended, bystander := svcEndRuns(st.svcEndStore)
			e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })
			e.runner.setFailKills(2)

			for i, want := range []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusOK} {
				if w := svcEndCall(e, c.handler(e.srv), c.method, "ops-bot", c.body); w.Code != want {
					t.Fatalf("call %d = %d %s, want %d", i+1, w.Code, w.Body.String(), want)
				}
				if got := e.st.runState(live); got != types.RunKilled {
					t.Fatalf("after call %d the run = %s, want KILLED", i+1, got)
				}
			}
			if got := e.runner.killCount(); got != 3 {
				t.Errorf("KillSandbox ran %d times, want the first kill and two repeats of its teardown", got)
			}
			if st.isOwed(live) {
				t.Error("the run is still marked teardown owed after its teardown was confirmed")
			}
			if w := svcEndCall(e, c.handler(e.srv), c.method, "ops-bot", c.body); w.Code != http.StatusOK || e.runner.killCount() != 3 {
				t.Errorf("a later repeat = %d with %d sandbox kills, want 200 and no kill", w.Code, e.runner.killCount())
			}
			if e.st.runState(ended) != types.RunCompleted || e.st.runState(bystander) != types.RunRunning {
				t.Errorf("an ended run or another identity's run was touched: %s %s", e.st.runState(ended), e.st.runState(bystander))
			}
		})
	}
}

// A run whose teardown owed mark cannot be written is not killed: a kill with no mark would leave a failed teardown
// nothing to find it by. The suspend or retire answers 500 with the run still live, and the same request again, with
// the mark written, ends it.
func TestServiceIdentityRunIsNotKilledWithoutItsTeardownMark(t *testing.T) {
	for _, c := range []struct {
		name, method, body string
		handler            func(*Server) http.HandlerFunc
	}{
		{"suspend", http.MethodPatch, `{"suspended":true}`, func(s *Server) http.HandlerFunc { return s.handleUpdateServiceIdentity }},
		{"retire", http.MethodDelete, "", func(s *Server) http.HandlerFunc { return s.handleRetireServiceIdentity }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &svcOwedStore{svcEndStore: newSvcEndStore(svcEndOpsBot()), owed: map[uuid.UUID]bool{}, markErr: errSCIMCovBoom}
			live, ended, bystander := svcEndRuns(st.svcEndStore)
			e := newSCIMCovEnv(t, st, func(c *Config) { c.Secrets = nil })

			if w := svcEndCall(e, c.handler(e.srv), c.method, "ops-bot", c.body); w.Code != http.StatusInternalServerError {
				t.Fatalf("with the mark failing = %d %s, want 500", w.Code, w.Body.String())
			}
			if got := e.st.runState(live); got != types.RunRunning || e.runner.killCount() != 0 {
				t.Fatalf("with the mark failing the run = %s after %d sandbox kills, want RUNNING and none", got, e.runner.killCount())
			}
			st.scimCovStore.mu.Lock()
			st.markErr = nil
			st.scimCovStore.mu.Unlock()
			if w := svcEndCall(e, c.handler(e.srv), c.method, "ops-bot", c.body); w.Code != http.StatusOK {
				t.Fatalf("repeat with the mark written = %d %s, want 200", w.Code, w.Body.String())
			}
			if got := e.st.runState(live); got != types.RunKilled || st.isOwed(live) {
				t.Errorf("after the repeat the run = %s, owed %v; want KILLED and nothing owed", got, st.isOwed(live))
			}
			if e.st.runState(ended) != types.RunCompleted || e.st.runState(bystander) != types.RunRunning {
				t.Errorf("an ended run or another identity's run was touched: %s %s", e.st.runState(ended), e.st.runState(bystander))
			}
		})
	}
}
