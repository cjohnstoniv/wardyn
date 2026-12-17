// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The run path of a drive kept on an organisation runner (run_drive_places.go): where a run with such a drive goes,
// what refuses it anywhere else, and what the switch does to a place. The tests that need no database call the
// run path's functions on small doubles; the others run the real routes against a real Postgres, guarded by
// WARDYN_TEST_PG (skipped cleanly when unset, must PASS when set).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const (
	kdNS      = "team-a"
	kdNSOther = "team-b"
	kdCreate  = "/api/v1/runs"
	kdPreview = "/api/v1/runs/preflight"
)

// ─── doubles for the tests that need no database ──────────────────────────────

func kdDriveRow(name string, backend types.DriveBackend) types.UserDrive {
	return types.UserDrive{ID: uuid.New(), Name: name, Backend: backend}
}

// kdKept is a run's drive kept on runner rn in namespace ns.
func kdKept(name string, rn uuid.UUID, ns string) runDrive {
	d := kdDriveRow(name, types.DriveBackendK8sPVCStatic)
	return runDrive{resolved: types.ResolvedDrive{Drive: d}, place: &types.DriveRunnerPlace{DriveID: d.ID, RunnerID: rn, RunsNamespace: ns}}
}

// kdPlain is a run's drive with no place.
func kdPlain(name string) runDrive {
	return runDrive{resolved: types.ResolvedDrive{Drive: kdDriveRow(name, types.DriveBackendDockerVolume)}}
}

// kdCluster is an organisation runner as a pool candidate, serving ns.
func kdCluster(rn uuid.UUID, ns string) poolTarget {
	return poolTarget{id: rn.String(), runnerID: &rn, ownerKind: types.RunnerOwnerOrg, runsNamespace: ns}
}

func kdKindsOf(targets ...poolTarget) map[types.Placement][]poolTarget {
	kinds := map[types.Placement][]poolTarget{}
	for _, t := range targets {
		kinds[t.placement()] = append(kinds[t.placement()], t)
	}
	return kinds
}

// kdRunnerStore answers GetRunner alone: any other read reaches PG's empty pool, so a test that makes one fails loudly.
type kdRunnerStore struct {
	PG    store.PG
	owner types.RunnerOwnerKind
	err   error
}

func (s kdRunnerStore) GetRunner(_ context.Context, id uuid.UUID) (types.Runner, error) {
	return types.Runner{ID: id, OwnerKind: s.owner}, s.err
}

// kdMembersStore answers a pool's members alone.
type kdMembersStore struct {
	PG      store.PG
	members []types.RunnerPoolMember
	err     error
}

func (s kdMembersStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, s.err
}

// kdPlaceStore is the member-drive double with a place store and a site config whose switch it counts. The switch
// reads are counted whenever they happen; siteErr fails only the reads made after a place was returned, so the
// request's other doors, which read the site config first, still pass.
type kdPlaceStore struct {
	*multiDriveStore
	places     map[uuid.UUID]types.DriveRunnerPlace
	placesErr  error
	siteErr    error
	on         bool
	placeReads int
	siteReads  int
	placesSeen bool
}

func (s *kdPlaceStore) PutDriveRunnerPlace(context.Context, types.DriveRunnerPlace) (types.DriveRunnerPlace, *types.DriveRunnerPlace, error) {
	return types.DriveRunnerPlace{}, nil, errors.New("kdPlaceStore: not a writer")
}

func (s *kdPlaceStore) DeleteDriveRunnerPlace(context.Context, uuid.UUID) (*types.DriveRunnerPlace, error) {
	return nil, errors.New("kdPlaceStore: not a writer")
}

func (s *kdPlaceStore) DriveRunnerPlaces(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]types.DriveRunnerPlace, error) {
	s.placeReads++
	if s.placesErr != nil {
		return nil, s.placesErr
	}
	out := map[uuid.UUID]types.DriveRunnerPlace{}
	for _, id := range ids {
		if p, ok := s.places[id]; ok {
			out[id] = p
		}
	}
	s.placesSeen = s.placesSeen || len(out) > 0
	return out, nil
}

func (s *kdPlaceStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	s.siteReads++
	if s.placesSeen && s.siteErr != nil {
		return types.SiteConfig{}, s.siteErr
	}
	sc, err := s.multiDriveStore.GetSiteConfig(ctx)
	if err != nil || !s.placesSeen {
		return sc, err
	}
	on := s.on
	sc.FeatureSwitches = &types.SiteFeatureSwitches{OrgRunnerDrives: &types.OrgRunnerDrivesFeature{Enabled: &on}}
	return sc, nil
}

var _ store.DriveRunnerPlaceStore = (*kdPlaceStore)(nil)

// kdUnitServer is a server over the drives the caller holds, and the double that answers for them; a test gives
// each drive its place with kdPlaceAt.
func kdUnitServer(winners []store.UserDriveWinner) (*Server, *kdPlaceStore) {
	st := &kdPlaceStore{multiDriveStore: &multiDriveStore{driveStore: &driveStore{}, winners: winners}, places: map[uuid.UUID]types.DriveRunnerPlace{}}
	return New(Config{Store: st, Audit: &recRecorder{}, RunnerTarget: "docker"}), st
}

func kdPlaceAt(st *kdPlaceStore, w store.UserDriveWinner, rn uuid.UUID, ns string) {
	st.places[w.Drive.ID] = types.DriveRunnerPlace{DriveID: w.Drive.ID, RunnerID: rn, RunsNamespace: ns}
}

// kdFold runs the drive-eligibility step for drives on a run placed on eligible, and answers whether it went on and what it wrote.
func kdFold(pooled bool, drives []runDrive, eligible ...poolTarget) (bool, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	f := &runFold{w: w, req: &createRunRequest{}, r: httptest.NewRequest(http.MethodPost, kdCreate, nil), drives: drives, mode: foldPreview,
		place: runPlacement{pooled: pooled, placement: types.PlacementLocal, eligible: eligible}}
	if !pooled {
		f.place = runPlacement{}
	}
	return (&Server{}).stepDriveEligibility(f, &foldRecorder{}), w
}

func kdWantRefusal(t *testing.T, what string, ok bool, w *httptest.ResponseRecorder, msg string) {
	t.Helper()
	var b errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	if ok || w.Code != http.StatusUnprocessableEntity || b.Reason != string(authz.ReasonDriveNotInPool) || b.Error != msg {
		t.Errorf("%s: step went on = %v, answered %d %s; want 422 %s %q", what, ok, w.Code, w.Body, authz.ReasonDriveNotInPool, msg)
	}
}

func kdRefusalOf(t *testing.T, what string, r *runRefusal, msg string) {
	t.Helper()
	if r == nil || r.status != http.StatusUnprocessableEntity || r.body.Reason != string(authz.ReasonDriveNotInPool) || r.body.Error != msg {
		t.Errorf("%s: refusal = %+v, want 422 %s %q", what, r, authz.ReasonDriveNotInPool, msg)
	}
}

// ─── placement: U5, U6, U8b and V8 ────────────────────────────────────────────

// V8: placedDriveKinds, every row.
func TestKeptDrive_PlacedDriveKindsValues(t *testing.T) {
	rk, other := uuid.New(), uuid.New()
	pool := types.RunnerPool{Name: "Cluster"}
	org, person := kdCluster(rk, kdNS), kdCluster(rk, kdNS)
	person.ownerKind = types.RunnerOwnerPerson
	alpha := poolTarget{id: "alpha", executor: "alpha"}
	boom := errors.New("runner store down")
	for _, tc := range []struct {
		name    string
		s       *Server
		in      placementInput
		targets []poolTarget
		kinds   []poolTarget // the kinds the earlier filters left: the targets, minus the filtered ones
		placed  bool
		keep    []string // the one local candidate kept, by id
		msg     string   // the refusal's sentence
		srvErr  bool
	}{
		{name: "the run mounts no drives", s: &Server{}, in: placementInput{driveRunner: &rk}, targets: []poolTarget{org}, kinds: []poolTarget{org}},
		{name: "no runner is bound", s: &Server{}, in: placementInput{drives: true}, targets: []poolTarget{org}, kinds: []poolTarget{org}},
		{name: "a folder is bound to a runner", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk, mountRunner: &other}, targets: []poolTarget{org}, kinds: []poolTarget{org}},
		{name: "the runner is local and an organisation's", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk},
			targets: []poolTarget{org, kdCluster(other, kdNSOther), alpha}, kinds: []poolTarget{org, kdCluster(other, kdNSOther), alpha}, placed: true, keep: []string{rk.String()}},
		{name: "the runner is local and a person's", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk}, targets: []poolTarget{person}, kinds: []poolTarget{person}},
		{name: "the organisation's runner was filtered out", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk},
			targets: []poolTarget{org, alpha}, kinds: []poolTarget{alpha}, placed: true, msg: drivePlacedKindMsg("Cluster")},
		{name: "a person's runner was filtered out", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk}, targets: []poolTarget{person, alpha}, kinds: []poolTarget{alpha}},
		{name: "the runner is not in the pool and an organisation's", s: &Server{cfg: Config{Store: overPG(kdRunnerStore{owner: types.RunnerOwnerOrg})}}, in: placementInput{drives: true, driveRunner: &rk},
			targets: []poolTarget{alpha}, kinds: []poolTarget{alpha}, placed: true, msg: drivePlacedNotInPoolMsg("Cluster")},
		{name: "the runner is not in the pool and a person's", s: &Server{cfg: Config{Store: overPG(kdRunnerStore{owner: types.RunnerOwnerPerson})}}, in: placementInput{drives: true, driveRunner: &rk},
			targets: []poolTarget{alpha}, kinds: []poolTarget{alpha}},
		{name: "the runner cannot be read", s: &Server{cfg: Config{Store: overPG(kdRunnerStore{err: boom})}}, in: placementInput{drives: true, driveRunner: &rk},
			targets: []poolTarget{alpha}, kinds: []poolTarget{alpha}, placed: true, srvErr: true},
		{name: "no runner store", s: &Server{}, in: placementInput{drives: true, driveRunner: &rk}, targets: []poolTarget{alpha}, kinds: []poolTarget{alpha}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kinds, refusal, placed := tc.s.placedDriveKinds(context.Background(), tc.in, pool, tc.targets, kdKindsOf(tc.kinds...))
			if placed != tc.placed {
				t.Fatalf("placed = %v, want %v (kinds %v, refusal %+v)", placed, tc.placed, kinds, refusal)
			}
			switch {
			case !placed:
				if kinds != nil || refusal != nil {
					t.Errorf("not placed, yet kinds %v and refusal %+v", kinds, refusal)
				}
			case tc.srvErr:
				if refusal == nil || !errors.Is(refusal.err, boom) {
					t.Errorf("refusal = %+v, want a server error carrying the read's", refusal)
				}
			case tc.msg != "":
				kdRefusalOf(t, tc.name, refusal, tc.msg)
				if kinds != nil {
					t.Errorf("a refused run keeps kinds %v", kinds)
				}
			default:
				if refusal != nil || len(kinds) != 1 || !slices.Equal(ids(kinds[types.PlacementLocal]), tc.keep) {
					t.Errorf("kinds = %v, refusal %+v; want the one local candidate %v", kinds, refusal, tc.keep)
				}
			}
		})
	}
}

// U5: a pool with the kept runner, a second organisation runner and a remote executor offers the kept runner alone,
// and a create there is placed on it, records it, and never reaches the executor.
func TestKeptDrive_RunGoesToItsRunnerAlone(t *testing.T) {
	t.Run("the eligible set", func(t *testing.T) {
		rk, other := uuid.New(), uuid.New()
		s := &Server{}
		in := placementInput{req: &createRunRequest{}, drives: true, driveRunner: &rk}
		targets := []poolTarget{kdCluster(rk, kdNS), kdCluster(other, kdNSOther), {id: "alpha", executor: "alpha"}}
		kinds, refusal := s.kindTargets(context.Background(), in, types.RunnerPool{Name: "Cluster"}, targets)
		if refusal != nil || len(kinds) != 1 || !slices.Equal(ids(kinds[types.PlacementLocal]), []string{rk.String()}) {
			t.Fatalf("kinds = %v, refusal %+v; want the kept runner alone, no remote kind", kinds, refusal)
		}
	})
	t.Run("the create", func(t *testing.T) {
		e := newPlacementEnv(t)
		k := newKdBase(t, e, 0)
		d := kdStatic(e, "Kept Claim", false)
		kdAllocate(e, d)
		kdKeep(e, d, k.rk, kdNS)
		other := e.orgRunner()
		kdServe(e, other, kdNSOther)
		kdJoin(e, k.pool, other, kdNSOther)
		e.addExecutors(k.pool.ID, "alpha")

		if w := e.call(e.person, http.MethodPost, kdPreview, kdBody(k.pool, "", d)); w.Code != http.StatusOK {
			t.Fatalf("preflight = %d %s, want it green", w.Code, w.Body)
		}
		run, code, refused := e.launchStored(kdBody(k.pool, "", d))
		if code != http.StatusCreated || run.RunnerID == nil || *run.RunnerID != k.rk || run.Placement != types.PlacementLocal {
			t.Fatalf("create = %d %s, run on %v (%s), want the kept runner %s", code, refused, run.RunnerID, run.Placement, k.rk)
		}
		spec := e.dispatchedSpec(run.ID)
		if len(spec.Drives) != 1 || spec.Drives[0].RunnerID == nil || *spec.Drives[0].RunnerID != k.rk || spec.Drives[0].Namespace != kdNS || spec.Namespace != kdNS {
			t.Errorf("dispatched drives %+v in namespace %q, want the claim on the kept runner in %s", spec.Drives, spec.Namespace, kdNS)
		}
		if got := kdCreateRow(e, run.ID); got == nil || got["runner_id"] != k.rk.String() {
			t.Errorf("the run.create row = %v, want it to record the kept runner", got)
		}
		if remote := kdRemoteCreates(e); remote != 0 {
			t.Errorf("the remote executor was asked to create %d time(s), want never", remote)
		}
	})
}

// U6: the kept runner is not in the pool: 422 drive_not_in_pool with the not-in-pool sentence and one authz.denied row,
// and nothing is created.
func TestKeptDrive_RunnerNotInPoolRefused(t *testing.T) {
	e := newPlacementEnv(t)
	k := newKdBase(t, e, 0)
	d := kdStatic(e, "Kept Claim", false)
	kdAllocate(e, d)
	kdKeep(e, d, k.rk, kdNS)
	elsewhere := kdPool(e, "Elsewhere", 0)
	e.addExecutors(elsewhere.ID, "alpha")

	code, reason, msg := kdPost(e, kdCreate, kdBody(elsewhere, "", d))
	if code != http.StatusUnprocessableEntity || reason != string(authz.ReasonDriveNotInPool) || msg != drivePlacedNotInPoolMsg("Elsewhere") {
		t.Fatalf("create = %d %s %q, want 422 %s %q", code, reason, msg, authz.ReasonDriveNotInPool, drivePlacedNotInPoolMsg("Elsewhere"))
	}
	denied := func(ev types.AuditEvent) bool { return ev.Action == authz.AuditAction && ev.Target == "runs.drive" }
	if n := e.auditCount(denied); n != 1 {
		t.Errorf("authz.denied{runs.drive} rows = %d, want 1", n)
	}
	if n, runs := e.runner.creates(), e.count(`SELECT count(*) FROM agent_runs WHERE created_by = $1`, e.personP); n != 0 || runs != 0 {
		t.Errorf("a refused create left %d run(s) and %d create(s)", runs, n)
	}
}

// U8b: a run that asks for remote placement, or whose profile denies local placement, is refused with the kind sentence
// in a pool that has the kept runner, and with the not-in-pool sentence in a pool that has not.
func TestKeptDrive_RemotePlacementRefused(t *testing.T) {
	rk := uuid.New()
	org, alpha := kdCluster(rk, kdNS), poolTarget{id: "alpha", executor: "alpha"}
	pool := types.RunnerPool{Name: "Cluster"}
	s := &Server{cfg: Config{Store: overPG(kdRunnerStore{owner: types.RunnerOwnerOrg})}}
	in := func(asked types.Placement) placementInput {
		return placementInput{req: &createRunRequest{Placement: asked}, drives: true, driveRunner: &rk}
	}
	_, refusal := s.kindTargets(context.Background(), in(types.PlacementRemote), pool, []poolTarget{org, alpha})
	kdRefusalOf(t, "asks for remote, pool has the runner", refusal, drivePlacedKindMsg("Cluster"))

	ctx := withOIDCHuman(context.Background(), "alice")
	denyLocal := governanceCeiling{Unit: &ResolvedUnit{Name: "walled"}, Limits: types.GovernanceLimits{DenyPlacements: []types.Placement{types.PlacementLocal}}}
	walled := in("")
	walled.ceiling = denyLocal
	_, refusal = s.kindTargets(ctx, walled, pool, []poolTarget{org, alpha})
	kdRefusalOf(t, "profile denies local, pool has the runner", refusal, drivePlacedKindMsg("Cluster"))

	_, refusal = s.kindTargets(context.Background(), in(types.PlacementRemote), types.RunnerPool{Name: "Remote"}, []poolTarget{alpha})
	kdRefusalOf(t, "asks for remote, pool lacks the runner", refusal, drivePlacedNotInPoolMsg("Remote"))
	walled = in("")
	walled.ceiling = denyLocal
	_, refusal = s.kindTargets(ctx, walled, types.RunnerPool{Name: "Remote"}, []poolTarget{alpha, {id: "beta", executor: "beta"}})
	if refusal == nil || refusal.body.Reason != string(authz.ReasonDriveNotInPool) || refusal.body.Error != drivePlacedNotInPoolMsg("Remote") {
		t.Errorf("profile denies local, pool lacks the runner: refusal %+v, want the not-in-pool sentence", refusal)
	}
}

// ─── refusals: U7, U8, U12 ────────────────────────────────────────────────────

// V9: placedDriveRefusalMsg, and U7: a membership in another namespace, and in the default one, is refused with the
// namespace sentence.
func TestKeptDrive_NamespaceMismatchRefused(t *testing.T) {
	rk, other := uuid.New(), uuid.New()
	d := kdKept("Kept Claim", rk, kdNS)
	for _, tc := range []struct {
		name string
		at   drivePlace
		want string
	}{
		{"no runner", drivePlace{}, drivePlacedElsewhereMsg("Kept Claim")},
		{"another runner", drivePlace{runner: &other, namespace: kdNS}, drivePlacedElsewhereMsg("Kept Claim")},
		{"a macOS VM on its runner", drivePlace{runner: &rk, namespace: kdNS, macOS: true}, drivePlacedElsewhereMsg("Kept Claim")},
		{"another namespace", drivePlace{runner: &rk, namespace: kdNSOther}, drivePlacedNamespaceMsg("Kept Claim", kdNS)},
		{"the default namespace", drivePlace{runner: &rk, namespace: ""}, drivePlacedNamespaceMsg("Kept Claim", kdNS)},
		{"its place", drivePlace{runner: &rk, namespace: kdNS}, ""},
	} {
		if got := placedDriveRefusalMsg(d, tc.at); got != tc.want {
			t.Errorf("V9 %s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for name, ns := range map[string]string{"another namespace": kdNSOther, "the default namespace": ""} {
		ok, w := kdFold(true, []runDrive{d}, kdCluster(rk, ns))
		kdWantRefusal(t, name, ok, w, drivePlacedNamespaceMsg("Kept Claim", kdNS))
	}
	if ok, w := kdFold(true, []runDrive{d}, kdCluster(rk, kdNS)); !ok || w.Body.Len() != 0 {
		t.Errorf("at its place: step went on = %v, wrote %s", ok, w.Body)
	}
}

// U8: a kept drive beside an unkept one is refused, and the run is bound to no runner.
func TestKeptDrive_MixedWithAnUnkeptDriveRefused(t *testing.T) {
	rk := uuid.New()
	kept, plain := kdKept("Kept Claim", rk, kdNS), kdPlain("Plain")
	for name, drives := range map[string][]runDrive{"kept first": {kept, plain}, "kept last": {plain, kept}} {
		if got := drivesBoundRunner(drives, nil); got != nil {
			t.Errorf("%s: bound to %v, want no runner (the kept drive is not alone)", name, got)
		}
		ok, w := kdFold(true, drives, kdCluster(rk, kdNS))
		kdWantRefusal(t, name, ok, w, driveOrgRunnersOnlyMsg("Plain"))
	}
}

// U8: the drive.enabled flag's drive is refused when it has a place, whatever the switch says, and the answer does
// not read the switch.
func TestKeptDrive_LegacyFlagRefused(t *testing.T) {
	withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
	w := winnerOf("Kept Claim", types.DriveBackendK8sPVCStatic, types.CapabilitySubjectUser, "sub-drive-bob", true)
	for _, on := range []bool{true, false} {
		srv, st := kdUnitServer([]store.UserDriveWinner{w})
		st.driveStore.drive, st.driveStore.grant, st.driveStore.tier = &w.Drive, &w.Grant, types.CapabilitySubjectUser
		kdPlaceAt(st, w, uuid.New(), kdNS)
		st.on = on
		r := httptest.NewRequest(http.MethodPost, kdCreate, nil).WithContext(driveMemberCtx(nil, false))
		drives, refusal := srv.authorizeRequestDrives(r, createRunRequest{Agent: "claude-code", Task: "t", Drive: &client.DriveSelection{Enabled: true}}, governanceCeiling{})
		kdRefusalOf(t, fmt.Sprintf("switch on=%v", on), refusal, drivePlacedLegacyMsg("Kept Claim"))
		if len(drives) != 0 {
			t.Errorf("switch on=%v: drives %v, want none", on, drives)
		}
	}
	srv, st := kdUnitServer([]store.UserDriveWinner{w})
	st.driveStore.drive, st.driveStore.grant, st.driveStore.tier = &w.Drive, &w.Grant, types.CapabilitySubjectUser
	r := httptest.NewRequest(http.MethodPost, kdCreate, nil).WithContext(driveMemberCtx(nil, false))
	if drives, refusal := srv.authorizeRequestDrives(r, createRunRequest{Agent: "claude-code", Task: "t", Drive: &client.DriveSelection{Enabled: true}}, governanceCeiling{}); refusal != nil || len(drives) != 1 || drives[0].place != nil {
		t.Errorf("a drive with no place: drives %v, refusal %+v, want the base's one drive", drives, refusal)
	}
}

// U8: a pin naming a person's own runner never moves a kept drive's run to it.
func TestKeptDrive_PinElsewhereRefused(t *testing.T) {
	rk, laptop := uuid.New(), uuid.New()
	own := poolTarget{id: laptop.String(), runnerID: &laptop, ownerKind: types.RunnerOwnerPerson}
	s := &Server{cfg: Config{Store: overPG(kdRunnerStore{owner: types.RunnerOwnerOrg})}}
	in := placementInput{req: &createRunRequest{RunnerID: laptop.String()}, drives: true, driveRunner: &rk}
	kinds, refusal := s.kindTargets(context.Background(), in, types.RunnerPool{Name: "Mine", Scope: types.RunnerPoolUser}, []poolTarget{own})
	kdRefusalOf(t, "a pin on the person's own runner", refusal, drivePlacedNotInPoolMsg("Mine"))
	if kinds != nil {
		t.Errorf("kinds = %v, want none", kinds)
	}
}

// U8: preflight answers what create answers, for every refusal, and is never green. The rows run the real routes.
func TestKeptDrive_PreflightMatchesCreate(t *testing.T) {
	e := newPlacementEnv(t)
	k := newKdBase(t, e, 0)
	kept := kdStatic(e, "Kept Claim", false)
	kdAllocate(e, kept)
	kdKeep(e, kept, k.rk, kdNS)
	plain := kdPlainDrive(e, "Plain")
	kdAllocate(e, plain)
	otherNS := kdPool(e, "Other namespace", 0)
	kdJoin(e, otherNS, k.rk, kdNSOther)
	mine := e.createOwnPool(e.person, "Mine")
	laptop := e.laptop(e.personP, 4000, 8192, types.CC1, types.CC2, types.CC3)
	e.addToPool(e.person, mine.ID, laptop)

	for _, tc := range []struct {
		name   string
		body   string
		msg    string // "" for a row whose sentence this test does not pin
		unpool bool
	}{
		{"mixed with an unkept drive", kdBody(k.pool, "", kept, plain), driveOrgRunnersOnlyMsg("Plain"), false},
		{"a membership in another namespace", kdBody(otherNS, "", kept), drivePlacedNamespaceMsg("Kept Claim", kdNS), false},
		{"a run pinned to another runner", kdBody(mine, `"placement":"local","runner_id":"`+laptop.String()+`"`, kept), drivePlacedNotInPoolMsg("Mine"), false},
		{"an unpooled run", runBody(`"drives":[{"drive_id":"` + kept.ID.String() + `"}]`), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unpool {
				saved := e.srv.cfg.Runner
				e.srv.cfg.Runner = nil
				t.Cleanup(func() { e.srv.cfg.Runner = saved })
			}
			cCode, cReason, cMsg := kdPost(e, kdCreate, tc.body)
			pCode, pReason, pMsg := kdPost(e, kdPreview, tc.body)
			if cCode < 400 || pCode < 400 {
				t.Fatalf("create = %d, preflight = %d: a refused kept drive is never green", cCode, pCode)
			}
			if cCode != pCode || cReason != pReason || cMsg != pMsg {
				t.Errorf("create answered %d %s %q, preflight %d %s %q; want one answer", cCode, cReason, cMsg, pCode, pReason, pMsg)
			}
			if tc.msg != "" && (cCode != http.StatusUnprocessableEntity || cReason != string(authz.ReasonDriveNotInPool) || cMsg != tc.msg) {
				t.Errorf("answered %d %s %q, want 422 %s %q", cCode, cReason, cMsg, authz.ReasonDriveNotInPool, tc.msg)
			}
			if n := e.count(`SELECT count(*) FROM agent_runs WHERE created_by = $1`, e.personP); n != 0 {
				t.Errorf("a refused create left %d run(s)", n)
			}
		})
	}
	if n := e.runner.creates(); n != 0 {
		t.Errorf("the refusals reached a runner %d time(s)", n)
	}
}

// U12: an unreadable switch, then an unreadable place store, refuses the run and attaches nothing: the drive is never
// taken for one with no place, and so never sent anywhere else.
func TestKeptDrive_UnreadableSiteConfigOrPlacesRefuses(t *testing.T) {
	withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
	w := winnerOf("Kept Claim", types.DriveBackendK8sPVCStatic, types.CapabilitySubjectUser, "sub-drive-bob", true)
	rk := uuid.New()
	siteDown, placesDown := errors.New("site config down"), errors.New("places down")
	for _, tc := range []struct {
		name  string
		setup func(*kdPlaceStore)
		err   error
	}{
		{"the site config", func(st *kdPlaceStore) { st.siteErr = siteDown }, siteDown},
		{"the place store", func(st *kdPlaceStore) { st.placesErr = placesDown }, placesDown},
		{"both", func(st *kdPlaceStore) { st.siteErr, st.placesErr = siteDown, placesDown }, placesDown},
	} {
		srv, st := kdUnitServer([]store.UserDriveWinner{w})
		kdPlaceAt(st, w, rk, kdNS)
		st.on = true
		tc.setup(st)
		drives, refusal := authorizeDrives(srv, driveMemberCtx(nil, false), drivesRequest(w.Drive.ID.String()))
		if refusal == nil || !errors.Is(refusal.err, tc.err) || len(drives) != 0 {
			t.Errorf("%s unreadable: drives %v, refusal %+v; want a server error carrying %v and no drive", tc.name, drives, refusal, tc.err)
		}
	}
	srv, st := kdUnitServer([]store.UserDriveWinner{w})
	kdPlaceAt(st, w, rk, kdNS)
	st.on = true
	drives, refusal := authorizeDrives(srv, driveMemberCtx(nil, false), drivesRequest(w.Drive.ID.String()))
	if refusal != nil || len(drives) != 1 || drives[0].place == nil || drives[0].place.RunnerID != rk || drives[0].place.RunsNamespace != kdNS {
		t.Errorf("both readable: drives %+v, refusal %+v, want the drive with its place", drives, refusal)
	}
}

// ─── dispatch: U11, V10, V11 ──────────────────────────────────────────────────

// V10 and V11, row by row.
func TestKeptDrive_DispatchTargetValues(t *testing.T) {
	rk, other := uuid.New(), uuid.New()
	mount := func(rn *uuid.UUID, ns string) types.DriveMount {
		return types.DriveMount{DriveID: uuid.New(), DriveName: "Kept Claim", RunnerID: rn, Namespace: ns}
	}
	for _, tc := range []struct {
		name    string
		run     types.AgentRun
		drive   types.DriveMount
		wantErr bool
	}{
		{"V10 an unnamespaced mount is skipped", types.AgentRun{}, mount(nil, ""), false},
		{"V10 the run has no runner", types.AgentRun{}, mount(&rk, kdNS), true},
		{"V10 the mount has no runner", types.AgentRun{RunnerID: &rk}, mount(nil, kdNS), true},
		{"V10 the two differ", types.AgentRun{RunnerID: &other}, mount(&rk, kdNS), true},
		{"V10 the two agree", types.AgentRun{RunnerID: &rk}, mount(&rk, kdNS), false},
	} {
		err := placedDriveTargetErr(tc.run, runner.SandboxSpec{Drives: []types.DriveMount{tc.drive}})
		if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, runner.ErrExecutorUnavailable)) {
			t.Errorf("%s: %v, want error %v (ErrExecutorUnavailable)", tc.name, err, tc.wantErr)
		}
	}
	for _, tc := range []struct {
		name      string
		mountNS   string
		specNS    string
		wantError bool
	}{
		{"V11 an unnamespaced mount is skipped", "", "anything", false},
		{"V11 another namespace", kdNS, kdNSOther, true},
		{"V11 the default namespace", kdNS, "", true},
		{"V11 the same namespace", kdNS, kdNS, false},
	} {
		err := placedDriveNamespaceErr(runner.SandboxSpec{Namespace: tc.specNS, Drives: []types.DriveMount{mount(&rk, tc.mountNS)}})
		if (err != nil) != tc.wantError || (err != nil && !errors.Is(err, runner.ErrExecutorUnavailable)) {
			t.Errorf("%s: %v, want error %v (ErrExecutorUnavailable)", tc.name, err, tc.wantError)
		}
	}
}

// U11: createSandboxAtTarget with a kept mount refuses the server substrate, a pool executor, another runner and a
// membership in another namespace, each with ErrExecutorUnavailable and no CreateSandbox call; the run's own runner
// in the mount's namespace still creates.
func TestKeptDrive_DispatchRefusesEveryOtherTarget(t *testing.T) {
	rk, other, pool := uuid.New(), uuid.New(), uuid.New()
	mount := types.DriveMount{DriveID: uuid.New(), DriveName: "Kept Claim", Backend: types.DriveBackendK8sPVCStatic, RunnerID: &rk, Namespace: kdNS}
	fr := &fakeRunner{}
	s := &Server{cfg: Config{Runner: fr}}
	calls := func() int {
		fr.mu.Lock()
		defer fr.mu.Unlock()
		return fr.createCalls
	}
	for _, tc := range []struct {
		name string
		run  types.AgentRun
		ns   string
	}{
		{"the server substrate", types.AgentRun{ID: uuid.New()}, kdNS},
		{"a pool executor", types.AgentRun{ID: uuid.New(), RunnerPoolID: &pool, RunnerPoolExecutor: "alpha"}, ""},
		{"another runner", types.AgentRun{ID: uuid.New(), RunnerID: &other}, kdNS},
		{"a membership in another namespace", types.AgentRun{ID: uuid.New(), RunnerID: &rk}, kdNSOther},
		{"a membership in the default namespace", types.AgentRun{ID: uuid.New(), RunnerID: &rk}, ""},
	} {
		_, err := s.createSandboxAtTarget(context.Background(), tc.run, runner.SandboxSpec{RunID: tc.run.ID, Namespace: tc.ns, Drives: []types.DriveMount{mount}})
		if !errors.Is(err, runner.ErrExecutorUnavailable) {
			t.Errorf("%s: %v, want ErrExecutorUnavailable", tc.name, err)
		}
	}
	if n := calls(); n != 0 {
		t.Fatalf("CreateSandbox was called %d time(s) for a refused target", n)
	}
	run := types.AgentRun{ID: uuid.New(), RunnerID: &rk}
	if _, err := s.createSandboxAtTarget(context.Background(), run, runner.SandboxSpec{RunID: run.ID, Namespace: kdNS, Drives: []types.DriveMount{mount}}); err != nil || calls() != 1 {
		t.Errorf("the run's own runner in %s: %v, %d create(s), want one create", kdNS, err, calls())
	}
}

// ─── portal and catalogue: U9, U10, V16 ───────────────────────────────────────

// U9: a portal run mounts the portal's own folder of a kept team drive on its runner and namespace, read-only; two
// portals get two objects.
func TestKeptDrive_PortalFolderMountsOnItsRunner(t *testing.T) {
	pe := newPortalLaunchEnv(t, 5)
	k := newKdBase(t, pe.placementEnv, 0)
	pe.rp = k.pool
	d := kdStatic(pe.placementEnv, "Portal Claim", true)
	pe.allocate(d)
	kdKeep(pe.placementEnv, d, k.rk, kdNS)

	second := pe.issuerPortal(t, nil)
	_, bearer2 := pe.portalBearer(t, second.portal, "bob")
	if _, err := pe.pg.AddUserDriveGrant(context.Background(), types.UserDriveGrant{SubjectType: types.DriveSubjectPortal,
		Subject: second.portal.ID.String(), DriveID: d.ID, Enabled: true, CreatedBy: "admin@example.com"}, true); err != nil {
		t.Fatalf("allocate to the second portal: %v", err)
	}

	mounted := map[string]bool{}
	for _, tc := range []struct {
		name   string
		portal uuid.UUID
		launch func() (queuedLaunchAnswer, *httptest.ResponseRecorder)
	}{
		{"the first portal", pe.portal.ID, func() (queuedLaunchAnswer, *httptest.ResponseRecorder) { return pe.launch(d) }},
		{"the second portal", second.portal.ID, func() (queuedLaunchAnswer, *httptest.ResponseRecorder) {
			return pe.launchAs(bearer2, fmt.Sprintf(`{"drive_id":%q}`, d.ID))
		}},
	} {
		out, w := tc.launch()
		if w.Code != http.StatusCreated {
			t.Fatalf("%s launch = %d %s, want 201", tc.name, w.Code, w.Body)
		}
		m := pe.dispatchedMount(out.ID, d.ID)
		want := types.DrivePortalObjectName(d, types.DrivePortalHome(d, tc.portal))
		if m.ObjectName != want || !strings.HasPrefix(m.ObjectName, "wardyn-portal-") || m.RunnerID == nil || *m.RunnerID != k.rk || m.Namespace != kdNS || !m.ReadOnly {
			t.Errorf("%s: mount %+v, want object %s on runner %s in %s, read-only", tc.name, m, want, k.rk, kdNS)
		}
		mounted[m.ObjectName] = true
	}
	if len(mounted) != 2 {
		t.Errorf("two portals mounted %v, want two objects", slices.Sorted(maps.Keys(mounted)))
	}
}

// V16 and U10: the catalogue names a kept drive unavailable by what the pool has, and a Docker control plane does
// not make it unmountable.
func TestKeptDrive_CatalogueAvailability(t *testing.T) {
	t.Run("V16", func(t *testing.T) {
		rk, other := uuid.New(), uuid.New()
		pool := store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{ID: uuid.New(), Name: "Cluster"}}
		kept := reachableDrive{place: &types.DriveRunnerPlace{RunnerID: rk, RunsNamespace: kdNS}}
		off := kept
		off.placeOff = true
		member := func(rn *uuid.UUID, ns string) []types.RunnerPoolMember {
			return []types.RunnerPoolMember{{RunnerID: rn, RunsNamespace: ns}}
		}
		for _, tc := range []struct {
			name    string
			d       reachableDrive
			checked bool
			st      kdMembersStore
			want    string
		}{
			{"the place is off", off, true, kdMembersStore{members: member(&rk, kdNS)}, client.MeDriveUnavailableUnmountable},
			{"the place is off, no pool named", off, false, kdMembersStore{}, client.MeDriveUnavailableUnmountable},
			{"no pool named", kept, false, kdMembersStore{}, ""},
			{"a member with this runner and namespace", kept, true, kdMembersStore{members: member(&rk, kdNS)}, ""},
			{"this runner in another namespace", kept, true, kdMembersStore{members: member(&rk, kdNSOther)}, client.MeDriveUnavailableNotInPool},
			{"another runner", kept, true, kdMembersStore{members: member(&other, kdNS)}, client.MeDriveUnavailableNotInPool},
			{"an executor", kept, true, kdMembersStore{members: member(nil, "")}, client.MeDriveUnavailableNotInPool},
			{"the members cannot be read", kept, true, kdMembersStore{err: errors.New("down")}, ""},
		} {
			s := &Server{cfg: Config{Store: overPG(tc.st)}}
			if got := s.placedDriveAvailability(context.Background(), tc.d, pool, tc.checked); got != tc.want {
				t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
			}
		}
	})
	t.Run("the routes", func(t *testing.T) {
		e := newPlacementEnv(t)
		k := newKdBase(t, e, 0)
		d := kdStatic(e, "Kept Claim", false)
		kdAllocate(e, d)
		kdKeep(e, d, k.rk, kdNS)
		elsewhere := kdPool(e, "Elsewhere", 0)
		e.addExecutors(elsewhere.ID, "alpha")
		otherNS := kdPool(e, "Other namespace", 0)
		kdJoin(e, otherNS, k.rk, kdNSOther)
		for name, want := range map[string]struct {
			pool types.RunnerPool
			why  string
		}{
			"the kept pool":     {k.pool, ""},
			"another pool":      {elsewhere, client.MeDriveUnavailableNotInPool},
			"another namespace": {otherNS, client.MeDriveUnavailableNotInPool},
		} {
			if got := kdReason(e, want.pool, d); got != want.why {
				t.Errorf("%s: unavailable_reason %q, want %q", name, got, want.why)
			}
		}
		w := e.call(e.person, http.MethodGet, "/api/v1/me/drives", "")
		if cat := decodeJSON[client.MeDriveCatalogue](t, w); w.Code != http.StatusOK || len(cat.Drives) != 1 || cat.Drives[0].UnavailableReason != "" {
			t.Errorf("no pool named: %d %s, want the drive listed and available", w.Code, w.Body)
		}
	})
}

// ─── the switch: U13a, U13b and V15 ───────────────────────────────────────────

// V15: attachDrivePlaces, row by row, and U13a's first half: with no place the switch is never read.
func TestOrgRunnerDrivesOff_NoPlaceIsBase(t *testing.T) {
	t.Run("V15", func(t *testing.T) {
		withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
		w := winnerOf("Kept Claim", types.DriveBackendK8sPVCStatic, types.CapabilitySubjectUser, "sub-drive-bob", true)
		rk, boom := uuid.New(), errors.New("down")
		reach := func() []reachableDrive { return []reachableDrive{{winner: w}} }

		if err := (&Server{cfg: Config{Store: &multiDriveStore{driveStore: &driveStore{}}}}).attachDrivePlaces(context.Background(), reach()); err != nil {
			t.Errorf("a store with no places: %v, want nil", err)
		}
		srv, st := kdUnitServer(nil)
		if err := srv.attachDrivePlaces(context.Background(), nil); err != nil || st.placeReads != 0 || st.siteReads != 0 {
			t.Errorf("no drives: %v, %d place read(s), %d switch read(s), want none", err, st.placeReads, st.siteReads)
		}
		srv, st = kdUnitServer(nil)
		st.placesErr = boom
		if err := srv.attachDrivePlaces(context.Background(), reach()); !errors.Is(err, boom) {
			t.Errorf("places unreadable: %v, want the read's error", err)
		}
		srv, st = kdUnitServer(nil)
		r := reach()
		if err := srv.attachDrivePlaces(context.Background(), r); err != nil || r[0].place != nil || r[0].placeOff || st.siteReads != 0 {
			t.Errorf("no place: %v, place %v, off %v, %d switch read(s), want nil, none, false, 0", err, r[0].place, r[0].placeOff, st.siteReads)
		}
		srv, st = kdUnitServer(nil)
		kdPlaceAt(st, w, rk, kdNS)
		st.siteErr = boom
		if err := srv.attachDrivePlaces(context.Background(), reach()); !errors.Is(err, boom) {
			t.Errorf("a place and an unreadable switch: %v, want the read's error", err)
		}
		for _, on := range []bool{true, false} {
			srv, st = kdUnitServer(nil)
			kdPlaceAt(st, w, rk, kdNS)
			st.on = on
			r = reach()
			if err := srv.attachDrivePlaces(context.Background(), r); err != nil || r[0].place == nil || r[0].place.RunnerID != rk || r[0].placeOff == on {
				t.Errorf("a place, switch on=%v: %v, place %v, off %v, want the place and off = %v", on, err, r[0].place, r[0].placeOff, !on)
			}
		}
		withSiteFeatureHooks(t, nil)
		srv, st = kdUnitServer(nil)
		kdPlaceAt(st, w, rk, kdNS)
		st.on = true
		r = reach()
		if err := srv.attachDrivePlaces(context.Background(), r); err != nil || r[0].place == nil || !r[0].placeOff {
			t.Errorf("a place, switch stored on, the key unavailable: %v, place %v, off %v, want the place held off", err, r[0].place, r[0].placeOff)
		}
	})

	// With no place a create's mounts, placement and run.create drives are the same with the switch stored off, the
	// key unavailable, and the switch on: the switch changes nothing for a drive that has no place.
	t.Run("the routes", func(t *testing.T) {
		e := newPlacementEnv(t)
		e.srv.cfg.RunnerTarget = "docker"
		e.setPeople("alpha", everyonePeople)
		pool := kdPool(e, "Remote", 0)
		e.addExecutors(pool.ID, "alpha")
		plain := kdPlainDrive(e, "Plain")
		kdAllocate(e, plain)
		type outcome struct {
			Drives    []types.DriveMount
			Placement types.Placement
			Runner    *uuid.UUID
			Audit     string
		}
		var got []outcome
		for _, state := range []struct {
			name      string
			available bool
			stored    bool
		}{{"the key unavailable", false, true}, {"stored off", true, false}, {"on", true, true}} {
			kdSwitchKey(t, state.available)
			kdSwitchStored(e, state.stored)
			before := kdRemoteCreates(e)
			run, code, refused := e.launchStored(kdBody(pool, "", plain))
			if code != http.StatusCreated {
				t.Fatalf("%s: create = %d %s", state.name, code, refused)
			}
			spec := kdExecutorSpec(e, before+1)
			audit := ""
			if row := kdCreateRow(e, run.ID); row != nil {
				b, _ := json.Marshal(row["drives"])
				audit = string(b)
			}
			got = append(got, outcome{spec.Drives, run.Placement, run.RunnerID, audit})
		}
		if len(got[0].Drives) != 1 || got[0].Audit == "" || got[0].Audit == "null" {
			t.Fatalf("the first create mounted %+v and audited %q, want one drive recorded", got[0].Drives, got[0].Audit)
		}
		for i := 1; i < len(got); i++ {
			if !reflect.DeepEqual(got[i], got[0]) {
				t.Errorf("state %d: %+v, want %+v (the first state's)", i, got[i], got[0])
			}
		}
	})
}

// U13b: a place holds whatever the switch says. With the switch stored off, and again with the key unavailable, a new
// create, a preflight and a portal run are each refused with the off sentence and reach no runner; the catalogue says
// unmountable; a run queued while the switch was on starts only on the kept runner or is refused; a run admitted
// while it was on keeps its runner on a retry; and with the place removed the drive is the base's again.
func TestOrgRunnerDrivesOff_PlacedDriveMountsNowhere(t *testing.T) {
	pe := newPortalLaunchEnv(t, 5)
	e := pe.placementEnv
	k := newKdBase(t, e, 2)
	pe.rp = k.pool
	mine := kdStatic(e, "Kept Claim", false)
	kdAllocate(e, mine)
	kdKeep(e, mine, k.rk, kdNS)
	team := kdStatic(e, "Portal Claim", true)
	pe.allocate(team)
	kdKeep(e, team, k.rk, kdNS)

	// Admitted while the switch is on.
	admitted, code, refused := e.launchStored(kdBackgroundBody(k.pool, mine))
	if code != http.StatusCreated || admitted.RunnerID == nil || *admitted.RunnerID != k.rk {
		t.Fatalf("create with the switch on = %d %s, run on %v, want the kept runner", code, refused, admitted.RunnerID)
	}
	first := e.dispatchedSpec(admitted.ID)
	// Queued while it is on: the occupant holds the pool's second place.
	occupant := pe.occupy(k.pool)
	w := e.call(e.person, http.MethodPost, kdCreate, kdBackgroundBody(k.pool, mine))
	queued := decodeJSON[queuedLaunchAnswer](t, w)
	if w.Code != http.StatusCreated || queued.State != types.RunQueued {
		t.Fatalf("a launch into a full pool = %d %s, want it queued", w.Code, w.Body)
	}
	creates := e.runner.creates()

	assertOff := func(state string) {
		t.Helper()
		for _, door := range []string{kdCreate, kdPreview} {
			code, reason, msg := kdPost(e, door, kdBackgroundBody(k.pool, mine))
			if code != http.StatusUnprocessableEntity || reason != string(authz.ReasonDriveNotInPool) || msg != drivePlacedOffMsg("Kept Claim") {
				t.Errorf("%s: %s = %d %s %q, want 422 %s %q", state, door, code, reason, msg, authz.ReasonDriveNotInPool, drivePlacedOffMsg("Kept Claim"))
			}
		}
		out, pw := pe.launch(team)
		if pw.Code != http.StatusUnprocessableEntity || wireReason(t, pw) != string(authz.ReasonDriveNotInPool) || wireError(t, pw) != drivePlacedOffMsg("Portal Claim") {
			t.Errorf("%s: a portal run = %d %s (%v), want 422 %s %q", state, pw.Code, pw.Body, out.ID, authz.ReasonDriveNotInPool, drivePlacedOffMsg("Portal Claim"))
		}
		if got := kdReason(e, k.pool, mine); got != client.MeDriveUnavailableUnmountable {
			t.Errorf("%s: the catalogue says %q, want %s", state, got, client.MeDriveUnavailableUnmountable)
		}
		if n := e.runner.creates(); n != creates {
			t.Errorf("%s: %d CreateSandbox call(s) after the refusals, want none beyond the %d admitted before", state, n, creates)
		}
	}

	// A retry of the admitted run, with the switch off: dispatch reads no switch, so it goes to its runner as admitted.
	kdSwitchStored(e, false)
	assertOff("stored off")
	if _, err := e.srv.createSandboxAtTarget(context.Background(), admitted, first); err != nil {
		t.Errorf("a retry of the admitted run with the switch off: %v, want it created on its runner", err)
	}
	e.runner.fakeRunner.mu.Lock()
	retried := e.runner.fakeRunner.lastSpec
	e.runner.fakeRunner.mu.Unlock()
	if len(retried.Drives) != 1 || retried.Drives[0].RunnerID == nil || *retried.Drives[0].RunnerID != k.rk {
		t.Errorf("the retry mounted %+v, want the claim on the kept runner", retried.Drives)
	}
	creates = e.runner.creates()

	// The queued run, started with the switch off: only on the kept runner, or refused.
	pe.free(occupant)
	pe.sweep()
	pe.eventually("the queued run to leave the queue", func() bool { return pe.run(queued.ID).State != types.RunQueued })
	if got := pe.run(queued.ID); got.RunnerID != nil && *got.RunnerID != k.rk {
		t.Errorf("the queued run went to runner %s, want the kept runner or a refusal", got.RunnerID)
	}
	if remote := kdRemoteCreates(e); remote != 0 {
		t.Errorf("the queued run reached a remote executor %d time(s)", remote)
	}
	creates = e.runner.creates()

	// The key unavailable, the switch stored on.
	kdSwitchKey(t, false)
	kdSwitchStored(e, true)
	assertOff("the key unavailable")

	// The place removed: the drive is the base's, whatever the switch says.
	if _, err := e.pg.DeleteDriveRunnerPlace(context.Background(), mine.ID); err != nil {
		t.Fatal(err)
	}
	code, reason, msg := kdPost(e, kdCreate, kdBackgroundBody(k.pool, mine))
	if msg == drivePlacedOffMsg("Kept Claim") || strings.Contains(msg, "kept on an organisation runner") {
		t.Errorf("with the place removed: %d %s %q, want the base's answer for a drive with no place", code, reason, msg)
	}
}

// ─── the values of the bound runner: U14 and U24 ──────────────────────────────

// U24: V18 to V22, one row each.
func TestKeptDrive_BoundRunnerValues(t *testing.T) {
	rk, rk2, mac, alt := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	same := func(got *uuid.UUID, want *uuid.UUID) bool {
		return (got == nil) == (want == nil) && (got == nil || *got == *want)
	}
	disk := func(name string, home *uuid.UUID) runDrive {
		d := kdDriveRow(name, types.DriveBackendMacDisk)
		d.HomeRunnerID = home
		return runDrive{resolved: types.ResolvedDrive{Drive: d}}
	}
	second := func(name string) runDrive {
		d := kdDriveRow(name, types.DriveBackendHostPath)
		d.AltRunnerID = &alt
		return runDrive{resolved: types.ResolvedDrive{Drive: d}}
	}

	t.Run("V18 boundRunner", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			d    runDrive
			want *uuid.UUID
		}{
			{"a place", kdKept("k", rk, kdNS), &rk},
			{"no place, a disk drive", disk("d", &mac), &mac},
			{"no place, a second place", second("s"), &alt},
			{"neither", kdPlain("p"), nil},
		} {
			if got := tc.d.boundRunner(); !same(got, tc.want) {
				t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("V19 drivesBoundRunner", func(t *testing.T) {
		keptWork := &keptWorkFolder{row: types.UserDrive{Backend: types.DriveBackendDockerVolume}}
		for _, tc := range []struct {
			name   string
			drives []runDrive
			keep   *keptWorkFolder
			want   *uuid.UUID
		}{
			{"one kept drive", []runDrive{kdKept("k", rk, kdNS)}, nil, &rk},
			{"a kept and an unkept drive", []runDrive{kdKept("k", rk, kdNS), kdPlain("p")}, nil, nil},
			{"two kept on different runners", []runDrive{kdKept("a", rk, kdNS), kdKept("b", rk2, kdNS)}, nil, nil},
			{"two kept on one runner in two namespaces", []runDrive{kdKept("a", rk, kdNS), kdKept("b", rk, kdNSOther)}, nil, &rk},
			{"a kept drive and a disk drive", []runDrive{kdKept("k", rk, kdNS), disk("d", &mac)}, nil, nil},
			{"a kept drive and a managed kept work folder", []runDrive{kdKept("k", rk, kdNS)}, keptWork, nil},
			{"no drives", nil, nil, nil},
		} {
			if got := drivesBoundRunner(tc.drives, tc.keep); !same(got, tc.want) {
				t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
			}
		}
		// Two kept in two namespaces of one runner: the run goes to the runner, and the second drive is then refused.
		drives := []runDrive{kdKept("a", rk, kdNS), kdKept("b", rk, kdNSOther)}
		ok, w := kdFold(true, drives, kdCluster(rk, kdNS))
		kdWantRefusal(t, "the second namespace", ok, w, drivePlacedNamespaceMsg("b", kdNSOther))
	})

	t.Run("V20 driveOffItsPlaceMsg", func(t *testing.T) {
		s := &Server{}
		at := drivePlace{runner: &rk, namespace: kdNS}
		diskSentence := driveMacDiskElsewhereMsg("d", macDiskNoName)
		for _, tc := range []struct {
			name   string
			drives []runDrive
			at     drivePlace
			want   string
		}{
			{"a disk drive off a person's runner comes first", []runDrive{kdKept("k", rk, kdNS), disk("d", nil)}, drivePlace{}, diskSentence},
			{"no kept drive", []runDrive{kdPlain("p")}, at, ""},
			{"the first kept drive off its place, in list order", []runDrive{kdKept("a", rk, kdNS), kdKept("b", rk, kdNSOther), kdKept("c", rk2, kdNS)}, at, drivePlacedNamespaceMsg("b", kdNSOther)},
			{"every kept drive at its place", []runDrive{kdKept("a", rk, kdNS), kdKept("b", rk, kdNS)}, at, ""},
		} {
			if got := s.driveOffItsPlaceMsg(context.Background(), tc.drives, tc.at); got != tc.want {
				t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
			}
		}
	})

	t.Run("V21 legacyDrivePlaceRefusal", func(t *testing.T) {
		w := winnerOf("Kept Claim", types.DriveBackendK8sPVCStatic, types.CapabilitySubjectUser, "sub-drive-bob", true)
		boom := errors.New("down")
		if ref := (&Server{}).legacyDrivePlaceRefusal(context.Background(), w.Drive); ref != nil {
			t.Errorf("no store: %+v, want nil", ref)
		}
		srv, st := kdUnitServer(nil)
		st.placesErr = boom
		if ref := srv.legacyDrivePlaceRefusal(context.Background(), w.Drive); ref == nil || !errors.Is(ref.err, boom) {
			t.Errorf("a read error: %+v, want a server error carrying it", ref)
		}
		for _, on := range []bool{true, false} {
			srv, st = kdUnitServer(nil)
			kdPlaceAt(st, w, rk, kdNS)
			st.on = on
			kdRefusalOf(t, fmt.Sprintf("a stored place, switch on=%v", on), srv.legacyDrivePlaceRefusal(context.Background(), w.Drive), drivePlacedLegacyMsg("Kept Claim"))
			if st.siteReads != 0 {
				t.Errorf("the switch was read %d time(s), want never", st.siteReads)
			}
		}
		srv, _ = kdUnitServer(nil)
		if ref := srv.legacyDrivePlaceRefusal(context.Background(), w.Drive); ref != nil {
			t.Errorf("no place: %+v, want nil", ref)
		}
	})

	t.Run("V22 placedNamespace", func(t *testing.T) {
		exec := poolTarget{id: "alpha", executor: "alpha"}
		for _, tc := range []struct {
			name     string
			eligible []poolTarget
			want     string
		}{
			{"no candidates", nil, ""},
			{"one runner in a namespace", []poolTarget{kdCluster(rk, kdNS)}, kdNS},
			{"one runner in its default namespace", []poolTarget{kdCluster(rk, "")}, ""},
			{"two runners", []poolTarget{kdCluster(rk, kdNS), kdCluster(rk2, kdNS)}, ""},
			{"an executor", []poolTarget{exec}, ""},
		} {
			if got := (runPlacement{eligible: tc.eligible}).placedNamespace(); got != tc.want {
				t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
			}
		}
	})
}

// U14: the second place and the disk drive give the targets and mounts they gave before places existed.
func TestKeptDrive_SecondPlaceAndMacDiskUnchanged(t *testing.T) {
	laptop, mac := uuid.New(), uuid.New()

	// Targets: a drive bound to a person's own runner keeps that runner, and the organisation-runner step stands aside.
	own := poolTarget{id: laptop.String(), runnerID: &laptop, ownerKind: types.RunnerOwnerPerson}
	remote := poolTarget{id: "alpha", executor: "alpha"}
	s := &Server{}
	pool := types.RunnerPool{Name: "Mixed", Scope: types.RunnerPoolUser}
	kinds, refusal := s.kindTargets(context.Background(), placementInput{req: &createRunRequest{}, drives: true, driveRunner: &laptop}, pool, []poolTarget{own, remote})
	if refusal != nil || !slices.Equal(ids(kinds[types.PlacementLocal]), []string{laptop.String()}) {
		t.Errorf("a second place: kinds %v, refusal %+v, want the bound runner kept", kinds, refusal)
	}
	if _, _, placed := s.placedDriveKinds(context.Background(), placementInput{drives: true, driveRunner: &laptop}, pool, []poolTarget{own, remote}, kdKindsOf(own, remote)); placed {
		t.Error("the organisation-runner step took a run bound to a person's runner")
	}

	// Mounts.
	ctx := context.Background()
	secondPlace := types.UserDrive{ID: uuid.New(), Name: "Share", Backend: types.DriveBackendHostPath, HostRoot: "/srv/share", HomeTemplate: types.HomeTemplateSub,
		AltBackend: types.DriveBackendHostPath, AltHostRoot: "/srv/dev/work/team", AltRunnerID: &laptop}
	d := runDrive{resolved: types.ResolvedDrive{Drive: secondPlace, HomeName: "alice", ObjectName: "/srv/share/alice", Writable: true}, target: runner.DrivesRoot + "/share"}
	w := httptest.NewRecorder()
	m, ok := s.driveMountFor(ctx, w, d, drivePlace{runner: &laptop})
	if !ok || m.RunnerID == nil || *m.RunnerID != laptop || m.Namespace != "" || m.Backend != types.DriveBackendHostPath || m.ObjectName != "/srv/dev/work/team/alice" {
		t.Errorf("a second place: mount %+v ok %v (%s), want the second place's path bound to the laptop with no namespace", m, ok, w.Body)
	}
	diskDrive := types.UserDrive{ID: uuid.New(), Name: "Notes", Backend: types.DriveBackendMacDisk, OwnerSubject: "alice", HomeRunnerID: &mac}
	d = runDrive{resolved: types.ResolvedDrive{Drive: diskDrive, Writable: true}, target: runner.DrivesRoot + "/notes"}
	w = httptest.NewRecorder()
	m, ok = s.driveMountFor(ctx, w, d, drivePlace{runner: &mac, macOS: true})
	if !ok || m.RunnerID == nil || *m.RunnerID != mac || m.Namespace != "" || m.Backend != types.DriveBackendMacDisk {
		t.Errorf("a disk drive: mount %+v ok %v (%s), want it bound to its Mac with no namespace", m, ok, w.Body)
	}
	if got := d.boundRunner(); got == nil || *got != mac {
		t.Errorf("a disk drive's bound runner = %v, want its Mac", got)
	}
	if got := (runDrive{resolved: types.ResolvedDrive{Drive: secondPlace}}).boundRunner(); got == nil || *got != laptop {
		t.Errorf("a second place's bound runner = %v, want the laptop", got)
	}
}

// ─── the database-backed rig ──────────────────────────────────────────────────

// kdBase is an organisation Kubernetes runner that serves a pool in kdNS, online with caps that say it mounts drives
// in kdNS and kdNSOther, and the switch stored on with its key available.
type kdBase struct {
	*placementEnv
	rk   uuid.UUID
	pool types.RunnerPool
}

func newKdBase(t *testing.T, e *placementEnv, poolCap int) *kdBase {
	t.Helper()
	e.srv.cfg.RunnerTarget = "docker"
	rk := e.orgRunner()
	kdServe(e, rk, kdNS, kdNSOther)
	b := &kdBase{placementEnv: e, rk: rk, pool: kdPool(e, "Cluster", poolCap)}
	kdJoin(e, b.pool, rk, kdNS)
	kdSwitchKey(t, true)
	kdSwitchStored(e, true)
	return b
}

// kdServe connects the runner to the server over loopback, reporting every class and that it mounts drives in namespaces.
func kdServe(e *placementEnv, id uuid.UUID, namespaces ...string) {
	e.t.Helper()
	all := append([]string{"wardyn-runs"}, namespaces...)
	facts := e.runner.runnerFacts[id.String()]
	facts.RunsNamespaces = all
	e.runner.runnerFacts[id.String()] = facts

	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	fake := runnertest.NewFake()
	fake.Support.Classes = []types.ConfinementClass{types.CC1, types.CC2, types.CC3}
	ep := e.srv.runnerEndpoint(id)
	orgSide, runSide := runnerwire.Loopback()
	ep.link.Attach(ctx, orgSide)
	served := runnertest.Serve(ctx, runSide, id.String(), fake)
	support, err := fake.Classes(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	data, err := json.Marshal(runnerwire.Caps{Support: support, Capacity: placement.Capacity{CPUMillisMax: 4000, MemoryMiBMax: 8192}, Version: "test",
		ProxySettings: runnerwire.ProxySettings, ProxyFence: true, FolderPassOnce: true, RunsNamespaces: all, Drives: true})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := served.Peer.Event(ctx, runnerwire.Event{Kind: runnerwire.EventCaps, Data: data}); err != nil {
		e.t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if caps, ok := ep.sub.Caps(); ok && caps.Drives {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatal("the runner's caps never arrived")
		}
	}
}

// kdPool is an organisation pool, running at most poolCap runs at once when that is above 0.
func kdPool(e *placementEnv, name string, poolCap int) types.RunnerPool {
	e.t.Helper()
	if poolCap == 0 {
		return e.createPool(name, types.RunnerPoolOrganization)
	}
	body := fmt.Sprintf(`{"name":%q,"limits":{"background":{"cpu_millis":{"default":500,"cap":4000},`+
		`"memory_mib":{"default":512,"cap":8192},"lifetime":{"default_sec":3600,"max_sec":7200}},"barriers":["CC1","CC2","CC3"],"max_concurrent_runs":%d}}`, name, poolCap)
	w := e.admin(http.MethodPost, "/api/v1/runner-pools", body)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("create pool = %d %s", w.Code, w.Body)
	}
	return decodeJSON[types.RunnerPool](e.t, w)
}

// kdJoin adds runner rn to pool, serving it in ns.
func kdJoin(e *placementEnv, pool types.RunnerPool, rn uuid.UUID, ns string) {
	e.t.Helper()
	body := ""
	if ns != "" {
		body = `{"runs_namespace":"` + ns + `"}`
	}
	if w := e.admin(http.MethodPut, orgRunnerPath(pool.ID, rn), body); w.Code != http.StatusCreated {
		e.t.Fatalf("add the runner to %s in %q = %d %s", pool.Name, ns, w.Code, w.Body)
	}
}

// kdSwitchKey makes the switch's key available or unavailable in this release, and restores it when the test ends.
func kdSwitchKey(t *testing.T, available bool) {
	t.Helper()
	if available {
		withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
		return
	}
	withSiteFeatureHooks(t, nil)
}

// kdSwitchStored stores features.org_runner_drives, leaving the rest of the site config as it is.
func kdSwitchStored(e *placementEnv, on bool) {
	e.t.Helper()
	ctx := context.Background()
	sc, err := e.pg.GetSiteConfig(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	if sc.FeatureSwitches == nil {
		sc.FeatureSwitches = &types.SiteFeatureSwitches{}
	}
	sc.FeatureSwitches.OrgRunnerDrives = &types.OrgRunnerDrivesFeature{Enabled: &on}
	if _, err := e.pg.PutSiteConfig(ctx, sc); err != nil {
		e.t.Fatal(err)
	}
}

// kdStatic stores an administrator's pre-provisioned claim.
func kdStatic(e *placementEnv, name string, team bool) types.UserDrive {
	e.t.Helper()
	d, err := e.pg.UpsertUserDrive(context.Background(), types.UserDrive{Name: name, Backend: types.DriveBackendK8sPVCStatic, HomeTemplate: types.HomeTemplateHash,
		SizeMiB: 10240, Writable: true, Reclaim: types.DriveReclaimRetain, Team: team, CreatedBy: "admin@example.com"}, false)
	if err != nil {
		e.t.Fatalf("store the claim %q: %v", name, err)
	}
	return d
}

// kdPlainDrive stores an administrator's Docker volume, a drive with no place.
func kdPlainDrive(e *placementEnv, name string) types.UserDrive {
	e.t.Helper()
	d, err := e.pg.UpsertUserDrive(context.Background(), types.UserDrive{Name: name, Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash,
		SizeMiB: 10240, Writable: true, Reclaim: types.DriveReclaimRetain, CreatedBy: "admin@example.com"}, false)
	if err != nil {
		e.t.Fatalf("store the drive %q: %v", name, err)
	}
	return d
}

// kdAllocate allocates d to the person, beside the drives already allocated: the replacing writer would take the
// person's earlier allocation away.
func kdAllocate(e *placementEnv, d types.UserDrive) {
	e.t.Helper()
	if _, err := e.pg.AddUserDriveGrant(context.Background(), *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = e.personP }), false); err != nil {
		e.t.Fatalf("allocate %q: %v", d.Name, err)
	}
}

// kdKeep keeps d on runner rn in ns, through the store's writer.
func kdKeep(e *placementEnv, d types.UserDrive, rn uuid.UUID, ns string) {
	e.t.Helper()
	if _, _, err := e.pg.PutDriveRunnerPlace(context.Background(), types.DriveRunnerPlace{DriveID: d.ID, RunnerID: rn, RunsNamespace: ns}); err != nil {
		e.t.Fatalf("keep %q on the runner: %v", d.Name, err)
	}
}

// kdBody is a run request into pool that mounts drives.
func kdBody(pool types.RunnerPool, extra string, drives ...types.UserDrive) string {
	list := make([]string, 0, len(drives))
	for _, d := range drives {
		list = append(list, fmt.Sprintf(`{"drive_id":%q}`, d.ID))
	}
	body := `"runner_pool_id":"` + pool.ID.String() + `","drives":[` + strings.Join(list, ",") + `]`
	if extra != "" {
		body += "," + extra
	}
	return runBody(body)
}

// kdBackgroundBody is a Background run request into pool that mounts drives: the body a pool that sets limits takes.
func kdBackgroundBody(pool types.RunnerPool, drives ...types.UserDrive) string {
	list := make([]string, 0, len(drives))
	for _, d := range drives {
		list = append(list, fmt.Sprintf(`{"drive_id":%q}`, d.ID))
	}
	return strings.Replace(endBody("background", `"runner_pool_id":"`+pool.ID.String()+`"`), `"no_repositories_or_drives":true`,
		`"drives":[`+strings.Join(list, ",")+`]`, 1)
}

// kdPost posts body to a run door as the person and answers its status, reason and sentence.
func kdPost(e *placementEnv, door, body string) (int, string, string) {
	e.t.Helper()
	w := e.call(e.person, http.MethodPost, door, body)
	return w.Code, wireReason(e.t, w), wireError(e.t, w)
}

// kdReason is the unavailable_reason the person's catalogue gives d for pool.
func kdReason(e *placementEnv, pool types.RunnerPool, d types.UserDrive) string {
	e.t.Helper()
	w := e.call(e.person, http.MethodGet, "/api/v1/me/drives?runner_pool_id="+pool.ID.String(), "")
	if w.Code != http.StatusOK {
		e.t.Fatalf("catalogue = %d %s", w.Code, w.Body)
	}
	for _, row := range decodeJSON[client.MeDriveCatalogue](e.t, w).Drives {
		if row.ID == d.ID.String() {
			return row.UnavailableReason
		}
	}
	e.t.Fatalf("the catalogue lists no drive %s: %s", d.ID, w.Body)
	return ""
}

// kdCreateRow is the data of run's run.create audit row, waited for because dispatch writes it; nil when none comes.
func kdCreateRow(e *placementEnv, run uuid.UUID) map[string]any {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, ev := range e.h.audit.snapshot() {
			var data map[string]any
			if ev.Action == "run.create" && ev.RunID != nil && *ev.RunID == run && json.Unmarshal(ev.Data, &data) == nil {
				return data
			}
		}
	}
	return nil
}

// kdRemoteCreates is how many creates a remote executor has been asked for.
func kdRemoteCreates(e *placementEnv) int {
	e.runner.fakeRunner.mu.Lock()
	defer e.runner.fakeRunner.mu.Unlock()
	return len(e.runner.onExecutor)
}

// kdExecutorSpec waits for the n-th create on a remote executor and returns its spec.
func kdExecutorSpec(e *placementEnv, n int) runner.SandboxSpec {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.runner.fakeRunner.mu.Lock()
		have, spec := len(e.runner.onExecutor), e.runner.fakeRunner.lastSpec
		e.runner.fakeRunner.mu.Unlock()
		if have >= n {
			return spec
		}
	}
	e.t.Fatalf("a remote executor was never asked for create %d", n)
	return runner.SandboxSpec{}
}
