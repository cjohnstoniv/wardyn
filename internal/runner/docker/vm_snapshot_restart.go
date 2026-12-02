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

// thawRetryFirst and thawRetryMax are keepThawing's first and longest waits between tries; variables so the
// tests can shorten them.
var (
	thawRetryFirst = time.Second
	thawRetryMax   = time.Minute
)

// SweepSnapshotTargets runs once at wardyn-runnerd's start, on the list read before snapshot work was accepted.
// Every pending thaw is recovered, with VM sandboxes on or off: a frozen guest outlives a failed start-up check
// or the switch turned off. With them on, every half-kept layer directory goes too, and run by run each pending
// thaw is tried (reconcileThaw) before anything of that run is removed, then every copy target is cancelled and
// deleted (clearLeftover, waiting for a QEMU whose job will not end): a pending copy never outlives the process
// that cut it. A run's targets are cleared while the run is held as a cut holds it (holdRun), so no cut, pending
// copy or Commit of this process overlaps them, even one that reuses a leftover's id. A thaw not yet confirmed
// is tried again (keepThawing) without holding its run or any other. It returns once all are done.
func (d *Driver) SweepSnapshotTargets(ctx context.Context, left SnapshotLeftovers) {
	if d.vmConfig() == nil {
		left.Half, left.Targets = nil, nil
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
	var open []vmsnapstate.Marker
	for _, m := range run.Thaws {
		if err := d.reconcileThaw(ctx, m); err != nil {
			slog.Warn("docker: a guest an earlier runner process froze for a snapshot may still be frozen; trying again",
				slog.String("run_id", runID.String()), slog.String("file", m.Path), slog.String("err", err.Error()))
			open = append(open, m)
		}
	}
	if len(run.Targets) > 0 && d.holdRun(ctx, runID) {
		for _, t := range run.Targets {
			if err := d.clearLeftover(ctx, runID, t.Dir, t.File, true); err != nil {
				slog.Warn("docker: a snapshot copy left by an earlier runner process", slog.String("file", t.File), slog.String("err", err.Error()))
			}
		}
		d.releaseRun(runID)
	}
	var wg sync.WaitGroup
	for _, m := range open {
		wg.Go(func() { d.keepThawing(ctx, m) })
	}
	wg.Wait()
}

// settleRunThaws reconciles every pending thaw of runID at its teardown and reports whether any is still open:
// its VM is live or the engine or its guest cannot say, so the run's directory, its qemu-ga socket in it, is
// kept and keepThawing goes on in the background. A marker goes only once that VM reads thawed or is gone.
func (d *Driver) settleRunThaws(ctx context.Context, stateDir string, runID uuid.UUID) bool {
	open := false
	for _, m := range vmsnapstate.RunThaws(stateDir, runID) {
		if err := d.reconcileThaw(ctx, m); err != nil {
			slog.Error("docker: a torn-down VM's guest may still be frozen; its run directory is kept while it is thawed",
				slog.String("run_id", runID.String()), slog.String("err", err.Error()))
			open = true
			go d.keepThawing(context.WithoutCancel(ctx), m)
		}
	}
	return open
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

// keepThawing tries the pending thaw m again until it is settled (reconcileThaw) or ctx ends, the wait between
// tries doubling from thawRetryFirst up to thawRetryMax. Each try holds no run, so it never waits on a cut and
// never delays another VM. One loop runs per marker in this process; a marker already gone ends it.
func (d *Driver) keepThawing(ctx context.Context, m vmsnapstate.Marker) {
	t := d.snaps()
	t.mu.Lock()
	if t.thawing[m.Path] {
		t.mu.Unlock()
		return
	}
	t.thawing[m.Path] = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.thawing, m.Path)
		t.mu.Unlock()
	}()
	wait := thawRetryFirst
	for {
		if _, err := os.Stat(m.Path); errors.Is(err, os.ErrNotExist) {
			return
		}
		err := d.reconcileThaw(ctx, m)
		if err == nil {
			return
		}
		slog.Warn("docker: a guest frozen for a snapshot is not yet seen thawed", slog.String("run_id", m.Thaw.RunID.String()),
			slog.String("retry_in", wait.String()), slog.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, thawRetryMax)
	}
}

// reconcileThaw settles the pending thaw m, a guest frozen for a cut whose thaw was lost or not confirmed. Only
// the same VM: the run's QEMU container, whose id must be the one the marker recorded, while it runs. Its guest
// is checked on a freshly synchronised stream and thawed while it reads frozen (confirmThawed). The marker goes
// once the guest reads thawed, or once that VM is gone, stopped (a freeze ends with its QEMU) or another
// container. An engine or a guest that cannot say keeps the marker and answers an error.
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
	if err := d.confirmThawed(VMConfig{StateDir: m.StateDir()}.runDir(m.Thaw.RunID)); err != nil {
		return err
	}
	return vmsnapstate.RemoveThaw(m.Path)
}

// confirmThawed reads the guest's filesystems on a new, synchronised qemu-ga stream (withQGA), thaws them while
// they read frozen, and answers nil only once they read thawed.
func (d *Driver) confirmThawed(dir string) error {
	return d.withQGA(dir, func(ctx context.Context, g *qemu.QGA) error {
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
}
