// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/vmsnapstate"
	"github.com/cjohnstoniv/wardyn/internal/vm/qemu"
)

func (r *snapRig) qgaPath(runID uuid.UUID) string {
	return filepath.Join(r.vc.runDir(runID), "ctl", qemu.QGASocket)
}

// fastThaws shortens the qemu-ga bound and keepThawing's waits for one test.
func fastThaws(t *testing.T) {
	t.Helper()
	w, first, most, insp := snapshotQGAWait, thawRetryFirst, thawRetryMax, thawInspectWait
	snapshotQGAWait, thawRetryFirst, thawRetryMax, thawInspectWait = 300*time.Millisecond, 20*time.Millisecond, 100*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { snapshotQGAWait, thawRetryFirst, thawRetryMax, thawInspectWait = w, first, most, insp })
}

func (r *snapRig) setQGAAnswer(f func(conn int, cmd string) (time.Duration, bool, bool)) {
	r.mu.Lock()
	r.qgaAnswer = f
	r.mu.Unlock()
}

func (r *snapRig) qgaCount(cmd string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.qga {
		if c == cmd {
			n++
		}
	}
	return n
}

// restarted is a second driver on the rig's engine and state, as a restarted wardyn-runnerd makes one: it reads
// the earlier process's leftovers before its VMs are enabled.
func (r *snapRig) restarted(t *testing.T) (*Driver, SnapshotLeftovers) {
	t.Helper()
	d2 := newTestDriver(r.f)
	left := d2.CaptureSnapshotLeftovers(r.vc.StateDir)
	if err := d2.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	return d2, left
}

// TestSnapshot_ClearsTheStepsALostRunnerLeft: a runner lost during a snapshot's step leaves the step's container,
// whose name the run's next snapshot needs. That snapshot removes it first, and so does the run's end.
func TestSnapshot_ClearsTheStepsALostRunnerLeft(t *testing.T) {
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	plant := func() []*createdContainer {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		var left []*createdContainer
		for _, what := range []string{"snap", "flatten"} {
			c := &createdContainer{name: vmPrepName(spec.RunID, what), cfg: &container.Config{}, host: &container.HostConfig{}}
			r.f.containers[c.name] = c
			left = append(left, c)
		}
		return left
	}
	check := func(when string, left []*createdContainer) {
		t.Helper()
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		for _, c := range left {
			if !c.removed {
				t.Errorf("%s: %s is still there", when, c.name)
			}
		}
	}
	left := plant()
	r.snapshot(t, sb.Ref)
	check("after the next snapshot", left)
	left = plant()
	if err := r.d.removeVMSidecars(ctx, spec.RunID); err != nil {
		t.Fatal(err)
	}
	check("after the run's end", left)
}

// TestSnapshot_RestartThawsAGuestLostWhileFrozen: a runner lost between a cut's freeze and its thaw leaves the
// guest frozen, its pending thaw on disk and its copy target. The restarted runner thaws that guest, still
// running, before it removes anything of that run, and the marker goes once the guest reads thawed.
func TestSnapshot_RestartThawsAGuestLostWhileFrozen(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
	id := uuid.New()

	// The runner is lost after the freeze, before the backup and the thaw.
	snapshotFrozen = func(uuid.UUID) { panic("runner lost") }
	t.Cleanup(func() { snapshotFrozen = func(uuid.UUID) {} })
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the cut was not interrupted")
			}
		}()
		_, _ = r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id})
	}()
	snapshotFrozen = func(uuid.UUID) {}
	marks := vmsnapstate.Capture(r.vc.StateDir).Thaws
	want := vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: id, ContainerID: sb.Ref}
	if !r.isFrozen(r.qgaPath(spec.RunID)) || len(marks) != 1 || marks[0].Thaw != want || !exists(r.target(spec.RunID, id)) {
		t.Fatalf("after the loss: frozen %v, markers %+v, target %v", r.isFrozen(r.qgaPath(spec.RunID)), marks, exists(r.target(spec.RunID, id)))
	}

	d2, left := r.restarted(t)
	var frozenAtUnlink []bool
	old := snapshotUnlinked
	snapshotUnlinked = func(string) { frozenAtUnlink = append(frozenAtUnlink, r.isFrozen(r.qgaPath(spec.RunID))) }
	t.Cleanup(func() { snapshotUnlinked = old })
	d2.SweepSnapshotTargets(ctx, left)
	if r.isFrozen(r.qgaPath(spec.RunID)) || exists(marks[0].Path) || exists(r.target(spec.RunID, id)) {
		t.Fatalf("after the restart: frozen %v, marker left %v, target left %v", r.isFrozen(r.qgaPath(spec.RunID)), exists(marks[0].Path), exists(r.target(spec.RunID, id)))
	}
	if !slices.Equal(frozenAtUnlink, []bool{false}) {
		t.Fatalf("frozen at each unlink = %v, want the thaw first", frozenAtUnlink)
	}

	// The restarted runner cuts the same run again, and a cut that thaws leaves no marker.
	snapshotUnlinked = old
	if _, err := d2.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	if left := vmsnapstate.Capture(r.vc.StateDir).Thaws; len(left) != 0 || r.isFrozen(r.qgaPath(spec.RunID)) {
		t.Fatalf("after a cut that thawed: markers %+v, frozen %v", left, r.isFrozen(r.qgaPath(spec.RunID)))
	}
}

// TestSnapshot_RestartThawsOnlyThatVM: a pending thaw is reconciled against its run's QEMU container by the id it
// recorded. Another container under the run's name, a stopped VM or a VM gone gets no thaw and the marker goes;
// a guest already thawed is only asked; an engine or a guest that cannot say at first is tried again until the
// guest reads thawed.
func TestSnapshot_RestartThawsOnlyThatVM(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		frozen bool
		before func(ref string) string // returns the container id the marker records
		thaw   bool
	}{
		{name: "frozen", frozen: true, before: func(ref string) string { return ref }, thaw: true},
		{name: "already thawed", before: func(ref string) string { return ref }},
		{name: "another container", frozen: true, before: func(ref string) string { return "an-earlier-container" }},
		{name: "stopped", frozen: true, before: func(ref string) string {
			r.f.mu.Lock()
			r.f.containers[ref].state = &container.State{Status: "exited"}
			r.f.mu.Unlock()
			return ref
		}},
		{name: "gone", frozen: true, before: func(ref string) string {
			r.f.mu.Lock()
			r.f.containers[ref].removed = true
			r.f.mu.Unlock()
			return ref
		}},
		{name: "engine cannot say at first", frozen: true, before: func(ref string) string {
			r.f.mu.Lock()
			r.f.inspectFailures = 1
			r.f.mu.Unlock()
			return ref
		}, thaw: true},
		{name: "guest cannot say at first", frozen: true, before: func(ref string) string {
			refused := false
			r.mu.Lock()
			r.qgaAnswer = func(_ int, cmd string) (time.Duration, bool, bool) {
				if cmd == "guest-fsfreeze-status" && !refused {
					refused = true
					return 0, false, true
				}
				return 0, false, false
			}
			r.mu.Unlock()
			return ref
		}, thaw: true},
	} {
		spec, sb := r.boot(t, nil)
		r.setFrozen(r.qgaPath(spec.RunID), tc.frozen)
		cid := tc.before(sb.Ref)
		mark, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: cid})
		if err != nil {
			t.Fatal(err)
		}
		thaws := r.qgaCount("guest-fsfreeze-thaw")
		d2, left := r.restarted(t)
		d2.SweepSnapshotTargets(ctx, left)
		if thawed := r.qgaCount("guest-fsfreeze-thaw") > thaws; thawed != tc.thaw {
			t.Errorf("%s: thaw sent %v, want %v", tc.name, thawed, tc.thaw)
		}
		if exists(mark) {
			t.Errorf("%s: the marker outlived its sweep", tc.name)
		}
		if tc.thaw && r.isFrozen(r.qgaPath(spec.RunID)) {
			t.Errorf("%s: the guest is still frozen", tc.name)
		}
		_ = os.Remove(mark)
		r.mu.Lock()
		r.qgaAnswer = nil
		r.mu.Unlock()
	}
}

// TestSnapshot_StartSweepActsOnlyOnWhatItCaptured: the start sweep acts on the list read before this process
// accepted snapshot work. A cut of the same run that has made its target but not yet recorded it pending is
// neither cancelled nor deleted (the sweep waits for the run), and a half-kept layer made after the list (a
// Commit's, in keepLayer) stays; the earlier process's target and half-kept layer go.
func TestSnapshot_StartSweepActsOnlyOnWhatItCaptured(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	mkdir := func(p string) string {
		t.Helper()
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldID := uuid.New()
	oldTarget := r.target(spec.RunID, oldID)
	if err := os.WriteFile(oldTarget, []byte("backing="+qemu.BaseDir+"/"+qemu.RootFS), 0o600); err != nil {
		t.Fatal(err)
	}
	r.qmp.set(func(q *snapQMP) { q.jobs[qemu.SnapshotNode(oldID)], q.runFor = "running", 0 })
	oldHalf := mkdir(filepath.Join(r.vc.StateDir, "snapshots", uuid.NewString()+".tmp-1"))
	left := r.d.CaptureSnapshotLeftovers(r.vc.StateDir)
	newHalf := mkdir(filepath.Join(r.vc.StateDir, "snapshots", uuid.NewString()+".tmp-2"))

	id := uuid.New()
	var mu sync.Mutex
	var cancelled []string
	swept := make(chan struct{})
	var once sync.Once
	r.qmp.set(func(q *snapQMP) {
		q.beforeAns = func(cmd string, args map[string]any) {
			switch cmd {
			case "blockdev-backup": // the cut's target exists and is not yet pending
				once.Do(func() { go func() { r.d.SweepSnapshotTargets(ctx, left); close(swept) }() })
			case "job-cancel":
				mu.Lock()
				job, _ := args["id"].(string)
				cancelled = append(cancelled, job)
				mu.Unlock()
			}
		}
	})
	if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * snapshotPoll)
	select {
	case <-swept:
		t.Fatal("the sweep did not wait for the run's pending copy")
	default:
	}
	if !exists(r.target(spec.RunID, id)) {
		t.Fatal("the sweep removed this process's copy target")
	}
	if _, err := r.d.CommitSnapshot(ctx, sb.Ref, id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-swept:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep did not finish after the commit")
	}
	r.qmp.set(func(q *snapQMP) { q.beforeAns = nil })
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(cancelled, qemu.SnapshotNode(id)) {
		t.Fatalf("the sweep cancelled this process's copy: %q", cancelled)
	}
	if !exists(r.d.layerDir(id)) || exists(oldTarget) || exists(oldHalf) || !exists(newHalf) {
		t.Fatalf("layer kept %v, old target left %v, old half left %v, new half kept %v",
			exists(r.d.layerDir(id)), exists(oldTarget), exists(oldHalf), exists(newHalf))
	}
}

// TestSnapshot_LiveThawNeverReadsALateFreezeAnswer: a freeze answered after its bound leaves its stream unread.
// Its late answer is not taken for the thaw's: the thaw goes on a new, synchronised stream, and the marker goes
// only once the guest reads thawed. Here the freeze's stream would never carry the thaw out.
func TestSnapshot_LiveThawNeverReadsALateFreezeAnswer(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
	freezeConn := 0
	var thawOnFreezeConn bool
	r.setQGAAnswer(func(conn int, cmd string) (time.Duration, bool, bool) {
		switch {
		case cmd == "guest-fsfreeze-freeze":
			freezeConn = conn
			return 3 * snapshotQGAWait / 2, false, false
		case cmd == "guest-fsfreeze-thaw" && conn == freezeConn:
			thawOnFreezeConn = true
			return 0, true, false
		}
		return 0, false, false
	})
	if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	r.setQGAAnswer(nil)
	r.mu.Lock()
	onFreezeConn := thawOnFreezeConn
	r.mu.Unlock()
	if r.isFrozen(r.qgaPath(spec.RunID)) || onFreezeConn || r.qgaCount("guest-fsfreeze-status") == 0 {
		t.Fatalf("frozen %v, thaw sent on the freeze's stream %v, status asked %d times",
			r.isFrozen(r.qgaPath(spec.RunID)), onFreezeConn, r.qgaCount("guest-fsfreeze-status"))
	}
	if left := vmsnapstate.Capture(r.vc.StateDir).Thaws; len(left) != 0 {
		t.Fatalf("markers left: %+v", left)
	}
}

// TestSnapshot_LiveThawUnconfirmedKeepsTheMarker: a thaw refused or never answered leaves the guest frozen and
// its marker in place; the runner tries again in the background and removes the marker once the guest reads
// thawed.
func TestSnapshot_LiveThawUnconfirmedKeepsTheMarker(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	for _, how := range []string{"refused", "unanswered"} {
		spec, sb := r.boot(t, nil)
		r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
		var mu sync.Mutex
		blocked := true
		r.setQGAAnswer(func(_ int, cmd string) (time.Duration, bool, bool) {
			mu.Lock()
			defer mu.Unlock()
			if cmd == "guest-fsfreeze-thaw" && blocked {
				return 0, how == "unanswered", how == "refused"
			}
			return 0, false, false
		})
		id := uuid.New()
		if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id}); err != nil {
			t.Fatal(err)
		}
		marks, _, _ := vmsnapstate.RunThaws(r.vc.StateDir, spec.RunID)
		if !r.isFrozen(r.qgaPath(spec.RunID)) || len(marks) != 1 || marks[0].Thaw.SnapshotID != id {
			t.Fatalf("%s: frozen %v, markers %+v", how, r.isFrozen(r.qgaPath(spec.RunID)), marks)
		}
		mu.Lock()
		blocked = false
		mu.Unlock()
		waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(marks[0].Path) })
		r.setQGAAnswer(nil)
	}
}

// TestSnapshot_VMsOffStillRecoverThaws: a runner whose VM sandboxes are off (a failed start-up check, or the switch
// turned off) still thaws a VM an earlier process left frozen; it leaves the copy targets alone.
func TestSnapshot_VMsOffStillRecoverThaws(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	r.setFrozen(r.qgaPath(spec.RunID), true)
	mark, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: sb.Ref})
	if err != nil {
		t.Fatal(err)
	}
	target := r.target(spec.RunID, uuid.New())
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	off := newTestDriver(r.f) // never enabled
	off.SweepSnapshotTargets(ctx, off.CaptureSnapshotLeftovers(r.vc.StateDir))
	if r.isFrozen(r.qgaPath(spec.RunID)) || exists(mark) || !exists(target) {
		t.Fatalf("frozen %v, marker left %v, target kept %v", r.isFrozen(r.qgaPath(spec.RunID)), exists(mark), exists(target))
	}
}

// TestSnapshot_TeardownKeepsThePendingThawOfAVMItCouldNotRemove: a teardown whose ContainerRemove failed leaves
// the original VM running, its guest maybe frozen. Its marker and the run directory that holds its qemu-ga socket
// stay while that guest cannot be seen thawed; the runner goes on trying, and the marker goes once it reads
// thawed. A guest that reads thawed at once lets the teardown remove both.
func TestSnapshot_TeardownKeepsThePendingThawOfAVMItCouldNotRemove(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	for _, guestAnswers := range []bool{false, true} {
		spec, sb := r.boot(t, nil)
		r.setFrozen(r.qgaPath(spec.RunID), true)
		mark, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: sb.Ref})
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		silent := !guestAnswers
		r.setQGAAnswer(func(int, string) (time.Duration, bool, bool) {
			mu.Lock()
			defer mu.Unlock()
			return 0, silent, false
		})
		r.f.mu.Lock()
		r.f.failRemove = map[string]int{sb.Ref: 1}
		r.f.mu.Unlock()
		if err := r.d.teardown(ctx, sb.Ref); err == nil {
			t.Fatal("teardown with a failed removal answered success")
		}
		r.f.mu.Lock()
		c := r.f.containers[sb.Ref]
		present := c != nil && !c.removed && c.state != nil && c.state.Running
		r.f.mu.Unlock()
		if !present {
			t.Fatal("the VM is not still there after the failed removal")
		}
		if guestAnswers {
			if r.isFrozen(r.qgaPath(spec.RunID)) || exists(mark) || exists(r.vc.runDir(spec.RunID)) {
				t.Fatalf("answering guest: frozen %v, marker left %v, run directory left %v",
					r.isFrozen(r.qgaPath(spec.RunID)), exists(mark), exists(r.vc.runDir(spec.RunID)))
			}
			r.setQGAAnswer(nil)
			continue
		}
		if !exists(mark) || !exists(r.qgaPath(spec.RunID)) {
			t.Fatalf("silent guest: marker kept %v, qemu-ga socket kept %v", exists(mark), exists(r.qgaPath(spec.RunID)))
		}
		mu.Lock()
		silent = false
		mu.Unlock()
		waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(mark) })
		r.setQGAAnswer(nil)
	}
}

// TestSnapshot_RefusedFreezeLeavesNoMarker: a guest that answers its freeze with an error did not freeze, so the
// cut leaves no pending thaw and nothing tries to thaw it again.
func TestSnapshot_RefusedFreezeLeavesNoMarker(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
	r.setQGAAnswer(func(_ int, cmd string) (time.Duration, bool, bool) {
		return 0, false, cmd == "guest-fsfreeze-freeze"
	})
	if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
		t.Fatal(err)
	}
	r.setQGAAnswer(nil)
	if marks, bad, err := vmsnapstate.RunThaws(r.vc.StateDir, spec.RunID); len(marks)+len(bad) != 0 || err != nil || r.isFrozen(r.qgaPath(spec.RunID)) {
		t.Fatalf("markers %+v, frozen %v", marks, r.isFrozen(r.qgaPath(spec.RunID)))
	}
}

// TestSnapshot_SweepThawsBeforeAStuckTargetClears: a runner lost between a cut's target and its thaw leaves both
// in one run. The target's job will not end, so its cleanup waits for the QEMU to exit; the thaw, not settled at
// its first try, is tried again meanwhile, and the guest thaws while the VM runs and the target is still there.
func TestSnapshot_SweepThawsBeforeAStuckTargetClears(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 300*time.Millisecond)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	id := uuid.New()
	target := r.target(spec.RunID, id)
	if err := os.WriteFile(target, []byte("backing="+qemu.BaseDir+"/"+qemu.RootFS), 0o600); err != nil {
		t.Fatal(err)
	}
	r.qmp.set(func(q *snapQMP) { q.jobs[qemu.SnapshotNode(id)], q.runFor, q.stuck = "running", 1<<30, true })
	r.setFrozen(r.qgaPath(spec.RunID), true)
	mark, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: id, ContainerID: sb.Ref})
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	r.setQGAAnswer(func(_ int, cmd string) (time.Duration, bool, bool) {
		if cmd == "guest-fsfreeze-status" && !refused {
			refused = true
			return 0, false, true
		}
		return 0, false, false
	})
	d2, left := r.restarted(t)
	done := make(chan struct{})
	go func() { d2.SweepSnapshotTargets(ctx, left); close(done) }()
	waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(mark) })
	r.f.mu.Lock()
	c := r.f.containers[sb.Ref]
	running := c != nil && !c.removed && c.state != nil && c.state.Running
	r.f.mu.Unlock()
	select {
	case <-done:
		t.Fatal("the sweep finished while the target's job had not ended and its QEMU ran")
	default:
	}
	if !running || !exists(target) {
		t.Fatalf("thawed with the VM running %v and the target still there %v; want both", running, exists(target))
	}
	r.f.mu.Lock()
	r.f.containers[sb.Ref].state = &container.State{Status: "exited"}
	r.f.mu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep did not finish after the QEMU exited")
	}
	r.setQGAAnswer(nil)
	r.qmp.set(func(q *snapQMP) { q.stuck = false })
	if exists(target) {
		t.Fatal("the target outlived its QEMU")
	}
}

// TestSnapshot_TeardownKeepsTheRunWhileAMarkerCannotBeRead: a teardown whose ContainerRemove failed, with a marker
// of the run it cannot read or decode, never thaws from it and keeps the run directory, its qemu-ga socket in it,
// while that VM runs. Once the VM is seen stopped, the marker goes.
func TestSnapshot_TeardownKeepsTheRunWhileAMarkerCannotBeRead(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	for _, how := range []string{"unreadable", "malformed"} {
		spec, sb := r.boot(t, nil)
		r.setFrozen(r.qgaPath(spec.RunID), true)
		dir := filepath.Join(r.vc.StateDir, "thaws")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		bad := filepath.Join(dir, spec.RunID.String()+"."+uuid.NewString()+".json")
		var err error
		if how == "unreadable" {
			err = os.Mkdir(bad, 0o700) // reading it fails for every user, root included
		} else {
			err = os.WriteFile(bad, []byte(`{"run_id": "`+spec.RunID.String()+`", "container_id": `), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
		thaws := r.qgaCount("guest-fsfreeze-thaw")
		r.f.mu.Lock()
		r.f.failRemove = map[string]int{sb.Ref: 1}
		r.f.mu.Unlock()
		if err := r.d.teardown(ctx, sb.Ref); err == nil {
			t.Fatalf("%s: teardown with a failed removal answered success", how)
		}
		if !exists(bad) || !exists(r.qgaPath(spec.RunID)) || r.qgaCount("guest-fsfreeze-thaw") != thaws {
			t.Fatalf("%s: marker kept %v, qemu-ga socket kept %v, thaws sent %d", how, exists(bad), exists(r.qgaPath(spec.RunID)),
				r.qgaCount("guest-fsfreeze-thaw")-thaws)
		}
		time.Sleep(5 * thawRetryMax / 2)
		if !exists(bad) || !exists(r.qgaPath(spec.RunID)) {
			t.Fatalf("%s: the marker or the socket went while the VM ran", how)
		}
		r.f.mu.Lock()
		r.f.containers[sb.Ref].state = &container.State{Status: "exited"}
		r.f.mu.Unlock()
		waitFor(t, func() bool { return !exists(bad) })
		// The settling loop's last read of the shortened waits is before it releases its claim: wait for the claim to go,
		// so fastThaws's cleanup restores them only after the loop is done with them.
		waitFor(t, func() bool {
			s := r.d.snaps()
			s.mu.Lock()
			defer s.mu.Unlock()
			return !s.thawing["run:"+spec.RunID.String()]
		})
		if r.qgaCount("guest-fsfreeze-thaw") != thaws {
			t.Fatalf("%s: a thaw was sent from a marker that could not be read", how)
		}
	}
}

// TestSnapshot_StartRetriesAMarkerItCouldNotRead: a marker the start cannot read is read again until it can be;
// once it reads and is valid, its guest is thawed, with no restart. Cuts of other VMs meanwhile are not held up
// and settle their own markers. The same with VM sandboxes off.
func TestSnapshot_StartRetriesAMarkerItCouldNotRead(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	for _, enabled := range []bool{true, false} {
		r := newSnapRig(t)
		ctx := context.Background()
		r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
		spec, sb := r.boot(t, nil)
		otherSpec, other := r.boot(t, nil)
		r.setFrozen(r.qgaPath(spec.RunID), true)
		p, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: sb.Ref})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o700); err != nil { // reading it fails for every user, root included
			t.Fatal(err)
		}
		d2 := newTestDriver(r.f)
		left := d2.CaptureSnapshotLeftovers(r.vc.StateDir)
		if enabled {
			if err := d2.EnableVM(r.vc); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(left.BadThaws, []string{p}) || left.ThawsErr != nil {
			t.Fatalf("enabled %v: bad %q, err %v", enabled, left.BadThaws, left.ThawsErr)
		}
		done := make(chan struct{})
		go func() { d2.SweepSnapshotTargets(ctx, left); close(done) }()
		if enabled {
			if _, err := d2.SnapshotSandbox(ctx, other.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
				t.Fatalf("a cut while a marker could not be read: %v", err)
			}
		}
		time.Sleep(5 * thawRetryMax / 2)
		if !r.isFrozen(r.qgaPath(spec.RunID)) || !exists(p) {
			t.Fatalf("enabled %v: before the marker reads, frozen %v, marker there %v", enabled, r.isFrozen(r.qgaPath(spec.RunID)), exists(p))
		}
		if marks, _, _ := vmsnapstate.RunThaws(r.vc.StateDir, otherSpec.RunID); len(marks) != 0 {
			t.Fatalf("enabled %v: the other VM's cut left markers %+v", enabled, marks)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(p) })
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("enabled %v: the sweep did not finish once the marker was settled", enabled)
		}
	}
}

// TestSnapshot_StartWaitsForAListOfPendingThaws: when the start cannot list the pending thaws, cuts are refused
// as busy until it can, so no new cut's marker is taken for a leftover. Once the list reads, the earlier guest
// is thawed with no restart, and cuts run and settle their own markers. The same with VM sandboxes off.
func TestSnapshot_StartWaitsForAListOfPendingThaws(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	for _, enabled := range []bool{true, false} {
		r := newSnapRig(t)
		ctx := context.Background()
		r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
		spec, sb := r.boot(t, nil)
		otherSpec, other := r.boot(t, nil)
		r.setFrozen(r.qgaPath(spec.RunID), true)
		p, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: sb.Ref})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(p)
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, nil, 0o600); err != nil { // listing it fails for every user, root included
			t.Fatal(err)
		}
		d2 := newTestDriver(r.f)
		left := d2.CaptureSnapshotLeftovers(r.vc.StateDir)
		if enabled {
			if err := d2.EnableVM(r.vc); err != nil {
				t.Fatal(err)
			}
		}
		if left.ThawsErr == nil {
			t.Fatalf("enabled %v: the unlistable thaws answered no error", enabled)
		}
		done := make(chan struct{})
		go func() { d2.SweepSnapshotTargets(ctx, left); close(done) }()
		time.Sleep(5 * thawRetryMax / 2)
		if enabled {
			if _, err := d2.SnapshotSandbox(ctx, other.Ref, runner.SnapshotRequest{ID: uuid.New()}); !errors.Is(err, runner.ErrSnapshotBusy) {
				t.Fatalf("a cut before the list reads = %v, want ErrSnapshotBusy", err)
			}
		}
		if !r.isFrozen(r.qgaPath(spec.RunID)) {
			t.Fatalf("enabled %v: thawed before its marker could be listed", enabled)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(p) })
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("enabled %v: the sweep did not finish once the list read", enabled)
		}
		if enabled {
			if _, err := d2.SnapshotSandbox(ctx, other.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
				t.Fatalf("a cut once the list read: %v", err)
			}
			if marks, bad, err := vmsnapstate.RunThaws(r.vc.StateDir, otherSpec.RunID); len(marks)+len(bad) != 0 || err != nil {
				t.Fatalf("the cut left markers %+v, bad %q, err %v", marks, bad, err)
			}
		}
	}
}

// TestSnapshot_StartHoldsARunUntilItsThawSettles: while the start sweep has not settled a run's pending thaw, a
// cut of that run is refused as busy, whether it reuses the lost cut's id (whose marker it would write over) or
// not, and the earlier marker is left as it was. Other VMs cut meanwhile. Once the thaw settles, the run cuts.
func TestSnapshot_StartHoldsARunUntilItsThawSettles(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
	spec, sb := r.boot(t, nil)
	otherSpec, other := r.boot(t, nil)
	r.setFrozen(r.qgaPath(spec.RunID), true)
	lost := uuid.New()
	p, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: lost, ContainerID: sb.Ref})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p)
	statusPath := r.qgaPath(spec.RunID)
	blocked := true
	r.setQGAAnswer(func(conn int, cmd string) (time.Duration, bool, bool) { // under r.mu
		return 0, false, blocked && cmd == "guest-fsfreeze-status" && r.connPath[conn] == statusPath
	})
	d2, left := r.restarted(t)
	done := make(chan struct{})
	go func() { d2.SweepSnapshotTargets(ctx, left); close(done) }()
	for _, id := range []uuid.UUID{lost, uuid.New()} {
		if _, err := d2.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id}); !errors.Is(err, runner.ErrSnapshotBusy) {
			t.Fatalf("a cut %s of the run under recovery = %v, want ErrSnapshotBusy", id, err)
		}
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Fatalf("the earlier marker changed: %s, was %s", after, before)
	}
	if _, err := d2.SnapshotSandbox(ctx, other.Ref, runner.SnapshotRequest{ID: uuid.New()}); err != nil {
		t.Fatalf("another VM's cut meanwhile: %v", err)
	}
	if marks, bad, err := vmsnapstate.RunThaws(r.vc.StateDir, otherSpec.RunID); len(marks)+len(bad) != 0 || err != nil {
		t.Fatalf("the other VM's cut left markers %+v, bad %q, err %v", marks, bad, err)
	}
	r.mu.Lock()
	blocked = false
	r.mu.Unlock()
	waitFor(t, func() bool { return !r.isFrozen(r.qgaPath(spec.RunID)) && !exists(p) })
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep did not finish once the thaw settled")
	}
	r.setQGAAnswer(nil)
	if _, err := d2.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: lost}); err != nil {
		t.Fatalf("a cut of the run once its thaw settled: %v", err)
	}
	if marks, bad, err := vmsnapstate.RunThaws(r.vc.StateDir, spec.RunID); len(marks)+len(bad) != 0 || err != nil {
		t.Fatalf("the run's cut left markers %+v, bad %q, err %v", marks, bad, err)
	}
}

// TestSnapshot_UnconfirmedThawHoldsTheRun: a cut whose thaw is not confirmed holds its run until the background
// thaw settles, so the next cut of that run in the same process, whether it retries the same id or takes a new
// one, is refused as busy and never meets that thaw: after a cut that was aborted, and after one whose backup
// failed. Other VMs cut meanwhile; once the guest reads thawed, the run cuts again.
func TestSnapshot_UnconfirmedThawHoldsTheRun(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	r.qmp.set(func(q *snapQMP) { q.runFor = 0 })
	_, other := r.boot(t, nil)
	for _, how := range []string{"aborted", "backup failed"} {
		spec, sb := r.boot(t, nil)
		qga := r.qgaPath(spec.RunID)
		blocked := true
		r.setQGAAnswer(func(conn int, cmd string) (time.Duration, bool, bool) { // under r.mu
			return 0, false, blocked && cmd == "guest-fsfreeze-thaw" && r.connPath[conn] == qga
		})
		id := uuid.New()
		if how == "aborted" {
			if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id}); err != nil {
				t.Fatal(err)
			}
			if err := r.d.AbortSnapshot(ctx, sb.Ref, id); err != nil {
				t.Fatal(err)
			}
		} else {
			r.qmp.set(func(q *snapQMP) { q.failCmd = "blockdev-backup" })
			if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: id}); err == nil {
				t.Fatal("a cut whose backup failed answered success")
			}
			r.qmp.set(func(q *snapQMP) { q.failCmd = "" })
		}
		marks, _, _ := vmsnapstate.RunThaws(r.vc.StateDir, spec.RunID)
		if !r.isFrozen(qga) || len(marks) != 1 {
			t.Fatalf("%s: frozen %v, markers %+v", how, r.isFrozen(qga), marks)
		}
		for _, next := range []uuid.UUID{id, uuid.New()} {
			if _, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: next}); !errors.Is(err, runner.ErrSnapshotBusy) {
				t.Fatalf("%s: the next cut %s of the run = %v, want ErrSnapshotBusy", how, next, err)
			}
		}
		if _, err := os.Stat(marks[0].Path); err != nil {
			t.Fatalf("%s: the unconfirmed cut's marker went: %v", how, err)
		}
		otherID := uuid.New()
		if _, err := r.d.SnapshotSandbox(ctx, other.Ref, runner.SnapshotRequest{ID: otherID}); err != nil {
			t.Fatalf("%s: another VM's cut meanwhile: %v", how, err)
		}
		if err := r.d.AbortSnapshot(ctx, other.Ref, otherID); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		blocked = false
		r.mu.Unlock()
		waitFor(t, func() bool { return !r.isFrozen(qga) && !exists(marks[0].Path) })
		r.setQGAAnswer(nil)
		waitFor(t, func() bool {
			_, err := r.d.SnapshotSandbox(ctx, sb.Ref, runner.SnapshotRequest{ID: uuid.New()})
			return err == nil
		})
		if left, bad, err := vmsnapstate.RunThaws(r.vc.StateDir, spec.RunID); len(left)+len(bad) != 0 || err != nil {
			t.Fatalf("%s: the run's next cut left markers %+v, bad %q, err %v", how, left, bad, err)
		}
	}
}

// TestSnapshot_ThawRetrySurvivesAStalledEngine: an engine inspection that never answers is cut off at its own
// bound, and the thaw is tried again: the first try at start and the liveness check of a marker that cannot be
// decoded each meet one stalled inspection, and both still settle.
func TestSnapshot_ThawRetrySurvivesAStalledEngine(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	fastThaws(t)
	r := newSnapRig(t)
	ctx := context.Background()
	spec, sb := r.boot(t, nil)
	r.setFrozen(r.qgaPath(spec.RunID), true)
	mark, err := vmsnapstate.WriteThaw(r.vc.StateDir, vmsnapstate.Thaw{RunID: spec.RunID, SnapshotID: uuid.New(), ContainerID: sb.Ref})
	if err != nil {
		t.Fatal(err)
	}
	stoppedSpec, stopped := r.boot(t, nil)
	malformed := filepath.Join(filepath.Dir(mark), stoppedSpec.RunID.String()+"."+uuid.NewString()+".json")
	if err := os.WriteFile(malformed, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.containers[stopped.Ref].state = &container.State{Status: "exited"}
	r.f.inspectStall = map[string]int{sb.Ref: 1, stopped.Ref: 1}
	r.f.mu.Unlock()
	d2, left := r.restarted(t)
	done := make(chan struct{})
	go func() { d2.SweepSnapshotTargets(ctx, left); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the sweep did not finish after a stalled inspection")
	}
	r.f.mu.Lock()
	stalls := r.f.inspectStall[sb.Ref] + r.f.inspectStall[stopped.Ref]
	r.f.mu.Unlock()
	if stalls != 0 || r.isFrozen(r.qgaPath(spec.RunID)) || exists(mark) || exists(malformed) {
		t.Fatalf("stalls left %d, frozen %v, marker left %v, malformed marker left %v", stalls, r.isFrozen(r.qgaPath(spec.RunID)), exists(mark), exists(malformed))
	}
}
