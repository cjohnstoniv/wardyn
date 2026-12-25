// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package admission

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// plantEntry writes a parsed entry file another local account made (the rig counts it as uid 666's).
func plantEntry(t *testing.T, r *rig, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A forged disk reservation must not add disk: a negative one, which is damage (a live VM holding as much
// as the run asked about), and the largest one, whose sum with the free-space floor would wrap. Each run is refused for
// disk with the free space the entry leaves, and the offer has no room.
func TestForgedDiskReserveAddsNoDiskHeadroom(t *testing.T) {
	for name, tc := range map[string]struct {
		free, left int64
		entry      string
	}{
		// 50 GiB free, under the 56 GiB a run needs; -100 GiB would read as 150 free.
		"negative": {free: 50 * gib, left: -1 * gib,
			entry: `{"id":"neg","kind":"leaked","state":"leaked","slot":-1,"disk_reserve_bytes":-107374182400}`},
		// 1 GiB free; 1 GiB less the largest int64 less the 5 GiB floor wraps to plenty.
		"largest": {free: 1 * gib, left: 1*gib - math.MaxInt64,
			entry: `{"id":"big","kind":"leaked","state":"leaked","slot":-1,"disk_reserve_bytes":9223372036854775807}`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, &fakeHost{boot: 1, session: "boot-1", mem: 64 * gib, avail: 48 * gib, free: tc.free})
			a := r.open(t, 501, "a")
			plantEntry(t, r, "e-disk.json", tc.entry)
			_, err := a.Admit(runReq(8 * gib))
			var ref *Refusal
			if !errors.As(err, &ref) || ref.DiskNeeded == 0 || ref.DiskFreeLeft != tc.left {
				t.Fatalf("Admit past a forged reservation = %v, want a disk refusal", err)
			}
			if o := offer(t, a, 8*gib); o.Headroom != 0 {
				t.Fatalf("a forged reservation raised the offer: %+v", o)
			}
		})
	}
}

// The status line's held disk sums debts the way admission does: past the largest int64 it holds there,
// and a sum that reaches it exactly is it, not past it.
func TestSumDiskHoldsAtTheLargest(t *testing.T) {
	const top = int64(math.MaxInt64)
	for name, tc := range map[string]struct {
		disks []int64
		want  int64
	}{
		"no entries":                {nil, 0},
		"zero figures":              {[]int64{0, 0, 0}, 0},
		"a plain sum":               {[]int64{2 * gib, 3 * gib}, 5 * gib},
		"the largest alone":         {[]int64{top}, top},
		"the largest and zero":      {[]int64{0, top, 0}, top},
		"an exact fit":              {[]int64{top - 1, 1}, top},
		"two past the largest":      {[]int64{top/2 + 1, top/2 + 1}, top},
		"stays once it has reached": {[]int64{top, 1, 0, 5}, top},
	} {
		t.Run(name, func(t *testing.T) {
			es := make([]Entry, len(tc.disks))
			for i, d := range tc.disks {
				es[i] = Entry{DiskReserve: d}
			}
			if got := SumDisk(es); got != tc.want {
				t.Fatalf("SumDisk(%v) = %d, want %d", tc.disks, got, tc.want)
			}
		})
	}
}

// Forged memory figures whose sum passes the largest uint64 must not wrap into free memory: a guest
// memory plus overhead that wraps to 1 GiB, and another login's Docker memory that wraps the reserve
// to nothing. Each request is refused, and the offer has no room.
func TestForgedNearOverflowMemoryAddsNoMemoryHeadroom(t *testing.T) {
	for name, tc := range map[string]struct {
		mem, avail uint64
		entry      string
		guest      uint64
	}{
		// 64 GiB less macOS's 4 and Docker's 8 leaves 52; the entry's 2^64-1 GiB plus 2 GiB wraps to 1 GiB.
		"guest memory": {mem: 64 * gib, avail: 48 * gib, guest: 8 * gib,
			entry: `{"id":"mem","kind":"leaked","state":"leaked","slot":-1,"guest_memory_bytes":18446744072635809792,"overhead_bytes":2147483648}`},
		// 24 GiB less 4 and 8 leaves 12, under the 15 asked; 4 GiB + (2^64-4 GiB) wraps to 0, leaving 16.
		"docker memory": {mem: 24 * gib, avail: 20 * gib, guest: 14 * gib,
			entry: `{"id":"dock","kind":"leaked","state":"leaked","slot":-1,"docker_memory_bytes":18446744069414584320}`},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, &fakeHost{boot: 1, session: "boot-1", mem: tc.mem, avail: tc.avail, free: 500 * gib})
			a := r.open(t, 501, "a")
			plantEntry(t, r, "e-big.json", tc.entry)
			if _, err := a.Admit(runReq(tc.guest)); !IsRefusal(err) {
				t.Fatalf("Admit past a wrapping forged memory figure = %v, want a refusal", err)
			}
			if o := offer(t, a, tc.guest); o.Headroom != 0 {
				t.Fatalf("a wrapping forged memory figure raised the offer: %+v", o)
			}
		})
	}
}

// An entry file that cannot be read is never "no entry": Read names it and whose it is, no call on it answers
// that it is gone, and it holds a slot and the memory and disk of the VM being asked about. This runner's
// other entries still release.
func TestUnreadableEntryIsNeverNoEntry(t *testing.T) {
	r := newRig(t, &fakeHost{boot: 1, session: "boot-1", mem: 32 * gib, avail: 30 * gib, free: 500 * gib})
	a := r.open(t, 501, "a")
	torn, err := a.Admit(runReq(8 * gib))
	if err != nil {
		t.Fatal(err)
	}
	other, err := a.Admit(runReq(1 * gib))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, entryFile(torn.ID)), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := a.Read()
	if err != nil || len(got.Counted) != 1 || got.Counted[0].ID != other.ID || !slices.Equal(got.Unreadable, Unreadable{{ID: torn.ID, Own: true}}) {
		t.Fatalf("read = %+v, %v", got, err)
	}
	if got.Unreadable.Err(torn.ID) == nil || got.Unreadable.Err(other.ID) != nil {
		t.Fatalf("unreadable: torn %v, other %v", got.Unreadable.Err(torn.ID), got.Unreadable.Err(other.ID))
	}
	for name, err := range map[string]error{
		"release": a.Release(torn.ID, Destroyed{Stopped: true}), "reclaim": a.ReclaimOwn(torn.ID, ""), "mark": a.MarkHelperEnded(torn.ID),
	} {
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s of an unreadable entry = %v, want a refusal that is not ErrNotExist", name, err)
		}
	}
	if err := a.Release(other.ID, Destroyed{Stopped: true}); err != nil {
		t.Fatalf("release beside an unreadable entry: %v", err)
	}
	// 32 GiB less macOS's 4 and Docker's 8 leaves 20: two VMs of 9 and 1 GiB of overhead fit, two of 10 do not.
	if o := offer(t, a, 10*gib); o.Headroom != 0 {
		t.Fatalf("offer at 10 GiB: %+v, want no headroom", o)
	}
	if _, err := a.Admit(runReq(10 * gib)); !IsRefusal(err) {
		t.Fatalf("admit at 10 GiB = %v, want a refusal", err)
	}
	if _, err := a.Admit(runReq(9 * gib)); err != nil {
		t.Fatalf("admit at 9 GiB = %v, want the one slot left", err)
	}
	if _, err := a.Admit(runReq(1 * gib)); !IsRefusal(err) {
		t.Fatalf("a third VM = %v, want a refusal", err)
	}
}
