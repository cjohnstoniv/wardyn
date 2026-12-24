// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package atomicfile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWrite_ReplacesTheFileAtItsMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	for _, mode := range []os.FileMode{0o400, 0o644} {
		if err := Write(path, []byte(mode.String()), mode); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		fi, serr := os.Stat(path)
		if err != nil || serr != nil || string(b) != mode.String() || fi.Mode().Perm() != mode {
			t.Fatalf("file = %q at %v (%v, %v); want %v", b, fi.Mode(), err, serr, mode)
		}
	}
}

// A write or a sync that fails leaves the old file and no temporary one. Mutation: rename before the sync, and a power
// loss can leave the new name with none of its bytes.
func TestWriteFrom_AFailureKeepsTheOldFile(t *testing.T) {
	full := errors.New("disk full")
	orig := syncFile
	t.Cleanup(func() { syncFile = orig })
	for name, c := range map[string]struct{ write, sync error }{"write": {write: full}, "sync": {sync: full}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "f")
			syncFile = orig
			if err := Write(path, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			syncFile = func(*os.File) error { return c.sync }
			err := WriteFrom(path, 0o600, func(w io.Writer) error { _, _ = io.WriteString(w, "new"); return c.write })
			if !errors.Is(err, full) {
				t.Fatalf("WriteFrom = %v, want the failure", err)
			}
			if b, _ := os.ReadFile(path); string(b) != "old" {
				t.Errorf("file = %q, want the old one", b)
			}
			if ents, _ := os.ReadDir(dir); len(ents) != 1 {
				t.Errorf("%d entries left, want the old file alone", len(ents))
			}
		})
	}
}
