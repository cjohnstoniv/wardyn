// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// drStaticDrive persists an organisation drive on k8s_pvc_static and removes it with the test.
func drStaticDrive(t *testing.T, st store.PG) types.UserDrive {
	t.Helper()
	d := newUserDrive("kept-" + uuid.NewString()[:8])
	d.Backend, d.Writable = types.DriveBackendK8sPVCStatic, true
	saved, err := st.UpsertUserDrive(context.Background(), d, false)
	if err != nil {
		t.Fatalf("seed a static drive: %v", err)
	}
	t.Cleanup(func() { _ = st.DeleteUserDrive(context.Background(), saved.ID) })
	return saved
}

func drPlace(d types.UserDrive, runner uuid.UUID, ns string) types.DriveRunnerPlace {
	return types.DriveRunnerPlace{DriveID: d.ID, RunnerID: runner, RunsNamespace: ns}
}

func drPlaces(t *testing.T, st store.PG, id uuid.UUID) map[uuid.UUID]types.DriveRunnerPlace {
	t.Helper()
	got, err := st.DriveRunnerPlaces(context.Background(), []uuid.UUID{id})
	if err != nil {
		t.Fatalf("read places: %v", err)
	}
	return got
}

func TestDriveRunnerPlaces_PutReplacesTheOneRow(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	r1, r2 := claimedOrgRunner(t, st), claimedOrgRunner(t, st)
	saved1, prev, err := st.PutDriveRunnerPlace(ctx, drPlace(d, r1, "team-a"))
	if err != nil || prev != nil || saved1.RunnerID != r1 || saved1.RunsNamespace != "team-a" || saved1.PlacedAt.IsZero() {
		t.Fatalf("first put = %+v, prev %v, %v; want the place and no previous one", saved1, prev, err)
	}
	saved2, prev, err := st.PutDriveRunnerPlace(ctx, drPlace(d, r2, "team-b"))
	if err != nil || saved2.RunnerID != r2 || prev == nil || prev.RunnerID != r1 || prev.RunsNamespace != "team-a" {
		t.Fatalf("second put = %+v, prev %+v, %v; want the first place back as prev", saved2, prev, err)
	}
	if got := drPlaces(t, st, d.ID); len(got) != 1 || got[d.ID].RunnerID != r2 || got[d.ID].RunsNamespace != "team-b" {
		t.Fatalf("places = %+v, want the one on the second runner", got)
	}
}

func TestDriveRunnerPlaces_ConcurrentPutsLeaveOne(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		r := claimedOrgRunner(t, st)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := st.PutDriveRunnerPlace(ctx, drPlace(d, r, "team-a"))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("a concurrent put = %v, want it written", err)
		}
	}
	if got := drPlaces(t, st, d.ID); len(got) != 1 {
		t.Fatalf("places = %+v, want exactly one", got)
	}
}

func TestDriveRunnerPlaces_DeleteReturnsThePlace(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	r := claimedOrgRunner(t, st)
	if _, _, err := st.PutDriveRunnerPlace(ctx, drPlace(d, r, "team-a")); err != nil {
		t.Fatal(err)
	}
	if got, err := st.DeleteDriveRunnerPlace(ctx, d.ID); err != nil || got == nil || got.RunnerID != r || got.RunsNamespace != "team-a" {
		t.Fatalf("delete = %+v, %v; want the place", got, err)
	}
	if got, err := st.DeleteDriveRunnerPlace(ctx, d.ID); err != nil || got != nil {
		t.Fatalf("second delete = %+v, %v; want nil, nil", got, err)
	}
}

func TestDriveRunnerPlaces_DriveDeleteCascades(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	if _, _, err := st.PutDriveRunnerPlace(ctx, drPlace(d, claimedOrgRunner(t, st), "team-a")); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserDrive(ctx, d.ID); err != nil {
		t.Fatalf("delete the drive: %v", err)
	}
	if got := drPlaces(t, st, d.ID); len(got) != 0 {
		t.Fatalf("places = %+v after the drive went, want none", got)
	}
}

func TestDriveRunnerPlaces_UnknownDriveOrRunner(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	r := claimedOrgRunner(t, st)
	if _, _, err := st.PutDriveRunnerPlace(ctx, types.DriveRunnerPlace{DriveID: uuid.New(), RunnerID: r, RunsNamespace: "team-a"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an unknown drive = %v, want ErrNotFound", err)
	}
	if _, _, err := st.PutDriveRunnerPlace(ctx, types.DriveRunnerPlace{DriveID: d.ID, RunnerID: uuid.New(), RunsNamespace: "team-a"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an unknown runner = %v, want ErrNotFound", err)
	}
	if got := drPlaces(t, st, d.ID); len(got) != 0 {
		t.Errorf("places = %+v after two refusals, want none", got)
	}
}

// A drive edit, or a runner change, that commits before the place write is seen by it: the write is refused with
// *DrivePlaceRefusedError and no row.
func TestDriveRunnerPlaces_PutRevalidatesUnderTheLock(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	refused := func(what string, d types.UserDrive, runner uuid.UUID) {
		t.Helper()
		_, _, err := st.PutDriveRunnerPlace(ctx, drPlace(d, runner, "team-a"))
		var pr *store.DrivePlaceRefusedError
		if !errors.As(err, &pr) {
			t.Errorf("%s: put = %v, want *DrivePlaceRefusedError", what, err)
		}
		if got := drPlaces(t, st, d.ID); len(got) != 0 {
			t.Errorf("%s: places = %+v, want none", what, got)
		}
	}

	d := drStaticDrive(t, st)
	edited := d
	edited.Backend = types.DriveBackendK8sPVC
	if _, err := st.UpsertUserDrive(ctx, edited, false); err != nil {
		t.Fatal(err)
	}
	refused("a drive edited to k8s_pvc", d, claimedOrgRunner(t, st))

	d = drStaticDrive(t, st)
	person, err := st.CreateRunner(ctx, newRunner("alice-"+uuid.NewString()[:8]+"@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	edited = d
	edited.AltBackend, edited.AltHostRoot, edited.AltRunnerID = types.DriveBackendHostPath, "/Volumes/team-share", &person.ID
	if _, err := st.UpsertUserDrive(ctx, edited, false); err != nil {
		t.Fatal(err)
	}
	refused("a drive given a second place", d, claimedOrgRunner(t, st))

	d = drStaticDrive(t, st)
	revoked := claimedOrgRunner(t, st)
	if _, err := st.RevokeRunner(ctx, revoked, time.Now(), "admin", ""); err != nil {
		t.Fatal(err)
	}
	refused("a revoked runner", d, revoked)

	unclaimed, err := st.CreateRunner(ctx, newOrgRunner())
	if err != nil {
		t.Fatal(err)
	}
	refused("an unclaimed runner", d, unclaimed.ID)
}

// A kept drive refuses an edit that would leave it unable to hold its place, and a rename that keeps it on
// k8s_pvc_static goes through.
func TestUserDriveWrite_RefusedWhileKept(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := drStaticDrive(t, st)
	if _, _, err := st.PutDriveRunnerPlace(ctx, drPlace(d, claimedOrgRunner(t, st), "team-a")); err != nil {
		t.Fatal(err)
	}
	unchanged := func(what string) {
		t.Helper()
		got, err := st.GetUserDrive(ctx, d.ID)
		if err != nil || got.Backend != types.DriveBackendK8sPVCStatic || got.AltBackend != "" || got.Name != d.Name {
			t.Errorf("%s: drive = %+v, %v; want it unchanged", what, got, err)
		}
	}

	other := d
	other.Backend = types.DriveBackendK8sPVC
	if _, err := st.UpsertUserDrive(ctx, other, false); !errors.Is(err, store.ErrDriveKept) {
		t.Errorf("a move to k8s_pvc = %v, want ErrDriveKept", err)
	}
	unchanged("a move to k8s_pvc")

	person, err := st.CreateRunner(ctx, newRunner("bob-"+uuid.NewString()[:8]+"@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	second := d
	second.AltBackend, second.AltHostRoot, second.AltRunnerID = types.DriveBackendHostPath, "/Volumes/team-share", &person.ID
	if _, err := st.UpsertUserDrive(ctx, second, false); !errors.Is(err, store.ErrDriveKept) {
		t.Errorf("a second place = %v, want ErrDriveKept", err)
	}
	unchanged("a second place")

	renamed := d
	renamed.Name = "renamed-" + uuid.NewString()[:8]
	if got, err := st.UpsertUserDrive(ctx, renamed, false); err != nil || got.Name != renamed.Name || got.Backend != types.DriveBackendK8sPVCStatic {
		t.Errorf("a rename on k8s_pvc_static = %+v, %v; want it written", got, err)
	}
}

// A place write and an incompatible drive write started together leave the pair consistent: either the place
// exists and the drive is unedited, or the edit landed and there is no place. Never both.
func TestDriveRunnerPlaces_RacingPutAndEditKeepTheInvariant(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	for round := 0; round < 16; round++ {
		d := drStaticDrive(t, st)
		runner := claimedOrgRunner(t, st)
		edit := d
		edit.Backend = types.DriveBackendK8sPVC
		var putErr, editErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, putErr = st.PutDriveRunnerPlace(ctx, drPlace(d, runner, "team-a"))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, editErr = st.UpsertUserDrive(ctx, edit, false)
		}()
		close(start)
		wg.Wait()

		got, err := st.GetUserDrive(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		placed := len(drPlaces(t, st, d.ID)) == 1
		var refused *store.DrivePlaceRefusedError
		switch {
		case placed && got.Backend == types.DriveBackendK8sPVCStatic && putErr == nil && errors.Is(editErr, store.ErrDriveKept):
		case !placed && got.Backend == types.DriveBackendK8sPVC && editErr == nil && errors.As(putErr, &refused):
		default:
			t.Fatalf("round %d: placed %v, backend %s, put %v, edit %v; want a place with an unedited drive or the edit with no place",
				round, placed, got.Backend, putErr, editErr)
		}
	}
}
