// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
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
