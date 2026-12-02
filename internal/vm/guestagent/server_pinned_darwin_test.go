// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// pinnedServer is a Server whose Root holds the system roots, with the agent home's .wardyn a link to a
// directory elsewhere when linked.
func pinnedServer(t *testing.T, linked bool) (s *Server, elsewhere string) {
	t.Helper()
	s = &Server{Root: t.TempDir()}
	if err := os.MkdirAll(s.path("/etc/ssl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(MacSystemRoots), []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	elsewhere = t.TempDir()
	if linked {
		if err := os.MkdirAll(s.path(MacAgentHome), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, s.path(MacAgentHome+"/.wardyn")); err != nil {
			t.Fatal(err)
		}
	}
	return s, elsewhere
}

func TestDarwinWriteFileWritesThroughThePinnedPath(t *testing.T) {
	s, _ := pinnedServer(t, false)
	f := File{Path: MacClaudeCodeManagedSettingsPath, Mode: 0o644, Content: []byte(`{"a":1}`)}
	if err := s.writeFile(f); err != nil {
		t.Fatal(err)
	}
	dst := s.path(f.Path)
	if b, _ := os.ReadFile(dst); string(b) != `{"a":1}` {
		t.Errorf("content = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
}

func TestDarwinWriteFileRefusesALinkedParent(t *testing.T) {
	s, elsewhere := pinnedServer(t, true)
	err := s.writeFile(File{Path: MacCABundlePath, Mode: 0o644, Content: []byte("CA")})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)

	// A managed directory that is itself a link to somewhere else.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(s.path(MacClaudeCodeManagedDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, s.path(MacClaudeCodeManagedDir)); err != nil {
		t.Fatal(err)
	}
	err = s.writeFile(File{Path: MacClaudeCodeManagedSettingsPath, Mode: 0o644, Content: []byte("{}")})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("managed dir link: err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, other)
}

func TestDarwinBuildCABundleRefusesALinkedParent(t *testing.T) {
	s, elsewhere := pinnedServer(t, true)
	err := s.buildCA([]File{{Path: MacCABundlePath, Content: []byte("CA\n")}})
	if !errors.Is(err, ErrUnsafeParent) {
		t.Fatalf("err = %v, want ErrUnsafeParent", err)
	}
	emptyDir(t, elsewhere)
}

func TestDarwinBuildCABundleWritesRootsThenTheRunCA(t *testing.T) {
	s, _ := pinnedServer(t, false)
	if err := s.buildCA([]File{{Path: MacCABundlePath, Content: []byte("CA\n")}}); err != nil {
		t.Fatal(err)
	}
	dst := s.path(MacCAFullPath)
	if b, _ := os.ReadFile(dst); string(b) != "SYSTEM ROOTS\nCA\n" {
		t.Errorf("bundle = %q", b)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v; want 0644", fi, err)
	}
	if es, _ := os.ReadDir(filepath.Dir(dst)); len(es) != 1 {
		t.Errorf("a temp file was left: %v", es)
	}
}

func TestDarwinWriteFileReplacesALinkAtTheFileName(t *testing.T) {
	s, _ := pinnedServer(t, false)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := s.path(MacCodexRequirementsPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, dst); err != nil {
		t.Fatal(err)
	}
	if err := s.writeFile(File{Path: MacCodexRequirementsPath, Mode: 0o644, Content: []byte("new")}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the write followed the link: victim = %q", b)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Errorf("file = %q", b)
	}
}
