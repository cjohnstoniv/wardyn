// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The mount a folder is on is the same from statx and from /proc/self/fdinfo, a folder below the home is on the
// home's mount, and /proc, another mount, is told apart by both.
func TestFdMountAgreesWithFdinfo(t *testing.T) {
	h := newHome(t)
	open := func(p string) int {
		fd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	home, work, proc := open(h), open(h+"/work"), open("/proc")
	hm, err := fdMount(home)
	if err != nil {
		t.Fatal(err)
	}
	if wm, err := fdMount(work); err != nil || wm != hm {
		t.Errorf("work = %+v, %v; home = %+v", wm, err, hm)
	}
	if fm, err := fdinfoMount(home); err != nil || fm != hm {
		t.Errorf("fdinfo mount = %+v, %v; statx mount = %+v", fm, err, hm)
	}
	pm, err := fdMount(proc)
	if err != nil || pm.id == hm.id {
		t.Errorf("/proc's mount = %+v, %v; the home's is %+v", pm, err, hm)
	}
	if fp, err := fdinfoMount(proc); err != nil || fp != pm || fp.id == hm.id {
		t.Errorf("/proc's fdinfo mount = %+v, %v; statx = %+v, home = %+v", fp, err, pm, hm)
	}
}

// A missing or malformed mnt_id in fdinfo is an error, never a mount.
func TestFdinfoMntID(t *testing.T) {
	ok := "pos:\t0\nflags:\t02200000\nmnt_id:\t31\nino:\t1234\n"
	if id, err := fdinfoMntID(ok); err != nil || id != "31" {
		t.Errorf("fdinfoMntID(present) = %q, %v; want 31", id, err)
	}
	for name, in := range map[string]string{
		"missing":  "pos:\t0\nflags:\t02200000\nino:\t1234\n",
		"empty":    "",
		"blank":    "mnt_id:\t\n",
		"negative": "mnt_id:\t-1\n",
		"text":     "mnt_id:\tabc\n",
		"two":      "mnt_id:\t3 4\n",
		"indented": " mnt_id:\t31\n",
	} {
		if id, err := fdinfoMntID(in); err == nil {
			t.Errorf("fdinfoMntID(%s) = %q, nil; want an error", name, id)
		}
	}
}

// fdMount takes the mount from fdinfo when statx is missing (ENOSYS), blocked (EPERM) or answers without the mount
// ID in its mask, and refuses on any other statx error.
func TestFdMountFallbackSelection(t *testing.T) {
	h := newHome(t)
	fd, err := unix.Open(h, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	want, err := fdinfoMount(fd)
	if err != nil {
		t.Fatal(err)
	}
	orig := statx
	t.Cleanup(func() { statx = orig })
	for name, fake := range map[string]func(int, string, int, int, *unix.Statx_t) error{
		"ENOSYS": func(int, string, int, int, *unix.Statx_t) error { return unix.ENOSYS },
		"EPERM":  func(int, string, int, int, *unix.Statx_t) error { return unix.EPERM },
		"no mount ID in the mask": func(_ int, _ string, _ int, _ int, st *unix.Statx_t) error {
			*st = unix.Statx_t{Mask: unix.STATX_BASIC_STATS, Mnt_id: 999999}
			return nil
		},
	} {
		statx = fake
		if got, err := fdMount(fd); err != nil || got != want {
			t.Errorf("%s: fdMount = %+v, %v; want the fdinfo mount %+v", name, got, err, want)
		}
	}
	statx = func(int, string, int, int, *unix.Statx_t) error { return unix.EIO }
	if got, err := fdMount(fd); err == nil {
		t.Errorf("an unrelated statx error: fdMount = %+v, nil; want an error", got)
	}
}
