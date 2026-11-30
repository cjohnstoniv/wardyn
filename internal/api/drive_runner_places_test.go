// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The place routes, a drive write's rule about a kept drive, and the admin preview of one, against in-memory stores.
// None of these runs in parallel: each swaps the registered switches.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dpPlaces is the place half of the store double: a map with the store's own refusal (judge) run inside the write,
// as the real one judges the pair under its locks. readErr fails every read, putErr the write.
type dpPlaces struct {
	places  map[uuid.UUID]types.DriveRunnerPlace
	judge   func(types.DriveRunnerPlace) error
	readErr error
	putErr  error
}

var _ store.DriveRunnerPlaceStore = (*dpPlaces)(nil)

func (p *dpPlaces) PutDriveRunnerPlace(_ context.Context, in types.DriveRunnerPlace) (types.DriveRunnerPlace, *types.DriveRunnerPlace, error) {
	if p.putErr != nil {
		return types.DriveRunnerPlace{}, nil, p.putErr
	}
	if p.judge != nil {
		if err := p.judge(in); err != nil {
			return types.DriveRunnerPlace{}, nil, err
		}
	}
	var prev *types.DriveRunnerPlace
	if old, ok := p.places[in.DriveID]; ok {
		prev = &old
	}
	in.PlacedAt = time.Now().UTC()
	p.places[in.DriveID] = in
	return in, prev, nil
}

func (p *dpPlaces) DeleteDriveRunnerPlace(_ context.Context, id uuid.UUID) (*types.DriveRunnerPlace, error) {
	old, ok := p.places[id]
	if !ok {
		return nil, nil
	}
	delete(p.places, id)
	return &old, nil
}

func (p *dpPlaces) DriveRunnerPlaces(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]types.DriveRunnerPlace, error) {
	if p.readErr != nil {
		return nil, p.readErr
	}
	out := map[uuid.UUID]types.DriveRunnerPlace{}
	for id, place := range p.places {
		if ids == nil || slices.Contains(ids, id) {
			out[id] = place
		}
	}
	return out, nil
}

// dpStore is the drive CRUD double with runners and places.
type dpStore struct {
	*driveCRUDStore
	*dpPlaces
	store.RunnerStore
	runners map[uuid.UUID]types.Runner
}

func (s *dpStore) GetRunner(_ context.Context, id uuid.UUID) (types.Runner, error) {
	rn, ok := s.runners[id]
	if !ok {
		return types.Runner{}, store.ErrNotFound
	}
	return rn, nil
}

// dpFixture is a super admin's server with the switch on, one organisation drive on k8s_pvc_static and one claimed
// organisation cluster runner.
type dpFixture struct {
	st     *dpStore
	srv    *Server
	audit  *recRecorder
	drive  types.UserDrive
	runner types.Runner
}

func dpNewFixture(t *testing.T, switchOn bool) *dpFixture {
	t.Helper()
	if switchOn {
		withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
	} else {
		withSiteFeatureHooks(t, nil)
	}
	crud := newDriveCRUDStore()
	on := switchOn
	crud.site.FeatureSwitches = &types.SiteFeatureSwitches{OrgRunnerDrives: &types.OrgRunnerDrivesFeature{Enabled: &on}}
	f := &dpFixture{
		drive:  types.UserDrive{ID: uuid.New(), Name: "team-claim", Backend: types.DriveBackendK8sPVCStatic, HomeTemplate: types.HomeTemplateHash},
		runner: types.Runner{ID: uuid.New(), OwnerKind: types.RunnerOwnerOrg, TrustClass: types.RunnerTrustOrgCluster, State: types.RunnerClaimed},
		audit:  &recRecorder{},
	}
	crud.drives[f.drive.ID] = f.drive
	f.st = &dpStore{driveCRUDStore: crud, dpPlaces: &dpPlaces{places: map[uuid.UUID]types.DriveRunnerPlace{}},
		runners: map[uuid.UUID]types.Runner{f.runner.ID: f.runner}}
	f.st.judge = func(p types.DriveRunnerPlace) error {
		d, ok := f.st.drives[p.DriveID]
		rn, okRunner := f.st.runners[p.RunnerID]
		if !ok || !okRunner {
			return store.ErrNotFound
		}
		if err := types.ValidateDriveRunnerPlace(d, rn); err != nil {
			return &store.DrivePlaceRefusedError{Err: err}
		}
		return nil
	}
	f.srv = New(Config{Store: f.st, Audit: f.audit, RunnerTarget: "docker", LocalMode: true})
	return f
}

func (f *dpFixture) put(t *testing.T, drive, body string) *httptest.ResponseRecorder {
	t.Helper()
	gaWarm(t, f.srv)
	body = strings.Replace(body, "{", `{"old_servers_stopped":true,`, 1)
	return driveCall(t, f.srv.handlePutDrivePlace, http.MethodPut, "/api/v1/drives/"+drive+"/place", body, map[string]string{"id": drive})
}

func (f *dpFixture) del(t *testing.T, drive uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return driveCall(t, f.srv.handleDeleteDrivePlace, http.MethodDelete, "/api/v1/drives/"+drive.String()+"/place", "", map[string]string{"id": drive.String()})
}

func (f *dpFixture) list(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return driveCall(t, f.srv.handleListDrivePlaces, http.MethodGet, "/api/v1/drives/places", "", nil)
}

func (f *dpFixture) body(runner uuid.UUID, ns string) string {
	return `{"runner_id":"` + runner.String() + `","runs_namespace":"` + ns + `"}`
}

// dpError is the reason and sentence of an error body.
func dpError(w *httptest.ResponseRecorder) (reason, msg string) {
	var b struct {
		Reason string `json:"reason"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	return b.Reason, b.Error
}

// dpListed is the drive ids a list answer names.
func dpListed(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var b struct {
		Places []types.DriveRunnerPlace `json:"places"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode the list: %v (%s)", err, w.Body)
	}
	var ids []string
	for _, p := range b.Places {
		ids = append(ids, p.DriveID.String())
	}
	return ids
}

// U1: while the switch is off no place is written, and a place can still be listed and removed.
func TestDrivePlace_PutRefusedWhileOff(t *testing.T) {
	f := dpNewFixture(t, false)
	w := f.put(t, f.drive.ID.String(), f.body(f.runner.ID, "team-a"))
	if reason, msg := dpError(w); w.Code != http.StatusForbidden || reason != reasonOrgRunnerDrivesOff || msg != orgRunnerDrivesOffMsg {
		t.Fatalf("PUT while off = %d %q %q, want 403 %s", w.Code, reason, msg, reasonOrgRunnerDrivesOff)
	}
	if len(f.st.places) != 0 || len(f.audit.snapshot()) != 0 {
		t.Fatalf("a refused PUT wrote %d place(s) and %d audit row(s)", len(f.st.places), len(f.audit.snapshot()))
	}
	f.st.places[f.drive.ID] = types.DriveRunnerPlace{DriveID: f.drive.ID, RunnerID: f.runner.ID, RunsNamespace: "team-a"}
	if w := f.list(t); w.Code != http.StatusOK || len(dpListed(t, w)) != 1 {
		t.Fatalf("GET while off = %d %s, want 200 with the place", w.Code, w.Body)
	}
	if w := f.del(t, f.drive.ID); w.Code != http.StatusNoContent || len(f.st.places) != 0 {
		t.Fatalf("DELETE while off = %d with %d place(s) left, want 204 and none", w.Code, len(f.st.places))
	}
}

// U2: every value of V1-V4 at the write, each with its status, reason and sentence.
func TestDrivePlace_PutValidates(t *testing.T) {
	longNS := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name   string
		setup  func(f *dpFixture)
		drive  func(f *dpFixture) string
		body   func(f *dpFixture) string
		caps   *runnerwire.Caps
		code   int
		reason string
		want   string
	}{
		{name: "a person's drive", setup: func(f *dpFixture) {
			f.st.drives[f.drive.ID] = dpDrive(f, func(d *types.UserDrive) { d.OwnerSubject = "carol" })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "drive place: a person's own drive cannot be kept"},
		{name: "a docker_volume drive", setup: func(f *dpFixture) {
			f.st.drives[f.drive.ID] = dpDrive(f, func(d *types.UserDrive) { d.Backend = types.DriveBackendDockerVolume })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "drive place: only an administrator's pre-provisioned claim"},
		{name: "a host_path drive with a second place", setup: func(f *dpFixture) {
			other := uuid.New()
			f.st.drives[f.drive.ID] = dpDrive(f, func(d *types.UserDrive) {
				d.Backend, d.HostRoot, d.AltBackend, d.AltHostRoot, d.AltRunnerID = types.DriveBackendHostPath, "/srv/x", types.DriveBackendHostPath, "/Volumes/x", &other
			})
		}, code: 422, reason: reasonDrivePlaceRefused, want: "drive place: only an administrator's pre-provisioned claim"},
		{name: "a k8s_pvc_static drive with a second place", setup: func(f *dpFixture) {
			other := uuid.New()
			f.st.drives[f.drive.ID] = dpDrive(f, func(d *types.UserDrive) {
				d.AltBackend, d.AltHostRoot, d.AltRunnerID = types.DriveBackendHostPath, "/Volumes/x", &other
			})
		}, code: 422, reason: reasonDrivePlaceRefused, want: "has a second place on a person's own runner"},
		{name: "a person's runner", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.OwnerKind = types.RunnerOwnerPerson })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not an organisation cluster runner"},
		{name: "an empty owner kind", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.OwnerKind = "" })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not an organisation cluster runner"},
		{name: "a personal runner trust class", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.TrustClass = types.RunnerTrustPersonal })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not an organisation cluster runner"},
		{name: "a managed_device trust class", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.TrustClass = types.RunnerTrustManagedDevice })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not an organisation cluster runner"},
		{name: "an empty trust class", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.TrustClass = "" })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not an organisation cluster runner"},
		{name: "an unclaimed runner", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.State = types.RunnerUnclaimed })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not claimed, or is revoked"},
		{name: "a revoked runner", setup: func(f *dpFixture) {
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.State = types.RunnerRevoked })
		},
			code: 422, reason: reasonDrivePlaceRefused, want: "is not claimed, or is revoked"},
		{name: "an empty state", setup: func(f *dpFixture) { f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.State = "" }) },
			code: 422, reason: reasonDrivePlaceRefused, want: "is not claimed, or is revoked"},
		{name: "a claimed runner with a revoked time", setup: func(f *dpFixture) {
			now := time.Now()
			f.st.runners[f.runner.ID] = dpRunner(f, func(r *types.Runner) { r.RevokedAt = &now })
		}, code: 422, reason: reasonDrivePlaceRefused, want: "is not claimed, or is revoked"},
		{name: "an unknown runner", body: func(f *dpFixture) string { return f.body(uuid.New(), "team-a") },
			code: 422, reason: reasonDrivePlaceRefused, want: "drive place: no runner "},
		{name: "an unknown drive", drive: func(*dpFixture) string { return uuid.NewString() },
			code: 404, reason: reasonUserDriveNotFound, want: "user drive not found"},
		{name: "an empty namespace", body: func(f *dpFixture) string { return f.body(f.runner.ID, "") },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceNamespaceMsg},
		{name: "a capitalised namespace", body: func(f *dpFixture) string { return f.body(f.runner.ID, "Team") },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceNamespaceMsg},
		{name: "a leading hyphen", body: func(f *dpFixture) string { return f.body(f.runner.ID, "-a") },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceNamespaceMsg},
		{name: "a 64-character namespace", body: func(f *dpFixture) string { return f.body(f.runner.ID, longNS) },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceNamespaceMsg},
		{name: "a bad runner id", body: func(*dpFixture) string { return `{"runner_id":"nope","runs_namespace":"team-a"}` },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceRunnerIDMsg},
		{name: "the nil runner id", body: func(f *dpFixture) string { return f.body(uuid.Nil, "team-a") },
			code: 400, reason: reasonDrivePlaceInvalid, want: drivePlaceRunnerIDMsg},
		{name: "a runner reporting drives off", caps: &runnerwire.Caps{Drives: false, RunsNamespaces: []string{"team-a"}},
			code: 422, reason: reasonDrivePlaceRefused, want: "reports that it does not mount drives in namespace"},
		{name: "a runner without the namespace", caps: &runnerwire.Caps{Drives: true, RunsNamespaces: []string{"team-b"}},
			code: 422, reason: reasonDrivePlaceRefused, want: "reports that it does not mount drives in namespace"},
		{name: "a runner reporting the namespace", caps: &runnerwire.Caps{Drives: true, RunsNamespaces: []string{"team-a"}}, code: 200},
		{name: "a runner reporting nothing here", code: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := dpNewFixture(t, true)
			if tc.setup != nil {
				tc.setup(f)
			}
			if tc.caps != nil {
				registerMoveRunnerCaps(t, f.srv, f.runner.ID, *tc.caps)
			}
			drive, body := f.drive.ID.String(), f.body(f.runner.ID, "team-a")
			if tc.drive != nil {
				drive = tc.drive(f)
			}
			if tc.body != nil {
				body = tc.body(f)
			}
			w := f.put(t, drive, body)
			reason, msg := dpError(w)
			if w.Code != tc.code {
				t.Fatalf("PUT = %d %q %q, want %d", w.Code, reason, msg, tc.code)
			}
			if tc.code == http.StatusOK {
				if len(f.st.places) != 1 {
					t.Fatalf("a valid PUT stored %d place(s), want 1", len(f.st.places))
				}
				return
			}
			if reason != tc.reason || !strings.Contains(msg, tc.want) {
				t.Errorf("PUT = %q %q, want reason %q and a sentence with %q", reason, msg, tc.reason, tc.want)
			}
			if len(f.st.places) != 0 || len(f.audit.snapshot()) != 0 {
				t.Errorf("a refused PUT wrote %d place(s) and %d audit row(s)", len(f.st.places), len(f.audit.snapshot()))
			}
		})
	}
}

func dpDrive(f *dpFixture, mut func(*types.UserDrive)) types.UserDrive {
	d := f.drive
	mut(&d)
	return d
}

func dpRunner(f *dpFixture, mut func(*types.Runner)) types.Runner {
	r := f.runner
	mut(&r)
	return r
}

// U3: the write, the replacing write and the delete each write one row with exactly their keys, and a delete with
// nothing to remove writes none.
func TestDrivePlace_AuditRows(t *testing.T) {
	f := dpNewFixture(t, true)
	second := dpRunner(f, func(r *types.Runner) { r.ID = uuid.New() })
	f.st.runners[second.ID] = second
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	want := func(t *testing.T, got map[string]any, wantKeys ...string) {
		t.Helper()
		if g := strings.Join(keys(got), ","); g != strings.Join(wantKeys, ",") {
			t.Fatalf("audit keys = %s, want %s", g, strings.Join(wantKeys, ","))
		}
	}

	if w := f.put(t, f.drive.ID.String(), f.body(f.runner.ID, "team-a")); w.Code != http.StatusOK {
		t.Fatalf("first PUT = %d %s", w.Code, w.Body)
	}
	ev := driveAuditEvent(t, f.audit, auditDrivePlaceWrite)
	if ev.Target != f.drive.ID.String() || ev.Outcome != "success" {
		t.Fatalf("write row target/outcome = %q/%q, want the drive and success", ev.Target, ev.Outcome)
	}
	data := driveAuditData(t, f.audit, auditDrivePlaceWrite)
	want(t, data, "drive_id", "runner_id", "runs_namespace")
	if data["runner_id"] != f.runner.ID.String() || data["runs_namespace"] != "team-a" {
		t.Fatalf("write row = %v", data)
	}

	if w := f.put(t, f.drive.ID.String(), f.body(second.ID, "team-b")); w.Code != http.StatusOK {
		t.Fatalf("replacing PUT = %d %s", w.Code, w.Body)
	}
	data = driveAuditData(t, f.audit, auditDrivePlaceWrite)
	want(t, data, "drive_id", "previous_runner_id", "previous_runs_namespace", "runner_id", "runs_namespace")
	if data["previous_runner_id"] != f.runner.ID.String() || data["previous_runs_namespace"] != "team-a" || data["runner_id"] != second.ID.String() || data["runs_namespace"] != "team-b" {
		t.Fatalf("replacing row = %v", data)
	}

	if w := f.del(t, f.drive.ID); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
	data = driveAuditData(t, f.audit, auditDrivePlaceDelete)
	want(t, data, "drive_id", "runner_id", "runs_namespace")
	if data["runner_id"] != second.ID.String() || data["runs_namespace"] != "team-b" {
		t.Fatalf("delete row = %v", data)
	}

	rows := len(f.audit.snapshot())
	if w := f.del(t, f.drive.ID); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE with no place = %d, want 204", w.Code)
	}
	if got := len(f.audit.snapshot()); got != rows {
		t.Fatalf("a delete with nothing to remove wrote %d row(s)", got-rows)
	}
}

// U4: a drive write that would break a kept drive's place is refused with the place's own reason, and a
// k8s_pvc_static drive can be made on a Docker deployment only while the switch is on.
func TestUserDriveWrite_KeptDrive(t *testing.T) {
	f := dpNewFixture(t, true)
	f.st.places[f.drive.ID] = types.DriveRunnerPlace{DriveID: f.drive.ID, RunnerID: f.runner.ID, RunsNamespace: "team-a"}

	w := driveCall(t, f.srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+f.drive.ID.String(),
		`{"name":"team-claim","backend":"docker_volume"}`, map[string]string{"id": f.drive.ID.String()})
	if reason, msg := dpError(w); w.Code != http.StatusUnprocessableEntity || reason != reasonDrivePlaceRefused || msg != drivePlaceEditMsg(types.UserDrive{ID: f.drive.ID, Name: "team-claim"}) {
		t.Fatalf("a backend change on a kept drive = %d %q %q, want 422 %s", w.Code, reason, msg, reasonDrivePlaceRefused)
	}
	if got := f.st.drives[f.drive.ID]; got.Backend != types.DriveBackendK8sPVCStatic {
		t.Fatalf("the refused edit changed the drive's backend to %s", got.Backend)
	}

	// A second place on the kept drive is refused for the same reason, before anything is written.
	mine := uuid.New()
	f.st.runners[mine] = types.Runner{ID: mine, OwnerKind: types.RunnerOwnerPerson, TrustClass: types.RunnerTrustPersonal, State: types.RunnerClaimed}
	w = driveCall(t, f.srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+f.drive.ID.String(),
		`{"name":"team-claim","backend":"k8s_pvc_static","home_template":"sub","alt_backend":"host_path","alt_host_root":"/Volumes/x","alt_runner_id":"`+mine.String()+`"}`,
		map[string]string{"id": f.drive.ID.String()})
	if reason, _ := dpError(w); w.Code != http.StatusUnprocessableEntity || reason != reasonDrivePlaceRefused {
		t.Fatalf("a second place on a kept drive = %d %q, want 422 %s: %s", w.Code, reason, reasonDrivePlaceRefused, w.Body)
	}

	// An edit that keeps the backend and adds no second place reads no place.
	f.st.readErr = errors.New("places down")
	w = driveCall(t, f.srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+f.drive.ID.String(),
		`{"name":"team-claim","backend":"k8s_pvc_static"}`, map[string]string{"id": f.drive.ID.String()})
	if w.Code != http.StatusOK {
		t.Fatalf("a plain edit of a kept drive = %d %s, want 200 without a place read", w.Code, w.Body)
	}
	// Any other backend reads it, and an unreadable place refuses the write.
	w = driveCall(t, f.srv.handleCreateUserDrive, http.MethodPost, "/api/v1/drives", driveCreateBody, nil)
	if reason, _ := dpError(w); w.Code != http.StatusInternalServerError || reason != reasonDrivePlaceUnavailable {
		t.Fatalf("a write with an unreadable place = %d %q, want 500 %s", w.Code, reason, reasonDrivePlaceUnavailable)
	}

	const claim = `{"name":"shared-claim","backend":"k8s_pvc_static"}`
	for _, tc := range []struct {
		on   bool
		code int
	}{{false, http.StatusBadRequest}, {true, http.StatusCreated}} {
		g := dpNewFixture(t, tc.on)
		if w := driveCall(t, g.srv.handleCreateUserDrive, http.MethodPost, "/api/v1/drives", claim, nil); w.Code != tc.code {
			t.Errorf("a k8s_pvc_static create on a Docker deployment with the switch %v = %d %s, want %d", tc.on, w.Code, w.Body, tc.code)
		}
	}
}

// U4c: the store's two refusals answer 422 drive_place_refused with their sentences.
func TestDrivePlace_StoreRefusalsMapTo422(t *testing.T) {
	f := dpNewFixture(t, true)
	f.st.upsertErr = store.ErrDriveKept
	w := driveCall(t, f.srv.handleCreateUserDrive, http.MethodPost, "/api/v1/drives", driveCreateBody, nil)
	reason, msg := dpError(w)
	if w.Code != http.StatusUnprocessableEntity || reason != reasonDrivePlaceRefused || !strings.Contains(msg, `drive "Corp NAS" is kept on an organisation runner; remove its place (DELETE /api/v1/drives/`) {
		t.Fatalf("ErrDriveKept = %d %q %q, want 422 %s with the edit sentence", w.Code, reason, msg, reasonDrivePlaceRefused)
	}

	f.st.putErr = &store.DrivePlaceRefusedError{Err: errors.New("runner is revoked meanwhile")}
	w = f.put(t, f.drive.ID.String(), f.body(f.runner.ID, "team-a"))
	if reason, msg := dpError(w); w.Code != http.StatusUnprocessableEntity || reason != reasonDrivePlaceRefused || msg != "drive place: runner is revoked meanwhile" {
		t.Fatalf("DrivePlaceRefusedError = %d %q %q, want 422 %s", w.Code, reason, msg, reasonDrivePlaceRefused)
	}

	f.st.putErr = store.ErrNotFound
	w = f.put(t, f.drive.ID.String(), f.body(f.runner.ID, "team-a"))
	if reason, _ := dpError(w); w.Code != http.StatusNotFound || reason != reasonUserDriveNotFound {
		t.Fatalf("ErrNotFound at the write = %d %q, want 404 %s", w.Code, reason, reasonUserDriveNotFound)
	}

	f.st.putErr = errors.New("disk full")
	if w = f.put(t, f.drive.ID.String(), f.body(f.runner.ID, "team-a")); w.Code != http.StatusInternalServerError {
		t.Fatalf("an unexpected write error = %d, want 500", w.Code)
	}
	if len(f.audit.snapshot()) != 0 {
		t.Fatalf("a refused write recorded %d audit row(s)", len(f.audit.snapshot()))
	}
}

// dpPreviewStore adds the place reads to the resolver double the preview runs on.
type dpPreviewStore struct {
	*driveStore
	*dpPlaces
}

// U4b: the preview of a kept drive prints its claim name on a Docker deployment, whatever the switch says; the same
// drive unplaced is refused as it was before.
func TestDrivePreview_KeptDriveOnDockerDeployment(t *testing.T) {
	withSiteFeatureHooks(t, nil)
	d := driveFixture(func(d *types.UserDrive) {
		d.Name, d.Backend, d.HomeTemplate = "Corp NAS", types.DriveBackendK8sPVCStatic, types.HomeTemplateSub
	})
	places := &dpPlaces{places: map[uuid.UUID]types.DriveRunnerPlace{}}
	srv := &Server{cfg: Config{RunnerTarget: "docker", Store: &dpPreviewStore{
		driveStore: &driveStore{drive: d, grant: grantFixture(d.ID, nil), tier: types.CapabilitySubjectUser}, dpPlaces: places}}}

	w := previewDriveHTTP(t, srv, []string{"Sub-ABC"}, nil)
	if reason, _ := dpError(w); w.Code != http.StatusUnprocessableEntity || reason != driveRefusalBackendElsewhere {
		t.Fatalf("an unplaced preview = %d %q, want the 422 %s refusal: %s", w.Code, reason, driveRefusalBackendElsewhere, w.Body)
	}

	places.places[d.ID] = types.DriveRunnerPlace{DriveID: d.ID, RunnerID: uuid.New(), RunsNamespace: "team-a"}
	w = previewDriveHTTP(t, srv, []string{"Sub-ABC"}, nil)
	var got userDrivePreviewResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.ObjectName != "wardyn-drive-corp-nas-sub-abc" {
		t.Fatalf("a placed preview = %d %s, want 200 with the claim name", w.Code, w.Body)
	}

	places.readErr = errors.New("places down")
	if w = previewDriveHTTP(t, srv, []string{"Sub-ABC"}, nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a preview with an unreadable place = %d, want the earlier 422", w.Code)
	}
}
