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
