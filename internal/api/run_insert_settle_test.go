// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errInsertReplyLost is what a run insert answers when its commit landed and its reply did not arrive.
var errInsertReplyLost = errors.New("conn closed: unexpected EOF")

// The refusals a run insert answers before anything commits skip the read back; any other error, a lost reply and
// a cancelled request included, is read back.
func TestInsertRefusedBeforeCommit(t *testing.T) {
	for _, err := range []error{
		&store.ConcurrentRunLimitError{Limit: 1, Active: 1}, &store.RunnerAtCapacityError{Runner: "alpha", Max: 1},
		errOrgRevoked, store.ErrRunCapReached, store.ErrRunnerPoolStale, store.ErrPortalRevoked,
		store.ErrRunCreateKeySuperseded, store.ErrRunQueueFull, store.ErrRunnerDraining, store.ErrRunUnitGone,
		store.ErrWorkloadSuperseded, store.ErrWorkloadBindingGone,
	} {
		if wrapped := fmt.Errorf("create scan run: %w", err); !insertRefusedBeforeCommit(wrapped) {
			t.Errorf("%v: read back, want a refusal before the commit", wrapped)
		}
	}
	for _, err := range []error{errInsertReplyLost, context.Canceled, context.DeadlineExceeded, errors.New("store: begin: dial tcp: refused")} {
		if insertRefusedBeforeCommit(fmt.Errorf("create run: %w", err)) {
			t.Errorf("%v: a refusal before the commit, want it read back", err)
		}
	}
}

// landedRuns keeps the runs an insert stored before it answered errInsertReplyLost, as an insert whose commit
// landed with its reply lost does, and moves them by compare-and-set.
type landedRuns struct {
	mu     sync.Mutex
	states map[uuid.UUID]types.RunState
}

func (l *landedRuns) land(run types.AgentRun) (types.AgentRun, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.states == nil {
		l.states = map[uuid.UUID]types.RunState{}
	}
	l.states[run.ID] = run.State
	return types.AgentRun{}, errInsertReplyLost
}

func (l *landedRuns) cas(id uuid.UUID, from, to types.RunState) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st, ok := l.states[id]; !ok || st != from {
		return false, nil
	}
	l.states[id] = to
	return true, nil
}

// kept is the run kept and its state; ok is false unless exactly one was kept.
func (l *landedRuns) kept() (uuid.UUID, types.RunState, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, st := range l.states {
		return id, st, len(l.states) == 1
	}
	return uuid.Nil, "", false
}

// createRunLandedStore is runWarnStore whose insert lands with its reply lost (landedRuns).
type createRunLandedStore struct {
	*runWarnStore
	landed landedRuns
}

func (s *createRunLandedStore) CreateRun(_ context.Context, run types.AgentRun) (types.AgentRun, error) {
	return s.landed.land(run)
}

func (s *createRunLandedStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	return s.landed.cas(id, from, to)
}

// A POST /runs insert that answered an error after its row was stored fails that run, its revoke cascade revoking
// the identity once, so no pending run holds a slot until the never-dispatched check.
func TestCreateRunWhoseInsertLandedUnacknowledgedFailsTheRun(t *testing.T) {
	h := newHarness(t)
	st := &createRunLandedStore{runWarnStore: &runWarnStore{capStore: &capStore{}}}
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, st)
	cfg.Identity = spy
	cfg.DefaultPolicy = types.RunPolicySpec{MinConfinementClass: types.CC2, AllowedDomains: []string{"api.anthropic.com"}}
	srv := New(cfg)
	w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, `{"agent":"claude-code","task":"t"}`)
	id, state, ok := st.landed.kept()
	if w.Code != http.StatusInternalServerError || !ok || state != types.RunFailed || !slices.Equal(spy.revoked, []uuid.UUID{id}) {
		t.Fatalf("code %d, run %s %s (one kept: %v), revoked %v; want 500, the run FAILED and its identity revoked once",
			w.Code, id, state, ok, spy.revoked)
	}
}

// createRunUnitGoneStore is runWarnStore whose insert loses to a unit delete (store.ErrRunUnitGone).
type createRunUnitGoneStore struct {
	*runWarnStore
}

func (s *createRunUnitGoneStore) CreateRun(context.Context, types.AgentRun) (types.AgentRun, error) {
	return types.AgentRun{}, fmt.Errorf("create run: %w", store.ErrRunUnitGone)
}

// A run insert refused by the unit fence is answered as an unknown unit is (403 unit_not_a_context), on the direct
// create and on the queue insert, and the identity minted for the run is revoked once.
func TestCreateRunUnitGoneAnswersUnknownUnit(t *testing.T) {
	h := newHarness(t)
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, &createRunUnitGoneStore{runWarnStore: &runWarnStore{capStore: &capStore{}}})
	cfg.Identity = spy
	cfg.DefaultPolicy = types.RunPolicySpec{MinConfinementClass: types.CC2, AllowedDomains: []string{"api.anthropic.com"}}
	w := do(t, New(cfg), http.MethodPost, "/api/v1/runs", adminToken, `{"agent":"claude-code","task":"t"}`)
	if w.Code != http.StatusForbidden || wireReason(t, w) != reasonUnitNotAContext || len(spy.revoked) != 1 {
		t.Fatalf("create: %d %s, revoked %v; want 403 %s and the identity revoked once", w.Code, w.Body, spy.revoked, reasonUnitNotAContext)
	}
	q := httptest.NewRecorder()
	if !writeQueuedInsertFailure(q, httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil), "pool", fmt.Errorf("queue run: %w", store.ErrRunUnitGone)) ||
		q.Code != http.StatusForbidden || wireReason(t, q) != reasonUnitNotAContext {
		t.Fatalf("queue insert: %d %s, want 403 %s", q.Code, q.Body, reasonUnitNotAContext)
	}
}

// loginLandedStore is createFailStore whose insert lands with its reply lost (landedRuns).
type loginLandedStore struct {
	createFailStore
	landed landedRuns
}

func (s *loginLandedStore) CreateRun(_ context.Context, run types.AgentRun) (types.AgentRun, error) {
	return s.landed.land(run)
}

func (s *loginLandedStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	return s.landed.cas(id, from, to)
}

// A sign-in launch whose insert answered an error after its row was stored fails that run with its revoke
// cascade, rather than revoking the identity and leaving the run pending.
func TestLaunchHarnessLoginRunWhoseInsertLandedUnacknowledgedFailsTheRun(t *testing.T) {
	spy := &revokeSpy{Provider: mustIDP(t)}
	st := &loginLandedStore{}
	s := &Server{cfg: Config{Runner: &probeFakeRunner{}, Identity: spy, Store: st, Now: time.Now}}
	hl, ok := agentHarnessLogin(awsSSOAgent)
	if !ok {
		t.Fatal("aws-sso harness login convention missing")
	}
	if _, _, err := s.launchHarnessLoginRun(context.Background(), "operator", hl, loginTarget{}); err == nil {
		t.Fatal("a launch whose insert answered an error succeeded")
	}
	id, state, kept := st.landed.kept()
	if !kept || state != types.RunFailed || !slices.Equal(spy.revoked, []uuid.UUID{id}) {
		t.Fatalf("run %s %s (one kept: %v), revoked %v; want the run FAILED and its identity revoked once", id, state, kept, spy.revoked)
	}
}

// probeLandedStore is probeStore whose insert keeps the run and answers errInsertReplyLost.
type probeLandedStore struct{ *probeStore }

func (s probeLandedStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	if _, err := s.probeStore.CreateRun(ctx, run); err != nil {
		return types.AgentRun{}, err
	}
	return types.AgentRun{}, errInsertReplyLost
}

// A site-config probe whose insert answered an error after its row was stored fails that run.
func TestSiteConfigProbeWhoseInsertLandedUnacknowledgedFailsTheRun(t *testing.T) {
	srv, ps := newProbeHarness(t, types.SiteConfig{UpstreamProxyURL: "http://proxy.corp:3128"}, &probeFakeRunner{exitCode: 0})
	srv.cfg.Store = probeLandedStore{ps}
	w := do(t, srv, http.MethodPost, "/api/v1/site-config/test-proxy", adminToken, "{}")
	ps.mu.Lock()
	defer ps.mu.Unlock()
	var states []types.RunState
	for _, r := range ps.runs {
		states = append(states, r.State)
	}
	if w.Code != http.StatusInternalServerError || !slices.Equal(states, []types.RunState{types.RunFailed}) {
		t.Fatalf("code %d, runs %v; want 500 and the one stored run FAILED", w.Code, states)
	}
}

// scanInsertLandedStore is scanLaneStore whose insert keeps the run and answers errInsertReplyLost.
type scanInsertLandedStore struct{ *scanLaneStore }

func (s scanInsertLandedStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	if _, err := s.scanLaneStore.CreateRun(ctx, run); err != nil {
		return types.AgentRun{}, err
	}
	return types.AgentRun{}, errInsertReplyLost
}

// A source scan whose insert answered an error after its row was stored fails that run through its release,
// instead of leaving it pending with a live identity, counted against the member's runs.
func TestSourceScanWhoseInsertLandedUnacknowledgedFailsTheRun(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	srv.cfg.Store = scanInsertLandedStore{&scanLaneStore{govEscapeStore: st}}
	src := types.Source{ID: uuid.New(), Kind: types.SourceRepo, Locator: govWorkspaceRepo}
	if _, err := srv.launchSourceScanRun(govMemberCtx([]string{"eng"}, false), "bob@corp.example", src, nil); err == nil {
		t.Fatal("a scan whose insert answered an error succeeded")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var states []types.RunState
	for _, state := range st.states {
		states = append(states, state)
	}
	if !slices.Equal(states, []types.RunState{types.RunFailed}) {
		t.Fatalf("runs %v; want the one stored scan run FAILED", states)
	}
}

// recordLandedStore is recordAbortStore whose insert records the run as stored and answers errInsertReplyLost.
type recordLandedStore struct{ *recordAbortStore }

func (s recordLandedStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	if _, err := s.recordAbortStore.CreateRun(ctx, run); err != nil {
		return types.AgentRun{}, err
	}
	return types.AgentRun{}, errInsertReplyLost
}

// A record launch already fails the run its insert may have stored: the import step's release fails it from
// PENDING with its revoke cascade (claimImportStep) and frees the workspace's slot.
func TestLaunchRecordRunWhoseInsertLandedUnacknowledgedFailsTheRun(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/w", Status: types.WorkspaceScanned}}
	fake.ws.Requirements, fake.site = grantingRequirement()
	cfg := baseTestConfig(h, recordLandedStore{fake})
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Secrets = &memSecrets{m: map[string][]byte{"artifactory-token": []byte("tok")}}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	if _, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false); err == nil {
		t.Fatal("a record launch whose insert answered an error succeeded")
	}
	if fake.createdRunID == uuid.Nil || fake.stateFrom != types.RunPending || fake.stateTo != types.RunFailed ||
		!fake.clearedActive || !slices.Contains(h.broker.revoked, fake.createdRunID) {
		t.Fatalf("run %s moved %q→%q, slot freed %v, broker revoked %v; want it failed from PENDING, revoked and the slot freed",
			fake.createdRunID, fake.stateFrom, fake.stateTo, fake.clearedActive, h.broker.revoked)
	}
}

// scanInsertDownStore is scanLaneStore whose insert stores nothing and answers an error.
type scanInsertDownStore struct{ *scanLaneStore }

func (scanInsertDownStore) CreateRun(context.Context, types.AgentRun) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("store: begin: dial tcp: refused")
}

// A source scan whose insert stored no row revokes the identity it minted for the run.
func TestSourceScanWhoseInsertStoredNoRowRevokesTheIdentity(t *testing.T) {
	srv, st, _ := govEscapeFixture(t, &capStore{})
	spy := &revokeSpy{Provider: srv.cfg.Identity}
	srv.cfg.Identity = spy
	srv.cfg.Store = scanInsertDownStore{&scanLaneStore{govEscapeStore: st}}
	src := types.Source{ID: uuid.New(), Kind: types.SourceRepo, Locator: govWorkspaceRepo}
	if _, err := srv.launchSourceScanRun(govMemberCtx([]string{"eng"}, false), "bob@corp.example", src, nil); err == nil {
		t.Fatal("a scan whose insert answered an error succeeded")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.states) != 0 || len(spy.revoked) != 1 {
		t.Fatalf("runs %v, identities revoked %v; want no run and the one minted identity revoked", st.states, spy.revoked)
	}
}

// recordNoRowStore is recordAbortStore whose insert stores nothing and answers an error, so the state swap that
// follows finds no run.
type recordNoRowStore struct{ *recordAbortStore }

func (s *recordNoRowStore) CreateRun(_ context.Context, run types.AgentRun) (types.AgentRun, error) {
	s.createdRunID = run.ID
	return types.AgentRun{}, errors.New("store: begin: dial tcp: refused")
}

func (*recordNoRowStore) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return false, nil
}

// A record launch whose insert stored no row revokes the identity it minted and frees the workspace's slot.
func TestLaunchRecordRunWhoseInsertStoredNoRowRevokesTheIdentity(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/w", Status: types.WorkspaceScanned}}
	fake.ws.Requirements, fake.site = grantingRequirement()
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, &recordNoRowStore{fake})
	cfg.Identity = spy
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Secrets = &memSecrets{m: map[string][]byte{"artifactory-token": []byte("tok")}}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	if _, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false); err == nil {
		t.Fatal("a record launch whose insert answered an error succeeded")
	}
	if fake.createdRunID == uuid.Nil || !slices.Equal(spy.revoked, []uuid.UUID{fake.createdRunID}) || !fake.clearedActive {
		t.Fatalf("run %s, identities revoked %v, slot freed %v; want the minted identity revoked once and the slot freed",
			fake.createdRunID, spy.revoked, fake.clearedActive)
	}
}

// A record session refused after its identity was minted and before its run was stored revokes that identity.
func TestRecordDoorRefusedBeforeTheInsertRevokesTheIdentity(t *testing.T) {
	root, project := memberProjectRoot(t)
	h := newHarness(t)
	ws := writeRowWorkspace(ownerMemberSub, project, "required")
	fake := newRecordLLMModeStore(ws)
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, recordListStore{fake})
	cfg.Identity = spy
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.UserMounts = runner.UserMountPolicy{Roots: []string{root}}
	srv := New(cfg)
	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+ws.ID.String()+"/record", adminToken, `{"name":"capture"}`)
	if w.Code != http.StatusUnprocessableEntity || len(fake.runs) != 0 || len(spy.revoked) != 1 {
		t.Fatalf("record: code %d, run rows %d, identities revoked %v; want 422, no run and the one minted identity revoked",
			w.Code, len(fake.runs), spy.revoked)
	}
}

// recordTargetNoRowStore is f093Store whose state swap finds no run, as a launch refused before its insert leaves none.
type recordTargetNoRowStore struct{ *f093Store }

func (recordTargetNoRowStore) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return false, nil
}

// A record session refused for a stored source target, after its identity was minted, revokes that identity.
func TestRecordDoorRefusedForAStoredTargetRevokesTheIdentity(t *testing.T) {
	ws := types.Workspace{
		ID: uuid.New(), OwnedBy: "sub-victim-member", Status: types.WorkspaceScanned,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: runner.DriveTarget}},
	}
	h := newHarness(t)
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, recordTargetNoRowStore{&f093Store{recordStore: &recordStore{importStateFake: importStateFake{ws: ws}}}})
	cfg.Identity = spy
	cfg.Runner = &fakeRunner{}
	srv := New(cfg)
	do(t, srv, http.MethodPost, "/api/v1/workspaces/"+ws.ID.String()+"/record", adminToken, `{"name":"capture"}`)
	if len(spy.revoked) != 1 {
		t.Fatalf("identities revoked %v; want the one minted identity revoked", spy.revoked)
	}
}

// recordRacedStore is recordAbortStore whose insert stores the run and answers errInsertReplyLost, and whose
// recording writes keep the entries and honour both guards the real store does (status and run id). After the
// insert answers, a LATER launch has already taken the freed slot and saved its own `recording` entry under the
// same key, which is what the first launch's abort then meets.
type recordRacedStore struct {
	*recordAbortStore
	later   uuid.UUID
	key     string
	entries map[string]RecordTaskResult
}

func (s *recordRacedStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	if _, err := s.recordAbortStore.CreateRun(ctx, run); err != nil {
		return types.AgentRun{}, err
	}
	s.entries[s.key] = RecordTaskResult{RunID: s.later, Label: s.key, Status: recordStatusRecording}
	return types.AgentRun{}, errInsertReplyLost
}

func (s *recordRacedStore) SetWorkspaceRecordResult(_ context.Context, _ uuid.UUID, key string, raw json.RawMessage, onlyIfStatus string, onlyIfRunID uuid.UUID) (types.Workspace, bool, error) {
	cur := s.entries[key]
	if (onlyIfStatus != "" && cur.Status != onlyIfStatus) || (onlyIfRunID != uuid.Nil && cur.RunID != onlyIfRunID) {
		return s.ws, false, nil
	}
	var res RecordTaskResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return types.Workspace{}, false, err
	}
	s.entries[key] = res
	return s.ws, true, nil
}

// A record launch whose insert answered an error, and whose abort writes after a later launch has taken the same
// label, leaves that later launch's `recording` entry alone: the abort's write names its own run, so the later
// launch's entry survives and its finalizer's write still lands.
func TestLaunchRecordRunLateAbortLeavesTheLaterLaunchRecording(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/w", Status: types.WorkspaceScanned}}
	fake.ws.Requirements, fake.site = grantingRequirement()
	st := &recordRacedStore{recordAbortStore: fake, later: uuid.New(), key: "build", entries: map[string]RecordTaskResult{}}
	cfg := baseTestConfig(h, st)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Secrets = &memSecrets{m: map[string][]byte{"artifactory-token": []byte("tok")}}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	if _, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false); err == nil {
		t.Fatal("a record launch whose insert answered an error succeeded")
	}
	if got := st.entries["build"]; got.RunID != st.later || got.Status != recordStatusRecording {
		t.Fatalf("entry %+v after the first launch's abort; want the later launch %s still recording", got, st.later)
	}
	done := RecordTaskResult{RunID: st.later, Label: "build", Status: recordStatusRecorded}
	if _, applied, err := srv.putRecordResult(context.Background(), fake.ws.ID, "build", done, recordStatusRecording, st.later); err != nil || !applied {
		t.Fatalf("the later launch's finalizing write applied=%v err=%v; want it to land", applied, err)
	}
}

// recordRepairStore is recordAbortStore whose insert stores the run and answers errInsertReplyLost, whose recording
// writes keep the entries, and which runs repair the moment the run is moved to a terminal state: a workspace read's
// repair at the worst time, between the settle and whatever the launch writes after it.
type recordRepairStore struct {
	*recordAbortStore
	entries map[string]RecordTaskResult
	repair  func()
	atEnd   map[string]RecordTaskResult // the entries as they stood when the run was moved to a terminal state
}

func (s *recordRepairStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	if _, err := s.recordAbortStore.CreateRun(ctx, run); err != nil {
		return types.AgentRun{}, err
	}
	return types.AgentRun{}, errInsertReplyLost
}

func (s *recordRepairStore) SetWorkspaceRecordResult(_ context.Context, _ uuid.UUID, key string, raw json.RawMessage, onlyIfStatus string, onlyIfRunID uuid.UUID) (types.Workspace, bool, error) {
	cur := s.entries[key]
	if (onlyIfStatus != "" && cur.Status != onlyIfStatus) || (onlyIfRunID != uuid.Nil && cur.RunID != onlyIfRunID) {
		return s.ws, false, nil
	}
	var res RecordTaskResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return types.Workspace{}, false, err
	}
	s.entries[key] = res
	return s.ws, true, nil
}

func (s *recordRepairStore) UpdateRunStateIf(ctx context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	applied, err := s.recordAbortStore.UpdateRunStateIf(ctx, id, from, to)
	if applied && to == types.RunFailed {
		if s.atEnd == nil {
			s.atEnd = maps.Clone(s.entries)
		}
		s.repair()
	}
	return applied, err
}

func (s *recordRepairStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	ws := s.ws.ID
	return types.AgentRun{ID: s.createdRunID, WorkspaceID: &ws, Task: "workspace record", State: s.stateTo}, nil
}

// A record launch whose insert answered an error writes its failed entry, with the launch's own hint, BEFORE the run is
// made terminal, so a read repair that runs the moment the run ends finds nothing `recording` to finalize and the
// specific hint survives it.
func TestLaunchRecordRunFailedEntryComesBeforeTheRunEnds(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/w", Status: types.WorkspaceScanned}}
	fake.ws.Requirements, fake.site = grantingRequirement()
	st := &recordRepairStore{recordAbortStore: fake, entries: map[string]RecordTaskResult{}}
	cfg := baseTestConfig(h, st)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Secrets = &memSecrets{m: map[string][]byte{"artifactory-token": []byte("tok")}}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	st.repair = func() {
		ws := fake.ws
		ws.RecordResults = mustJSON(st.entries)
		srv.repairStaleWorkspaceRuns(context.Background(), ws)
	}
	if _, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false); err == nil {
		t.Fatal("a record launch whose insert answered an error succeeded")
	}
	atEnd := st.atEnd["build"]
	if atEnd.Status != recordStatusFailed || atEnd.FailureHint == "" {
		t.Fatalf("entry %+v when the run ended; want the failed entry with the launch's hint already written", atEnd)
	}
	if got := st.entries["build"]; got.Status != recordStatusFailed || got.FailureHint != atEnd.FailureHint {
		t.Fatalf("entry %+v after the launch; want the hint %q the launch wrote, kept", got, atEnd.FailureHint)
	}
}

// recordAckLostStore is recordAbortStore whose recording writes keep the entries, and whose first one (the launch's
// initial entry) stores it and then answers an error, as a hydration failure after the update does.
type recordAckLostStore struct {
	*recordAbortStore
	entries map[string]RecordTaskResult
	failed  bool
}

func (s *recordAckLostStore) SetWorkspaceRecordResult(_ context.Context, _ uuid.UUID, key string, raw json.RawMessage, onlyIfStatus string, onlyIfRunID uuid.UUID) (types.Workspace, bool, error) {
	cur := s.entries[key]
	if (onlyIfStatus != "" && cur.Status != onlyIfStatus) || (onlyIfRunID != uuid.Nil && cur.RunID != onlyIfRunID) {
		return s.ws, false, nil
	}
	var res RecordTaskResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return types.Workspace{}, false, err
	}
	s.entries[key] = res
	if !s.failed {
		s.failed = true
		return types.Workspace{}, false, errors.New("hydrate the workspace: connection reset")
	}
	return s.ws, true, nil
}

// A launch whose first entry write stored the entry and then answered an error settles that entry as failed, with the
// launch's hint, and frees the claim: left `recording`, it would name a run that never existed.
func TestLaunchRecordRunSettlesAnEntryWhoseWriteAnsweredAnError(t *testing.T) {
	h := newHarness(t)
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New(), Kind: types.WorkspaceKindLocalDir, Source: "/w", Status: types.WorkspaceScanned}}
	fake.ws.Requirements, fake.site = grantingRequirement()
	st := &recordAckLostStore{recordAbortStore: fake, entries: map[string]RecordTaskResult{}}
	cfg := baseTestConfig(h, st)
	cfg.Runner = &fakeRunner{}
	cfg.Broker = h.broker
	cfg.Secrets = &memSecrets{m: map[string][]byte{"artifactory-token": []byte("tok")}}
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	if _, _, err := srv.launchRecordRun(context.Background(), "alice@example.com", fake.ws, "build", "build", false); err == nil {
		t.Fatal("a record launch whose entry write answered an error succeeded")
	}
	got := st.entries["build"]
	if got.Status != recordStatusFailed || got.FailureHint == "" {
		t.Fatalf("entry %+v; want the stored entry settled as failed with the launch's hint", got)
	}
	if !fake.clearedActive {
		t.Error("the claim was not released")
	}
}

// claimSlotStore models the workspace's one active-run slot with the store's compare-and-set and its fenced clear.
// landThenErr makes a claim that wins store the run and still answer an error, as a failed read-back after the update does.
type claimSlotStore struct {
	*recordAbortStore
	slot        *uuid.UUID
	landThenErr bool
	errOnLoss   bool
}

func (s *claimSlotStore) ClaimWorkspaceActiveRun(_ context.Context, _ uuid.UUID, runID uuid.UUID, expected *uuid.UUID) (types.Workspace, bool, error) {
	same := (s.slot == nil && expected == nil) || (s.slot != nil && expected != nil && *s.slot == *expected)
	if !same {
		if s.errOnLoss {
			return types.Workspace{}, false, errors.New("read the workspace: connection reset")
		}
		return s.ws, false, nil
	}
	s.slot = &runID
	if s.landThenErr {
		return types.Workspace{}, false, errors.New("hydrate the workspace: connection reset")
	}
	return s.ws, true, nil
}

func (s *claimSlotStore) ClearWorkspaceActiveRun(_ context.Context, _ uuid.UUID, runID uuid.UUID) (bool, error) {
	if s.slot == nil || *s.slot != runID {
		return false, nil
	}
	s.slot = nil
	return true, nil
}

func claimSlotServer(t *testing.T, st *claimSlotStore) *Server {
	t.Helper()
	h := newHarness(t)
	cfg := baseTestConfig(h, st)
	cfg.Broker = h.broker
	return New(cfg)
}

// A claim whose update stored the run and then answered an error leaves the slot clear: a run that is never created
// must not keep the workspace busy for every later start.
func TestClaimImportStepClearsASlotWhoseClaimAnsweredAnError(t *testing.T) {
	fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New()}}
	st := &claimSlotStore{recordAbortStore: fake, landThenErr: true}
	srv := claimSlotServer(t, st)
	if _, _, err := srv.claimImportStep(context.Background(), fake.ws, uuid.New()); err == nil {
		t.Fatal("a claim that answered an error succeeded")
	}
	if st.slot != nil {
		t.Fatalf("slot holds %s after the failed claim; want it clear", st.slot)
	}
}

// A launch that loses the slot to another, by a claim that answers not-applied or by one that errors, leaves the
// winner's claim in place.
func TestClaimImportStepLeavesTheWinnersSlot(t *testing.T) {
	for name, errOnLoss := range map[string]bool{"not applied": false, "read error": true} {
		winner := uuid.New()
		fake := &recordAbortStore{ws: types.Workspace{ID: uuid.New()}}
		st := &claimSlotStore{recordAbortStore: fake, slot: &winner, errOnLoss: errOnLoss}
		srv := claimSlotServer(t, st)
		if _, _, err := srv.claimImportStep(context.Background(), fake.ws, uuid.New()); err == nil {
			t.Fatalf("%s: a claim that lost the slot succeeded", name)
		}
		if st.slot == nil || *st.slot != winner {
			t.Fatalf("%s: slot = %v; want the winner's %s untouched", name, st.slot, winner)
		}
	}
}

// hungStateStore is createFailStore whose state swap waits for its context to end, as a store that stops answering does.
type hungStateStore struct{ createFailStore }

func (hungStateStore) UpdateRunStateIf(ctx context.Context, _ uuid.UUID, _, _ types.RunState) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// A settlement whose store never answers returns within heldStoreCallBound for each of its two calls, and still
// revokes the identity it was minted.
func TestSettleRefusedInsert_AStoreThatNeverAnswersIsCutAtTheBound(t *testing.T) {
	old := heldStoreCallBound
	heldStoreCallBound = 50 * time.Millisecond
	t.Cleanup(func() { heldStoreCallBound = old })
	h := newHarness(t)
	spy := &revokeSpy{Provider: h.idp}
	cfg := baseTestConfig(h, hungStateStore{})
	cfg.Identity = spy
	srv := New(cfg)
	id := uuid.New()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.settleRefusedInsert(context.Background(), id, errInsertReplyLost, createRunInternalError)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the settlement was still waiting on the store long after heldStoreCallBound")
	}
	if !slices.Equal(spy.revoked, []uuid.UUID{id}) {
		t.Fatalf("identities revoked %v; want the minted identity revoked once", spy.revoked)
	}
}

// flakyRevoker is a provider whose RevokeRun fails its first failures calls with a message that must stay out of the
// audit row.
type flakyRevoker struct {
	identity.Provider
	mu       sync.Mutex
	failures int
	calls    int
}

func (f *flakyRevoker) RevokeRun(context.Context, uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failures {
		return errors.New("provider refused token tok-secret-value")
	}
	return nil
}

// A minted identity whose revoke fails, with no run row to carry an owed mark, leaves a run.revoke failure row for
// the run that names the step and no token, and is revoked again until it lands, which writes the success row.
func TestSettleRefusedInsert_AFailedRevokeIsRecordedAndRetried(t *testing.T) {
	old := unusedIdentityRevokeEvery
	unusedIdentityRevokeEvery = 5 * time.Millisecond
	t.Cleanup(func() { unusedIdentityRevokeEvery = old })
	h := newHarness(t)
	fl := &flakyRevoker{Provider: h.idp, failures: 2}
	cfg := baseTestConfig(h, createFailStore{})
	cfg.Identity = fl
	srv := New(cfg)
	id := uuid.New()
	srv.settleRefusedInsert(context.Background(), id, store.ErrRunCapReached, createRunInternalError)
	fail := findAudit(h.audit.snapshot(), id, "run.revoke", "failure")
	if fail == nil || !strings.Contains(string(fail.Data), `"identity_error":"`+auditStepRevokeIdentity+`"`) || strings.Contains(string(fail.Data), "tok-secret-value") {
		t.Fatalf("failure row = %+v; want one for the run naming the step and no token", fail)
	}
	srv.WaitBackground()
	if findAudit(h.audit.snapshot(), id, "run.revoke", "success") == nil {
		t.Fatalf("no success row after the retry landed (revoke calls %d)", fl.calls)
	}
	if fl.calls != 3 {
		t.Fatalf("revoke calls = %d, want the first and two retries", fl.calls)
	}
}

// lateQueuedStore is a queue store whose run becomes readable only at its visibleAt-th read, as a commit that lands
// after the first read does, and which records the runs ended.
type lateQueuedStore struct {
	queueListStore
	mu        sync.Mutex
	visibleAt int
	reads     int
	exited    []uuid.UUID
}

func (s *lateQueuedStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reads++; s.reads < s.visibleAt {
		return types.AgentRun{}, store.ErrNotFound
	}
	return types.AgentRun{ID: id, State: types.RunQueued}, nil
}

func (s *lateQueuedStore) ExitQueuedRun(_ context.Context, id uuid.UUID, _ types.RunState, _, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exited = append(s.exited, id)
	return true, nil
}

func shortLateWindow(t *testing.T) {
	t.Helper()
	oldWindow, oldPoll := queuedInsertLateWindow, queuedInsertLatePoll
	queuedInsertLateWindow, queuedInsertLatePoll = 2*time.Second, time.Millisecond
	t.Cleanup(func() { queuedInsertLateWindow, queuedInsertLatePoll = oldWindow, oldPoll })
}

// A queue insert that answered an error, whose row is not yet visible at the first read, still has that row ended
// when it appears; a row that never appears ends nothing.
func TestSettleRefusedQueuedInsert_ALateRowIsEnded(t *testing.T) {
	shortLateWindow(t)
	for _, tc := range []struct {
		name      string
		visibleAt int
		ended     bool
	}{{"row visible at the third read", 3, true}, {"row visible at the first read", 1, true}, {"row never visible", 1 << 30, false}} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.ended {
				queuedInsertLateWindow = 30 * time.Millisecond
			}
			h := newHarness(t)
			st := &lateQueuedStore{visibleAt: tc.visibleAt}
			h.srv.cfg.Store = st
			id := uuid.New()
			h.srv.settleRefusedQueuedInsert(context.Background(), id, nil, errInsertReplyLost)
			if got := slices.Equal(st.exited, []uuid.UUID{id}); got != tc.ended {
				t.Fatalf("runs ended %v after %d reads; want the late row ended: %v", st.exited, st.reads, tc.ended)
			}
		})
	}
}

// waitingInsertStore is lateQueuedStore that can wait for the pool's open insert (queuedInsertReader): its run is
// never visible to a plain read, only to the read that waits.
type waitingInsertStore struct {
	*lateQueuedStore
	pools []uuid.UUID
}

func (s *waitingInsertStore) QueuedRunAfterInsert(_ context.Context, pool, id uuid.UUID) (types.AgentRun, error) {
	s.pools = append(s.pools, pool)
	return types.AgentRun{ID: id, State: types.RunQueued}, nil
}

// A store that waits for the pool's open insert answers once, with no polling: the row it finds is ended.
func TestSettleRefusedQueuedInsert_AStoreThatWaitsForTheInsertIsReadOnce(t *testing.T) {
	h := newHarness(t)
	st := &waitingInsertStore{lateQueuedStore: &lateQueuedStore{visibleAt: 1 << 30}}
	h.srv.cfg.Store = st
	id, pool := uuid.New(), uuid.New()
	h.srv.settleRefusedQueuedInsert(context.Background(), id, &pool, errInsertReplyLost)
	if !slices.Equal(st.exited, []uuid.UUID{id}) || !slices.Equal(st.pools, []uuid.UUID{pool}) || st.reads != 0 {
		t.Fatalf("runs ended %v, pools read %v, plain reads %d; want the run ended after one read of pool %s", st.exited, st.pools, st.reads, pool)
	}
}
