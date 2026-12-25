// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// movedDriveStore commits another edit's storage move right after the re-home guard has read the drives.
type movedDriveStore struct {
	PG   store.PG
	move func()
}

func (s *movedDriveStore) ListUserDrives(ctx context.Context) ([]types.UserDriveListItem, error) {
	drives, err := s.PG.ListUserDrives(ctx)
	if s.move != nil {
		s.move()
		s.move = nil
	}
	return drives, err
}

// A size edit whose storage fields matched the drive when it was judged is refused once the drive has moved, and the
// move stands.
func TestPG_UpdateUserDriveKeepsAMoveCommittedMeanwhile(t *testing.T) {
	ctx := context.Background()
	pg := store.PG{Pool: throwawayPGPool(t)}
	d, err := pg.UpsertUserDrive(ctx, *driveFixture(func(d *types.UserDrive) {
		d.Name, d.Backend, d.HomeTemplate, d.Reclaim, d.SizeMiB =
			"stale-"+uuid.NewString(), types.DriveBackendDockerVolume, types.HomeTemplateHash, types.DriveReclaimRetain, 1024
	}), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertUserDriveGrant(ctx, *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = "alice" }), true); err != nil {
		t.Fatal(err)
	}
	st := &movedDriveStore{PG: pg, move: func() {
		to := d
		to.Backend, to.StorageClass = types.DriveBackendK8sPVC, "fast"
		if _, err := pg.UpsertUserDrive(ctx, to, false); err != nil {
			t.Errorf("the other edit's move: %v", err)
		}
	}}
	srv := New(Config{Store: overPG(st), Audit: &recRecorder{}, RunnerTarget: "docker", LocalMode: true})
	w := driveCall(t, srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+d.ID.String(),
		`{"name":"`+d.Name+`","backend":"docker_volume","home_template":"hash","reclaim":"retain","size_mib":2048}`,
		map[string]string{"id": d.ID.String()})
	if w.Code != http.StatusConflict || errorReason(w) != reasonUserDriveStale {
		t.Errorf("edit = %d %s, want 409 %s", w.Code, w.Body, reasonUserDriveStale)
	}
	if got, err := pg.GetUserDrive(ctx, d.ID); err != nil || got.Backend != types.DriveBackendK8sPVC || got.StorageClass != "fast" {
		t.Errorf("stored drive = %s %q (%v), want the committed move kept", got.Backend, got.StorageClass, err)
	}
}

// A confirmed move is refused when an allocation joined the drive after the move was counted, so its audit row never
// names fewer allocations than it moved. Confirmed again, it is written with the new count.
func TestPG_UpdateUserDriveRecountsAConfirmedMove(t *testing.T) {
	ctx := context.Background()
	pg := store.PG{Pool: throwawayPGPool(t)}
	d, err := pg.UpsertUserDrive(ctx, *driveFixture(func(d *types.UserDrive) {
		d.Name, d.Backend, d.SizeMiB = "recount-"+uuid.NewString(), types.DriveBackendK8sPVC, 1024
	}), false)
	if err != nil {
		t.Fatal(err)
	}
	allocate := func(subject string) {
		if _, err := pg.UpsertUserDriveGrant(ctx, *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = subject }), true); err != nil {
			t.Errorf("allocate %s: %v", subject, err)
		}
	}
	allocate("alice")
	rec := &recRecorder{}
	st := &movedDriveStore{PG: pg, move: func() { allocate("bob") }}
	srv := New(Config{Store: overPG(st), Audit: rec, RunnerTarget: "docker", LocalMode: true})
	put := func() *httptest.ResponseRecorder {
		return driveCall(t, srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+d.ID.String()+"?confirm=rehome",
			`{"name":"`+d.Name+`","backend":"docker_volume","home_template":"hash","reclaim":"retain","size_mib":1024}`,
			map[string]string{"id": d.ID.String()})
	}
	if w := put(); w.Code != http.StatusConflict || errorReason(w) != reasonUserDriveAllocatedConflict {
		t.Fatalf("confirmed move = %d %s, want 409 %s", w.Code, w.Body, reasonUserDriveAllocatedConflict)
	}
	if got, err := pg.GetUserDrive(ctx, d.ID); err != nil || got.Backend != types.DriveBackendK8sPVC || len(rec.snapshot()) != 0 {
		t.Errorf("after the refusal: backend %s (%v), %d audit rows; want the drive unmoved and no row", got.Backend, err, len(rec.snapshot()))
	}
	if w := put(); w.Code != http.StatusOK {
		t.Fatalf("confirmed again = %d %s, want 200", w.Code, w.Body)
	}
	rows := rec.snapshot()
	var data struct {
		Rehomed  bool `json:"rehomed"`
		Subjects int  `json:"rehomed_subjects"`
	}
	if len(rows) != 1 || json.Unmarshal(rows[0].Data, &data) != nil || !data.Rehomed || data.Subjects != 2 {
		t.Errorf("audit rows %+v, want one drive.write that moved 2 allocations", rows)
	}
}

// A confirmation that names the version its warning was judged on is refused once the drive has been saved or
// deleted since, so it never moves people from a place the warning did not name.
func TestPG_UpdateUserDriveHoldsAConfirmedMoveToTheReviewedVersion(t *testing.T) {
	ctx := context.Background()
	pg := store.PG{Pool: throwawayPGPool(t)}
	d, err := pg.UpsertUserDrive(ctx, *driveFixture(func(d *types.UserDrive) {
		d.Name, d.Backend, d.SizeMiB = "reviewed-"+uuid.NewString(), types.DriveBackendK8sPVC, 1024
	}), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.UpsertUserDriveGrant(ctx, *grantFixture(d.ID, func(g *types.UserDriveGrant) { g.Subject = "alice" }), true); err != nil {
		t.Fatal(err)
	}
	srv := New(Config{Store: overPG(pg), Audit: &recRecorder{}, RunnerTarget: "docker", LocalMode: true})
	put := func(id uuid.UUID, query, expected string) *httptest.ResponseRecorder {
		return driveCall(t, srv.handleUpdateUserDrive, http.MethodPut, "/api/v1/drives/"+id.String()+query,
			`{"name":"`+d.Name+`","backend":"docker_volume","home_template":"hash","reclaim":"retain","size_mib":1024`+expected+`}`,
			map[string]string{"id": id.String()})
	}
	reviewed := func(w *httptest.ResponseRecorder) string {
		var body struct {
			Version string `json:"drive_updated_at"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusConflict || body.Version == "" {
			t.Fatalf("warning = %d %s, want 409 with drive_updated_at", w.Code, w.Body)
		}
		return `,"expected_updated_at":"` + body.Version + `"`
	}
	stale := func(what string, w *httptest.ResponseRecorder) {
		if w.Code != http.StatusConflict || errorReason(w) != reasonUserDriveStale {
			t.Errorf("%s = %d %s, want 409 %s", what, w.Code, w.Body, reasonUserDriveStale)
		}
	}
	first := reviewed(put(d.ID, "", ""))
	saved := d
	saved.SizeMiB = 2048
	if _, err := pg.UpsertUserDrive(ctx, saved, false); err != nil {
		t.Fatal(err)
	}
	stale("confirmation of an older version", put(d.ID, "?confirm=rehome", first))
	stale("an id that had no drive when reviewed", put(d.ID, "?confirm=rehome", `,"expected_updated_at":"0001-01-01T00:00:00Z"`))
	stale("a reviewed drive that is gone", put(uuid.New(), "?confirm=rehome", first))
	if got, err := pg.GetUserDrive(ctx, d.ID); err != nil || got.Backend != types.DriveBackendK8sPVC {
		t.Errorf("after the refusals: backend %s (%v), want the drive unmoved", got.Backend, err)
	}
	if w := put(d.ID, "?confirm=rehome", reviewed(put(d.ID, "", ""))); w.Code != http.StatusOK {
		t.Errorf("confirmation of the current version = %d %s, want 200", w.Code, w.Body)
	}
}
