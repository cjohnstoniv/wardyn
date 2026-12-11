// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The edges of a run whose drive is kept on an organisation runner, against a real Postgres: a GPU run, a move, a kept
// work folder, a drive homed at a site, a waiting run, runner reports that are old or missing, a member who holds no
// allocation, two registrations on one namespace, a revoked runner and a rename. Each answer must be the runner and
// namespace the place names, or a refusal that creates nothing. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
// The cases that admit a run need the placement gate's kept-drive arm (internal/placement/enforce.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/hostcapacity"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// keNS is the runs namespace the kept drives of these tests name.
const keNS = "team-a"

// keKept is a deployment with one organisation pool holding one organisation runner in namespace keNS and the remote-hosted
// executor alpha, the runner reporting that it mounts kept drives there, and one administrator's claim kept on that
// runner and allocated to the first person, with the switch on.
type keKept struct {
	*queueEnv
	cpool   types.RunnerPool
	cluster uuid.UUID
	drive   types.UserDrive
}

// keNew is a keKept whose pool runs at most poolMax runs at once.
func keNew(t *testing.T, poolMax int) *keKept {
	t.Helper()
	withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives, featureOrgSites))
	e := &keKept{queueEnv: newQueueEnv(t)}
	e.srv.cfg.RunnerTarget = "docker"
	e.keSite(func(sc *types.SiteConfig) { keSwitches(sc, false, true) })
	e.cpool = e.kePool("Cluster", poolMax)
	e.cluster = e.keRunner(e.cpool)
	e.drive = e.keDrive("Cluster share", e.personP)
	e.kePlace(e.drive, e.cluster)
	return e
}

// keSwitches sets the two switches the edges read: organisation sites and drives kept on organisation runners.
func keSwitches(sc *types.SiteConfig, sites, drives bool) {
	sc.Runners = &types.RunnerSettings{Enabled: true}
	sc.FeatureSwitches = &types.SiteFeatureSwitches{OrgSites: &types.OrgSitesFeature{Enabled: &sites},
		OrgRunnerDrives: &types.OrgRunnerDrivesFeature{Enabled: &drives}}
}

// keSite reads the stored site config, lets mut change it and stores it.
func (e *keKept) keSite(mut func(*types.SiteConfig)) {
	e.t.Helper()
	sc, err := e.pg.GetSiteConfig(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	mut(&sc)
	if _, err := e.pg.PutSiteConfig(context.Background(), sc); err != nil {
		e.t.Fatal(err)
	}
}

// kePool is an organisation pool that runs at most max runs at once, with the executor alpha.
func (e *keKept) kePool(name string, max int) types.RunnerPool {
	e.t.Helper()
	body := fmt.Sprintf(`{"name":%q,"limits":{"background":{"cpu_millis":{"default":500,"cap":4000},`+
		`"memory_mib":{"default":512,"cap":8192},"lifetime":{"default_sec":3600,"max_sec":7200}},"barriers":["CC1","CC2","CC3"],"max_concurrent_runs":%d}}`, name, max)
	w := e.admin(http.MethodPost, "/api/v1/runner-pools", body)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("create pool = %d %s", w.Code, w.Body)
	}
	p := decodeJSON[types.RunnerPool](e.t, w)
	e.addExecutors(p.ID, "alpha")
	return e.reread(p)
}

// keRunner is a claimed organisation runner that serves pool in namespace keNS, is online, and has reported that it mounts
// drives kept on it there.
func (e *keKept) keRunner(pool types.RunnerPool) uuid.UUID {
	e.t.Helper()
	id := e.orgRunner()
	if w := e.admin(http.MethodPut, orgRunnerPath(pool.ID, id), `{"runs_namespace":"`+keNS+`"}`); w.Code != http.StatusCreated {
		e.t.Fatalf("add the runner to %s = %d %s", pool.Name, w.Code, w.Body)
	}
	facts := e.runner.runnerFacts[id.String()]
	facts.RunsNamespaces = []string{keNS}
	e.runner.runnerFacts[id.String()] = facts
	e.stream(id, types.CC1, types.CC2, types.CC3)
	e.keCaps(id, true, keNS)
	return id
}

// keCaps makes runner id's last caps event say whether it mounts kept drives, and the runs namespaces it serves.
func (e *keKept) keCaps(id uuid.UUID, drives bool, namespaces ...string) {
	e.t.Helper()
	caps := laptopCaps(types.CC1, types.CC2, types.CC3)
	caps.Drives, caps.RunsNamespaces = drives, namespaces
	e.srv.runnerEndpoint(id).sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: mustJSON(caps)})
}

// keDrive is an administrator's pre-provisioned claim allocated to subject. It has no place yet.
func (e *keKept) keDrive(name, subject string) types.UserDrive {
	e.t.Helper()
	ctx := context.Background()
	d, err := e.pg.UpsertUserDrive(ctx, *driveFixture(func(d *types.UserDrive) {
		d.Name, d.Backend, d.HomeTemplate, d.SizeMiB, d.Writable, d.CreatedBy = name, types.DriveBackendK8sPVCStatic, types.HomeTemplateHash, 0, true, "admin@example.com"
	}), false)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pg.AddUserDriveGrant(ctx, *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = subject }), true); err != nil {
		e.t.Fatal(err)
	}
	return d
}

// keVolume is a drive of the deployment's own substrate (a Docker volume), allocated to subject when it is not empty.
func (e *keKept) keVolume(name, subject string) types.UserDrive {
	e.t.Helper()
	ctx := context.Background()
	d, err := e.pg.UpsertUserDrive(ctx, *driveFixture(func(d *types.UserDrive) { d.Name, d.CreatedBy = name, "admin@example.com" }), false)
	if err != nil {
		e.t.Fatal(err)
	}
	if subject != "" {
		if _, err := e.pg.AddUserDriveGrant(ctx, *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = subject }), true); err != nil {
			e.t.Fatal(err)
		}
	}
	return d
}

// kePlace keeps d on runner id in namespace keNS.
func (e *keKept) kePlace(d types.UserDrive, id uuid.UUID) {
	e.t.Helper()
	if _, _, err := e.pg.PutDriveRunnerPlace(context.Background(), types.DriveRunnerPlace{DriveID: d.ID, RunnerID: id, RunsNamespace: keNS}); err != nil {
		e.t.Fatal(err)
	}
}

// keBody is a background launch of the kept drive into pool, with extra request fields.
func (e *keKept) keBody(pool types.RunnerPool, extra string) string {
	return memberDriveLaunch(pool, e.drive, extra)
}

// keSandboxes is how many sandboxes the deployment's runner was asked to create, on any target.
func (e *keKept) keSandboxes() int {
	e.runner.fakeRunner.mu.Lock()
	defer e.runner.fakeRunner.mu.Unlock()
	return e.runner.fakeRunner.createCalls + len(e.runner.onExecutor)
}

// keRuns is how many runs the first person has.
func (e *keKept) keRuns() int {
	return e.count(`SELECT count(*) FROM agent_runs WHERE created_by = $1`, e.personP)
}

// keRefused fails unless w is the 422 reason, with sentence msg when it is not empty.
func (e *keKept) keRefused(what string, w *httptest.ResponseRecorder, reason, msg string) {
	e.t.Helper()
	if w.Code != http.StatusUnprocessableEntity || wireReason(e.t, w) != reason || (msg != "" && wireError(e.t, w) != msg) {
		e.t.Fatalf("%s = %d %s, want 422 %s %q", what, w.Code, w.Body, reason, msg)
	}
}

// A GPU run whose drive is kept on an organisation runner keeps that runner alone, though the pool has GPU executors
// that the GPU rule would otherwise narrow it to: the remote-hosted kind and the pool's other runners are dropped, and
// no refusal is made. Without a kept drive the same pool narrows to its GPU executor.
func TestKeptDrive_GPURunStaysOnItsRunner(t *testing.T) {
	kept, other := uuid.New(), uuid.New()
	kind := func(id uuid.UUID) poolTarget {
		return poolTarget{id: id.String(), runnerID: &id, ownerKind: types.RunnerOwnerOrg, runsNamespace: keNS,
			facts: runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3}}}
	}
	gpu := poolTarget{id: "alpha", executor: "alpha", facts: runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3},
		GPU: map[types.ConfinementClass][]types.GPUKind{types.CC1: {types.GPUNvidia}}}}
	targets := []poolTarget{kind(kept), kind(other), gpu}
	pool := types.RunnerPool{Name: "GPU pool"}
	req := &createRunRequest{GPU: string(types.GPUNvidia)}
	s := &Server{}

	kinds, refusal := s.kindTargets(context.Background(), placementInput{req: req, drives: true, driveRunner: &kept}, pool, targets)
	if refusal != nil {
		t.Fatalf("a GPU run with a drive kept on its runner is refused: %+v", refusal)
	}
	if len(kinds) != 1 || len(kinds[types.PlacementLocal]) != 1 || kinds[types.PlacementLocal][0].id != kept.String() {
		t.Fatalf("eligible kinds = %+v, want the kept runner alone", kinds)
	}

	kinds, refusal = s.kindTargets(context.Background(), placementInput{req: req}, pool, targets)
	if refusal != nil || len(kinds[types.PlacementLocal]) != 0 || len(kinds[types.PlacementRemote]) != 1 {
		t.Fatalf("the same pool for a GPU run with no kept drive = %+v, %+v; want the GPU executor alone", kinds, refusal)
	}
}

// A kept drive's run is never moved: to another runner, to the organisation's executors, nor to a runner of the run's
// owner, each answer names the drive layer and the move stops nothing, copies nothing and creates nothing.
func TestKeptDrive_MoveNeverLeavesItsRunner(t *testing.T) {
	kept, other := uuid.New(), uuid.New()
	mount := types.DriveMount{DriveName: "Cluster share", Backend: types.DriveBackendK8sPVCStatic, Target: "/home/agent/drives/cluster-share",
		RunnerID: &kept, Namespace: keNS}
	rec := runSandboxSpecRecord{Drives: []types.DriveMount{mount}}
	onKept := moveDest{Placement: types.PlacementLocal, RunnerID: &kept}
	onOther := moveDest{Placement: types.PlacementLocal, RunnerID: &other}
	executor := moveDest{Placement: types.PlacementRemote}
	keptRun := types.AgentRun{RunnerID: &kept}

	if got, ref := moveDestDrives(rec, keptRun, onKept, "docker"); ref != nil || len(got) != 1 {
		t.Fatalf("a move onto its own runner = %+v, %+v; the control must re-attach the drive", got, ref)
	}
	caps := runner.Capabilities{ConfinementClasses: []types.ConfinementClass{types.CC1}}
	for name, d := range map[string]moveDest{"another runner": onOther, "an executor": executor} {
		for _, readOnly := range []bool{false, true} {
			rec := rec
			rec.Drives = []types.DriveMount{mount}
			rec.Drives[0].ReadOnly = readOnly
			if got, ref := moveDestDrives(rec, keptRun, d, "docker"); ref == nil || ref.layer != "drive" || ref.reason != reasonMoveDestinationRefused || len(got) != 0 {
				t.Errorf("to %s (read only %v) = %+v, %+v; want a drive-layer refusal", name, readOnly, got, ref)
			}
			if ref := moveRecordRefusal(rec, keptRun, d, caps, "docker"); ref == nil || ref.layer != "drive" {
				t.Errorf("moveRecordRefusal to %s (read only %v) = %+v, want layer drive", name, readOnly, ref)
			}
		}
	}

	f := newMoveFixture(t)
	f.record(t, runSandboxSpecRecord{Image: "ghcr.io/example/agent:1", ConfinementClass: types.CC1, Interactive: true, Drives: []types.DriveMount{mount}})
	code, body := f.move(t, "org")
	reason, layer := moveAnswer(t, body)
	if code != http.StatusForbidden || reason != reasonMoveDestinationRefused || layer != "drive" {
		t.Fatalf("a move to the organisation's executors = %d %s, want 403 %s layer drive", code, body, reasonMoveDestinationRefused)
	}
	f.wantNotStopped(t)
	// The same run, asked to move onto another runner of its owner's, through the same door: refused the same way,
	// before anything is stopped, copied or created.
	own := f.addRunner(t, f.run.CreatedBy, types.RunnerOwnerPerson, moveCapsAll)
	code, body = f.move(t, "runner:"+own.String())
	reason, layer = moveAnswer(t, body)
	if code != http.StatusForbidden || reason != reasonMoveDestinationRefused || layer != "drive" {
		t.Fatalf("a move onto another runner = %d %s, want 403 %s layer drive", code, body, reasonMoveDestinationRefused)
	}
	f.wantNotStopped(t)
	f.mr.mu.Lock()
	creates := f.mr.createCalls
	f.mr.mu.Unlock()
	if creates != 0 {
		t.Errorf("the refused moves asked the runner for %d sandbox(es), want none", creates)
	}
	moves, _ := f.ms.ListRunMoves(context.Background(), f.run.ID)
	if len(moves) != 2 {
		t.Fatalf("the refusals left %d move row(s), want one for each door call", len(moves))
	}
	for _, mv := range moves {
		if mv.State != types.MoveRefused || mv.Failure != reasonMoveDestinationRefused {
			t.Errorf("move row = %s %q, want refused %q", mv.State, mv.Failure, reasonMoveDestinationRefused)
		}
	}
}

// A run that keeps its work folder on a managed volume is not held to the kept drive's runner, so placement may put it on
// the pool's executor: create and preflight then refuse the drive with the sentence for a drive off its place, and nothing
// is created.
func TestKeptDrive_KeptWorkFolderRefused(t *testing.T) {
	e := keNew(t, 50)
	e.srv.cfg.Runner = &keepPoolRunner{e.runner}
	e.keSite(func(sc *types.SiteConfig) { sc.WorkspaceProviders = keepSite(true, true, 3, 0).WorkspaceProviders })
	body := memberDriveLaunch(e.cpool, e.drive, `"keep_work_folder":true`)
	want := drivePlacedElsewhereMsg(e.drive.Name)
	for _, door := range []string{"/api/v1/runs/preflight", "/api/v1/runs"} {
		e.keRefused(door, e.call(e.person, http.MethodPost, door, body), string(authz.ReasonDriveNotInPool), want)
	}
	if n, runs := e.keSandboxes(), e.keRuns(); n != 0 || runs != 0 {
		t.Errorf("a refused launch asked for %d sandbox(es) and left %d run(s)", n, runs)
	}
}

// A kept drive homed at a site whose default pool does not hold its runner is not moved by that site: with no pool named
// the run goes where the drive is kept, in the pool the deployment defaults to that holds the runner, and the site is not
// the reason for the pool. A drive with no place homed at the same site still goes to the site's pool.
func TestKeptDrive_HomeSiteNeverMovesIt(t *testing.T) {
	e := keNew(t, 50)
	office := e.sitePool("Office", "beta", 5)
	e.orgDefaults(`{"pool_id":"` + e.cpool.ID.String() + `"}`)
	site, plain := e.orgSiteAt("Leeds office", office)
	// orgSiteAt allocates by replacing the person's allocation, so the kept drive is allocated again beside it.
	if _, err := e.pg.AddUserDriveGrant(context.Background(), *grantFixture(e.drive.ID, func(g *types.UserDriveGrant) { g.Subject = e.personP }), true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pg.SetDriveSite(context.Background(), e.drive.ID, site.ID); err != nil {
		t.Fatal(err)
	}
	e.keSite(func(sc *types.SiteConfig) { keSwitches(sc, true, true) })

	assertAdmittedAtSite(t, "a drive with no place", e.run(e.driveLaunch(plain).ID), office, site)

	run := e.run(e.driveLaunch(e.drive).ID)
	if run.RunnerID == nil || *run.RunnerID != e.cluster || run.Placement != types.PlacementLocal {
		t.Fatalf("the kept drive's run is placed %s on runner %v, want local on %s", run.Placement, run.RunnerID, e.cluster)
	}
	if run.RunnerPoolID == nil || *run.RunnerPoolID != e.cpool.ID || run.RunnerPoolSelection == types.RunnerPoolSelectedSite {
		t.Errorf("the kept drive's run is in pool %v chosen as %s, want the pool that holds its runner, not the site's default", run.RunnerPoolID, run.RunnerPoolSelection)
	}
}

// A run waiting for room in the pool starts on the runner its drive is kept on, in that namespace, or is refused when
// that runner left the pool while it waited. It is never started on the pool's executor.
func TestKeptDrive_WaitingRunStartsOnlyOnItsRunner(t *testing.T) {
	for _, withdrawn := range []bool{false, true} {
		t.Run(fmt.Sprintf("runner withdrawn while it waited=%v", withdrawn), func(t *testing.T) {
			e := keNew(t, 1)
			occupant := e.occupy(e.cpool)
			w := e.call(e.person, http.MethodPost, "/api/v1/runs", e.keBody(e.cpool, ""))
			var queued queuedLaunchAnswer
			if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil || w.Code != http.StatusCreated || queued.State != types.RunQueued {
				t.Fatalf("launch into the full pool = %d %.300s; want 201 QUEUED", w.Code, w.Body.String())
			}
			if withdrawn {
				if w := e.admin(http.MethodDelete, orgRunnerPath(e.cpool.ID, e.cluster), ""); w.Code != http.StatusNoContent {
					t.Fatalf("remove the runner from the pool = %d %s", w.Code, w.Body)
				}
			}
			e.free(occupant)
			if withdrawn {
				e.eventually("the waiting run to fail", func() bool { return e.run(queued.ID).State == types.RunFailed })
				r := e.run(queued.ID)
				if r.SPIFFEID != "" || !strings.Contains(r.StatusDetail, string(authz.ReasonDriveNotInPool)) {
					t.Errorf("the run is %s %q minted=%v; want FAILED naming drive_not_in_pool with nothing minted", r.State, r.StatusDetail, r.SPIFFEID != "")
				}
			} else {
				r := e.waitStarted(queued.ID)
				if r.State == types.RunFailed || r.Placement != types.PlacementLocal || r.RunnerID == nil || *r.RunnerID != e.cluster {
					t.Fatalf("the run is %s %q placed %s on runner %v; want started on %s", r.State, r.StatusDetail, r.Placement, r.RunnerID, e.cluster)
				}
				spec := e.specFor(queued.ID)
				if len(spec.Drives) != 1 || spec.Drives[0].RunnerID == nil || *spec.Drives[0].RunnerID != e.cluster || spec.Drives[0].Namespace != keNS || spec.Namespace != keNS {
					t.Errorf("the dispatched spec mounts %+v in namespace %q, want the kept drive on %s in %s", spec.Drives, spec.Namespace, e.cluster, keNS)
				}
			}
			if calls := e.runner.executorCalls(); len(calls) != 0 {
				t.Errorf("the run was created on executor(s) %v, want none", calls)
			}
		})
	}
}

// A waiting run whose kept drive's runner left the pool ends even when an earlier refusal than the drive's own would
// answer its placement: the runner was the pool's last member, so the pool offers no target at all, or the launch asks
// for the local kind and only a remote-hosted executor is left. It ends with that earlier refusal before anything is
// minted or created. While it waits its row names the runner the launch was placed on; the promotion binds it to none
// and clears that preference, so the ended row names no runner.
func TestKeptDrive_WithdrawnRunnerEndsTheWaitingRun(t *testing.T) {
	for _, tc := range []struct {
		name, extra, detail string
		lastMember          bool
	}{
		{name: "the runner was the pool's last member", lastMember: true, detail: "queue: runner_pool_no_eligible_member"},
		{name: "the launch asks for the local kind", extra: `"placement":"local"`, detail: "queue: runner_pool_member_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := keNew(t, 1)
			if tc.lastMember {
				if w := e.admin(http.MethodDelete, "/api/v1/runner-pools/"+e.cpool.ID.String()+"/remote-runners/alpha", ""); w.Code != http.StatusNoContent {
					t.Fatalf("remove the executor from the pool = %d %s", w.Code, w.Body)
				}
			}
			occupant := e.occupy(e.cpool)
			w := e.call(e.person, http.MethodPost, "/api/v1/runs", e.keBody(e.cpool, tc.extra))
			var queued queuedLaunchAnswer
			if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil || w.Code != http.StatusCreated || queued.State != types.RunQueued {
				t.Fatalf("launch into the full pool = %d %.300s; want 201 QUEUED", w.Code, w.Body.String())
			}
			if r := e.run(queued.ID); r.RunnerID == nil || *r.RunnerID != e.cluster {
				t.Fatalf("the waiting run is placed on runner %v, want the kept drive's runner %s", r.RunnerID, e.cluster)
			}
			sandboxes := e.keSandboxes()
			if w := e.admin(http.MethodDelete, orgRunnerPath(e.cpool.ID, e.cluster), ""); w.Code != http.StatusNoContent {
				t.Fatalf("remove the runner from the pool = %d %s", w.Code, w.Body)
			}
			e.free(occupant)
			e.eventually("the waiting run to fail", func() bool { return e.run(queued.ID).State == types.RunFailed })
			if r := e.run(queued.ID); r.SPIFFEID != "" || r.StatusDetail != tc.detail || r.RunnerID != nil {
				t.Errorf("the run is %s %q on runner %v minted=%v; want FAILED %q on no runner, nothing minted", r.State, r.StatusDetail, r.RunnerID, r.SPIFFEID != "", tc.detail)
			}
			if n := e.keSandboxes(); n != sandboxes {
				t.Errorf("%d sandbox(es) asked, want %d", n, sandboxes)
			}
			if calls := e.runner.executorCalls(); len(calls) != 0 {
				t.Errorf("the run was created on executor(s) %v, want none", calls)
			}
		})
	}
}

// A waiting run promoted with no runner because its kept drive's runner had left the pool, whose runner is back in
// the pool but drained by the time its start replays the launch, is never started on that runner: the runner it was
// placed on while it queued was not a place its promotion took, so it gets no drained runner's exemption there.
func TestKeptDrive_WithdrawnRunnerBackButDrainedIsNotUsed(t *testing.T) {
	e := keNew(t, 1)
	ctx := context.Background()
	var restored atomic.Bool
	restoreErr := make(chan error, 1)
	// Installed before the launch, so nothing running reads the field while it is written.
	e.srv.queueRace = func(point string) {
		if point != queueRaceStartAfterPrecheck || !restored.CompareAndSwap(false, true) {
			return
		}
		_, _, _, err := e.pg.AddOrgRunnerToPool(ctx, e.cpool.ID, e.cluster, federation.OrgURLSHA256(poolTestOrgURL), keNS)
		if err == nil {
			_, _, err = e.pg.DrainRunner(ctx, e.cluster, types.RunnerDrain{CreatedBy: "admin", CreatedAt: time.Now().UTC(), Reason: "upgrade"})
		}
		restoreErr <- err
	}
	occupant := e.occupy(e.cpool)
	w := e.call(e.person, http.MethodPost, "/api/v1/runs", e.keBody(e.cpool, ""))
	var queued queuedLaunchAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil || w.Code != http.StatusCreated || queued.State != types.RunQueued {
		t.Fatalf("launch into the full pool = %d %.300s; want 201 QUEUED", w.Code, w.Body.String())
	}
	if r := e.run(queued.ID); r.RunnerID == nil || *r.RunnerID != e.cluster {
		t.Fatalf("the waiting run is placed on runner %v, want the kept drive's runner %s", r.RunnerID, e.cluster)
	}
	sandboxes := e.keSandboxes()
	if w := e.admin(http.MethodDelete, orgRunnerPath(e.cpool.ID, e.cluster), ""); w.Code != http.StatusNoContent {
		t.Fatalf("remove the runner from the pool = %d %s", w.Code, w.Body)
	}
	e.free(occupant)
	select {
	case err := <-restoreErr:
		if err != nil {
			t.Fatalf("put the runner back in the pool and drain it: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the withdrawn run's start")
	}
	e.eventually("the start to finish", func() bool { return e.run(queued.ID).State != types.RunPending })
	if r := e.run(queued.ID); r.SPIFFEID != "" || (r.RunnerID != nil && *r.RunnerID == e.cluster) {
		t.Errorf("the run is %s %q on runner %v minted=%v; want it neither started nor placed on the drained runner", r.State, r.StatusDetail, r.RunnerID, r.SPIFFEID != "")
	}
	if n := e.keSandboxes(); n != sandboxes {
		t.Errorf("%d sandbox(es) asked, want %d", n, sandboxes)
	}
}

// A waiting run whose kept drive's runner left the pool is still held by the host's capacity as any run is: while the
// host is full it keeps its place, and only once the host has room is it promoted and ended, with nothing minted. The
// guard is installed once, before the launch, and only its memory sample changes while the server runs.
func TestKeptDrive_WithdrawnRunnerStillWaitsForTheHost(t *testing.T) {
	e := keNew(t, 1)
	const floorMiB = 1 << 20
	availMiB := &atomic.Int64{}
	availMiB.Store(2 * floorMiB)
	e.srv.cfg.HostCapacity = hostcapacity.New(hostcapacity.Limits{MinAvailableMiB: floorMiB}, func() (int, float64, error) {
		return int(availMiB.Load()), 0, nil
	})
	occupant := e.occupy(e.cpool)
	w := e.call(e.person, http.MethodPost, "/api/v1/runs", e.keBody(e.cpool, ""))
	var queued queuedLaunchAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &queued); err != nil || w.Code != http.StatusCreated || queued.State != types.RunQueued {
		t.Fatalf("launch into the full pool = %d %.300s; want 201 QUEUED", w.Code, w.Body.String())
	}
	if w := e.admin(http.MethodDelete, orgRunnerPath(e.cpool.ID, e.cluster), ""); w.Code != http.StatusNoContent {
		t.Fatalf("remove the runner from the pool = %d %s", w.Code, w.Body)
	}
	availMiB.Store(100)
	e.free(occupant)
	e.sweep()
	if r := e.run(queued.ID); r.State != types.RunQueued {
		t.Fatalf("a promotion while the host is full moved the withdrawn run to %s %q; want it QUEUED", r.State, r.StatusDetail)
	}
	availMiB.Store(2 * floorMiB)
	e.sweep()
	e.eventually("the waiting run to fail", func() bool { return e.run(queued.ID).State == types.RunFailed })
	if r := e.run(queued.ID); r.SPIFFEID != "" {
		t.Errorf("the withdrawn run was minted for: %s %q", r.State, r.StatusDetail)
	}
}

// keWithdrawStore answers the runner and pool member reads keptRunnerWithdrawn makes, and fails every read of the
// runner switch.
type keWithdrawStore struct {
	PG         store.PG
	runner     types.Runner
	runnerErr  error
	members    []types.RunnerPoolMember
	membersErr error
}

func (s keWithdrawStore) GetRunner(context.Context, uuid.UUID) (types.Runner, error) {
	return s.runner, s.runnerErr
}

func (s keWithdrawStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, s.membersErr
}

func (s keWithdrawStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, errors.New("site config unreadable")
}

// A waiting run is taken as withdrawn from its kept drive's runner only when the pool's member rows, read now, no
// longer list that organisation runner. A runner still listed waits as any other run, whatever its namespace and
// although the runner switch cannot be read; a person's runner, a runner that is gone and a launch with no such drive
// are not judged; a read that fails keeps the run's place.
func TestKeptDrive_WithdrawnOnlyByTheMemberRows(t *testing.T) {
	kept, other := uuid.New(), uuid.New()
	org := types.Runner{ID: kept, OwnerKind: types.RunnerOwnerOrg}
	member := func(id uuid.UUID, ns string) types.RunnerPoolMember {
		return types.RunnerPoolMember{Kind: types.RunnerKindSelfHosted, RunnerID: &id, RunsNamespace: ns}
	}
	executor := types.RunnerPoolMember{Kind: types.RunnerKindRemoteHosted, RemoteRunnerID: "alpha"}
	launch := queuedLaunch{Drives: true, DriveRunner: &kept}
	for _, tc := range []struct {
		name    string
		st      keWithdrawStore
		launch  queuedLaunch
		gone    bool
		wantErr bool
	}{
		{name: "still a member, the runner switch unreadable", st: keWithdrawStore{runner: org, members: []types.RunnerPoolMember{member(kept, keNS), executor}}, launch: launch},
		{name: "still a member in another namespace", st: keWithdrawStore{runner: org, members: []types.RunnerPoolMember{member(kept, "wardyn-runs")}}, launch: launch},
		{name: "no longer a member, an executor and another runner left", st: keWithdrawStore{runner: org, members: []types.RunnerPoolMember{member(other, keNS), executor}}, launch: launch, gone: true},
		{name: "no longer a member, no member left", st: keWithdrawStore{runner: org}, launch: launch, gone: true},
		{name: "the member rows cannot be read", st: keWithdrawStore{runner: org, membersErr: errors.New("database down")}, launch: launch, wantErr: true},
		{name: "the runner cannot be read", st: keWithdrawStore{runnerErr: errors.New("database down")}, launch: launch, wantErr: true},
		{name: "the runner is gone", st: keWithdrawStore{runnerErr: store.ErrNotFound}, launch: launch},
		{name: "a person's runner", st: keWithdrawStore{runner: types.Runner{ID: kept, OwnerKind: types.RunnerOwnerPerson}}, launch: launch},
		{name: "a launch with no drive", st: keWithdrawStore{runner: org}, launch: queuedLaunch{DriveRunner: &kept}},
		{name: "a launch whose folders are bound to a runner", st: keWithdrawStore{runner: org}, launch: queuedLaunch{Drives: true, DriveRunner: &kept, MountRunner: &other}},
	} {
		s := &Server{cfg: Config{Store: overPG(tc.st)}}
		gone, err := s.keptRunnerWithdrawn(context.Background(), uuid.New(), tc.launch)
		if gone != tc.gone || (err != nil) != tc.wantErr {
			t.Errorf("%s: withdrawn = %v, %v; want %v, error %v", tc.name, gone, err, tc.gone, tc.wantErr)
		}
	}
}

// keCountedReads is keWithdrawStore counting its runner and member reads.
type keCountedReads struct {
	keWithdrawStore
	runnerReads, memberReads *atomic.Int64
}

func (s keCountedReads) GetRunner(ctx context.Context, id uuid.UUID) (types.Runner, error) {
	s.runnerReads.Add(1)
	return s.keWithdrawStore.GetRunner(ctx, id)
}

func (s keCountedReads) ListRunnerPoolMembers(ctx context.Context, id uuid.UUID) ([]types.RunnerPoolMember, error) {
	s.memberReads.Add(1)
	return s.keWithdrawStore.ListRunnerPoolMembers(ctx, id)
}

// Within one judging the withdrawal check reads each runner once and each pool's members once, whatever the number of
// waiting runs that name them; outside a judging every check reads again.
func TestKeptDrive_WithdrawnReadsOncePerJudging(t *testing.T) {
	kept, second := uuid.New(), uuid.New()
	st := keCountedReads{keWithdrawStore: keWithdrawStore{runner: types.Runner{ID: kept, OwnerKind: types.RunnerOwnerOrg}},
		runnerReads: &atomic.Int64{}, memberReads: &atomic.Int64{}}
	s := &Server{cfg: Config{Store: overPG(st)}}
	poolA, poolB := uuid.New(), uuid.New()
	check := func(ctx context.Context, pool, rid uuid.UUID) {
		t.Helper()
		if _, err := s.keptRunnerWithdrawn(ctx, pool, queuedLaunch{Drives: true, DriveRunner: &rid}); err != nil {
			t.Fatal(err)
		}
	}
	judging := withQueueJudging(context.Background())
	for range 3 {
		check(judging, poolA, kept)
	}
	check(judging, poolA, second)
	check(judging, poolB, kept)
	if r, m := st.runnerReads.Load(), st.memberReads.Load(); r != 2 || m != 2 {
		t.Errorf("one judging read runners %d and member lists %d times, want 2 and 2 (one per runner, one per pool)", r, m)
	}
	for range 3 {
		check(context.Background(), poolA, kept)
	}
	if r, m := st.runnerReads.Load(), st.memberReads.Load(); r != 5 || m != 5 {
		t.Errorf("outside a judging the reads are %d and %d, want 5 and 5 (every check reads)", r, m)
	}
}

// A runner whose caps are unknown, that do not carry the drives flag, or that list no such namespace is never sent a
// kept drive's run: create answers placement_capability and asks no sandbox of any target. The same runner reporting
// the drives and the namespace takes the run.
func TestKeptDrive_RunnerCapsUnknownOrOld(t *testing.T) {
	e := keNew(t, 50)
	body := e.keBody(e.cpool, "")

	run, code, why := e.launchStored(body)
	if code != http.StatusCreated || run.RunnerID == nil || *run.RunnerID != e.cluster {
		t.Fatalf("control: a runner that reports the drives = %d %s, runner %v; want a run on %s", code, why, run.RunnerID, e.cluster)
	}
	e.specFor(run.ID)
	sandboxes, runs := e.keSandboxes(), e.keRuns()

	for _, tc := range []struct {
		name string
		set  func()
	}{
		{"the drives flag is false", func() { e.keCaps(e.cluster, false, keNS) }},
		{"the namespace is not listed", func() { e.keCaps(e.cluster, true, "wardyn-runs") }},
		{"no namespace is listed", func() { e.keCaps(e.cluster, true) }},
		{"the caps are unknown", func() {
			e.srv.runnerStreams.subsMu.Lock()
			delete(e.srv.runnerStreams.subs, e.cluster)
			e.srv.runnerStreams.subsMu.Unlock()
		}},
	} {
		tc.set()
		e.keRefused(tc.name, e.call(e.person, http.MethodPost, "/api/v1/runs", body), string(placement.ReasonPlacementCapability), "")
		if n, r := e.keSandboxes(), e.keRuns(); n != sandboxes || r != runs {
			t.Errorf("%s: %d sandbox(es) asked and %d run(s) made, want %d and %d", tc.name, n, r, sandboxes, runs)
		}
	}
}

// A member whose allocations do not include the kept drive, whether they hold none or hold another drive, is refused as
// for any drive that does not exist for them, in the same words, and the refusal names neither the runner nor the
// namespace.
func TestKeptDrive_UnallocatedMemberCannotAttach(t *testing.T) {
	e := keNew(t, 50)
	twin := e.keVolume("Twin share", "")
	body := func(d types.UserDrive) string {
		return memberDriveLaunch(e.cpool, d, "")
	}
	other := e.keVolume("Other team share", e.otherP)
	for _, held := range []string{"no allocation", "an allocation of another drive"} {
		if held != "no allocation" {
			if _, err := e.pg.UpsertUserDriveGrant(context.Background(), *grantFixture(other.ID, func(g *types.UserDriveGrant) { g.Subject = e.otherP }), true); err != nil {
				t.Fatal(err)
			}
		}
		for _, door := range []string{"/api/v1/runs/preflight", "/api/v1/runs"} {
			kept := e.call(e.other, http.MethodPost, door, body(e.drive))
			base := e.call(e.other, http.MethodPost, door, body(twin))
			e.keRefused(held+" at "+door, kept, string(authz.ReasonDriveNotFound), driveNotFoundMsg(e.drive.ID.String()))
			e.keRefused("the drive with no place, "+held+" at "+door, base, string(authz.ReasonDriveNotFound), driveNotFoundMsg(twin.ID.String()))
			if swapped := strings.ReplaceAll(kept.Body.String(), e.drive.ID.String(), twin.ID.String()); swapped != base.Body.String() {
				t.Errorf("%s at %s: %s differs from the answer for a drive with no place: %s", held, door, kept.Body, base.Body)
			}
			if s := kept.Body.String(); strings.Contains(s, e.cluster.String()) || strings.Contains(s, keNS) {
				t.Errorf("%s at %s names the place: %s", held, door, s)
			}
		}
	}
	if n := e.count(`SELECT count(*) FROM agent_runs WHERE created_by = $1`, e.otherP); n != 0 || e.keSandboxes() != 0 {
		t.Errorf("a refused member left %d run(s) and %d sandbox(es)", n, e.keSandboxes())
	}
	places, err := e.pg.DriveRunnerPlaces(context.Background(), []uuid.UUID{e.drive.ID})
	if err != nil || places[e.drive.ID].RunnerID != e.cluster || places[e.drive.ID].RunsNamespace != keNS {
		t.Errorf("the place after the refusals = %+v, %v; want it unchanged", places, err)
	}
}

// Two registrations serve namespace keNS, one in each of two pools, and the drive is kept on the first. A run in the
// second pool is refused at create and at preflight, though that runner serves the same namespace and mounts drives
// there, and a spec dispatched to the second runner, or to no runner, is refused before any sandbox is asked for.
func TestKeptDrive_SecondRegistrationOnTheSameNamespaceNeverMountsIt(t *testing.T) {
	e := keNew(t, 50)
	second := e.kePool("Second", 50)
	other := e.keRunner(second)
	body := e.keBody(second, "")
	want := drivePlacedNotInPoolMsg(second.Name)
	for _, door := range []string{"/api/v1/runs/preflight", "/api/v1/runs"} {
		e.keRefused(door, e.call(e.person, http.MethodPost, door, body), string(authz.ReasonDriveNotInPool), want)
	}
	if n, runs := e.keSandboxes(), e.keRuns(); n != 0 || runs != 0 {
		t.Errorf("a refused launch asked for %d sandbox(es) and left %d run(s)", n, runs)
	}

	spec := runner.SandboxSpec{Namespace: keNS, Drives: []types.DriveMount{{DriveName: e.drive.Name, Backend: types.DriveBackendK8sPVCStatic,
		RunnerID: &e.cluster, Namespace: keNS}}}
	for name, run := range map[string]types.AgentRun{
		"the second runner": {ID: uuid.New(), Placement: types.PlacementLocal, RunnerID: &other},
		"no runner":         {ID: uuid.New(), Placement: types.PlacementRemote},
	} {
		if _, err := e.srv.createSandboxAtTarget(context.Background(), run, spec); !errors.Is(err, runner.ErrExecutorUnavailable) {
			t.Errorf("a spec dispatched to %s = %v, want ErrExecutorUnavailable", name, err)
		}
	}
	if err := placedDriveTargetErr(types.AgentRun{RunnerID: &other}, spec); !errors.Is(err, runner.ErrExecutorUnavailable) {
		t.Errorf("placedDriveTargetErr for the second runner = %v, want ErrExecutorUnavailable", err)
	}
	if err := placedDriveTargetErr(types.AgentRun{RunnerID: &e.cluster}, spec); err != nil {
		t.Errorf("placedDriveTargetErr for the kept runner = %v, want none", err)
	}
	if n := e.keSandboxes(); n != 0 {
		t.Errorf("%d sandbox(es) were asked for", n)
	}
}

// A place does not outlive its runner's standing as a way to reach another runner: once the runner is revoked, create is
// refused and asks no sandbox of any target, the run is not sent to the pool's executor, and the place is still listed
// for the administrator to remove.
func TestKeptDrive_RunnerRevokedAfterThePlace(t *testing.T) {
	e := keNew(t, 50)
	if _, err := e.pg.RevokeRunner(context.Background(), e.cluster, time.Now(), "admin", ""); err != nil {
		t.Fatal(err)
	}
	// The runner stays online, so only the revoke can be the cause: a revoked runner is no candidate of its pool, and
	// the drive's runner is then one the pool does not have.
	if !e.online[e.cluster] {
		t.Fatal("the revoked runner must still be online, or the refusal could be its being offline")
	}
	want := drivePlacedNotInPoolMsg(e.cpool.Name)
	for _, door := range []string{"/api/v1/runs/preflight", "/api/v1/runs"} {
		e.keRefused(door+" for a revoked runner's drive", e.call(e.person, http.MethodPost, door, e.keBody(e.cpool, "")), string(authz.ReasonDriveNotInPool), want)
	}
	if n, runs := e.keSandboxes(), e.keRuns(); n != 0 || runs != 0 {
		t.Errorf("a refused launch asked for %d sandbox(es) and left %d run(s)", n, runs)
	}
	places, err := e.pg.DriveRunnerPlaces(context.Background(), []uuid.UUID{e.drive.ID})
	if err != nil || len(places) != 1 || places[e.drive.ID].RunnerID != e.cluster || places[e.drive.ID].RunsNamespace != keNS {
		t.Errorf("places after the revoke = %+v, %v; want the one place still listed", places, err)
	}
}

// A rename of a kept, allocated drive follows its object scheme. On the id scheme the claim's name carries the drive's id,
// so the rename is a plain 200 and the next run mounts the same claim. On the slug scheme the claim's name carries the
// drive's name, so the rename is refused without the confirmation, and with it the place is unchanged and the next run
// mounts the claim of the new name: a rename cannot keep the original claim.
func TestKeptDrive_RenameByObjectScheme(t *testing.T) {
	const renamed = "Renamed share"
	put := func(e *keKept, query string) *httptest.ResponseRecorder {
		return e.admin(http.MethodPut, "/api/v1/drives/"+e.drive.ID.String()+query,
			`{"name":"`+renamed+`","backend":"k8s_pvc_static","home_template":"hash","writable":true}`)
	}
	for _, scheme := range []types.DriveObjectScheme{types.DriveObjectSchemeID, types.DriveObjectSchemeSlug} {
		t.Run(string(scheme), func(t *testing.T) {
			e := keNew(t, 50)
			e.srv.cfg.RunnerTarget = "k8s" // the drive's backend is a Kubernetes one, which the write checks against the deployment
			if scheme == types.DriveObjectSchemeSlug {
				if _, err := e.pool.Exec(context.Background(), `UPDATE user_drives SET object_scheme = 'slug', name_slug = $2 WHERE id = $1`,
					e.drive.ID, types.DriveSlug(e.drive.Name)); err != nil {
					t.Fatal(err)
				}
			}
			launch := func(what string) types.DriveMount {
				t.Helper()
				run, code, why := e.launchStored(e.keBody(e.cpool, ""))
				if code != http.StatusCreated || run.RunnerID == nil || *run.RunnerID != e.cluster {
					t.Fatalf("%s = %d %s, runner %v; want a run on %s", what, code, why, run.RunnerID, e.cluster)
				}
				spec := e.specFor(run.ID)
				if len(spec.Drives) != 1 {
					t.Fatalf("%s mounts %+v, want the one kept drive", what, spec.Drives)
				}
				e.exec(`UPDATE agent_runs SET state = 'COMPLETED', ended_at = now() WHERE id = $1`, run.ID)
				return spec.Drives[0]
			}
			before := launch("the run before the rename")
			if before.RunnerID == nil || *before.RunnerID != e.cluster || before.Namespace != keNS {
				t.Fatalf("the mount before the rename = %+v, want the kept drive on %s in %s", before, e.cluster, keNS)
			}
			named := func(name string) string {
				return types.DriveObjectName(types.UserDrive{ID: e.drive.ID, Name: name, Backend: types.DriveBackendK8sPVCStatic, ObjectScheme: scheme}, before.HomeName)
			}
			if before.ObjectName != named(e.drive.Name) {
				t.Fatalf("the mount's claim is %q, want %q", before.ObjectName, named(e.drive.Name))
			}

			if scheme == types.DriveObjectSchemeSlug {
				w := put(e, "")
				if w.Code != http.StatusConflict || wireReason(t, w) != reasonUserDriveRehomeInvalid {
					t.Fatalf("a rename without the confirmation = %d %s, want 409 %s", w.Code, w.Body, reasonUserDriveRehomeInvalid)
				}
				if got := e.keName(); got != e.drive.Name {
					t.Fatalf("the refused rename left the name %q", got)
				}
				if w := put(e, "?confirm=rehome"); w.Code != http.StatusOK {
					t.Fatalf("the confirmed rename = %d %s, want 200", w.Code, w.Body)
				}
			} else if w := put(e, ""); w.Code != http.StatusOK {
				t.Fatalf("a rename on the id scheme = %d %s, want 200 with no confirmation", w.Code, w.Body)
			}
			if got := e.keName(); got != renamed {
				t.Fatalf("the drive is named %q after the rename, want %q", got, renamed)
			}
			places, err := e.pg.DriveRunnerPlaces(context.Background(), []uuid.UUID{e.drive.ID})
			if err != nil || len(places) != 1 || places[e.drive.ID].RunnerID != e.cluster || places[e.drive.ID].RunsNamespace != keNS {
				t.Fatalf("places after the rename = %+v, %v; want the place unchanged", places, err)
			}

			after := launch("the run after the rename")
			if after.RunnerID == nil || *after.RunnerID != e.cluster || after.Namespace != keNS {
				t.Errorf("the mount after the rename = %+v, want the kept drive on %s in %s", after, e.cluster, keNS)
			}
			if want := named(renamed); after.ObjectName != want {
				t.Errorf("the mount's claim after the rename is %q, want %q", after.ObjectName, want)
			}
			if same := after.ObjectName == before.ObjectName; same != (scheme == types.DriveObjectSchemeID) {
				t.Errorf("claim before %q and after %q: same = %v on the %s scheme", before.ObjectName, after.ObjectName, same, scheme)
			}
		})
	}
}

// keName is the kept drive's stored name.
func (e *keKept) keName() string {
	e.t.Helper()
	var name string
	if err := e.pool.QueryRow(context.Background(), `SELECT name FROM user_drives WHERE id = $1`, e.drive.ID).Scan(&name); err != nil {
		e.t.Fatal(err)
	}
	return name
}
