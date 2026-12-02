// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// sensorBins writes a stand-in Tetragon and ingest, each a shell script, and returns their directory.
func sensorBins(t *testing.T, tetragon, ingest string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"tetragon": tetragon, "wardyn-tetragon-ingest": ingest} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// noOOM replaces the OOM protection, which needs a privilege, with fn for the test and records every pid it saw.
func noOOM(t *testing.T, fn func(n int, pid int) error) *[]int {
	t.Helper()
	var pids []int
	old := setOOMScoreAdj
	setOOMScoreAdj = func(pid int) error {
		pids = append(pids, pid)
		return fn(len(pids), pid)
	}
	t.Cleanup(func() { setOOMScoreAdj = old })
	return &pids
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: timed out", what)
	}
}

func reaped(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func TestStartSensorProcesses_FirstChildExitsImmediately(t *testing.T) {
	noOOM(t, func(int, int) error { return nil })
	dir := sensorBins(t, "exit 0", "exec sleep 60")
	sp, err := startSensorProcesses(dir, t.TempDir(), "http://127.0.0.1:1/x")
	if err != nil {
		t.Fatal(err)
	}
	waitClosed(t, sp.exited, "exited")
	sp.watchers.Wait() // both watchers finished: the sibling was killed and each child waited on once
	for i, c := range sp.cmds {
		if c.ProcessState == nil {
			t.Fatalf("child %d was not reaped", i)
		}
	}
}

func TestStartSensorProcesses_FailureAfterOneChildStarted(t *testing.T) {
	pids := noOOM(t, func(n, _ int) error {
		if n == 2 {
			return errors.New("denied")
		}
		return nil
	})
	dir := sensorBins(t, "exec sleep 60", "exec sleep 60")
	if sp, err := startSensorProcesses(dir, t.TempDir(), "http://127.0.0.1:1/x"); err == nil || sp != nil {
		t.Fatalf("want a start error, got %v %v", sp, err)
	}
	if len(*pids) != 2 {
		t.Fatalf("saw %d children, want 2", len(*pids))
	}
	for _, pid := range *pids {
		if !reaped(pid) { // a zombie still answers signal 0: only a reaped child is gone
			t.Fatalf("child %d is still there after a failed start", pid)
		}
	}
}

func TestStartSensorProcesses_BothExitTogether(t *testing.T) {
	noOOM(t, func(int, int) error { return nil })
	dir := sensorBins(t, "exit 1", "exit 1")
	for i := 0; i < 40; i++ { // the race detector watches the closes and the sibling reads
		sp, err := startSensorProcesses(dir, t.TempDir(), "http://127.0.0.1:1/x")
		if err != nil {
			t.Fatal(err)
		}
		waitClosed(t, sp.exited, "exited")
		sp.watchers.Wait()
		sp.stop() // after both are reaped: harmless
	}
}

// within runs probeUntil with d from now for the probe to be seen and a short delivery window after that.
func within(d time.Duration, run, probe string, exited <-chan struct{}, runProbe func(context.Context)) string {
	return probeUntil(context.Background(), run, probe, time.Now().Add(d), 300*time.Millisecond, exited, runProbe)
}

// writeAfter writes name in dir after d, from its own goroutine.
func writeAfter(d time.Duration, dir, name, body string) {
	go func() {
		time.Sleep(d)
		_ = os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)
	}()
}

// A probe seen late, just before the seen budget ends, still gets its delivery window: a delivery that lands after
// the seen budget is delivered.
func TestProbeUntil_SeenLateDeliveredAfterTheSeenBudget(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	writeAfter(800*time.Millisecond, run, "export.log", probe)
	writeAfter(1600*time.Millisecond, run, "delivered", "")
	began := time.Now()
	got := probeUntil(context.Background(), run, probe, began.Add(time.Second), 2*time.Second, make(chan struct{}), func(context.Context) {})
	if took := time.Since(began); got != "" || took < 1500*time.Millisecond {
		t.Fatalf("reason %q after %s, want delivered at about 1.6 s, after the 1 s seen budget", got, took)
	}
}

// A probe seen but never delivered is not_delivered at seenAt plus the window, not at the seen budget.
func TestProbeUntil_SeenNeverDeliveredEndsAtTheDeliveryWindow(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	fake := func(context.Context) { _ = os.WriteFile(filepath.Join(run, "export.log"), []byte(probe), 0o600) }
	began := time.Now()
	got := probeUntil(context.Background(), run, probe, began.Add(300*time.Millisecond), time.Second, make(chan struct{}), fake)
	if took := time.Since(began); got != sensorNotDelivered || took < 900*time.Millisecond || took > 3*time.Second {
		t.Fatalf("reason %q after %s, want not_delivered at about 1 s (the window), not at 0.3 s", got, took)
	}
}

// A stall past seenBy+deliver, with the probe in the export and no delivered marker, answers not_delivered at once:
// it starts no fresh wait and execs nothing.
func TestProbeUntil_SeenAfterTheLatestBoundAnswersAtOnce(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	if err := os.WriteFile(filepath.Join(run, "export.log"), []byte(probe), 0o600); err != nil {
		t.Fatal(err)
	}
	var execs atomic.Int32
	began := time.Now()
	got := probeUntil(context.Background(), run, probe, began.Add(-3*time.Second), 2*time.Second, make(chan struct{}), func(context.Context) { execs.Add(1) })
	if took := time.Since(began); got != sensorNotDelivered || took > time.Second || execs.Load() != 0 {
		t.Fatalf("reason %q after %s with %d exec(s), want not_delivered at once and no exec", got, took, execs.Load())
	}
}

// A probe never seen is probe_not_seen at the seen budget, whatever the delivery window.
func TestProbeUntil_NeverSeenEndsAtTheSeenBudget(t *testing.T) {
	began := time.Now()
	got := probeUntil(context.Background(), t.TempDir(), "p", began.Add(500*time.Millisecond), 10*time.Second, make(chan struct{}), func(context.Context) {})
	if took := time.Since(began); got != sensorProbeNotSeen || took < 450*time.Millisecond || took > 3*time.Second {
		t.Fatalf("reason %q after %s, want probe_not_seen at about 0.5 s", got, took)
	}
}

// The sensor exiting after the probe was seen ends the wait at once, not at the end of the delivery window.
func TestProbeUntil_SensorExitAfterSeenReturnsAtOnce(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	exited := make(chan struct{})
	writeAfter(0, run, "export.log", probe)
	go func() { time.Sleep(400 * time.Millisecond); close(exited) }()
	began := time.Now()
	got := probeUntil(context.Background(), run, probe, began.Add(time.Second), 30*time.Second, exited, func(context.Context) {})
	if took := time.Since(began); got != sensorNotDelivered || took > 3*time.Second {
		t.Fatalf("reason %q after %s, want not_delivered soon after the sensor exited", got, took)
	}
}

func TestProbeUntil_DelayedObserverMissesFirstExec(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	var execs atomic.Int32
	// The observer attaches after the second exec: the first two execs leave nothing in the export.
	fake := func(context.Context) {
		if execs.Add(1) < 3 {
			return
		}
		_ = os.WriteFile(filepath.Join(run, "export.log"), []byte(`{"arguments":"`+probe+`"}`), 0o600)
		_ = os.WriteFile(filepath.Join(run, "delivered"), nil, 0o600)
	}
	if got := within(30*time.Second, run, probe, make(chan struct{}), fake); got != "" {
		t.Fatalf("reason %q, want delivered", got)
	}
	if n := execs.Load(); n != 3 {
		t.Fatalf("%d execs, want 3: a missed exec repeats, a seen one does not", n)
	}
}

func TestProbeUntil_NoRepeatOnceExportHoldsProbe(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	var execs atomic.Int32
	fake := func(context.Context) { // seen by Tetragon at once, but never committed
		execs.Add(1)
		_ = os.WriteFile(filepath.Join(run, "export.log"), []byte(probe), 0o600)
	}
	if got := within(2500*time.Millisecond, run, probe, make(chan struct{}), fake); got != sensorNotDelivered {
		t.Fatalf("reason %q, want %q", got, sensorNotDelivered)
	}
	if n := execs.Load(); n != 1 {
		t.Fatalf("%d execs, want exactly 1 once the export holds the probe", n)
	}
}

// A probe seen once stays seen: the export rotating it away is not probe_not_seen.
func TestProbeUntil_SeenThenRotated(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	export := filepath.Join(run, "export.log")
	fake := func(context.Context) { _ = os.WriteFile(export, []byte(probe), 0o600) }
	go func() { // the export rotates after the probe was seen
		for i := 0; i < 100; i++ {
			time.Sleep(50 * time.Millisecond)
			if b, _ := os.ReadFile(export); strings.Contains(string(b), probe) {
				time.Sleep(2 * sensorProbePoll)
				_ = os.WriteFile(export, []byte("rotated"), 0o600)
				return
			}
		}
	}()
	if got := within(2*time.Second, run, probe, make(chan struct{}), fake); got != sensorNotDelivered {
		t.Fatalf("reason %q, want %q after the export rotated", got, sensorNotDelivered)
	}
}

func TestProbeUntil_NeverSeen(t *testing.T) {
	if got := within(300*time.Millisecond, t.TempDir(), "p", make(chan struct{}), func(context.Context) {}); got != sensorProbeNotSeen {
		t.Fatalf("reason %q, want %q", got, sensorProbeNotSeen)
	}
}

// A probe that hangs is cancelled at the deadline: the answer comes within it, not after the hung shell.
func TestProbeUntil_HangingProbeReturnsAtTheDeadline(t *testing.T) {
	var cancelled atomic.Bool
	hang := func(ctx context.Context) { <-ctx.Done(); cancelled.Store(true) }
	began := time.Now()
	got := within(500*time.Millisecond, t.TempDir(), "p", make(chan struct{}), hang)
	if took := time.Since(began); got != sensorProbeNotSeen || took > 3*time.Second || !cancelled.Load() {
		t.Fatalf("answer %q after %s, cancelled %v: want probe_not_seen at the deadline, probe cancelled", got, took, cancelled.Load())
	}
}

// The sensor exiting while a probe runs cancels the probe and answers at once.
func TestProbeUntil_SensorExitDuringProbe(t *testing.T) {
	exited := make(chan struct{})
	started := make(chan struct{})
	hang := func(ctx context.Context) { close(started); <-ctx.Done() }
	go func() { <-started; close(exited) }()
	began := time.Now()
	got := within(30*time.Second, t.TempDir(), "p", exited, hang)
	if took := time.Since(began); got != sensorProbeNotSeen || took > 5*time.Second {
		t.Fatalf("answer %q after %s: want probe_not_seen soon after the sensor exited", got, took)
	}
}

// A real hung shell is killed and reaped when the deadline passes.
func TestProbe_RealShellBoundedByDeadline(t *testing.T) {
	sp := &sensorProcs{exited: make(chan struct{})}
	began := time.Now()
	got := sp.probe(t.TempDir(), "sleep 30; wardyn-sensor-probe-x", time.Now().Add(1500*time.Millisecond), sensorDeliverAfterSeen)
	if took := time.Since(began); got != sensorProbeNotSeen || took > 5*time.Second {
		t.Fatalf("answer %q after %s", got, took)
	}
}

// Every reason the guest agent answers is one the runner's fixed vocabulary lets a guest state: a reason added here
// without a row there would turn a real answer into invalid_guest_response.
func TestSensorReasonsAreGuestOwned(t *testing.T) {
	for _, r := range []string{sensorBadProxyURL, sensorNoProxyURL, sensorDirUnsafe, sensorStartFailed, sensorProbeNotSeen, sensorNotDelivered} {
		if !runner.GuestOwnedSensorPair(GuestSensorFailed, r) {
			t.Errorf("failed/%s is not a guest-owned pair", r)
		}
	}
	if !runner.GuestOwnedSensorPair(GuestSensorAbsent, sensorNoImage) || !runner.GuestOwnedSensorPair(GuestSensorReady, "") {
		t.Error("absent/no_sensor_in_image or ready is not a guest-owned pair")
	}
}
