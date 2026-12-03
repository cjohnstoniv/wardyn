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
