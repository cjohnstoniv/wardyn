// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package guestagent

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriteCAFullIsSystemRootsThenTheRunCA(t *testing.T) {
	dir := t.TempDir()
	roots := filepath.Join(dir, "cert.pem")
	if err := os.WriteFile(roots, []byte("ROOTS"), 0o644); err != nil { // no trailing newline
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "ca-bundle.pem")
	fd := openDirFD(t, dir)
	if err := writeCAFull(roots, []byte("RUNCA\n"), fd, dir, "ca-bundle.pem"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "ROOTS\nRUNCA\n" {
		t.Errorf("bundle = %q", b)
	}
	if err := writeCAFull(filepath.Join(dir, "missing"), []byte("x"), fd, dir, "ca-bundle.pem"); err == nil {
		t.Error("a missing system roots file was accepted")
	}
}

func TestWriteCAFullReplacesALinkAtTheBundleName(t *testing.T) {
	dir := t.TempDir()
	roots := filepath.Join(dir, "cert.pem")
	_ = os.WriteFile(roots, []byte("ROOTS\n"), 0o644)
	victim := filepath.Join(dir, "victim")
	_ = os.WriteFile(victim, []byte("keep"), 0o600)
	dst := filepath.Join(dir, "ca-bundle.pem")
	if err := os.Symlink(victim, dst); err != nil {
		t.Fatal(err)
	}
	if err := writeCAFull(roots, []byte("RUNCA\n"), openDirFD(t, dir), dir, "ca-bundle.pem"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the write followed the link: victim = %q", b)
	}
	if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("bundle = %v, %v; want the link replaced by a file", fi, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "ROOTS\nRUNCA\n" {
		t.Errorf("bundle = %q", b)
	}
}

// openDirFD is dir as a descriptor, closed with the test.
func openDirFD(t *testing.T, dir string) int {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}
