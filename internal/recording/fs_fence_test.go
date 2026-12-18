// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestFSStore_ErasureSurvivesSweepAndRecreatedCast(t *testing.T) {
	root := t.TempDir()
	s, _ := NewFSStore(root)
	if _, err := s.DeleteRun(t.Context(), "run"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "run.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the erased run's lock file: %v", err)
	}
	if _, err := s.Sweep(-time.Hour); err != nil {
		t.Fatal(err)
	}
	s, _ = NewFSStore(root)
	for _, key := range []string{"run", "run~attach", "run~part-2"} {
		if err := os.WriteFile(filepath.Join(root, key+".cast"), []byte("external writer"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.OpenCast(t.Context(), key); !errors.Is(err, ErrErased) {
			t.Fatalf("recreated OpenCast = %v", err)
		}
		if _, _, err := s.StatAndTail(t.Context(), key, 32); !errors.Is(err, ErrErased) {
			t.Fatalf("recreated StatAndTail = %v", err)
		}
		if err := s.SaveCast(t.Context(), key, strings.NewReader("late")); !errors.Is(err, ErrErased) {
			t.Fatalf("save after sweep/restart = %v", err)
		}
	}
	if n, err := s.DeleteRun(t.Context(), "run"); err != nil || n != 3 {
		t.Fatalf("repeat erasure = %d, %v", n, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "run.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the lock file the refused saves made outlived the repeat erasure: %v", err)
	}
}

// A run's lock file goes with a whole-run erasure (DeleteRun of a bare id, DeleteRuns), and only then: a composite
// erasure leaves the run live, and the sweep keeps a live run's lock file however old.
func TestFSStore_RunLockFileGoesWithTheRun(t *testing.T) {
	root := t.TempDir()
	s, _ := NewFSStore(root)
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(root, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return err == nil
	}
	for _, key := range []string{"a", "a~part-2", "b", "c"} {
		if err := s.SaveCast(t.Context(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Sweep(-time.Hour); err != nil {
		t.Fatal(err)
	}
	if !exists("a.lock") || !exists("b.lock") || !exists("c.lock") {
		t.Fatal("the sweep removed a live run's lock file")
	}
	if err := s.SaveCast(t.Context(), "a~part-2", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteRun(t.Context(), "a~part-2"); err != nil {
		t.Fatal(err)
	}
	if !exists("a.lock") {
		t.Fatal("a composite erasure removed the run's lock file")
	}
	if _, err := s.DeleteRun(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteRuns(t.Context(), []string{"b", "missing"}); err != nil || n != 0 { // the sweep took b.cast
		t.Fatalf("DeleteRuns = %d, %v", n, err)
	}
	if exists("a.lock") || exists("b.lock") || exists("missing.lock") || !exists("c.lock") {
		t.Fatal("after erasing a and b: want only c.lock")
	}
	if err := s.SaveCast(t.Context(), "b", strings.NewReader("late")); !errors.Is(err, ErrErased) {
		t.Fatalf("save after the lock file went = %v", err)
	}
}

// An in-place save whose copy fails part way leaves the file partial and its guard not Placed, so the save's audit
// does not say its bytes replaced the recording; one that copies them all is Placed.
func TestFSStore_FailedInPlaceCopyIsNotPlaced(t *testing.T) {
	root := t.TempDir()
	s, _ := NewFSStore(root)
	if err := s.SaveRecordingFile(t.Context(), "run.cast", strings.NewReader("old bytes")); err != nil {
		t.Fatal(err)
	}
	orig := copyInPlace
	t.Cleanup(func() { copyInPlace = orig })
	boom := errors.New("disk full")
	copyInPlace = func(dst io.Writer, src io.Reader) (int64, error) {
		n, _ := io.CopyN(dst, src, 2)
		return n, boom
	}
	failed := &placedGuard{}
	if err := s.SaveRecordingFile(WithSaveGuard(t.Context(), failed), "run.cast", strings.NewReader("new bytes")); !errors.Is(err, boom) {
		t.Fatalf("failed in-place save = %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "run.cast"))
	if failed.placed || failed.written || string(got) != "ne" {
		t.Fatalf("failed in-place copy: Placed %v, Written %v, file %q", failed.placed, failed.written, got)
	}
	copyInPlace = orig
	ok := &placedGuard{}
	if err := s.SaveRecordingFile(WithSaveGuard(t.Context(), ok), "run.cast", strings.NewReader("new bytes")); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(root, "run.cast"))
	if !ok.placed || !ok.written || string(got) != "new bytes" {
		t.Fatalf("in-place copy: Placed %v, Written %v, file %q", ok.placed, ok.written, got)
	}
}

func TestFSStore_FencePathsRefuseSymlinks(t *testing.T) {
	for _, path := range []string{".erased", "run.lock", ".erased/run.cast"} {
		t.Run(path, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			s, _ := NewFSStore(root)
			target := outside
			if path != ".erased" {
				if strings.Contains(path, "/") {
					if err := os.Mkdir(filepath.Join(root, filepath.Dir(path)), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				target = filepath.Join(outside, "untouched")
				if err := os.WriteFile(target, []byte("private"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, filepath.Join(root, path)); err != nil {
				t.Fatal(err)
			}
			if err := s.SaveCast(t.Context(), "run", strings.NewReader("cast")); err == nil {
				t.Fatal("save followed a fence symlink")
			}
			if _, err := s.DeleteRun(t.Context(), "run"); err == nil {
				t.Fatal("erase followed a fence symlink")
			}
			if _, err := s.OpenCast(t.Context(), "run"); err == nil {
				t.Fatal("read ignored a fence symlink")
			}
			entries, _ := os.ReadDir(outside)
			if path != ".erased" {
				data, _ := os.ReadFile(target)
				if string(data) != "private" || len(entries) != 1 {
					t.Fatal("outside file changed")
				}
			} else if len(entries) != 0 {
				t.Fatal("fence files escaped root")
			}
		})
	}
}

func TestFSStore_FenceLockCancellation(t *testing.T) {
	rootPath := t.TempDir()
	s, _ := NewFSStore(rootPath)
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock, err := lockFSRun(t.Context(), root, "run")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	for _, action := range []string{"save", "fallback", "erase", "open", "stat"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			var err error
			switch action {
			case "save":
				err = s.SaveCast(ctx, "run~part-2", strings.NewReader("late"))
			case "fallback":
				err = s.SaveRecordingFile(ctx, "run~part-2.log", strings.NewReader("late"))
			case "erase":
				_, err = s.DeleteRun(ctx, "run")
			case "open":
				_, err = s.OpenCast(ctx, "run")
			case "stat":
				_, _, err = s.StatAndTail(ctx, "run", 32)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancelled %s = %v", action, err)
			}
		})
	}
	if err := s.SaveCast(t.Context(), "distinct", strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCast(t.Context(), "run", strings.NewReader("after cancellation")); err != nil {
		t.Fatal(err)
	}
	entries, _ := filepath.Glob(filepath.Join(rootPath, ".tmp-cast-*"))
	if len(entries) != 0 {
		t.Fatalf("cancelled write leaked temp files: %v", entries)
	}
}

func TestFSStore_FIFODoesNotPinErasure(t *testing.T) {
	root := t.TempDir()
	s, _ := NewFSStore(root)
	if err := unix.Mkfifo(filepath.Join(root, "run.cast"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.OpenCast(ctx, "run"); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("opened FIFO as a recording")
		}
	case <-ctx.Done():
		t.Fatal("FIFO pinned the run lock")
	}
	if _, err := s.DeleteRun(ctx, "run"); err != nil {
		t.Fatal(err)
	}
}
