// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// moveWallsStore is the move fixture's store with the run's folder walls kept on its row: the record, or the error
// its read answers.
type moveWallsStore struct {
	*moveStore
	rec types.LocalFolderWallsRecord
	err error
}

var _ store.RunLocalFolderWallsStore = (*moveWallsStore)(nil)

func (s *moveWallsStore) KeepRunLocalFolderWalls(context.Context, uuid.UUID, types.LocalFolderWallsRecord) error {
	return nil
}

func (s *moveWallsStore) RunLocalFolderWalls(context.Context, uuid.UUID) (types.LocalFolderWallsRecord, error) {
	return s.rec, s.err
}

var denyRemoteWalls = types.LocalFolderWallsRecord{Walls: &types.LocalFolderRules{DenyRemote: true},
	Layers: map[string]types.LocalFolderWallLayer{wallDenyRemote: {Layer: "boundary"}}}

// onOwnRunner puts the fixture's run on a runner of its owner and keeps walls on the store.
func (f *moveFixture) onOwnRunner(t *testing.T, rec types.LocalFolderWallsRecord) (types.Runner, *moveWallsStore) {
	t.Helper()
	id := f.addRunner(t, f.run.CreatedBy, types.RunnerOwnerPerson, moveCapsAll)
	f.ms.mu.Lock()
	f.ms.run.Placement, f.ms.run.RunnerID, f.ms.run.RunnerPoolExecutor = types.PlacementLocal, &id, ""
	f.ms.mu.Unlock()
	f.run = f.current(t)
	ws := &moveWallsStore{moveStore: f.ms, rec: rec}
	f.srv.cfg.Store = ws
	rn, err := f.ms.GetRunner(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return rn, ws
}

// TestMoveFolderWalls: deny_remote keeps a run on its owner's own runner inside that boundary. The destination's
// stripped policy is the source's in every case here (the walls are not in it), so only the saved record decides.
func TestMoveFolderWalls(t *testing.T) {
	ctx := context.Background()
	f := newMoveFixture(t)
	_, ws := f.onOwnRunner(t, denyRemoteWalls)
	org := moveDest{Placement: types.PlacementRemote}
	laptop := func(owner string, kind types.RunnerOwnerKind) moveDest {
		rn := types.Runner{ID: uuid.New(), Owner: owner, OwnerKind: kind}
		return moveDest{Placement: types.PlacementLocal, RunnerID: &rn.ID, Runner: rn}
	}
	for _, c := range []struct {
		name    string
		rec     types.LocalFolderWallsRecord
		d       moveDest
		refused bool
	}{
		{"deny_remote to the organisation", denyRemoteWalls, org, true},
		{"deny_remote to an organisation runner", denyRemoteWalls, laptop(f.run.CreatedBy, types.RunnerOwnerOrg), true},
		{"deny_remote to another person's runner", denyRemoteWalls, laptop("someone@example.com", types.RunnerOwnerPerson), true},
		{"deny_remote to the owner's other runner", denyRemoteWalls, laptop(f.run.CreatedBy, types.RunnerOwnerPerson), false},
		{"no walls", types.LocalFolderWallsRecord{}, org, false},
		{"other walls only", types.LocalFolderWallsRecord{Walls: &types.LocalFolderRules{DenyPull: true, MaxPushMiB: 5}}, org, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ws.rec = c.rec
			ref, err := f.srv.moveFolderWallsRefusal(ctx, f.run, c.d)
			if err != nil {
				t.Fatal(err)
			}
			if c.refused != (ref != nil) {
				t.Fatalf("refusal = %+v, want refused %v", ref, c.refused)
			}
			if ref != nil && (ref.reason != reasonMoveDestinationRefused || ref.layer != "local_folders" || ref.status != http.StatusForbidden) {
				t.Errorf("refusal = %+v, want 403 move_destination_refused at local_folders", ref)
			}
		})
	}

	// A run that is not on its owner's own runner holds no files the wall keeps there.
	ws.rec = denyRemoteWalls
	elsewhere := f.run
	elsewhere.RunnerID = nil
	if ref, err := f.srv.moveFolderWallsRefusal(ctx, elsewhere, org); err != nil || ref != nil {
		t.Errorf("a run on the organisation's executor: %+v %v, want admitted", ref, err)
	}

	// An unreadable record and an unreadable runner are errors, never admission.
	ws.err = errors.New("store down")
	if ref, err := f.srv.moveFolderWallsRefusal(ctx, f.run, org); err == nil || ref != nil {
		t.Errorf("an unreadable walls record: %+v %v, want an error", ref, err)
	}
	ws.err = nil
	missing := uuid.New()
	gone := f.run
	gone.RunnerID = &missing
	if ref, err := f.srv.moveFolderWallsRefusal(ctx, gone, org); err == nil || ref != nil {
		t.Errorf("an unreadable runner: %+v %v, want an error", ref, err)
	}
}

// TestMoveFolderWalls_AdmissionAndUnreadable: a move of a deny_remote run from its owner's runner to the
// organisation is refused at admission with the layer named and nothing stopped, and an unreadable record refuses it
// too, each with nothing stopped.
func TestMoveFolderWalls_AdmissionAndUnreadable(t *testing.T) {
	f := newMoveFixture(t)
	_, ws := f.onOwnRunner(t, denyRemoteWalls)
	code, body := f.move(t, "org")
	reason, layer := moveAnswer(t, body)
	if code != http.StatusForbidden || reason != reasonMoveDestinationRefused || layer != "local_folders" {
		t.Fatalf("move = %d %s, want 403 move_destination_refused local_folders", code, body)
	}
	f.wantNotStopped(t)

	ws.err = errors.New("store down")
	code, body = f.move(t, "org")
	if reason, _ := moveAnswer(t, body); code != http.StatusServiceUnavailable || reason != reasonMovePolicyUnreadable {
		t.Fatalf("an unreadable record: %d %s, want 503 %s", code, body, reasonMovePolicyUnreadable)
	}
	f.wantNotStopped(t)
}

// moveSiteDenied reports whether the organisation's machine-kind denials refuse a container on a personal runner for
// the run as d places it, judged as the destination judgement does (moveDestRun, denialSiteOf, LocalEligibility).
func moveSiteDenied(t *testing.T, f *siteFixture, run types.AgentRun, d moveDest, denials []types.MachineKindDenial) bool {
	t.Helper()
	p := placement.LocalPlan{Spec: runner.SandboxSpec{Image: "alpine"}, Trust: types.RunnerTrustPersonal, MachineKindDenials: denials}
	if err := f.srv.denialSiteOf(context.Background(), f.st.sc, moveDestRun(run, d, ""), &p); err != nil {
		t.Fatal(err)
	}
	_, ref := placement.LocalEligibility(p)
	return ref != nil && ref.Field == "machine_kind"
}

// TestMoveDestSite: the destination's site is its pool's, and the run's own site never stands in for it.
func TestMoveDestSite(t *testing.T) {
	ctx := context.Background()
	f := newSiteFixture(t)
	sitesOn(t, f)
	officePool, mine := &f.officePool.ID, &f.mine.ID
	at := func(pool *uuid.UUID) moveDest { return moveDest{Placement: types.PlacementLocal, PoolID: pool} }

	got, err := f.srv.moveDestSite(ctx, f.st.sc, at(officePool))
	if err != nil || got == nil || *got != f.office.ID {
		t.Fatalf("a pool at the office = %v %v, want %s", got, err, f.office.ID)
	}
	delete(f.st.poolSites, f.officePool.ID)
	if got, err := f.srv.moveDestSite(ctx, f.st.sc, at(officePool)); err != nil || got != nil {
		t.Errorf("a pool at no site = %v %v, want none", got, err)
	}
	reads := f.st.siteReads
	if got, err := f.srv.moveDestSite(ctx, f.st.sc, moveDest{Placement: types.PlacementRemote}); err != nil || got != nil || f.st.siteReads != reads {
		t.Errorf("a destination with no pool = %v %v with %d reads, want none and no read", got, err, f.st.siteReads-reads)
	}
	f.st.poolSiteErr = errors.New("sites unreadable")
	if _, err := f.srv.moveDestSite(ctx, f.st.sc, at(mine)); err == nil {
		t.Error("an unreadable pool site was read as none")
	}
	f.st.poolSiteErr = nil
	sitesStored(f, false)
	if got, err := f.srv.moveDestSite(ctx, f.st.sc, at(mine)); err != nil || got != nil {
		t.Errorf("with sites off = %v %v, want none", got, err)
	}
}

// TestMoveDestSite_DenialsFollowTheDestination: a denial keyed to one site refuses a container moved from no site
// into a pool at it, and does not refuse one moved from that site into a pool at none or at another site.
func TestMoveDestSite_DenialsFollowTheDestination(t *testing.T) {
	f := newSiteFixture(t)
	sitesOn(t, f)
	denials := []types.MachineKindDenial{{Trust: types.RunnerTrustPersonal, MachineKind: types.MachineContainer, SiteID: f.office.ID.String()}}
	atOffice, atBranch := f.office.ID, f.branch.ID

	unassigned := types.AgentRun{ID: uuid.New()}
	if !moveSiteDenied(t, f, unassigned, moveDest{Placement: types.PlacementLocal, SiteID: &atOffice}, denials) {
		t.Error("a run from no site into a pool at the denying site was admitted")
	}
	if moveSiteDenied(t, f, unassigned, moveDest{Placement: types.PlacementLocal}, denials) {
		t.Error("a run into a destination at no site was refused by a rule keyed to the office")
	}
	denying := types.AgentRun{ID: uuid.New(), SiteID: &atOffice}
	if moveSiteDenied(t, f, denying, moveDest{Placement: types.PlacementLocal}, denials) {
		t.Error("a run from the denying site into a destination at no site was refused by its source's site")
	}
	if moveSiteDenied(t, f, denying, moveDest{Placement: types.PlacementLocal, SiteID: &atBranch}, denials) {
		t.Error("a run from the denying site into a pool at another site was refused by its source's site")
	}
	if !moveSiteDenied(t, f, denying, moveDest{Placement: types.PlacementLocal, SiteID: &atOffice}, denials) {
		t.Error("a run into a pool at the denying site was admitted")
	}
}

// TestMoveDestSite_ReassignedBetweenAdmissionAndCommit: the destination resolved again at commit reads the pool's
// site as it is then, so a denial that holds only at the new site refuses the commit's judgement, and moving the pool
// off the denying site admits it.
func TestMoveDestSite_ReassignedBetweenAdmissionAndCommit(t *testing.T) {
	ctx := context.Background()
	f := newSiteFixture(t)
	sitesOn(t, f)
	denials := []types.MachineKindDenial{{Trust: types.RunnerTrustPersonal, MachineKind: types.MachineContainer, SiteID: f.branch.ID.String()}}
	run := types.AgentRun{ID: uuid.New()}
	dest := moveDest{Placement: types.PlacementLocal, PoolID: &f.officePool.ID}

	var err error
	if dest.SiteID, err = f.srv.moveDestSite(ctx, f.st.sc, dest); err != nil || dest.SiteID == nil || *dest.SiteID != f.office.ID {
		t.Fatalf("at admission = %v %v, want the office", dest.SiteID, err)
	}
	if moveSiteDenied(t, f, run, dest, denials) {
		t.Fatal("at admission the destination was refused by a rule keyed to another site")
	}
	f.st.poolSites[f.officePool.ID] = f.branch.ID
	if dest.SiteID, err = f.srv.moveDestSite(ctx, f.st.sc, dest); err != nil || dest.SiteID == nil || *dest.SiteID != f.branch.ID {
		t.Fatalf("at commit = %v %v, want the branch", dest.SiteID, err)
	}
	if !moveSiteDenied(t, f, run, dest, denials) {
		t.Error("at commit the pool at the denying site was admitted")
	}
}

// TestMoveDestHeld: a pool destination holds only while its pool still lists the exact runner or executor the move
// prepared for, and the answer carries the revision it was read at.
func TestMoveDestHeld(t *testing.T) {
	ctx := context.Background()
	f := newSiteFixture(t)
	pool := f.officePool
	a, b := uuid.New(), uuid.New()
	rows := func(row store.RunnerPoolCatalogueRow) {
		row.Pool = pool
		f.st.rows = []store.RunnerPoolCatalogueRow{row}
	}
	runnerDest := moveDest{Placement: types.PlacementLocal, RunnerID: &a, PoolID: &pool.ID, PoolRevision: pool.Revision}
	execDest := moveDest{Placement: types.PlacementRemote, Executor: "kind-a", PoolID: &pool.ID, PoolRevision: pool.Revision}
	for _, c := range []struct {
		name string
		row  store.RunnerPoolCatalogueRow
		d    moveDest
		want bool
	}{
		{"own runner unchanged", store.RunnerPoolCatalogueRow{OwnRunnerIDs: []uuid.UUID{a, b}}, runnerDest, true},
		{"organisation runner unchanged", store.RunnerPoolCatalogueRow{OrgRunnerIDs: []string{a.String()}}, runnerDest, true},
		{"runner replaced by another", store.RunnerPoolCatalogueRow{OwnRunnerIDs: []uuid.UUID{b}}, runnerDest, false},
		{"runner removed", store.RunnerPoolCatalogueRow{}, runnerDest, false},
		{"executor unchanged", store.RunnerPoolCatalogueRow{ExecutorIDs: []string{"kind-b", "kind-a"}}, execDest, true},
		{"executor replaced by another", store.RunnerPoolCatalogueRow{ExecutorIDs: []string{"kind-b"}}, execDest, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rows(c.row)
			rev, held, err := f.srv.moveDestHeld(ctx, "owner@example.com", c.d)
			if err != nil || held != c.want || rev != pool.Revision {
				t.Fatalf("held = %v at revision %d, err %v; want %v at %d", held, rev, err, c.want, pool.Revision)
			}
			if c.want {
				// The pool moved to another site keeps its members and raises its revision: not the revision judged.
				stale := c.d
				stale.PoolRevision--
				if end := (&moveExec{s: f.srv, run: types.AgentRun{CreatedBy: "owner@example.com"}, dest: stale}).destPoolChanged(ctx); end == nil {
					t.Fatal("a pool at another revision than the one judged was held")
				}
			}
			x := &moveExec{s: f.srv, run: types.AgentRun{CreatedBy: "owner@example.com"}, dest: c.d}
			end := x.destPoolChanged(ctx)
			if c.want != (end == nil) || (end != nil && (end.state != types.MoveFailed || end.reason != reasonMovePolicyChanged)) {
				t.Fatalf("destPoolChanged = %+v, want nil %v, else failed move_policy_changed", end, c.want)
			}
		})
	}

	// A pool the owner may no longer see, and a destination that names none.
	f.st.rows = nil
	if _, held, err := f.srv.moveDestHeld(ctx, "owner@example.com", runnerDest); err != nil || held {
		t.Errorf("a pool gone from the catalogue: held %v %v, want not held", held, err)
	}
	if _, held, err := f.srv.moveDestHeld(ctx, "owner@example.com", moveDest{Placement: types.PlacementRemote}); err != nil || !held {
		t.Errorf("a destination with no pool: held %v %v, want held", held, err)
	}
}

// movePoolStore is the move fixture's store with a pool catalogue, as the move's destination resolution reads it.
type movePoolStore struct {
	*moveStore
	store.RunnerPoolStore
	pmu  sync.Mutex
	rows []store.RunnerPoolCatalogueRow
}

var _ store.RunnerPoolStore = (*movePoolStore)(nil)

func (s *movePoolStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return slices.Clone(s.rows), nil
}

// ListRunnerPoolMembers is the catalogue row's executors as members, as the run's pool membership check reads them.
func (s *movePoolStore) ListRunnerPoolMembers(_ context.Context, id uuid.UUID) ([]types.RunnerPoolMember, error) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	var out []types.RunnerPoolMember
	for _, row := range s.rows {
		if row.Pool.ID == id {
			for _, e := range row.ExecutorIDs {
				out = append(out, types.RunnerPoolMember{PoolID: id, RemoteRunnerID: e})
			}
		}
	}
	return out, nil
}

// reassign raises the pool's revision, as moving it to another site does, and leaves its members as they were.
func (s *movePoolStore) reassign() {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	s.rows[0].Pool.Revision++
}

// TestMovePoolReassignedBeforeImport: a pool destination whose pool is reassigned after the move was judged, with the
// same member, is not sent the run's files: the move fails as a changed judgement with no importer call and the
// source still the run's. The control, with the pool as judged, is not failed for it.
func TestMovePoolReassignedBeforeImport(t *testing.T) {
	for _, reassigned := range []bool{true, false} {
		f := newMoveFixture(t)
		pool := types.RunnerPool{ID: uuid.New(), Name: "Dest", Scope: types.RunnerPoolOrganization, State: types.RunnerPoolActive, Revision: 3}
		ps := &movePoolStore{moveStore: f.ms, rows: []store.RunnerPoolCatalogueRow{{Pool: pool, ExecutorIDs: []string{f.srv.cfg.Runner.Name()}}}}
		f.srv.cfg.Store = ps
		if reassigned {
			f.fk.onStop = ps.reassign
		}
		f.move(t, "pool:"+pool.ID.String())
		mv := f.only(t)
		failedAsChanged := mv.State == types.MoveFailed && mv.Failure == reasonMovePolicyChanged
		if failedAsChanged != reassigned {
			t.Fatalf("reassigned %v: row = %s %q, want failed move_policy_changed only when reassigned", reassigned, mv.State, mv.Failure)
		}
		if reassigned && f.mr.importCount() != 0 {
			t.Fatalf("a reassigned pool's destination was sent the files: %d importer calls", f.mr.importCount())
		}
	}
}
