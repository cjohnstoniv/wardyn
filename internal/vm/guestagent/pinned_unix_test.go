// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func putBytes(s string) func(*os.File) error {
	return func(f *os.File) error { _, err := f.WriteString(s); return err }
}

func emptyDir(t *testing.T, dir string) {
	t.Helper()
	if es, err := os.ReadDir(dir); err != nil || len(es) != 0 {
		t.Errorf("%s = %v, %v; want empty", dir, es, err)
	}
}

func TestWritePinnedMakesParentsAndWritesWithTheMode(t *testing.T) {
	root := t.TempDir()
	if err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o644, putBytes("CA")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "Users/agent/.wardyn/ca.pem")
	if b, _ := os.ReadFile(dst); string(b) != "CA" {
		t.Errorf("content = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(dst)); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("made parent = %v, %v; want 0755", fi, err)
	}
	if err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o600, putBytes("NEW")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "NEW" {
		t.Errorf("rewrite = %q", b)
	}
	if es, _ := os.ReadDir(filepath.Dir(dst)); len(es) != 1 {
		t.Errorf("a temp file was left: %v", es)
	}
}

func TestWritePinnedRefusesALinkedParent(t *testing.T) {
	for name, link := range map[string]string{"the last parent": "Users/agent/.wardyn", "an ancestor": "Users/agent"} {
		t.Run(name, func(t *testing.T) {
			root, elsewhere := t.TempDir(), t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(link)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
			err := writePinned(root, "/Users/agent/.wardyn/ca.pem", 0o644, putBytes("CA"))
			if !errors.Is(err, ErrUnsafeParent) {
				t.Fatalf("err = %v, want ErrUnsafeParent", err)
			}
			emptyDir(t, elsewhere)
		})
	}
}

func TestWritePinnedRefusesADanglingLinkAndAFileAsAParent(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(filepath.Join(elsewhere, "gone"), filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/d/f", 0o644, putBytes("x")); !errors.Is(err, ErrUnsafeParent) {
		t.Errorf("dangling link: %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/file/f", 0o644, putBytes("x")); !errors.Is(err, ErrUnsafeParent) {
		t.Errorf("file as a parent: %v, want ErrUnsafeParent", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "file")); string(b) != "keep" {
		t.Errorf("the file = %q", b)
	}
}

func TestWritePinnedReplacesALinkAtTheFileNameWithoutFollowingIt(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if err := writePinned(root, "/f", 0o644, putBytes("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the write followed the link: victim = %q", b)
	}
	if fi, err := os.Lstat(filepath.Join(root, "f")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("f = %v, %v; want the regular file", fi, err)
	}
}

func TestWritePinnedFailureLeavesNoTempFile(t *testing.T) {
	root := t.TempDir()
	if err := writePinned(root, "/d/f", 0o644, func(*os.File) error { return errors.New("no") }); err == nil {
		t.Fatal("a failed fill was accepted")
	}
	emptyDir(t, filepath.Join(root, "d"))
}

func TestWritePinnedRefusesUncleanPaths(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"rel/f", "/a/../f", "/a//f", "/"} {
		if err := writePinned(root, p, 0o644, putBytes("x")); err == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestResolveSystemLinks(t *testing.T) {
	for in, want := range map[string]string{
		"/etc/codex/requirements.toml": "/private/etc/codex/requirements.toml",
		"/var/run/wardyn/x":            "/private/var/run/wardyn/x",
		"/tmp/x":                       "/private/tmp/x",
		"/Library/Application Support": "/Library/Application Support",
		"/Users/agent/.wardyn/ca.pem":  "/Users/agent/.wardyn/ca.pem",
		"/etcetera/x":                  "/etcetera/x",
		"/private/etc/zshenv":          "/private/etc/zshenv",
	} {
		if got := resolveSystemLinks(in); got != want {
			t.Errorf("resolveSystemLinks(%q) = %q, want %q", in, got, want)
		}
	}
}

// In a parent the agent user can write, the walk never changes the mode of a directory it opens: it cannot tell
// the one it made from one put in the slot between the make and the open. A directory already there keeps its mode.
func TestWritePinnedLeavesModesAloneInAParentOnlyRootChanges(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	for _, trusted := range []bool{true, false} {
		root := t.TempDir()
		odd := filepath.Join(root, "home", "odd")
		if err := os.MkdirAll(odd, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(odd, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "home"), 0o755); err != nil {
			t.Fatal(err)
		}
		uid := uint32(os.Getuid())
		if !trusted {
			uid++ // the test user is the agent: the parents are not root's
		}
		setVar(t, &trustedOwnerUID, uid)
		for _, p := range []string{"/home/a/b/f", "/home/odd/c/f"} {
			if err := writePinned(root, p, 0o644, putBytes("x")); err != nil {
				t.Fatal(err)
			}
		}
		// Mkdirat's 0755 under umask 077 is 0700; 0755 is set only below a parent only root can change.
		for d, want := range map[string]os.FileMode{"home/a": 0o700, "home/a/b": 0o700, "home/odd/c": 0o700} {
			if trusted && strings.HasPrefix(d, "home/a") {
				want = 0o755
			}
			if fi, err := os.Stat(filepath.Join(root, d)); err != nil || fi.Mode().Perm() != want {
				t.Errorf("trusted=%v: made %s = %v, %v; want %v", trusted, d, fi, err, want)
			}
		}
		if fi, _ := os.Stat(odd); fi.Mode().Perm() != 0o777 {
			t.Errorf("trusted=%v: the existing directory = %v, want 0777 unchanged", trusted, fi.Mode())
		}
	}
}
