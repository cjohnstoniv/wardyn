// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package agentconfig

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The mount a folder is on is the same from statx and from /proc/self/mountinfo, a folder below the home is on
// the home's mount, and /proc, another mount, is told apart.
func TestFdMountAgreesWithMountinfo(t *testing.T) {
	h := newHome(t)
	open := func(p string) int {
		fd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		return fd
	}
	home, work := open(h), open(h+"/work")
	hm, err := fdMount(home)
	if err != nil {
		t.Fatal(err)
	}
	if wm, err := fdMount(work); err != nil || wm != hm {
		t.Errorf("work = %+v, %v; home = %+v", wm, err, hm)
	}
	id, err := mountInfoID(home)
	if err != nil || id != hm.id {
		t.Errorf("mountinfo id = %q, %v; statx id = %q", id, err, hm.id)
	}
	if pm, err := fdMount(open("/proc")); err != nil || pm.id == hm.id {
		t.Errorf("/proc's mount = %+v, %v; the home's is %+v", pm, err, hm)
	}
}

func TestUnescapeMount(t *testing.T) {
	for in, want := range map[string]string{`/a\040b`: "/a b", `/a\134b`: `/a\b`, `/a\`: `/a\`, `/a\09`: `/a\09`, "/": "/"} {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q, want %q", in, got, want)
		}
	}
}
