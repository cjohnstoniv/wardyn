// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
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
	left := r.vc.SnapshotLeftovers()
	d2 := newTestDriver(r.f)
	if err := d2.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	return d2, left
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
// a guest already thawed is only asked; an engine that cannot say keeps the marker for the next start.
func TestSnapshot_RestartThawsOnlyThatVM(t *testing.T) {
	fastSnapshots(t, time.Hour, time.Minute, 2*time.Second)
	r := newSnapRig(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		frozen     bool
		before     func(ref string) string // returns the container id the marker records
		thaw, kept bool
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
		{name: "engine cannot say", frozen: true, before: func(ref string) string {
			r.f.mu.Lock()
			r.f.inspectFailures = 1
			r.f.mu.Unlock()
			return ref
		}, kept: true},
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
		if exists(mark) != tc.kept {
			t.Errorf("%s: marker kept %v, want %v", tc.name, exists(mark), tc.kept)
		}
		if tc.thaw && r.isFrozen(r.qgaPath(spec.RunID)) {
			t.Errorf("%s: the guest is still frozen", tc.name)
		}
		_ = os.Remove(mark)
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
	left := r.vc.SnapshotLeftovers()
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
