// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package admission

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// renameRefusedOnce is a fault that refuses the first rename of name with EPERM, as the system does for an
// entry carrying the user immutable flag.
func renameRefusedOnce(name string) func(op, dir, n string) error {
	done := false
	return func(op, _, n string) error {
		if op == "rename" && n == name && !done {
			done = true
			return unix.EPERM
		}
		return nil
	}
}

// A left-over staging directory's entry that carries the user immutable flag is merged into the entries
// directory after setup clears the flag, as the relink does for a link; it is not left to stop every setup.
func TestSetupClearsTheUserImmutableFlagOnAMergedEntry(t *testing.T) {
	r := newRig(t, bigMac())
	names := admitN(t, r, 1)
	stage := leftover(t, r, stageDir(r, 1), names...)
	want := ino(t, filepath.Join(stage, names[0]))
	var cleared []uint32
	err := Setup(r.setupCfg(func(c *SetupConfig) {
		c.fault = renameRefusedOnce(names[0])
		c.flagsOf = func(st unix.Stat_t) uint32 {
			if st.Ino == want {
				return flagUserImmutable
			}
			return 0
		}
		c.fchflags = func(_ int, flags uint32) error { cleared = append(cleared, flags); return nil }
	}))
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if len(cleared) != 1 || cleared[0] != 0 {
		t.Fatalf("fchflags calls = %v, want one with 0", cleared)
	}
	wantEntries(t, r, names, "the merge past a uchg entry")
	if n := counted(t, r); n != 1 {
		t.Fatalf("a helper counts %d of 1 entries", n)
	}
	wantLayout(t, r)
}

// A flagged entry setup cannot clear (a directory of sock/) stops it with the path and the command that clears
// the flag, where it once stopped on a bare error.
func TestSetupNamesTheFlagOnAMovedDirectoryEntry(t *testing.T) {
	r := newRig(t, bigMac())
	if err := Setup(r.setupCfg()); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(filepath.Dir(r.dir), sockName)
	child := filepath.Join(sock, "u501")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	r.fs.set(child, 501)
	if err := os.Chmod(sock, 0o755); err != nil { // not exact: its sound children move into a new sock/
		t.Fatal(err)
	}
	err := Setup(r.setupCfg(func(c *SetupConfig) {
		c.fault = renameRefusedOnce("u501")
		c.flagsOf = func(unix.Stat_t) uint32 { return flagUserImmutable }
		c.fchflags = func(int, uint32) error { t.Error("fchflags ran on a directory"); return nil }
	}))
	if err == nil || !strings.Contains(err.Error(), child) || !strings.Contains(err.Error(), "chflags nouchg,nouappnd") {
		t.Fatalf("Setup = %v; want an error naming %s and chflags nouchg,nouappnd", err, child)
	}
}
