// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestGvisorMonitorLive runs the receiver against a real runsc-trace runtime: the nightly gvisor-cc2-live job
// registers it with a static trace session whose remote sink is WARDYN_TEST_GVISOR_SOCKET (ignore_setup_error
// false), then sets WARDYN_TEST_GVISOR_MONITOR=1. It proves, in order: a traced container is refused while nothing
// listens; live on the run whose container label the point's container_id names, and an operator-level kernel.process.exec (no run) carrying that id as claimed_container;
// runsc trace list's output parses to a dropped count; lost when the trace session is deleted from the running
// container (its sink connection closes while it runs); and, for a second container, lost when the receiver stops
// and again from the next receiver's startup sweep (runsc's sink never reconnects).
func TestGvisorMonitorLive(t *testing.T) {
	if os.Getenv("WARDYN_TEST_GVISOR_MONITOR") != "1" {
		t.Skip("WARDYN_TEST_GVISOR_MONITOR=1 not set: needs Docker with the runsc-trace runtime (nightly gvisor-cc2-live)")
	}
	socket := os.Getenv("WARDYN_TEST_GVISOR_SOCKET")
	if socket == "" {
		t.Fatal("WARDYN_TEST_GVISOR_SOCKET must name the socket the runsc-trace pod-init-config's remote sink connects to")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// ignore_setup_error false: with no receiver listening, runsc refuses to start the container.
	_ = os.Remove(socket)
	// The refusal must be runsc's own, naming the sink it could not reach, so an unrelated Docker error is no proof.
	if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--runtime=runsc-trace", "busybox:latest", "true").CombinedOutput(); err == nil {
		t.Fatalf("a runsc-trace container started with no receiver listening: %s", out)
	} else if !strings.Contains(string(out), socket) {
		t.Fatalf("a runsc-trace container with no receiver failed, but not on its sink %s: %v: %s", socket, err, out)
	}

	corr := newDockerCorrelator(nil, nil, time.Second)
	if err := corr.Refresh(ctx); err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	go corr.Watch(ctx)
	var (
		mu       sync.Mutex
		rows     []types.AuditEvent
		unmapped atomic.Uint64
	)
	r := &gvisorReceiver{corr: corr, unmapped: &unmapped, running: dockerRunning,
		tick: gvisorTick, grace: gvisorLostGrace,
		emit: func(ev types.AuditEvent) bool { mu.Lock(); rows = append(rows, ev); mu.Unlock(); return true }}
	ln, err := listenGvisor(socket)
	if err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithCancel(ctx)
	defer rcancel()
	go r.serve(rctx, ln)

	run := uuid.New()
	start := func(run uuid.UUID) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--runtime=runsc-trace",
			"--label", "wardyn.managed=true", "--label", "wardyn.component=agent", "--label", "wardyn.run-id="+run.String(),
			"busybox:latest", "sh", "-c", "sleep 2; ls / >/dev/null; sleep 600").CombinedOutput()
		if err != nil {
			t.Fatalf("docker run --runtime=runsc-trace: %v: %s", err, out)
		}
		cid := strings.TrimSpace(string(out))
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", cid).Run() })
		return cid
	}
	cid := start(run)

	wait := func(what string, want func(types.AuditEvent) bool) types.AuditEvent {
		t.Helper()
		for ctx.Err() == nil {
			mu.Lock()
			for _, ev := range rows {
				if want(ev) {
					mu.Unlock()
					return ev
				}
			}
			mu.Unlock()
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("%s: never written; rows %s, unmapped %d", what, actionsOf(rows), unmapped.Load())
		return types.AuditEvent{}
	}
	onRun := func(ev types.AuditEvent) bool { return ev.RunID != nil && *ev.RunID == run }
	wait("live", func(ev types.AuditEvent) bool {
		return onRun(ev) && ev.Action == groundtruth.ActionGvisorMonitorConnect
	})
	exe := wait("an operator-level exec", func(ev types.AuditEvent) bool { return ev.RunID == nil && ev.Action == groundtruth.ActionProcessExec })
	var d groundtruth.EventData
	if err := json.Unmarshal(exe.Data, &d); err != nil || d.Stream != groundtruth.StreamGvisor || d.ClaimedContainer != cid || d.ContainerID != "" || d.Correlation != groundtruth.CorrelationUnmapped {
		t.Errorf("exec data %+v (%v), want stream gvisor, claimed container %s, unmapped", d, err, cid)
	}

	root := runscRootFor(ctx, t, cid)
	list, err := exec.CommandContext(ctx, "sudo", "-n", "runsc", "--root", root, "trace", "list", cid).Output()
	if _, ok := parseTraceListDropped(list); err != nil || !ok {
		t.Errorf("runsc trace list did not parse to a dropped count (%v): %s", err, list)
	}
	if out, err := exec.CommandContext(ctx, "sudo", "-n", "runsc", "--root", root, "trace", "delete", "--name", "Default", cid).CombinedOutput(); err != nil {
		t.Fatalf("runsc trace delete: %v: %s", err, out)
	}
	wait("lost", func(ev types.AuditEvent) bool {
		return onRun(ev) && ev.Action == groundtruth.ActionGvisorMonitorDisconnect
	})

	// A receiver restart: the stop writes lost for the connection it holds, and the next receiver's sweep writes
	// lost again for the container still running, whose sink cannot reach it.
	run2 := uuid.New()
	start(run2)
	lostOn2 := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, ev := range rows {
			if ev.RunID != nil && *ev.RunID == run2 && ev.Action == groundtruth.ActionGvisorMonitorDisconnect {
				n++
			}
		}
		return n
	}
	wait("live on the second run", func(ev types.AuditEvent) bool {
		return ev.RunID != nil && *ev.RunID == run2 && ev.Action == groundtruth.ActionGvisorMonitorConnect
	})
	r.shutdown()
	rcancel()
	// Stopped means the old listener is closed and its socket unlinked before the next one binds: its close is
	// otherwise left to serve's goroutine, and a late one would unlink the successor's socket. Close is idempotent.
	_ = ln.Close()
	if n := lostOn2(); n != 1 {
		t.Fatalf("stop: %d lost rows on the second run, want 1", n)
	}
	r2 := &gvisorReceiver{corr: corr, unmapped: &unmapped, running: dockerRunning, tick: gvisorTick, grace: gvisorLostGrace,
		traced: dockerTraced, emit: r.emit}
	ln2, err := listenGvisor(socket)
	if err != nil {
		t.Fatal(err)
	}
	listened := time.Now()
	go r2.serve(ctx, ln2)
	r2.sweep(ctx, listened)
	if n := lostOn2(); n != 2 {
		t.Fatalf("startup sweep: %d lost rows on the second run, want 2", n)
	}
	// The restarted receiver is reachable at the socket path: a new sandbox's sink connects to it.
	run3 := uuid.New()
	start(run3)
	wait("live on a run started after the restart", func(ev types.AuditEvent) bool {
		return ev.RunID != nil && *ev.RunID == run3 && ev.Action == groundtruth.ActionGvisorMonitorConnect
	})
}

// runscRootFor finds the runsc state root Docker keeps the container under: the one where trace list answers.
func runscRootFor(ctx context.Context, t *testing.T, cid string) string {
	t.Helper()
	// /run/docker is root's alone, so the test user lists it through sudo; a glob of its own finds nothing.
	out, err := exec.CommandContext(ctx, "sudo", "-n", "sh", "-c", "ls -d /run/docker/runtime-*/moby").CombinedOutput()
	if err != nil {
		t.Fatalf("list the runsc state roots under /run/docker: %v: %s", err, out)
	}
	for _, d := range strings.Fields(string(out)) {
		if exec.CommandContext(ctx, "sudo", "-n", "runsc", "--root", d, "trace", "list", cid).Run() == nil {
			return d
		}
	}
	t.Fatalf("no runsc state root of %q answers trace list for %s", strings.Fields(string(out)), cid)
	return ""
}
