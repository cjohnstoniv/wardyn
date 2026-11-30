// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The join tests of a drive kept on an organisation runner. Every half is on one head here, so these drive the switch,
// the place, a preflight, a create and a drain through the real routes against a real Postgres (guarded by
// WARDYN_TEST_PG, skipped cleanly when unset, must PASS when set), and the switch's key is the release's own: no hook
// makes it available.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// kjRig is one organisation Kubernetes runner that serves a pool in kdNS, online with caps that say it mounts drives, one
// pre-provisioned claim allocated to the person, and the switch at its default: off.
type kjRig struct {
	*queueEnv
	rk      uuid.UUID
	cluster types.RunnerPool
	drive   types.UserDrive
}

func kjNewRig(t *testing.T, poolCap int) *kjRig {
	t.Helper()
	q := newQueueEnv(t)
	e := q.placementEnv
	e.srv.cfg.RunnerTarget = "docker"
	rk := e.orgRunner()
	kdServe(e, rk, kdNS, kdNSOther)
	pool := kdPool(e, "Cluster", poolCap)
	kdJoin(e, pool, rk, kdNS)
	d := kdStatic(e, "Kept Claim", false)
	kdAllocate(e, d)
	return &kjRig{queueEnv: q, rk: rk, cluster: pool, drive: d}
}

// switchTo writes features.org_runner_drives through PUT /site-config as the super admin.
func (r *kjRig) switchTo(on bool) {
	r.t.Helper()
	body := fmt.Sprintf(`{"features":{"org_runner_drives":{"enabled":%t}}}`, on)
	if w := r.admin(http.MethodPut, "/api/v1/site-config", body); w.Code != http.StatusOK {
		r.t.Fatalf("PUT /site-config %s = %d %s", body, w.Code, w.Body)
	}
}

// put keeps the drive on the runner in kdNS, as the super admin, after a clean warm window.
func (r *kjRig) put() *httptest.ResponseRecorder {
	r.t.Helper()
	gaWarm(r.t, r.srv)
	body := fmt.Sprintf(`{"old_servers_stopped":true,"runner_id":%q,"runs_namespace":%q}`, r.rk, kdNS)
	return r.admin(http.MethodPut, "/api/v1/drives/"+r.drive.ID.String()+"/place", body)
}

func (r *kjRig) mustPut() {
	r.t.Helper()
	if w := r.put(); w.Code != http.StatusOK {
		r.t.Fatalf("PUT place = %d %s, want 200", w.Code, w.Body)
	}
}

func (r *kjRig) del() *httptest.ResponseRecorder {
	r.t.Helper()
	return r.admin(http.MethodDelete, "/api/v1/drives/"+r.drive.ID.String()+"/place", "")
}

// body is a Background run request into the pool that mounts the claim.
func (r *kjRig) body() string { return kdBackgroundBody(r.cluster, r.drive) }

// kjWantMount fails unless the last create on the deployment's runner mounted the claim on the kept runner in kdNS.
func kjWantMount(t *testing.T, r *kjRig) {
	t.Helper()
	r.runner.fakeRunner.mu.Lock()
	spec := r.runner.fakeRunner.lastSpec
	r.runner.fakeRunner.mu.Unlock()
	if len(spec.Drives) != 1 || spec.Drives[0].RunnerID == nil || *spec.Drives[0].RunnerID != r.rk || spec.Drives[0].Namespace != kdNS {
		t.Errorf("the created sandbox mounts %+v, want the claim on the kept runner %s in %s", spec.Drives, r.rk, kdNS)
	}
}

// Place, preflight, create and remove, through the routes with the switch turned on through PUT /site-config.
func TestKeptDrive_PlaceThenRun(t *testing.T) {
	r := kjNewRig(t, 0)
	r.switchTo(true)
	r.mustPut()

	if w := r.call(r.person, http.MethodPost, kdPreview, r.body()); w.Code != http.StatusOK {
		t.Fatalf("preflight = %d %s, want it green", w.Code, w.Body)
	}
	run, code, refused := r.launchStored(r.body())
	if code != http.StatusCreated || run.RunnerID == nil || *run.RunnerID != r.rk || run.Placement != types.PlacementLocal {
		t.Fatalf("create = %d %s, run on %v (%s), want the kept runner %s", code, refused, run.RunnerID, run.Placement, r.rk)
	}
	spec := r.dispatchedSpec(run.ID)
	if len(spec.Drives) != 1 || spec.Drives[0].RunnerID == nil || *spec.Drives[0].RunnerID != r.rk || spec.Drives[0].Namespace != kdNS || spec.Namespace != kdNS {
		t.Errorf("dispatched drives %+v in namespace %q, want the claim on the kept runner in %s", spec.Drives, spec.Namespace, kdNS)
	}
	if remote := kdRemoteCreates(r.placementEnv); remote != 0 {
		t.Errorf("the remote executor was asked to create %d time(s), want never", remote)
	}

	if w := r.del(); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE place = %d %s, want 204", w.Code, w.Body)
	}
	creates := r.runner.creates()
	again, code, msg := r.launchStored(r.body())
	if code == http.StatusCreated && again.RunnerID != nil && *again.RunnerID == r.rk {
		t.Errorf("a create with the place removed went to the kept runner again, want the base's answer")
	}
	if strings.Contains(msg, "kept on an organisation runner") {
		t.Errorf("a create with the place removed answered %d %q, want the base's answer for a drive with no place", code, msg)
	}
	if code != http.StatusCreated && r.runner.creates() != creates {
		t.Errorf("the refused create reached a runner: %d create(s), want %d", r.runner.creates(), creates)
	}
}

// A place holds while the switch is off: a create is refused, a place write is refused 403, a delete still works; with
// the switch on again the kept drive goes to its runner.
func TestKeptDrive_SwitchOffHoldsThePlace(t *testing.T) {
	r := kjNewRig(t, 0)
	r.switchTo(true)
	r.mustPut()

	r.switchTo(false)
	creates := r.runner.creates()
	code, reason, msg := kdPost(r.placementEnv, kdCreate, r.body())
	if code != http.StatusUnprocessableEntity || reason != string(authz.ReasonDriveNotInPool) || msg != drivePlacedOffMsg("Kept Claim") {
		t.Errorf("create with the switch off = %d %s %q, want 422 %s %q", code, reason, msg, authz.ReasonDriveNotInPool, drivePlacedOffMsg("Kept Claim"))
	}
	if w := r.put(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "org_runner_drives_off") {
		t.Errorf("PUT place with the switch off = %d %s, want 403 org_runner_drives_off", w.Code, w.Body)
	}
	if n := r.runner.creates(); n != creates {
		t.Errorf("the refusals reached a runner: %d create(s), want %d", n, creates)
	}

	r.switchTo(true)
	run, code, refused := r.launchStored(r.body())
	if code != http.StatusCreated || run.RunnerID == nil || *run.RunnerID != r.rk {
		t.Fatalf("create with the place kept and the switch on again = %d %s, run on %v, want the kept runner %s", code, refused, run.RunnerID, r.rk)
	}
	r.dispatchedSpec(run.ID)
	kjWantMount(t, r)

	r.switchTo(false)
	if w := r.del(); w.Code != http.StatusNoContent {
		t.Errorf("DELETE place with the switch off = %d %s, want 204", w.Code, w.Body)
	}
}

// A drained runner takes nothing, so a kept drive on it mounts nowhere until it is undrained: a create and a preflight
// answer runner_draining and reach no runner, a run queued before the drain waits and starts nowhere else, and after
// the undrain the kept runner takes the next create.
func TestKeptDrive_DrainedRunnerTakesNothing(t *testing.T) {
	r := kjNewRig(t, 2)
	r.switchTo(true)
	r.mustPut()

	o1, o2 := r.occupy(r.cluster), r.occupy(r.cluster)
	w := r.call(r.person, http.MethodPost, kdCreate, r.body())
	queued := decodeJSON[queuedLaunchAnswer](t, w)
	if w.Code != http.StatusCreated || queued.State != types.RunQueued {
		t.Fatalf("a launch into a full pool = %d %s, want it queued", w.Code, w.Body)
	}

	r.drainRunnerAs(nil, r.rk, "node pool upgrade")
	r.free(o1)
	r.free(o2)
	r.sweep()
	creates := r.runner.creates()

	want := placement.ReasonRunnerDraining
	for _, door := range []string{kdCreate, kdPreview} {
		code, reason, msg := kdPost(r.placementEnv, door, r.body())
		if code != want.Status() || reason != string(want) {
			t.Errorf("%s with the kept runner drained = %d %s %q, want %d %s", door, code, reason, msg, want.Status(), want)
		}
	}
	if n := r.runner.creates(); n != creates {
		t.Errorf("the drained runner's refusals reached a runner: %d create(s), want %d", n, creates)
	}
	if remote := kdRemoteCreates(r.placementEnv); remote != 0 {
		t.Errorf("a remote executor was asked to create %d time(s), want never", remote)
	}
	if got := r.run(queued.ID); got.State != types.RunQueued || r.queueRows(queued.ID) != 1 {
		t.Errorf("the run queued before the drain is %s with %d queue row(s) after a sweep, want it waiting", got.State, r.queueRows(queued.ID))
	}
	if n := r.count(`SELECT count(*) FROM agent_runs WHERE created_by = $1`, r.personP); n != 1 {
		t.Errorf("%d run(s) of the person, want only the queued one", n)
	}

	if w := r.admin(http.MethodDelete, drainPath(r.rk), ""); w.Code != http.StatusOK {
		t.Fatalf("undrain = %d %s, want 200", w.Code, w.Body)
	}
	r.sweep()
	if got := r.waitStarted(queued.ID); got.RunnerID == nil || *got.RunnerID != r.rk {
		t.Errorf("the queued run started on %v after the undrain, want the kept runner %s", got.RunnerID, r.rk)
	}
	next, code, refused := r.launchStored(r.body())
	if code != http.StatusCreated || next.RunnerID == nil || *next.RunnerID != r.rk {
		t.Fatalf("create after the undrain = %d %s, run on %v, want the kept runner %s", code, refused, next.RunnerID, r.rk)
	}
	r.eventually("both runs to be created on the kept runner", func() bool { return r.runner.creates() >= creates+2 })
	kjWantMount(t, r)
}
