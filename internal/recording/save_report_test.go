// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// FSStore reports a part held as a link as replaced with no previous length, a stored zero-length part as replaced from
// zero bytes, and a part it cannot read to compare as replaced, storing the upload all the same.
func TestFSStore_SaveReportNamesTheEntryItReplaced(t *testing.T) {
	const runID = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name  string
		place func(t *testing.T, root, dst string)
		want  SaveReport
	}{
		{"link", func(t *testing.T, root, dst string) {
			if err := os.WriteFile(filepath.Join(root, "elsewhere"), []byte("ten bytes!"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", dst); err != nil {
				t.Fatal(err)
			}
		}, SaveReport{Replaced: true, PrevBytes: -1, Bytes: 4}},
		{"empty file", func(t *testing.T, _, dst string) {
			if err := os.WriteFile(dst, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, SaveReport{Replaced: true, PrevBytes: 0, Bytes: 4}},
		{"unreadable file of the same length", func(t *testing.T, _, dst string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a file whatever its mode")
			}
			if err := os.WriteFile(dst, []byte("abcd"), 0o000); err != nil {
				t.Fatal(err)
			}
		}, SaveReport{Replaced: true, PrevBytes: 4, Bytes: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			s, err := NewFSStore(root)
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(root, CastKey(runID, "part-2")+".cast")
			tc.place(t, root, dst)
			var rep SaveReport
			if err := s.SaveCastNamed(WithSaveReport(context.Background(), &rep), runID, "part-2", strings.NewReader("data")); err != nil {
				t.Fatal(err)
			}
			if rep != tc.want {
				t.Fatalf("report %+v, want %+v", rep, tc.want)
			}
			if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() || fi.Size() != 4 {
				t.Fatalf("stored entry %v %v, want a 4-byte file", fi, err)
			}
			if got, err := os.ReadFile(filepath.Join(root, "elsewhere")); tc.name == "link" && (err != nil || string(got) != "ten bytes!") {
				t.Fatalf("the link's target now holds %q (%v), want it untouched", got, err)
			}
		})
	}
}

// A directory sync that fails after the rename fails the save, but the bytes stand, so the save still reports the part
// it replaced: the upload's failure row carries it.
func TestFSStore_SaveReportSurvivesAFailedDirectorySync(t *testing.T) {
	const runID = "33333333-3333-4333-8333-333333333333"
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.SaveCast(ctx, runID, strings.NewReader("newer, longer")); err != nil {
		t.Fatal(err)
	}
	syncDir = func(*os.File) error { return syscall.EIO }
	var rep SaveReport
	if err := s.SaveCast(WithSaveReport(ctx, &rep), runID, strings.NewReader("older")); !errors.Is(err, syscall.EIO) {
		t.Fatalf("save error %v, want the sync's EIO", err)
	}
	if want := (SaveReport{Replaced: true, PrevBytes: 13, Bytes: 5}); rep != want {
		t.Fatalf("report %+v, want %+v", rep, want)
	}
}
