// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A filesystem that cannot fsync a directory (FUSE, 9p, older CIFS) answers EINVAL or ENOTSUP after the
// rename has already stored the cast; that is not a failed save. Any other directory-sync error still is.
func TestFSStore_SaveCastIgnoresDirectorySyncThatIsNotSupported(t *testing.T) {
	const runID = "11111111-1111-4111-8111-111111111111"
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"EINVAL", &os.PathError{Op: "sync", Path: ".", Err: syscall.EINVAL}, false},
		{"ENOTSUP", fmt.Errorf("sync: %w", syscall.ENOTSUP), false},
		{"EIO", &os.PathError{Op: "sync", Path: ".", Err: syscall.EIO}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			syncDir = func(*os.File) error { return tc.err }
			s, err := NewFSStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			err = s.SaveCast(context.Background(), runID, strings.NewReader("data"))
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("SaveCast error = %v, want error=%v", err, tc.wantErr)
			}
			if !tc.wantErr {
				rc, err := s.OpenCast(context.Background(), runID)
				if err != nil {
					t.Fatalf("the stored cast cannot be read back: %v", err)
				}
				rc.Close()
			}
		})
	}
}

// The in-place copy of wardyn-rec's shared-volume file is acknowledged like a cast, so its bytes are
// fsynced before SaveRecordingFile returns, and a failed fsync is a failed save.
func TestFSStore_SaveRecordingFileSyncsTheFile(t *testing.T) {
	const name = "11111111-1111-4111-8111-111111111111.log"
	orig := syncFile
	t.Cleanup(func() { syncFile = orig })
	synced := 0
	syncFile = func(f *os.File) error { synced++; return orig(f) }
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRecordingFile(context.Background(), name, strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	if synced != 1 {
		t.Errorf("the file was fsynced %d times, want once", synced)
	}
	boom := errors.New("fsync failed")
	syncFile = func(*os.File) error { return boom }
	if err := s.SaveRecordingFile(context.Background(), name, strings.NewReader("more")); !errors.Is(err, boom) {
		t.Errorf("a failed fsync returned %v, want it", err)
	}
}

// Erasure takes the same tolerance a save does (#2785): on a filesystem that cannot fsync a directory
// the marker is written and the files removed, instead of erasure failing every time.
func TestFSStore_DeleteRunIgnoresDirectorySyncThatIsNotSupported(t *testing.T) {
	const runID = "11111111-1111-4111-8111-111111111111"
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCast(context.Background(), runID, strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	syncDir = func(*os.File) error { return &os.PathError{Op: "sync", Path: ".", Err: syscall.EINVAL} }
	n, err := s.DeleteRun(context.Background(), runID)
	if err != nil || n != 1 {
		t.Fatalf("DeleteRun = %d, %v; want 1 removed and no error", n, err)
	}
	if _, err := s.OpenCast(context.Background(), runID); !errors.Is(err, ErrErased) {
		t.Fatalf("OpenCast after erase = %v, want ErrErased", err)
	}
	syncDir = func(*os.File) error { return &os.PathError{Op: "sync", Path: ".", Err: syscall.EIO} }
	if _, err := s.DeleteRun(context.Background(), runID); !errors.Is(err, syscall.EIO) {
		t.Fatalf("a real directory-sync failure returned %v, want EIO", err)
	}
}

// placedGuard is a SaveGuard that lets the save write and notes Placed and Written.
type placedGuard struct{ placed, written bool }

func (g *placedGuard) Admit(context.Context, pgx.Tx, func(bool) (bool, error)) (bool, error) {
	return true, nil
}
func (g *placedGuard) Placed()                               { g.placed = true }
func (g *placedGuard) Written(context.Context, pgx.Tx) error { g.written = true; return nil }

// A directory sync that fails after the rename fails the save, but the new bytes stand and the guard was told they
// were placed before it: the save never reaches Written, so a guard that waited for Written would not know.
func TestFSStore_DirectorySyncFailureAfterTheRenameIsPlaced(t *testing.T) {
	const runID = "11111111-1111-4111-8111-111111111111"
	ctx := context.Background()
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCast(ctx, runID, strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	syncDir = func(*os.File) error { return &os.PathError{Op: "sync", Path: ".", Err: syscall.EIO} }
	g := &placedGuard{}
	if err := s.SaveCast(WithSaveGuard(ctx, g), runID, strings.NewReader("new")); !errors.Is(err, syscall.EIO) {
		t.Fatalf("SaveCast = %v, want the directory sync's EIO", err)
	}
	syncDir = orig
	rc, err := s.OpenCast(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "new" || !g.placed || g.written {
		t.Fatalf("stored %q, Placed %v, Written %v; want the new bytes, Placed and no Written", got, g.placed, g.written)
	}
}
