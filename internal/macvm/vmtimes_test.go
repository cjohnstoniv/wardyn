// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
	// block makes the wall clock wait on release, as a slow file write does; entered says a reader is waiting.
	block   atomic.Bool
	entered chan struct{}
	release chan struct{}
	// writes counts the wall clock's readings, one for each write of the file.
	writes atomic.Int64
}

func newVMClock() *vmClock {
	return &vmClock{base: time.Now(), entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (c *vmClock) options(every time.Duration) *macvm.VMTimesOptions {
	return &macvm.VMTimesOptions{
		Every: every, Boot: func() string { return "boot-1" },
		// base.Add keeps base's monotonic reading, so Sub of two readings is the mono offset difference.
		Mono: func() time.Time { return c.base.Add(time.Duration(c.mono.Load())) },
		Wall: func() time.Time {
			c.writes.Add(1)
			if c.block.Load() {
				select {
				case c.entered <- struct{}{}:
				default:
				}
				<-c.release
			}
			return c.base.Round(0).Add(time.Duration(c.wall.Load()))
		},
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
	// The two clocks are stored apart, so one write can read the new held time with the old wall time; wait for both.
	back := waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool {
		return v.HeldNS == int64(15*time.Second) && before.WrittenAt-v.WrittenAt >= int64(time.Hour/time.Microsecond)-int64(time.Minute/time.Microsecond)
	})
	if got := before.WrittenAt - back.WrittenAt; got < int64(time.Hour/time.Microsecond)-int64(time.Minute/time.Microsecond) {
		t.Fatalf("written_at did not follow the stepped wall clock: %d then %d", before.WrittenAt, back.WrittenAt)
	}
	clk.wall.Store(int64(24 * time.Hour)) // and a day ahead of the start
	clk.mono.Store(int64(30 * time.Second))
	fwd := waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool {
		return v.HeldNS == int64(30*time.Second) && v.WrittenAt-back.WrittenAt >= int64(23*time.Hour/time.Microsecond)
	})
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

// A VM that would not stop is held to the moment the helper gave up, the heartbeat ends, and the record is not stopped.
func TestVMTimes_HardStopTimeoutNotStopped(t *testing.T) {
	defer macvm.SetHardStopWait(50 * time.Millisecond)()
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{IgnoreRequestStop: true, IgnoreStop: true}, func(_ *macvm.RunConfig, o *macvm.RunOptions) {
		o.VMTimes = clk.options(2 * time.Millisecond)
	})
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	clk.mono.Store(int64(40 * time.Second))
	waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == int64(40*time.Second) })
	_ = r.cc.Stop(context.Background(), false, time.Second) // the helper answers that the VM is in error
	if err := <-r.done; err != nil {
		t.Fatalf("Run after a requested stop: %v", err)
	}
	last, err := macvm.ReadVMTimes(r.dir)
	if err != nil || last.Stopped || last.HeldNS != int64(40*time.Second) {
		t.Fatalf("final record %+v %v, want held 40 s and not stopped", last, err)
	}
	clk.mono.Store(int64(400 * time.Second))
	time.Sleep(30 * time.Millisecond) // the heartbeat has ended: nothing moves the file
	if again, _ := macvm.ReadVMTimes(r.dir); again != last {
		t.Fatalf("file changed after the final write: %+v then %+v", last, again)
	}
}

// The held time ends where the stop was seen: a heartbeat write still in flight, or a slow final write, never lengthens it.
func TestVMTimes_DelayedFinalWriteKeepsConfirmedEnd(t *testing.T) {
	clk := newVMClock()
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) { o.VMTimes = clk.options(2 * time.Millisecond) })
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	waitVMTimes(t, r.dir, func(macvm.VMTimes) bool { return true })
	clk.block.Store(true) // the next heartbeat write stalls
	select {
	case <-clk.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat never wrote")
	}
	clk.mono.Store(int64(50 * time.Second))
	go func() { _ = r.cc.Stop(context.Background(), true, time.Second) }() // answers once the run has ended
	watch, err := macvm.DialControl(context.Background(), filepath.Join(r.sock, macvm.ControlSock))
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	waitState(t, watch, macvm.StateStopped) // the stop is confirmed; the helper now waits on the stalled writer
	clk.mono.Store(int64(500 * time.Second))
	close(clk.release)
	if err := <-r.done; err != nil {
		t.Fatalf("Run after a requested stop: %v", err)
	}
	last, err := macvm.ReadVMTimes(r.dir)
	if err != nil || !last.Stopped || last.HeldNS != int64(50*time.Second) {
		t.Fatalf("final record %+v %v, want held 50 s, the confirmed end, and stopped", last, err)
	}
}

// stallStopped is a log handler that holds the "stopped" state notification until release is closed, as a slow log
// sink would, and says by entered that it holds one.
type stallStopped struct {
	slog.Handler
	entered chan struct{}
	release chan struct{}
}

func (h stallStopped) Enabled(context.Context, slog.Level) bool { return true }

func (h stallStopped) Handle(ctx context.Context, r slog.Record) error {
	stopped := false
	r.Attrs(func(a slog.Attr) bool {
		stopped = stopped || (a.Key == "state" && a.Value.String() == string(macvm.StateStopped))
		return true
	})
	if stopped && r.Message == "macvm: state" {
		close(h.entered)
		<-h.release
	}
	return h.Handler.Handle(ctx, r)
}

// A heartbeat racing the capture of the stop never publishes more than the captured end: the held time a reader sees
// never falls from one file to the next, which the usage accumulator would take for a counter that restarted.
func TestVMTimes_HeartbeatNeverAboveCapturedStop(t *testing.T) {
	clk := newVMClock()
	h := stallStopped{Handler: slog.NewJSONHandler(io.Discard, nil),
		entered: make(chan struct{}), release: make(chan struct{})}
	r := startRun(t, &macvmtest.Engine{}, func(_ *macvm.RunConfig, o *macvm.RunOptions) {
		o.VMTimes = clk.options(time.Millisecond)
		o.Log = slog.New(h)
	})
	r.attach(t)
	waitState(t, r.cc, macvm.StateRunning)
	clk.mono.Store(int64(50 * time.Second))
	waitVMTimes(t, r.dir, func(v macvm.VMTimes) bool { return v.HeldNS == int64(50*time.Second) })
	go func() { _ = r.cc.Stop(context.Background(), true, time.Second) }()
	select {
	case <-h.entered: // the stop is captured at 50 s and its state notification is stalled, the heartbeat still running
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never reached its state notification")
	}
	clk.mono.Store(int64(500 * time.Second))
	seen := clk.writes.Load()
	var prev int64
	deadline := time.Now().Add(5 * time.Second)
	for clk.writes.Load() < seen+5 && time.Now().Before(deadline) {
		v, err := macvm.ReadVMTimes(r.dir)
		if err != nil {
			t.Fatal(err)
		}
		if v.HeldNS > int64(50*time.Second) || v.HeldNS < prev {
			t.Fatalf("a heartbeat published held %d after %d, want no more than the captured stop at 50 s", v.HeldNS, prev)
		}
		prev = v.HeldNS
		time.Sleep(time.Millisecond)
	}
	if clk.writes.Load() < seen+5 {
		t.Fatal("the heartbeat stopped writing")
	}
	close(h.release)
	if err := <-r.done; err != nil {
		t.Fatalf("Run after a requested stop: %v", err)
	}
	last, err := macvm.ReadVMTimes(r.dir)
	if err != nil || !last.Stopped || last.HeldNS != int64(50*time.Second) || last.HeldNS < prev {
		t.Fatalf("final record %+v %v, want held 50 s, no lower than the last read %d, and stopped", last, err, prev)
	}
}

// A record with no held_ns, a null one or one that is not a whole non-negative number is no record; an explicit 0 is.
func TestReadVMTimes_HeldNSMustBePresent(t *testing.T) {
	dir := t.TempDir()
	read := func(body string) (macvm.VMTimes, error) {
		if err := os.WriteFile(filepath.Join(dir, macvm.VMTimesFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return macvm.ReadVMTimes(dir)
	}
	for name, body := range map[string]string{
		"absent": `{"started_at":1}`, "null": `{"held_ns":null,"started_at":1}`, "fraction": `{"held_ns":1.5,"started_at":1}`,
		"negative": `{"held_ns":-1,"started_at":1}`, "string": `{"held_ns":"3","started_at":1}`, "empty": ``,
	} {
		if v, err := read(body); err == nil {
			t.Errorf("%s: read as %+v", name, v)
		}
	}
	if v, err := read(`{"held_ns":0,"started_at":1}`); err != nil || v.HeldNS != 0 || v.StartedAt != 1 {
		t.Errorf("an explicit 0: %+v %v", v, err)
	}
	if v, err := read(`{"held_ns":7,"boot_session":"b","started_at":1,"written_at":2,"stopped":true}`); err != nil || v != (macvm.VMTimes{HeldNS: 7, BootSession: "b", StartedAt: 1, WrittenAt: 2, Stopped: true}) {
		t.Errorf("a full record: %+v %v", v, err)
	}
}
