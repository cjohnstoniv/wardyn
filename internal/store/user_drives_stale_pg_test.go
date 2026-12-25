// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Of two edits prepared from one read of a drive, only the first to commit is written, whichever of them moves the
// storage; the second would put back what the first replaced.
func TestPG_UserDrive_SeenAtRefusesAStaleWrite(t *testing.T) {
	for _, moveFirst := range []bool{true, false} {
		st := store.NewPG(runsPGPool(t))
		ctx := context.Background()
		read := seedUserDrive(t, st, "test-stale-"+uuid.NewString())
		seen := store.WithUserDriveSeenAt(ctx, read.UpdatedAt)
		moved, resized := read, read
		moved.StorageClass, resized.SizeMiB = "fast", read.SizeMiB*2
		first, second := moved, resized
		if !moveFirst {
			first, second = resized, moved
		}
		want, err := st.UpsertUserDrive(seen, first, false)
		if err != nil {
			t.Fatalf("moveFirst=%v: first edit: %v", moveFirst, err)
		}
		if _, err := st.UpsertUserDrive(seen, second, false); !errors.Is(err, store.ErrDriveStale) || !errors.Is(err, store.ErrConflict) {
			t.Errorf("moveFirst=%v: second edit of one read: err = %v, want ErrDriveStale", moveFirst, err)
		}
		got, err := st.GetUserDrive(ctx, read.ID)
		if err != nil || got.StorageClass != want.StorageClass || got.SizeMiB != want.SizeMiB {
			t.Errorf("moveFirst=%v: stored %q %d (%v), want the first edit's %q %d", moveFirst, got.StorageClass, got.SizeMiB, err, want.StorageClass, want.SizeMiB)
		}
	}
}

// A confirmed move is written only while the drive has the allocations that were counted for it, in number and in kind.
func TestPG_UserDrive_SeenGrantsRefusesARecountedMove(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := seedUserDrive(t, st, "test-recount-"+uuid.NewString())
	seedUserDriveGrant(t, st, types.UserDriveGrant{SubjectType: types.CapabilitySubjectUser, Subject: "late-" + uuid.NewString(), DriveID: d.ID})
	moved := d
	moved.Backend = types.DriveBackendK8sPVC
	for _, seen := range [][2]int{{0, 0}, {2, 0}, {1, 1}} {
		if _, err := st.UpsertUserDrive(store.WithUserDriveSeenGrants(ctx, seen[0], seen[1]), moved, false); !errors.Is(err, store.ErrDriveAllocated) {
			t.Errorf("a move counted over %v with one person's allocation held: err = %v, want ErrDriveAllocated", seen, err)
		}
	}
	if got, err := st.GetUserDrive(ctx, d.ID); err != nil || got.Backend != d.Backend {
		t.Errorf("backend %q (%v) after the refusals, want %q", got.Backend, err, d.Backend)
	}
	if _, err := st.UpsertUserDrive(store.WithUserDriveSeenGrants(ctx, 1, 0), moved, false); err != nil {
		t.Errorf("the move with its count unchanged: %v", err)
	}
}

// A confirmed move waits for a removal of one of the allocations it counted, then is refused: it never counts an
// allocation that is on its way out.
func TestPG_UserDrive_SeenGrantsWaitsForARemovalUnderWay(t *testing.T) {
	pool := runsPGPool(t)
	st := store.NewPG(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d := seedUserDrive(t, st, "test-recount-removal-"+uuid.NewString())
	g := seedUserDriveGrant(t, st, types.UserDriveGrant{SubjectType: types.CapabilitySubjectUser, Subject: "gone-" + uuid.NewString(), DriveID: d.ID})
	removal, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer removal.Rollback(context.Background()) //nolint:errcheck // a no-op once committed
	var pid int
	if err := removal.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := removal.Exec(ctx, `DELETE FROM user_drive_grants WHERE id = $1`, g.ID); err != nil {
		t.Fatal(err)
	}
	moved := d
	moved.Backend = types.DriveBackendK8sPVC
	result := make(chan error, 1)
	go func() {
		_, err := st.UpsertUserDrive(store.WithUserDriveSeenGrants(ctx, 1, 0), moved, false)
		result <- err
	}()
	for waiting := false; !waiting; {
		// On the held connection: pg_stat_activity is snapshotted per transaction, so drop the snapshot first.
		if _, err := removal.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatal(err)
		}
		if err := removal.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-result:
			t.Fatalf("the move did not wait for the removal: err = %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	if err := removal.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, store.ErrDriveAllocated) {
		t.Errorf("a move counted over an allocation removed meanwhile: err = %v, want ErrDriveAllocated", err)
	}
	if got, err := st.GetUserDrive(ctx, d.ID); err != nil || got.Backend != d.Backend {
		t.Errorf("backend %q (%v) after the refusal, want %q", got.Backend, err, d.Backend)
	}
}

// A write that read no row creates one, and is refused when the id has gained a row since.
func TestPG_UserDrive_SeenAtOfAnAbsentRow(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	absent := store.WithUserDriveSeenAt(context.Background(), time.Time{})
	d := newUserDrive("test-stale-absent-" + uuid.NewString())
	d.ID = uuid.New()
	if _, err := st.UpsertUserDrive(absent, d, false); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = st.DeleteUserDrive(context.Background(), d.ID) })
	if _, err := st.UpsertUserDrive(absent, d, false); !errors.Is(err, store.ErrDriveStale) {
		t.Errorf("write over a row created since the read: err = %v, want ErrDriveStale", err)
	}
}
