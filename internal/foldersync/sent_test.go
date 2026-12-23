// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A file this sync only pulled is the sandbox's: deleting or renaming the laptop's copy leaves it there.
func TestSync_DeletingOrRenamingAPulledCopyKeepsTheSandboxOriginal(t *testing.T) {
	for _, rename := range []bool{false, true} {
		sy, box, root := pipeSyncer(t, true)
		putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644) // an all-empty tree deletes nothing
		putSyncFile(t, filepath.Join(box, "result.txt"), "the agent's", 0o644)
		pass(t, sy)
		var err error
		if rename {
			err = os.Rename(filepath.Join(root, "result.txt"), filepath.Join(root, "mine.txt"))
		} else {
			err = os.Remove(filepath.Join(root, "result.txt"))
		}
		if err != nil {
			t.Fatal(err)
		}
		rep := pass(t, sy)
		if got := getSyncFile(t, filepath.Join(box, "result.txt")); got != "the agent's" || len(rep.DeletedRemote)+len(rep.Renamed) != 0 {
			t.Errorf("rename=%v: sandbox original = %q, deleted %v, renamed %v", rename, got, rep.DeletedRemote, rep.Renamed)
		}
	}
}

// A push that cannot finish leaves the sandbox's complete copy, and no temp file, behind.
func TestSync_AFailedPushKeepsTheSandboxCopy(t *testing.T) {
	sy, box, root := pipeSyncer(t, false)
	p := filepath.Join(root, "a.txt")
	putSyncFile(t, p, "first version", 0o644)
	pass(t, sy)
	before := sy.State.Files["a.txt"]

	// The laptop's file is shorter than the walk listed: it shrank while syncing.
	putSyncFile(t, p, "short", 0o644)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	walked := syncFile{localSide(fi), fi.Mode()}
	walked.side.Size += 100
	rep := NewReport()
	if err := sy.push(context.Background(), "a.txt", walked, rep); err != nil {
		t.Fatal(err)
	}
	if got := getSyncFile(t, filepath.Join(box, "a.txt")); got != "first version" || sy.State.Files["a.txt"] != before {
		t.Errorf("sandbox = %q, record = %+v: a short read must change neither", got, sy.State.Files["a.txt"])
	}
	if len(rep.Pushed) != 0 || len(rep.Refused) != 1 {
		t.Errorf("pushed %v, refused %v", rep.Pushed, rep.Refused)
	}
	if left, _ := filepath.Glob(filepath.Join(box, uploadTempPrefix+"*")); len(left) != 0 {
		t.Errorf("left in the sandbox: %v", left)
	}
}

// An upload cut off by a lost connection is never pulled, and is removed once it is old.
func TestSync_AnAbandonedUploadIsNotPulledAndIsRemovedOnceOld(t *testing.T) {
	sy, box, root := pipeSyncer(t, true)
	old, recent := uploadTempPrefix+strings.Repeat("a", 16), uploadTempPrefix+strings.Repeat("b", 16)
	for _, n := range []string{old, recent} {
		putSyncFile(t, filepath.Join(box, n), "part", 0o644)
	}
	at := time.Now().Add(-2 * uploadTempKept)
	if err := os.Chtimes(filepath.Join(box, old), at, at); err != nil {
		t.Fatal(err)
	}
	if rep := pass(t, sy); len(rep.Pulled) != 0 {
		t.Errorf("pulled %v", rep.Pulled)
	}
	if _, err := os.Stat(filepath.Join(box, old)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old upload is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(box, recent)); err != nil {
		t.Errorf("a recent upload, maybe another sync's, was removed: %v", err)
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Errorf("the laptop got %v", ents)
	}
}

// Conflict copies an earlier pass kept do not spend the next pass's pull budget, so a pass over the
// budget moves on to the copies still owed.
func TestPass_KeptConflictCopiesAreNotFetchedAgain(t *testing.T) {
	sy, box, root := runnerSyncer(t, true)
	putSyncFile(t, filepath.Join(root, "keep.txt"), "k", 0o644)
	names := []string{"a.txt", "b.txt", "c.txt"}
	for _, n := range names {
		putSyncFile(t, filepath.Join(root, n), "base", 0o644)
	}
	pass(t, sy)
	later := time.Now().Add(time.Hour)
	for _, n := range names {
		if err := os.Remove(filepath.Join(root, n)); err != nil {
			t.Fatal(err)
		}
		putSyncFile(t, filepath.Join(box, n), "0123456789", 0o644)
		if err := os.Chtimes(filepath.Join(box, n), later, later); err != nil {
			t.Fatal(err)
		}
	}
	sy.Opts.MaxPullBytes = 20 // two of the three
	// The laptop's rules leave the copies out, as the docs suggest, so none is sent back.
	putSyncFile(t, filepath.Join(root, ".wardynignore"), "* (sandbox conflict *)*\n", 0o644)

	if rep := pass(t, sy); !slices.Equal(rep.Kept, []string{"a.txt", "b.txt"}) || rep.Unsynced != 1 {
		t.Fatalf("first pass kept %v, unsynced %d; want a.txt and b.txt, and 1", rep.Kept, rep.Unsynced)
	}
	st, err := LoadState(sy.StateFile, root, box)
	if err != nil {
		t.Fatal(err)
	}
	sy.State = st
	rep := pass(t, sy)
	if !slices.Equal(rep.Kept, []string{"c.txt"}) || rep.Unsynced != 0 || rep.BytesIn != 10 {
		t.Errorf("second pass kept %v, unsynced %d, read %d bytes; want c.txt alone", rep.Kept, rep.Unsynced, rep.BytesIn)
	}
	// A copy the person deleted is fetched again.
	if err := os.Remove(filepath.Join(root, conflictNames("a.txt", testTag)[0])); err != nil {
		t.Fatal(err)
	}
	if rep := pass(t, sy); !slices.Equal(rep.Kept, []string{"a.txt"}) {
		t.Errorf("after deleting a.txt's copy, kept %v", rep.Kept)
	}
}

// Each pair of directories keeps its own state, and an earlier release's per-run state is taken over by
// the pair it is for alone.
func TestAdoptState_TakesOverOnlyItsOwnPair(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	top, err := StateRoot()
	if err != nil {
		t.Fatal(err)
	}
	old, _ := statePath("run-1")
	st := &State{Local: "/front", Remote: "/home/agent/front", Files: map[string]FileSeen{"a": {}}}
	if err := st.SaveUnder(old, top); err != nil {
		t.Fatal(err)
	}
	load := func(local, remote string) *State {
		t.Helper()
		file, err := StatePath("run-1", local, remote)
		if err != nil {
			t.Fatal(err)
		}
		if err := AdoptState(file, local, remote, "run-1", "RUN-1"); err != nil {
			t.Fatal(err)
		}
		got, err := LoadState(file, local, remote)
		if err != nil {
			t.Fatal(err)
		}
		if err := got.SaveUnder(file, top); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := load("/back", "/home/agent/back"); len(got.Files) != 0 {
		t.Errorf("another pair took the state: %+v", got)
	}
	for range 2 { // taken over, then its own
		if got := load("/front", "/home/agent/front"); len(got.Files) != 1 {
			t.Errorf("the pair lost its state: %+v", got)
		}
	}
	if err := os.WriteFile(old, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, _ := StatePath("run-1", "/new", "/home/agent/new")
	if err := AdoptState(file, "/new", "/home/agent/new", "run-1"); err == nil {
		t.Error("an unreadable earlier state was ignored")
	}
}
