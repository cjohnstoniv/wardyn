// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Walls for a runner (runner_walls.go): every walls knob is enforced or refused at the write, the seal and
// the recording floor narrow a run on a walled runner and only that run, unread walls fail closed, and an
// approval row names the layer whose deny blocks its host, the layer the approve's refusal names.

// runnerWallsData is the runner rows, their walls (or wallsErr) and the agent rules a walls fake keeps.
type runnerWallsData struct {
	runners  map[uuid.UUID]types.Runner
	walls    map[uuid.UUID]store.RunnerWalls
	wallsErr error
	rules    []types.AgentRules
}

func newRunnerWallsData() *runnerWallsData {
	return &runnerWallsData{runners: map[uuid.UUID]types.Runner{}, walls: map[uuid.UUID]store.RunnerWalls{}}
}

func (d *runnerWallsData) GetRunner(_ context.Context, id uuid.UUID) (types.Runner, error) {
	if r, ok := d.runners[id]; ok {
		return r, nil
	}
	return types.Runner{}, store.ErrNotFound
}

func (d *runnerWallsData) GetRunnerWalls(_ context.Context, id uuid.UUID) (store.RunnerWalls, bool, error) {
	if d.wallsErr != nil {
		return store.RunnerWalls{}, false, d.wallsErr
	}
	w, ok := d.walls[id]
	return w, ok, nil
}

func (d *runnerWallsData) PutRunnerWalls(_ context.Context, id uuid.UUID, spec types.PersonalWallsSpec, _ string, version int64) (int64, error) {
	if d.walls[id].Version != version {
		return 0, store.ErrConflict
	}
	d.walls[id] = store.RunnerWalls{Spec: spec, Version: version + 1, UpdatedAt: time.Now()}
	return version + 1, nil
}

func (d *runnerWallsData) DeleteRunnerWalls(_ context.Context, id uuid.UUID, version int64) error {
	w, ok := d.walls[id]
	if !ok {
		return store.ErrNotFound
	}
	if w.Version != version {
		return store.ErrConflict
	}
	delete(d.walls, id)
	return nil
}

func (d *runnerWallsData) ListAgentRules(context.Context) ([]types.AgentRules, error) {
	return slices.Clone(d.rules), nil
}

func (d *runnerWallsData) PutAgentRules(context.Context, types.AgentRules, int) (types.AgentRules, error) {
	return types.AgentRules{}, errors.New("the fake keeps its rules read-only")
}

func (d *runnerWallsData) DeleteAgentRules(context.Context, string, int) (types.AgentRules, error) {
	return types.AgentRules{}, errors.New("the fake keeps its rules read-only")
}

// wall puts spec on a new person's runner owned by owner and answers its id.
func (d *runnerWallsData) wall(owner string, kind types.RunnerOwnerKind, spec types.PersonalWallsSpec) uuid.UUID {
	id := uuid.New()
	d.runners[id] = types.Runner{ID: id, Name: "laptop-" + id.String()[:4], Owner: owner, OwnerKind: kind}
	d.walls[id] = store.RunnerWalls{Spec: spec, Version: 1, UpdatedAt: time.Now()}
	return id
}

// runnerWallsTestStore is the walls fake (principal preferences) plus runners, their walls and agent rules.
type runnerWallsTestStore struct {
	*wallsStore
	*runnerWallsData
}

var (
	_ store.RunnerWallsStore = (*runnerWallsTestStore)(nil)
	_ store.AgentRulesStore  = (*runnerWallsTestStore)(nil)
	_ runnerReader           = (*runnerWallsTestStore)(nil)
)

func runnerWallsServer(t *testing.T) (*Server, *runnerWallsTestStore) {
	t.Helper()
	srv, ws := wallsRunFixture(t)
	st := &runnerWallsTestStore{wallsStore: ws, runnerWallsData: newRunnerWallsData()}
	srv.cfg.Store = st
	return srv, st
}

// TestRunnerWallsKnobs_EveryWallsFieldClassified: every json name of PersonalWallsSpec and of its push rules is
// in exactly one of runnerWallsEnforced and runnerWallsRefused, and a write naming a refused one is 422.
func TestRunnerWallsKnobs_EveryWallsFieldClassified(t *testing.T) {
	var names []string
	for _, name := range jsonNamesOf(reflect.TypeFor[types.PersonalWallsSpec]()) {
		if name != "push_rules" {
			names = append(names, name)
		}
	}
	for _, name := range names {
		if slices.Contains(runnerWallsEnforced, name) == slices.Contains(runnerWallsRefused, name) {
			t.Errorf("%s: a walls field is exactly one of enforced and refused", name)
		}
	}
	for _, name := range slices.Concat(runnerWallsEnforced, runnerWallsRefused) {
		if !slices.Contains(names, name) {
			t.Errorf("%s is classified but is no walls field", name)
		}
	}
	srv, st := runnerWallsServer(t)
	owner := "sub-runner-owner"
	id := st.wall(owner, types.RunnerOwnerPerson, types.PersonalWallsSpec{})
	delete(st.walls, id)
	session := ssoSession(t, owner, "owner@corp.example", oidc.RoleUser)
	values := map[string]types.PersonalWallsSpec{
		"azure_devops_capabilities": {AzureDevOpsCapabilities: &[]adoscope.Capability{adoscope.CapCodeRead}},
		"github_capabilities":       {GitHubCapabilities: &[]ghscope.Capability{ghscope.CapCodeRead}},
	}
	for _, name := range runnerWallsRefused {
		spec, ok := values[name]
		if !ok {
			spec = agentRulesKnobRows[name].rule
		}
		body, _ := json.Marshal(runnerWallsWrite{Spec: spec})
		w := doSSO(t, srv, http.MethodPut, "/api/v1/me/runners/"+id.String()+"/walls", session, string(body))
		if w.Code != http.StatusUnprocessableEntity || wireReason(t, w) != reasonRunnerWallsUnenforced || !strings.HasPrefix(wallsErrorText(t, w), name+": ") {
			t.Errorf("PUT %s = %d %s, want 422 %s naming %s", body, w.Code, w.Body, reasonRunnerWallsUnenforced, name)
		}
	}
	if _, saved := st.walls[id]; saved {
		t.Error("a refused write was saved")
	}
}

func wallsErrorText(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	return body.Error
}

func runOnRunner(runnerID *uuid.UUID) types.AgentRun {
	return types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: "sub-runner-run", RunnerID: runnerID}
}

// runnerLayers is the seal layers run's runner walls give.
func runnerLayers(layers []sealLayer) []sealLayer {
	var out []sealLayer
	for _, l := range layers {
		if l.rec.Layer == policyref.LayerRunnerWalls {
			out = append(out, l)
		}
	}
	return out
}

// TestRunnerWallsSeal_NarrowsEachEnforcedKnob: for each enforced knob, a run on the walled runner whose policy
// leaves the knob unset, and one whose policy sets it wider, is narrowed by the runner's walls: the sealed
// policy, the credentials withheld, the refused pushes and the recording floor.
func TestRunnerWallsSeal_NarrowsEachEnforcedKnob(t *testing.T) {
	ctx := context.Background()
	on := true
	screen := types.RecordingScreenActions
	blocked := types.DesktopControls{PasteIn: types.TransferBlocked}
	allowed := types.DesktopControls{PasteIn: types.TransferAllowed}
	type check func(srv *Server, run types.AgentRun, spec types.RunPolicySpec, layers []sealLayer) bool
	rows := map[string]struct {
		walls       types.PersonalWallsSpec
		unset, wide types.RunPolicySpec
		holds       check
	}{
		"denied_domains": {walls: types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")},
			unset: types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}, wide: types.RunPolicySpec{DeniedDomains: []string{"other.example.com"}},
			holds: func(_ *Server, _ types.AgentRun, spec types.RunPolicySpec, layers []sealLayer) bool {
				return slices.Contains(spec.DeniedDomains, "evil.example.com") && withholding{layers: layers}.withheldAny([]string{"evil.example.com"})
			}},
		"desktop": {walls: types.PersonalWallsSpec{Desktop: &blocked}, wide: types.RunPolicySpec{Desktop: &allowed},
			holds: func(_ *Server, _ types.AgentRun, spec types.RunPolicySpec, _ []sealLayer) bool {
				return spec.Desktop.Effective().PasteIn == types.TransferBlocked
			}},
		"withheld_grants": {walls: types.PersonalWallsSpec{WithheldGrants: []types.GrantSpec{{Kind: types.GrantSSHKey}}},
			wide: types.RunPolicySpec{EligibleGrants: []types.GrantSpec{wallsSSH}},
			holds: func(_ *Server, _ types.AgentRun, _ types.RunPolicySpec, layers []sealLayer) bool {
				return withholding{layers: layers}.credentialWithheld(wallsSSH)
			}},
		"push_rules.deny_all": {walls: types.PersonalWallsSpec{PushRules: &types.PersonalWallsPushRules{DenyAll: &on}},
			wide: types.RunPolicySpec{PushRules: &types.PushRulesSpec{DenyPaths: []string{"secrets/**"}}},
			holds: func(_ *Server, _ types.AgentRun, _ types.RunPolicySpec, layers []sealLayer) bool {
				return slices.ContainsFunc(runnerLayers(layers), func(l sealLayer) bool { return l.denyAllPushes })
			}},
		"recording": {walls: types.PersonalWallsSpec{Recording: &screen}, wide: types.RunPolicySpec{Recording: types.RecordingTerminal},
			holds: func(srv *Server, run types.AgentRun, spec types.RunPolicySpec, _ []sealLayer) bool {
				floor, err := srv.wallsRecordingFloor(ctx, run, nil)
				return err == nil && floor == screen && floor.Rank() > spec.Recording.Rank()
			}},
	}
	for _, name := range runnerWallsEnforced {
		row, ok := rows[name]
		if !ok {
			t.Errorf("%s is enforced but has no row", name)
			continue
		}
		for kind, policy := range map[string]types.RunPolicySpec{"unset": row.unset, "wide": row.wide} {
			srv, st := runnerWallsServer(t)
			id := st.wall("sub-runner-owner", types.RunnerOwnerPerson, row.walls)
			run := runOnRunner(&id)
			spec := policy.Clone()
			layers := srv.sealRunPolicy(ctx, run, &spec, nil)
			if !row.holds(srv, run, spec, layers) {
				t.Errorf("%s, policy %s: the runner's walls did not narrow the run (spec %+v, layers %+v)", name, kind, spec, layers)
			}
		}
	}
}

// TestRunnerWallsSeal_UnreadSealsShut: walls that cannot be read seal the run to no egress and no credential; a
// runner with no walls gives no layer.
func TestRunnerWallsSeal_UnreadSealsShut(t *testing.T) {
	srv, st := runnerWallsServer(t)
	id := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")})
	run := runOnRunner(&id)
	st.wallsErr = errors.New("the store is down")
	layers := srv.runnerWallsSealLayer(context.Background(), run)
	if len(layers) != 1 || layers[0].rec.Layer != policyref.LayerRunnerWalls || layers[0].egress.AllowedDomains == nil || len(*layers[0].egress.AllowedDomains) != 0 ||
		layers[0].egress.AllowAllEgress == nil || *layers[0].egress.AllowAllEgress || layers[0].grants == nil || len(*layers[0].grants) != 0 {
		t.Errorf("unread walls: layers %+v, want one runner layer with no egress and no credential", layers)
	}
	st.wallsErr = nil
	delete(st.walls, id)
	if layers := srv.runnerWallsSealLayer(context.Background(), run); len(layers) != 0 {
		t.Errorf("no walls: layers %+v, want none", layers)
	}
}

// failingRunnerWallsStore is the dispatch fixture's store with runner walls that cannot be read.
type failingRunnerWallsStore struct{ *dispatchTestStore }

func (failingRunnerWallsStore) GetRunnerWalls(context.Context, uuid.UUID) (store.RunnerWalls, bool, error) {
	return store.RunnerWalls{}, false, errors.New("the store is down")
}

func (failingRunnerWallsStore) PutRunnerWalls(context.Context, uuid.UUID, types.PersonalWallsSpec, string, int64) (int64, error) {
	return 0, errors.New("read-only")
}

func (failingRunnerWallsStore) DeleteRunnerWalls(context.Context, uuid.UUID, int64) error {
	return errors.New("read-only")
}

// TestRunnerWallsRecordingFloor_UnreadRefusesDispatch: a failing read of the runner's walls for the recording
// floor fails the run at dispatch; the run is never recorded at a lower level.
func TestRunnerWallsRecordingFloor_UnreadRefusesDispatch(t *testing.T) {
	srv, st, audit, run := dispatchTeardownFixture(t, &fakeRunner{}, types.RunPending)
	srv.cfg.Store = failingRunnerWallsStore{st}
	id := uuid.New()
	run.RunnerID = &id
	if floor, err := srv.wallsRecordingFloor(context.Background(), run, nil); err == nil || floor != "" {
		t.Fatalf("floor = %q, %v, want an error and no level", floor, err)
	}
	if srv.applyDispatchRecording(context.Background(), &run, &runner.SandboxSpec{}, types.RunPolicySpec{}, dispatchCeiling{}, types.SiteConfig{}, nil) {
		t.Error("the dispatch went on though the runner's walls could not be read")
	}
	if findAudit(audit.snapshot(), run.ID, "run.create", "failure") == nil {
		t.Fatal("no run.create failure row for the refused dispatch")
	}
	run.RunnerID = nil
	if _, err := srv.wallsRecordingFloor(context.Background(), run, nil); err != nil {
		t.Errorf("a run with no registered runner read the walls store: %v", err)
	}
}

// mintDoorStore is a runner walls store that also holds one run and its grant, for the mint door's reads.
type mintDoorStore struct {
	*runnerWallsTestStore
	run   types.AgentRun
	grant types.CredentialGrant
}

func (s *mintDoorStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	if id != s.run.ID {
		return types.AgentRun{}, store.ErrNotFound
	}
	return s.run, nil
}

func (s *mintDoorStore) ListGrantsByRun(_ context.Context, id uuid.UUID) ([]types.CredentialGrant, error) {
	if id != s.run.ID {
		return nil, nil
	}
	return []types.CredentialGrant{s.grant}, nil
}

// TestRunnerWallsLiveMint_UnreadIs503: at a live credential mint unreadable runner walls are an error the door
// retries (503 credential_withheld_unread), never the shut layer whose 403 would say the credential is withheld.
func TestRunnerWallsLiveMint_UnreadIs503(t *testing.T) {
	srv, st := runnerWallsServer(t)
	id := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")})
	run := runOnRunner(&id)
	live, err := srv.liveWithholding(context.Background(), run)
	if err != nil || !live.withheldAny([]string{"evil.example.com"}) {
		t.Fatalf("readable walls: %v, evil.example.com withheld %v; want nil, true", err, live.withheldAny([]string{"evil.example.com"}))
	}
	door := &mintDoorStore{runnerWallsTestStore: st, run: run, grant: types.CredentialGrant{ID: uuid.New(), RunID: run.ID}}
	srv.cfg.Store = door
	st.wallsErr = errors.New("the store is down")
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/internal/mint", nil)
	if _, done := srv.refuseWithheldGrant(w, r, &identity.Claims{RunID: run.ID}, door.grant.ID, mintWithheldUnread(w, r)); !done {
		t.Fatal("the mint door went on to mint though the runner's walls could not be read")
	}
	if w.Code != http.StatusServiceUnavailable || wireReason(t, w) != reasonGrantWithheldUnread {
		t.Errorf("mint door = %d %s, want 503 %s", w.Code, w.Body, reasonGrantWithheldUnread)
	}
}

// TestRecordingFloorReadFailure_NamesTheRunnersWalls: a recording floor that failed on the runner's walls is
// named as theirs, in the audit operation and in the sentence the run fails with, never as the owner's walls.
func TestRecordingFloorReadFailure_NamesTheRunnersWalls(t *testing.T) {
	srv, st := runnerWallsServer(t)
	id := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{})
	st.wallsErr = errors.New("the store is down")
	_, err := srv.wallsRecordingFloor(context.Background(), runOnRunner(&id), nil)
	if !errors.As(err, new(*runnerWallsReadError)) {
		t.Fatalf("floor error %v, want a runnerWallsReadError", err)
	}
	op, sentence := recordingFloorReadFailure(err)
	if op != "read the runner's walls" || !strings.Contains(sentence, "the walls of the runner this run is on could not be read") ||
		strings.Contains(sentence, "your walls") {
		t.Errorf("failure = %q, %q; want the runner's walls named", op, sentence)
	}
}

// TestRunnerWallsSeal_OnlyTheRunsRunner: a run with no registered runner, a run on a remote-hosted pool runner and
// a run on a runner with no walls have no runner layer; a run that started on runner B is bound by B's walls,
// never by those of runner A it was created on.
func TestRunnerWallsSeal_OnlyTheRunsRunner(t *testing.T) {
	ctx := context.Background()
	srv, st := runnerWallsServer(t)
	a := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{DeniedDomains: wallsList("a.example.com")})
	b := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{DeniedDomains: wallsList("b.example.com")})
	bare := st.wall("sub-runner-owner", types.RunnerOwnerPerson, types.PersonalWallsSpec{})
	delete(st.walls, bare)
	pool := runOnRunner(nil)
	pool.RunnerPoolExecutor = "remote-runner-1"
	for name, run := range map[string]types.AgentRun{"no runner": runOnRunner(nil), "a remote-hosted pool runner": pool, "a runner with no walls": runOnRunner(&bare)} {
		if layers := srv.runnerWallsSealLayer(ctx, run); len(layers) != 0 {
			t.Errorf("%s: layers %+v, want none", name, layers)
		}
		spec := types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}
		srv.sealRunPolicy(ctx, run, &spec, nil)
		if slices.Contains(spec.DeniedDomains, "a.example.com") || slices.Contains(spec.DeniedDomains, "b.example.com") {
			t.Errorf("%s: another runner's walls bound the run: denied %v", name, spec.DeniedDomains)
		}
	}
	created := runOnRunner(&a)
	started := created
	started.RunnerID = &b
	layers := srv.runnerWallsSealLayer(ctx, started)
	if len(layers) != 1 || layers[0].rec.Name != b.String() || layers[0].egress.DeniedDomains == nil ||
		!slices.Equal(*layers[0].egress.DeniedDomains, []string{"b.example.com"}) {
		t.Errorf("started on B: layers %+v, want B's walls alone", layers)
	}
}

// TestRunnerWallsSeal_ProvenanceNamesTheLayer: each knob the seal records that the runner's walls decide is
// recorded as theirs, named by the runner id: denied_domains and desktop. The layers apply in order (the owner's
// walls, the runner's, the wall preset), and the seal records the last layer that changed a knob: a layer whose
// list adds nothing to what an earlier one denied records nothing (sealPolicy), so a list both deny keeps the
// earlier layer.
func TestRunnerWallsSeal_ProvenanceNamesTheLayer(t *testing.T) {
	ctx := context.Background()
	blocked := types.DesktopControls{PasteIn: types.TransferBlocked}
	allowed := types.DesktopControls{PasteIn: types.TransferAllowed}
	preset := func(spec types.PersonalWallsSpec) *types.WallPresetOnRun {
		return &types.WallPresetOnRun{ID: uuid.NewString(), Name: "Locked down", Scope: types.WallPresetScopeOrg, Version: 1, Spec: spec}
	}
	for _, c := range []struct {
		name      string
		own       *types.PersonalWallsSpec
		runner    types.PersonalWallsSpec
		preset    *types.WallPresetOnRun
		knob      string
		wantLayer string
	}{
		{"denied_domains, the runner's walls alone", nil, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, nil,
			"denied_domains", policyref.LayerRunnerWalls},
		{"desktop, the runner's walls alone", nil, types.PersonalWallsSpec{Desktop: &blocked}, nil, "desktop", policyref.LayerRunnerWalls},
		{"denied_domains, the runner's after the owner's", &types.PersonalWallsSpec{DeniedDomains: wallsList("own.example.com")},
			types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, nil, "denied_domains", policyref.LayerRunnerWalls},
		{"desktop, the runner's after the owner's, which leave it open", &types.PersonalWallsSpec{DeniedDomains: wallsList("own.example.com")},
			types.PersonalWallsSpec{Desktop: &blocked}, nil, "desktop", policyref.LayerRunnerWalls},
		{"denied_domains, the owner's and the runner's the same list", &types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")},
			types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}, nil, "denied_domains", policyref.LayerPersonal},
		{"denied_domains, the runner's and the preset the same list", nil, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")},
			preset(types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")}), "denied_domains", policyref.LayerRunnerWalls},
		{"denied_domains, the preset adds a host after the runner's", nil, types.PersonalWallsSpec{DeniedDomains: wallsList("evil.example.com")},
			preset(types.PersonalWallsSpec{DeniedDomains: wallsList("preset.example.com")}), "denied_domains", policyref.LayerWallPreset},
	} {
		srv, st := runnerWallsServer(t)
		id := st.wall("sub-runner-owner", types.RunnerOwnerPerson, c.runner)
		run := runOnRunner(&id)
		if c.own != nil {
			saveWalls(t, st, run.CreatedBy, *c.own)
		}
		run.WallPreset = c.preset
		prov := knobProvenance{}
		spec := types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, Desktop: &allowed}
		srv.sealRunPolicy(ctx, run, &spec, prov)
		got := prov[c.knob]
		if got.Layer != c.wantLayer || (c.wantLayer == policyref.LayerRunnerWalls && got.Name != id.String()) {
			t.Errorf("%s: %s provenance %+v, want layer %s", c.name, c.knob, got, c.wantLayer)
		}
	}
}

// The walls-block fixtures: every layer an approve's gate reads, over a store that keeps person's walls (wallsStore) or
// neither walls nor presets (integStore).

// wallsBlockData is the boundary and the restrictions a walls-block fake keeps.
type wallsBlockData struct {
	boundary     types.Boundary
	restrictions []types.Restriction
}

func (d *wallsBlockData) GetBoundary(context.Context) (types.Boundary, error) { return d.boundary, nil }
func (d *wallsBlockData) PutBoundary(context.Context, types.BoundaryWrite, string) (types.Boundary, error) {
	return types.Boundary{}, errors.New("the fake keeps its boundary read-only")
}
func (d *wallsBlockData) ListRestrictions(context.Context) ([]types.Restriction, error) {
	return d.restrictions, nil
}
func (d *wallsBlockData) GetRestriction(_ context.Context, id uuid.UUID) (types.Restriction, error) {
	for _, r := range d.restrictions {
		if r.ID == id {
			return r, nil
		}
	}
	return types.Restriction{}, store.ErrNotFound
}
func (d *wallsBlockData) PutRestriction(context.Context, types.Restriction, string) (types.Restriction, error) {
	return types.Restriction{}, errors.New("read-only")
}
func (d *wallsBlockData) DeleteRestriction(context.Context, uuid.UUID) (types.Restriction, error) {
	return types.Restriction{}, errors.New("read-only")
}
func (d *wallsBlockData) ListRestrictionsFor(context.Context, []string, []string, string) ([]types.Restriction, error) {
	return nil, nil
}
func (d *wallsBlockData) HasGroupTierRestrictions(context.Context) (bool, error) { return false, nil }
func (d *wallsBlockData) RestrictionUserTypes(context.Context) ([]string, error) { return nil, nil }
func (d *wallsBlockData) CountRestrictions(context.Context) (int, error) {
	return len(d.restrictions), nil
}
func (d *wallsBlockData) GetRestrictionsByID(_ context.Context, ids []uuid.UUID) ([]types.Restriction, error) {
	var out []types.Restriction
	for _, r := range d.restrictions {
		if slices.Contains(ids, r.ID) {
			out = append(out, r)
		}
	}
	return out, nil
}

type wallsBlockStore struct {
	*wallsStore
	*runnerWallsData
	*wallsBlockData
}

type wallsBlockBareStore struct {
	*integStore
	*runnerWallsData
	*wallsBlockData
}

var (
	_ store.RestrictionStore   = (*wallsBlockStore)(nil)
	_ store.BoundaryStore      = (*wallsBlockStore)(nil)
	_ store.RunnerWallsStore   = (*wallsBlockBareStore)(nil)
	_ store.AgentRulesStore    = (*wallsBlockBareStore)(nil)
	_ store.RestrictionStore   = (*wallsBlockBareStore)(nil)
	_ store.PrincipalPrefStore = (*wallsBlockStore)(nil)
)

type wallsBlockFixture struct {
	srv  *Server
	ws   *wallsStore
	data *runnerWallsData
	gov  *wallsBlockData
}

func newWallsBlockFixture(t *testing.T, bare bool) *wallsBlockFixture {
	t.Helper()
	srv, ws := wallsRunFixture(t)
	f := &wallsBlockFixture{srv: srv, ws: ws, data: newRunnerWallsData(), gov: &wallsBlockData{boundary: types.Boundary{Mode: types.BoundaryNoLimits}}}
	if bare {
		srv.cfg.Store = &wallsBlockBareStore{integStore: ws.integStore, runnerWallsData: f.data, wallsBlockData: f.gov}
		if srv.wallsDenyHosts() {
			t.Fatal("the bare fixture keeps walls or presets")
		}
	} else {
		srv.cfg.Store = &wallsBlockStore{wallsStore: ws, runnerWallsData: f.data, wallsBlockData: f.gov}
	}
	return f
}

const wallsBlockHost = "evil.example.com"

func wallsBlockRow(runID uuid.UUID, host string) types.ApprovalRequest {
	return types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(`{"host":"` + host + `"}`)}
}

// wallsBlockArm is one layer (or several) denying wallsBlockHost on a run, and the layer and reason the row and
// the approve must name.
type wallsBlockArm struct {
	name   string
	bare   bool
	layer  string
	reason string
	setup  func(t *testing.T, f *wallsBlockFixture, run *types.AgentRun)
	check  func(t *testing.T, row types.ApprovalRequest)
}

func wbDenyBoundary(_ *testing.T, f *wallsBlockFixture, _ *types.AgentRun) {
	f.gov.boundary = types.Boundary{Mode: types.BoundaryHardLimits, Spec: types.BoundarySpec{DeniedDomains: wallsList(wallsBlockHost)},
		Contact: &policyref.Contact{Owner: "Security team"}}
}

func wbDenyRestriction(name, owner string) func(*testing.T, *wallsBlockFixture, *types.AgentRun) {
	return func(_ *testing.T, f *wallsBlockFixture, run *types.AgentRun) {
		r := types.Restriction{ID: uuid.New(), Name: name, Spec: types.RestrictionSpec{DeniedDomains: wallsList(wallsBlockHost)}}
		if owner != "" {
			r.Contact = &policyref.Contact{Owner: owner}
		}
		f.gov.restrictions = append(f.gov.restrictions, r)
		run.RestrictionIDs = append(run.RestrictionIDs, r.ID)
	}
}

func wbNoNetwork(_ *testing.T, _ *wallsBlockFixture, run *types.AgentRun) {
	run.WallPreset = &types.WallPresetOnRun{ID: types.WallPresetNoNetwork, Name: "No network", Scope: types.WallPresetScopeBuiltin, Version: 1}
}

func wbDenyAgentRules(_ *testing.T, f *wallsBlockFixture, _ *types.AgentRun) {
	f.data.rules = []types.AgentRules{claudeRules(types.PersonalWallsSpec{DeniedDomains: wallsList(wallsBlockHost)})}
}

func wbDenyRunner(kind types.RunnerOwnerKind) func(*testing.T, *wallsBlockFixture, *types.AgentRun) {
	return func(_ *testing.T, f *wallsBlockFixture, run *types.AgentRun) {
		owner := "sub-runner-owner"
		if kind == types.RunnerOwnerOrg {
			owner = ""
		}
		id := f.data.wall(owner, kind, types.PersonalWallsSpec{DeniedDomains: wallsList(wallsBlockHost)})
		run.RunnerID = &id
	}
}

func wbDenyOwn(t *testing.T, f *wallsBlockFixture, run *types.AgentRun) {
	saveWalls(t, f.ws, run.CreatedBy, types.PersonalWallsSpec{DeniedDomains: wallsList(wallsBlockHost)})
}

func wbDenyPreset(_ *testing.T, _ *wallsBlockFixture, run *types.AgentRun) {
	run.WallPreset = &types.WallPresetOnRun{ID: uuid.NewString(), Name: "Locked down", Scope: types.WallPresetScopeOrg, Version: 1,
		Spec: types.PersonalWallsSpec{DeniedDomains: wallsList(wallsBlockHost)}}
}

func wbAll(steps ...func(*testing.T, *wallsBlockFixture, *types.AgentRun)) func(*testing.T, *wallsBlockFixture, *types.AgentRun) {
	return func(t *testing.T, f *wallsBlockFixture, run *types.AgentRun) {
		for _, s := range steps {
			s(t, f, run)
		}
	}
}

var wallsBlockArms = []wallsBlockArm{
	{name: "the boundary", layer: types.WallsBlockBoundary, reason: reasonBoundaryHost, setup: wbDenyBoundary,
		check: func(t *testing.T, row types.ApprovalRequest) {
			if p := row.WallsBlockPolicy; p == nil || p.Source != policyref.SourceDeployment || p.Layer != policyref.LayerDeployment || p.Owner != "Security team" {
				t.Errorf("walls_block_policy = %+v, want the boundary with its contact", p)
			}
		}},
	{name: "a restriction", layer: types.WallsBlockUnit, reason: reasonRestrictionHost, setup: wbDenyRestriction("Finance lock", "Finance team"),
		check: func(t *testing.T, row types.ApprovalRequest) {
			if p := row.WallsBlockPolicy; p == nil || p.Name != "Finance lock" || p.Layer != policyref.LayerUnit || p.Owner != "Finance team" {
				t.Errorf("walls_block_policy = %+v, want Finance lock with its contact", p)
			}
		}},
	{name: "the no-network preset", layer: types.WallsBlockPreset, reason: reasonWallPresetHost, setup: wbNoNetwork},
	{name: "an agent's rules", layer: types.WallsBlockAgentRules, reason: reasonAgentRulesHost, setup: wbDenyAgentRules,
		check: func(t *testing.T, row types.ApprovalRequest) {
			if row.WallsBlockName != agentDisplay("claude-code") {
				t.Errorf("walls_block_name = %q, want %q", row.WallsBlockName, agentDisplay("claude-code"))
			}
		}},
	{name: "a person's runner", layer: types.WallsBlockRunnerLayer, reason: reasonRunnerWallsHost, setup: wbDenyRunner(types.RunnerOwnerPerson),
		check: func(t *testing.T, row types.ApprovalRequest) {
			if r := row.WallsBlockRunner; r == nil || r.OwnerKind != types.RunnerOwnerPerson || r.Owner != "sub-runner-owner" || r.Name == "" || r.ID == uuid.Nil {
				t.Errorf("walls_block_runner = %+v, want the person's runner and its owner", r)
			}
		}},
	{name: "an organisation's runner", layer: types.WallsBlockRunnerLayer, reason: reasonRunnerWallsHost, setup: wbDenyRunner(types.RunnerOwnerOrg),
		check: func(t *testing.T, row types.ApprovalRequest) {
			if r := row.WallsBlockRunner; r == nil || r.OwnerKind != types.RunnerOwnerOrg || r.Owner != "" {
				t.Errorf("walls_block_runner = %+v, want the organisation's runner with no owner", r)
			}
		}},
	{name: "the run owner's walls", layer: types.WallsBlockOwn, reason: reasonPersonalWallsHost, setup: wbDenyOwn},
	{name: "the wall preset's denied list", layer: types.WallsBlockPreset, reason: reasonWallPresetHost, setup: wbDenyPreset},
}

// wallsBlockMatchArms are the arms the approve gate must agree with beyond one layer each: the two layers a store
// with neither walls nor presets still reads, two restrictions denying one host, and stacked layers.
var wallsBlockMatchArms = []wallsBlockArm{
	{name: "an agent's rules, no walls store", bare: true, layer: types.WallsBlockAgentRules, reason: reasonAgentRulesHost, setup: wbDenyAgentRules},
	{name: "a runner, no walls store", bare: true, layer: types.WallsBlockRunnerLayer, reason: reasonRunnerWallsHost, setup: wbDenyRunner(types.RunnerOwnerPerson)},
	{name: "two restrictions", layer: types.WallsBlockUnit, reason: reasonRestrictionHost,
		setup: wbAll(wbDenyRestriction("Alpha lock", "Alpha team"), wbDenyRestriction("Beta lock", "Beta team")),
		check: func(t *testing.T, row types.ApprovalRequest) {
			if p := row.WallsBlockPolicy; p == nil || p.Name != "Alpha lock" {
				t.Errorf("walls_block_policy = %+v, want the first restriction", p)
			}
		}},
	{name: "every layer", layer: types.WallsBlockBoundary, reason: reasonBoundaryHost,
		setup: wbAll(wbDenyBoundary, wbDenyRestriction("Finance lock", ""), wbDenyAgentRules, wbDenyRunner(types.RunnerOwnerPerson), wbDenyOwn, wbDenyPreset)},
	{name: "agent rules, runner, owner's walls and preset", layer: types.WallsBlockAgentRules, reason: reasonAgentRulesHost,
		setup: wbAll(wbDenyAgentRules, wbDenyRunner(types.RunnerOwnerPerson), wbDenyOwn, wbDenyPreset)},
	{name: "runner, owner's walls and preset", layer: types.WallsBlockRunnerLayer, reason: reasonRunnerWallsHost,
		setup: wbAll(wbDenyRunner(types.RunnerOwnerOrg), wbDenyOwn, wbDenyPreset)},
}

// projectArm sets up arm on a fresh fixture and answers the projected row for wallsBlockHost, the fixture
// and the run.
func wbProjectArm(t *testing.T, arm wallsBlockArm) (types.ApprovalRequest, *wallsBlockFixture, types.AgentRun) {
	t.Helper()
	f := newWallsBlockFixture(t, arm.bare)
	run := types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: "sub-run-owner"}
	arm.setup(t, f, &run)
	f.ws.runs[run.ID] = run
	rows := []types.ApprovalRequest{wallsBlockRow(run.ID, wallsBlockHost), wallsBlockRow(run.ID, "docs.example.com")}
	f.srv.projectWallsBlock(context.Background(), rows)
	if other := rows[1]; arm.name != "the no-network preset" &&
		(other.WallsBlock || other.WallsBlockLayer != "" || other.WallsBlockPolicy != nil || other.WallsBlockName != "" || other.WallsBlockRunner != nil) {
		t.Errorf("%s: a host no layer denies was marked: %+v", arm.name, other)
	}
	return rows[0], f, run
}

// TestProjectWallsBlock_NamesEachLayer: each layer that denies a PENDING egress_domain row's host marks it and
// names itself: the boundary and a restriction with the projected policy and contact, an agent's rules with
// the agent's name, a runner with its id, name, kind and owner (none for an organisation's).
func TestProjectWallsBlock_NamesEachLayer(t *testing.T) {
	for _, arm := range wallsBlockArms {
		row, _, _ := wbProjectArm(t, arm)
		if !row.WallsBlock || row.WallsBlockLayer != arm.layer {
			t.Errorf("%s: walls_block %v layer %q, want true %q", arm.name, row.WallsBlock, row.WallsBlockLayer, arm.layer)
			continue
		}
		if arm.check != nil {
			arm.check(t, row)
		}
		if arm.layer != types.WallsBlockUnit && arm.layer != types.WallsBlockBoundary && row.WallsBlockPolicy != nil {
			t.Errorf("%s: walls_block_policy %+v on a layer that names none", arm.name, row.WallsBlockPolicy)
		}
		if (arm.layer == types.WallsBlockRunnerLayer) != (row.WallsBlockRunner != nil) || (arm.layer == types.WallsBlockAgentRules) != (row.WallsBlockName != "") {
			t.Errorf("%s: runner %+v name %q, want each only on its own layer", arm.name, row.WallsBlockRunner, row.WallsBlockName)
		}
	}
}

// wallsBlockReasons is the reason an approve answers for each layer the row names.
var wallsBlockReasons = map[string]string{
	types.WallsBlockBoundary: reasonBoundaryHost, types.WallsBlockUnit: reasonRestrictionHost, types.WallsBlockPreset: reasonWallPresetHost,
	types.WallsBlockAgentRules: reasonAgentRulesHost, types.WallsBlockRunnerLayer: reasonRunnerWallsHost, types.WallsBlockOwn: reasonPersonalWallsHost,
}

// TestProjectWallsBlock_LayerMatchesTheApproveRefusal: for every arm, the approve of the row's host is refused
// with the reason of the layer the row names, including on a store that keeps neither walls nor presets (agent
// rules and runner walls still mark and refuse there) and when two restrictions deny the host (the row and the
// refusal name the same, first, one).
func TestProjectWallsBlock_LayerMatchesTheApproveRefusal(t *testing.T) {
	for _, arm := range slices.Concat(wallsBlockArms, wallsBlockMatchArms) {
		row, f, run := wbProjectArm(t, arm)
		if row.WallsBlockLayer != arm.layer {
			t.Errorf("%s: row layer %q, want %q", arm.name, row.WallsBlockLayer, arm.layer)
		}
		if arm.check != nil {
			arm.check(t, row)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/x/approve", nil).WithContext(memberCtxFor("sub-approver"))
		_, _, ok := f.srv.admitApprovalBounds(w, r, row, run, true)
		if ok || w.Code != http.StatusForbidden || wireReason(t, w) != arm.reason || wallsBlockReasons[row.WallsBlockLayer] != arm.reason {
			t.Errorf("%s: approve ok %v %d %s; row layer %q; want 403 %s", arm.name, ok, w.Code, w.Body, row.WallsBlockLayer, arm.reason)
		}
		if arm.name == "two restrictions" && !strings.Contains(wallsErrorText(t, w), "Alpha lock") {
			t.Errorf("two restrictions: the refusal %q does not name the first restriction", wallsErrorText(t, w))
		}
	}
}

// TestWallsBlockLayer_GoldenNamesEveryLayer: the console's walls-block golden has a case for each of the six
// layers and no other, and every runner case says the own-walls words never appear.
func TestWallsBlockLayer_GoldenNamesEveryLayer(t *testing.T) {
	raw, err := os.ReadFile("../../ui/src/app/lib/walls-block-layer.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string   `json:"name"`
		Layer string   `json:"layer"`
		Never []string `json:"never"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 6 {
		t.Fatalf("golden table: %v (%d cases)", err, len(cases))
	}
	got := map[string]bool{}
	for _, c := range cases {
		got[c.Layer] = true
		if c.Layer == types.WallsBlockRunnerLayer && (!slices.Contains(c.Never, "Your walls block ") || !slices.Contains(c.Never, "Your walls")) {
			t.Errorf("%s: a runner case must list the own-walls words in never, has %v", c.Name, c.Never)
		}
	}
	want := map[string]bool{}
	for layer := range wallsBlockReasons {
		want[layer] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("golden layers %v, want the six WallsBlock consts %v", got, want)
	}
}
