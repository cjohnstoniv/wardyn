// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner/vmsnapstate"
	"github.com/cjohnstoniv/wardyn/internal/vm/qemu"
)

// SnapshotLeftovers is what earlier runner processes' snapshots left under a VM state directory: pending thaws,
// copy targets and half-kept layers.
type SnapshotLeftovers = vmsnapstate.Leftovers

// SnapshotLeftovers lists what earlier runner processes left under c's state directory. wardyn-runnerd reads it
// before EnableVM lets this process cut or commit a snapshot, so the start sweep acts only on that list.
func (c VMConfig) SnapshotLeftovers() SnapshotLeftovers { return vmsnapstate.Capture(c.StateDir) }

// SweepSnapshotTargets runs once at wardyn-runnerd's start, on the list read before snapshot work was accepted.
// Every half-kept layer directory goes. Then, run by run, each pending thaw is reconciled (reconcileThaw) before
// anything of that run is removed, and every copy target is cancelled and deleted (clearLeftover, waiting for a
// QEMU whose job will not end): a pending copy never outlives the process that cut it. Each run is held as a cut
// holds it (holdRun) from its first thaw to its last target, so no cut, pending copy or Commit of this process
// overlaps that run's sweep, even one that reuses a leftover's id. It returns once all are done.
func (d *Driver) SweepSnapshotTargets(ctx context.Context, left SnapshotLeftovers) {
	if d.vmConfig() == nil {
		return
	}
	for _, h := range left.Half {
		_ = os.RemoveAll(h)
	}
	var wg sync.WaitGroup
	for runID, run := range left.ByRun() {
		wg.Go(func() { d.sweepRun(ctx, runID, run) })
	}
	wg.Wait()
}

func (d *Driver) sweepRun(ctx context.Context, runID uuid.UUID, run vmsnapstate.Run) {
	if !d.holdRun(ctx, runID) {
		return
	}
	defer d.releaseRun(runID)
	for _, m := range run.Thaws {
		if err := d.reconcileThaw(ctx, m); err != nil {
			slog.Error("docker: a guest an earlier runner process froze for a snapshot may still be frozen",
				slog.String("run_id", runID.String()), slog.String("file", m.Path), slog.String("err", err.Error()))
		}
	}
	for _, t := range run.Targets {
		if err := d.clearLeftover(ctx, runID, t.Dir, t.File, true); err != nil {
			slog.Warn("docker: a snapshot copy left by an earlier runner process", slog.String("file", t.File), slog.String("err", err.Error()))
		}
	}
}

// holdRun waits until no cut or pending copy of runID is under way in this process, then holds the run as a
// cut does, so a cut asked for meanwhile answers ErrSnapshotBusy. It reports false once ctx ends.
func (d *Driver) holdRun(ctx context.Context, runID uuid.UUID) bool {
	t := d.snaps()
	for {
		t.mu.Lock()
		if !t.runs[runID] {
			t.runs[runID] = true
			t.mu.Unlock()
			return true
		}
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-time.After(snapshotPoll):
		}
	}
}

func (d *Driver) releaseRun(runID uuid.UUID) {
	t := d.snaps()
	t.mu.Lock()
	delete(t.runs, runID)
	t.mu.Unlock()
}

// reconcileThaw thaws the guest an earlier runner process froze for a cut and lost before its thaw. Only the
// same VM: the run's QEMU container, whose id must be the one the marker recorded, while it runs and its
// qemu-ga reads frozen. The marker goes once the guest reads thawed, or once that VM is gone, stopped (a
// freeze ends with its QEMU) or another container. An engine or a guest that cannot say keeps the marker for
// the next start and answers an error.
func (d *Driver) reconcileThaw(ctx context.Context, m vmsnapstate.Marker) error {
	res, err := d.cli.ContainerInspect(ctx, agentContainerName(m.Thaw.RunID), client.ContainerInspectOptions{})
	switch {
	case isNotFound(err):
		return vmsnapstate.RemoveThaw(m.Path)
	case err != nil:
		return err
	case res.Container.ID != m.Thaw.ContainerID:
		return vmsnapstate.RemoveThaw(m.Path)
	case res.Container.State == nil:
		return errors.New("the engine did not say whether the VM runs")
	case !res.Container.State.Running:
		return vmsnapstate.RemoveThaw(m.Path)
	}
	err = d.withQGA(d.vmConfig().runDir(m.Thaw.RunID), func(ctx context.Context, g *qemu.QGA) error {
		var st string
		if err := g.Execute(ctx, "guest-fsfreeze-status", nil, &st); err != nil {
			return err
		}
		if st == "frozen" {
			if err := g.Execute(ctx, "guest-fsfreeze-thaw", nil, nil); err != nil {
				return err
			}
			if err := g.Execute(ctx, "guest-fsfreeze-status", nil, &st); err != nil {
				return err
			}
		}
		if st != "thawed" {
			return fmt.Errorf("the guest's filesystems read %q", st)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return vmsnapstate.RemoveThaw(m.Path)
}
