// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/macvmtest"
)

// vmClock is a pair of clocks the test moves: mono counts the VM's running time, wall is the calendar clock a test
// may step.
type vmClock struct {
	base time.Time
	mono atomic.Int64
	wall atomic.Int64
}

func newVMClock() *vmClock { return &vmClock{base: time.Now()} }

func (c *vmClock) options(every time.Duration) *macvm.VMTimesOptions {
	return &macvm.VMTimesOptions{
		Every: every, Boot: func() string { return "boot-1" },
		// base.Add keeps base's monotonic reading, so Sub of two readings is the mono offset difference.
		Mono: func() time.Time { return c.base.Add(time.Duration(c.mono.Load())) },
		Wall: func() time.Time { return c.base.Round(0).Add(time.Duration(c.wall.Load())) },
	}
}

// waitVMTimes polls the run's vmtimes.json until ok accepts it.
func waitVMTimes(t *testing.T, dir string, ok func(macvm.VMTimes) bool) macvm.VMTimes {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v, err := macvm.ReadVMTimes(dir)
		if err == nil && ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("vmtimes.json never matched: %+v %v", v, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func stopRun(t *testing.T, r *runRig) {
	t.Helper()
	if err := r.cc.Stop(context.Background(), true, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-r.done; err != nil {
		t.Fatalf("Run after a requested stop: %v", err)
	}
}

func TestVMTimes_WrittenAfterStart(t *testing.T) {
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) { o.VMTimes = clk.options(time.Hour) })
	if _, err := os.Stat(filepath.Join(r.dir, macvm.VMTimesFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("vmtimes.json before the VM started: %v", err)
	}
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	first := waitVMTimes(t, r.dir, func(macvm.VMTimes) bool { return true })
	if first.Stopped || first.HeldNS != 0 || first.BootSession != "boot-1" || first.StartedAt == 0 || first.WrittenAt == 0 {
		t.Fatalf("first write %+v", first)
	}
	if fi, err := os.Stat(filepath.Join(r.dir, macvm.VMTimesFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("vmtimes.json mode %v %v", fi, err)
	}
	clk.mono.Store(int64(90 * time.Second))
	stopRun(t, r)
	last, err := macvm.ReadVMTimes(r.dir)
	if err != nil || !last.Stopped || last.HeldNS != int64(90*time.Second) {
		t.Fatalf("final write %+v %v", last, err)
	}
}

func TestVMTimes_StartFailureWritesNothing(t *testing.T) {
	r := startRun(t, &macvmtest.Engine{StartErr: errors.New("boom")}, func(_ *macvm.RunConfig, o *macvm.RunOptions) {
		o.VMTimes = newVMClock().options(time.Millisecond)
	})
	r.attach(t)
	if err := <-r.done; err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Run returned %v, want the start error", err)
	}
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), "vmtimes") {
			t.Fatalf("%s left behind after a failed start", e.Name())
		}
	}
}

// A reader racing a fast heartbeat only ever sees a whole file or none, and no temp file outlives the run.
func TestVMTimes_AtomicWrite(t *testing.T) {
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) { o.VMTimes = clk.options(200 * time.Microsecond) })
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	var last int64
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
		clk.mono.Add(int64(time.Second))
		v, err := macvm.ReadVMTimes(r.dir)
		if err != nil {
			t.Fatalf("a reader saw a partial or missing file: %v", err)
		}
		if v.HeldNS < last || v.BootSession != "boot-1" || v.StartedAt == 0 {
			t.Fatalf("read %+v after held %d", v, last)
		}
		last = v.HeldNS
	}
	stopRun(t, r)
	ents, _ := os.ReadDir(r.dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".vmtimes") {
			t.Fatalf("temp file %s left behind", e.Name())
		}
	}
}

func TestVMTimes_HeartbeatAdvances(t *testing.T) {
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) { o.VMTimes = clk.options(2 * time.Millisecond) })
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == 0 })
	for _, step := range []time.Duration{15 * time.Second, 30 * time.Second, 45 * time.Second} {
		clk.mono.Store(int64(step))
		v := waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == int64(step) })
		if v.Stopped {
			t.Fatalf("stopped set while the VM runs: %+v", v)
		}
	}
	clk.mono.Store(int64(50 * time.Second))
	stopRun(t, r)
	last, err := macvm.ReadVMTimes(r.dir)
	if err != nil || !last.Stopped || last.HeldNS != int64(50*time.Second) {
		t.Fatalf("final write %+v %v", last, err)
	}
	time.Sleep(20 * time.Millisecond) // the heartbeat is gone: nothing writes after the final record
	if again, _ := macvm.ReadVMTimes(r.dir); again != last {
		t.Fatalf("file changed after the final write: %+v then %+v", last, again)
	}
}

// A step of the calendar clock moves written_at, never held_ns.
func TestVMTimes_ClockStepIgnored(t *testing.T) {
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) { o.VMTimes = clk.options(2 * time.Millisecond) })
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	before := waitVMTimes(t, r.dir, func(macvm.VMTimes) bool { return true })

	clk.wall.Store(int64(-time.Hour)) // the wall clock steps back an hour, then the VM's time moves on
	clk.mono.Store(int64(15 * time.Second))
	back := waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == int64(15*time.Second) })
	if got := before.WrittenAt - back.WrittenAt; got < int64(time.Hour/time.Microsecond)-int64(time.Minute/time.Microsecond) {
		t.Fatalf("written_at did not follow the stepped wall clock: %d then %d", before.WrittenAt, back.WrittenAt)
	}
	clk.wall.Store(int64(24 * time.Hour)) // and a day ahead of the start
	clk.mono.Store(int64(30 * time.Second))
	fwd := waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == int64(30*time.Second) })
	if fwd.WrittenAt-back.WrittenAt < int64((23 * time.Hour / time.Microsecond)) {
		t.Fatalf("written_at did not follow the forward step: %d then %d", back.WrittenAt, fwd.WrittenAt)
	}
	if back.StartedAt != before.StartedAt || fwd.StartedAt != before.StartedAt {
		t.Fatalf("started_at moved: %d %d %d", before.StartedAt, back.StartedAt, fwd.StartedAt)
	}
	stopRun(t, r)
	if last, _ := macvm.ReadVMTimes(r.dir); last.HeldNS != int64(30*time.Second) {
		t.Fatalf("final held %d, want 30 s whatever the wall clock did", last.HeldNS)
	}
}
