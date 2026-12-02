// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// caFixture is a guest root with a /tmp, and a victim directory elsewhere that holds one file.
func caFixture(t *testing.T) (root, victim string) {
	t.Helper()
	root = t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	victim = mkdirMode(t, filepath.Join(t.TempDir(), "victim"), 0o700)
	if err := os.WriteFile(filepath.Join(victim, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, victim
}

// untouched fails the test when dir's mode or its file's content is not what caFixture made.
func untouched(t *testing.T, dir string) {
	t.Helper()
	if fi, err := os.Stat(dir); err != nil || fi.Mode() != os.ModeDir|0o700 {
		t.Errorf("%s = %v, %v; want mode drwx------ unchanged", dir, fi, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "keep")); string(b) != "keep" {
		t.Errorf("%s/keep = %q", dir, b)
	}
	if names := entries(t, dir); len(names) != 1 {
		t.Errorf("%s holds %v, want only keep", dir, names)
	}
}

func TestOpenCADirMakesAndVerifiesTheDirectory(t *testing.T) {
	for _, existing := range []bool{false, true} {
		root, _ := caFixture(t)
		dir := filepath.Join(root, "tmp", "wardyn")
		if existing {
			mkdirMode(t, dir, 0o755)
		}
		fd, err := openCADir(root, "/tmp/wardyn")
		if err != nil {
			t.Fatalf("existing=%v: %v", existing, err)
		}
		_ = unix.Close(fd)
		if fi, err := os.Stat(dir); err != nil || fi.Mode() != os.ModeDir|os.ModeSticky|0o777 {
			t.Errorf("existing=%v: CA dir = %v, %v; want sticky 1777", existing, fi, err)
		}
	}
}

func TestOpenCADirRefusesALinkAndLeavesItsTargetAlone(t *testing.T) {
	root, victim := caFixture(t)
	if err := os.Symlink(victim, filepath.Join(root, "tmp", "wardyn")); err != nil {
		t.Fatal(err)
	}
	if _, err := openCADir(root, "/tmp/wardyn"); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("a linked CA dir = %v, want ErrUnsafeParent", err)
	}
	untouched(t, victim)
}

func TestOpenCADirRefusesADirectoryAnotherUserOwns(t *testing.T) {
	root, victim := caFixture(t)
	if err := os.Rename(victim, filepath.Join(root, "tmp", "wardyn")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "tmp", "wardyn")
	setVar(t, &trustedOwnerUID, uint32(os.Getuid())+1) // the test user is the foreign one now
	if _, err := openCADir(root, "/tmp/wardyn"); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("a CA dir another user owns = %v, want ErrUnsafeParent", err)
	}
	untouched(t, dir)
	trustedOwnerUID = uint32(os.Getuid()) // the expected owner: the same directory is taken
	fd, err := openCADir(root, "/tmp/wardyn")
	if err != nil {
		t.Fatalf("the expected owner's CA dir: %v", err)
	}
	_ = unix.Close(fd)
	if fi, _ := os.Stat(dir); fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o777 {
		t.Errorf("a verified CA dir = %v, want 1777", fi.Mode())
	}
}

func TestOpenCADirRefusesALinkedParent(t *testing.T) {
	root, victim := caFixture(t)
	if err := os.Remove(filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(victim), filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	if _, err := openCADir(root, "/tmp/wardyn"); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("a linked /tmp = %v, want ErrUnsafeParent", err)
	}
	if names := entries(t, filepath.Dir(victim)); len(names) != 1 || names[0] != "victim" {
		t.Errorf("the link's target holds %v, want only victim", names)
	}
}

func TestWriteRunCAWritesBothFilesThroughOneVerifiedDirectory(t *testing.T) {
	root, _ := caFixture(t)
	roots := filepath.Join(t.TempDir(), "roots.crt")
	if err := os.WriteFile(roots, []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{Root: root, CADir: "/tmp/wardyn", SystemRoots: roots}
	if err := s.writeRunCA("PEM\n"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "tmp", "wardyn")
	for name, want := range map[string]string{"mitm-ca.pem": "PEM\n", "ca-bundle.pem": "SYSTEM ROOTS\nPEM\n"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		fi, serr := os.Stat(filepath.Join(dir, name))
		if err != nil || serr != nil || string(b) != want || fi.Mode() != 0o644 {
			t.Errorf("%s = %q, %v, %v; want %q at 0644", name, b, err, fi, want)
		}
	}
	if fi, _ := os.Stat(dir); fi.Mode() != os.ModeDir|os.ModeSticky|0o777 {
		t.Errorf("CA dir = %v, want sticky 1777", fi.Mode())
	}
	if names := entries(t, dir); len(names) != 2 {
		t.Errorf("CA dir holds %v, want the two files and no temp file", names)
	}
}

func TestWriteRunCARefusesALinkedCADirWithoutWritingOrChangingIt(t *testing.T) {
	root, victim := caFixture(t)
	if err := os.Symlink(victim, filepath.Join(root, "tmp", "wardyn")); err != nil {
		t.Fatal(err)
	}
	roots := filepath.Join(t.TempDir(), "roots.crt")
	_ = os.WriteFile(roots, []byte("SYSTEM ROOTS\n"), 0o644)
	s := &Server{Root: root, CADir: "/tmp/wardyn", SystemRoots: roots}
	if err := s.writeRunCA("PEM\n"); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("writeRunCA through a linked CA dir = %v, want ErrUnsafeParent", err)
	}
	untouched(t, victim)
}

func TestWriteFileRefusesALinkedAncestorAndWritesAnOrdinaryPath(t *testing.T) {
	root := t.TempDir()
	victim := mkdirMode(t, filepath.Join(t.TempDir(), "victim"), 0o700)
	if err := os.Symlink(victim, filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	s := &Server{Root: root}
	if err := s.writeFile(File{Path: "/etc/managed/requirements.toml", Mode: 0o644, Content: []byte("x")}); !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("writeFile through a linked /etc = %v, want ErrUnsafeParent", err)
	}
	if names := entries(t, victim); len(names) != 0 {
		t.Errorf("the link's target holds %v, want nothing", names)
	}
	if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o700 {
		t.Errorf("victim mode = %v, want 0700", fi.Mode())
	}

	s.Cred = &syscall.Credential{Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())}
	f := File{Path: "/home/agent/.config/x.json", Mode: 0o640, AgentOwned: true, Content: []byte(`{"a":1}`)}
	if err := s.writeFile(f); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(root, f.Path)
	fi, err := os.Stat(p)
	if b, _ := os.ReadFile(p); err != nil || string(b) != `{"a":1}` || fi.Mode() != 0o640 {
		t.Errorf("%s = %q, %v, %v; want the content at 0640", p, b, err, fi)
	}
	if fi, _ := os.Stat(filepath.Dir(p)); fi.Mode() != os.ModeDir|0o755 {
		t.Errorf("a made parent = %v, want 0755", fi.Mode())
	}
}

func TestWriteFileChecksTheCeilingChainInTheFixtureRoot(t *testing.T) {
	root := t.TempDir() // the test user's, so not root's: the host's own /etc is not what is read
	s := &Server{Root: root}
	err := s.writeFile(File{Path: "/etc/codex/requirements.toml", Mode: 0o644, Content: []byte("x")})
	if err == nil || !strings.Contains(err.Error(), "managed file directory / must be a directory owned by root") {
		t.Fatalf("writeFile in a ceiling dir under a user-owned Root = %v, want the root-ownership refusal of its /", err)
	}
	if names := entries(t, root); len(names) != 0 {
		t.Errorf("Root holds %v, want nothing written", names)
	}
}
