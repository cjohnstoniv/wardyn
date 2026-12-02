// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"errors"
	"os"
	"path/filepath"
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

func TestProbeUntil_DelayedObserverMissesFirstExec(t *testing.T) {
	run := t.TempDir()
	const probe = "wardyn-sensor-probe-abc"
	var execs atomic.Int32
	// The observer attaches after the second exec: the first two execs leave nothing in the export.
	fake := func() {
		if execs.Add(1) < 3 {
			return
		}
		_ = os.WriteFile(filepath.Join(run, "export.log"), []byte(`{"arguments":"`+probe+`"}`), 0o600)
		_ = os.WriteFile(filepath.Join(run, "delivered"), nil, 0o600)
	}
	got := probeUntil(run, probe, time.Now().Add(30*time.Second), make(chan struct{}), fake)
	if got != "" {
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
	fake := func() { // seen by Tetragon at once, but never committed
		execs.Add(1)
		_ = os.WriteFile(filepath.Join(run, "export.log"), []byte(probe), 0o600)
	}
	got := probeUntil(run, probe, time.Now().Add(2500*time.Millisecond), make(chan struct{}), fake)
	if got != sensorNotDelivered {
		t.Fatalf("reason %q, want %q", got, sensorNotDelivered)
	}
	if n := execs.Load(); n != 1 {
		t.Fatalf("%d execs, want exactly 1 once the export holds the probe", n)
	}
}

func TestProbeUntil_NeverSeen(t *testing.T) {
	run := t.TempDir()
	got := probeUntil(run, "p", time.Now().Add(300*time.Millisecond), make(chan struct{}), func() {})
	if got != sensorProbeNotSeen {
		t.Fatalf("reason %q, want %q", got, sensorProbeNotSeen)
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
