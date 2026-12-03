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

// CaptureSnapshotLeftovers lists what earlier runner processes left under the VM state directory stateDir.
// wardyn-runnerd calls it before EnableVM lets this process cut or commit a snapshot, so the start sweep acts
// only on that list. A list of pending thaws that could not be read refuses every cut (ErrSnapshotBusy) until
// the sweep has read a complete one. Each run with a pending thaw in the list refuses its cuts the same way until
// the sweep has settled that thaw (recoverRun).
func (d *Driver) CaptureSnapshotLeftovers(stateDir string) SnapshotLeftovers {
	left := vmsnapstate.Capture(stateDir)
	t := d.snaps()
	t.mu.Lock()
	defer t.mu.Unlock()
	if left.ThawsErr != nil {
		t.unlisted = true
	} else {
		t.recoverRunsLocked(left)
	}
	return left
}

// recoverRunsLocked holds every run of left's pending thaws, readable or not, for the start sweep (recovering).
// A marker whose file name gives no run is left alone by the sweep and holds nothing.
func (t *snapTable) recoverRunsLocked(left SnapshotLeftovers) {
	for _, m := range left.Thaws {
		t.recovering[m.Thaw.RunID]++
	}
	for _, p := range left.BadThaws {
		if runID, ok := vmsnapstate.RunOf(p); ok {
			t.recovering[runID]++
		}
	}
}

// holdRecovery holds runID for one more pending thaw being recovered (recovering).
func (d *Driver) holdRecovery(runID uuid.UUID) {
	t := d.snaps()
	t.mu.Lock()
	t.recovering[runID]++
	t.mu.Unlock()
}

// recovered releases one of runID's pending thaws held by recoverRunsLocked or holdRecovery, once it is settled.
func (d *Driver) recovered(runID uuid.UUID) {
	t := d.snaps()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.recovering[runID]--; t.recovering[runID] <= 0 {
		delete(t.recovering, runID)
	}
}

// thawRetryFirst and thawRetryMax are keepThawing's first and longest waits between tries; variables so the
// tests can shorten them.
var (
	thawRetryFirst = time.Second
	thawRetryMax   = time.Minute
	// thawInspectWait bounds each engine inspection of a thaw's VM: the engine client has no deadline of its own,
	// and a retry loop's context has none either.
	thawInspectWait = 30 * time.Second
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
	left, ok := d.completeInventory(ctx, left)
	if !ok {
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, p := range left.BadThaws {
		wg.Go(func() { d.keepReadingThaw(ctx, p) })
	}
	if d.vmConfig() == nil {
		left.Half, left.Targets = nil, nil
	}
	for _, h := range left.Half {
		_ = os.RemoveAll(h)
	}
	for runID, run := range left.ByRun() {
		wg.Go(func() { d.sweepRun(ctx, runID, run) })
	}
}

// completeInventory reads the leftovers again, the wait doubling from thawRetryFirst up to thawRetryMax, until
// the pending thaws can be listed, then holds their runs (recoverRunsLocked) and admits cuts. No cut runs
// meanwhile (CaptureSnapshotLeftovers), so all a later read finds is still an earlier process's. It reports
// false once ctx ends first.
func (d *Driver) completeInventory(ctx context.Context, left SnapshotLeftovers) (SnapshotLeftovers, bool) {
	wait := thawRetryFirst
	for left.ThawsErr != nil {
		slog.Warn("docker: the pending thaws an earlier runner process left cannot be listed; snapshots wait for them",
			slog.String("retry_in", wait.String()), slog.String("err", left.ThawsErr.Error()))
		select {
		case <-ctx.Done():
			return left, false
		case <-time.After(wait):
		}
		wait = min(2*wait, thawRetryMax)
		if left = vmsnapstate.Capture(left.StateDir); left.ThawsErr == nil {
			// Its runs are held before cuts are admitted, under the same lock.
			t := d.snaps()
			t.mu.Lock()
			t.recoverRunsLocked(left)
			t.unlisted = false
			t.mu.Unlock()
		}
	}
	return left, true
}

// keepReadingThaw reads again, as keepThawing tries a thaw, a marker the start could not read or decode. Once it
// reads and is valid it is settled as any other (keepThawing). One that reads but is invalid never leads to a
// thaw: it goes once the run its file name gives has its VM seen stopped or gone (vmEnded), and one that names
// no run is left alone. A marker gone ends it.
func (d *Driver) keepReadingThaw(ctx context.Context, path string) {
	settled := false
	if runID, ok := vmsnapstate.RunOf(path); ok {
		defer func() {
			if settled {
				d.recovered(runID)
			}
		}()
	}
	wait := thawRetryFirst
	for {
		m, err := vmsnapstate.ReadThaw(path)
		switch {
		case err == nil:
			settled = d.keepThawing(ctx, m)
			return
		case errors.Is(err, os.ErrNotExist):
			settled = true
			return
		case errors.Is(err, vmsnapstate.ErrInvalid):
			runID, ok := vmsnapstate.RunOf(path)
			if !ok {
				slog.Warn("docker: a file among the pending-thaw markers names no run; it is left alone", slog.String("file", path), slog.String("err", err.Error()))
				return
			}
			if ended, verr := d.vmEnded(ctx, runID); verr == nil && ended {
				if rerr := vmsnapstate.RemoveThaw(path); rerr == nil {
					settled = true
					return
				}
			}
		}
		slog.Warn("docker: a pending-thaw marker an earlier runner process left is not yet settled", slog.String("file", path),
			slog.String("retry_in", wait.String()), slog.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, thawRetryMax)
	}
}

func (d *Driver) sweepRun(ctx context.Context, runID uuid.UUID, run vmsnapstate.Run) {
	// A thaw not settled at its first try is tried again from that moment, never after the run's targets: a
	// target's cleanup may wait for its QEMU to exit, and the guest is not left frozen meanwhile.
	var wg sync.WaitGroup
	for _, m := range run.Thaws {
		if err := d.reconcileThaw(ctx, m); err != nil {
			slog.Warn("docker: a guest an earlier runner process froze for a snapshot may still be frozen; trying again",
				slog.String("run_id", runID.String()), slog.String("file", m.Path), slog.String("err", err.Error()))
			wg.Go(func() {
				if d.keepThawing(ctx, m) {
					d.recovered(runID)
				}
			})
			continue
		}
		d.recovered(runID)
	}
	if len(run.Targets) > 0 && d.holdRun(ctx, runID) {
		for _, t := range run.Targets {
			if err := d.clearLeftover(ctx, runID, t.Dir, t.File, true); err != nil {
				slog.Warn("docker: a snapshot copy left by an earlier runner process", slog.String("file", t.File), slog.String("err", err.Error()))
			}
		}
		d.releaseRun(runID)
	}
	wg.Wait()
}

// settleRunThaws settles runID's pending thaws at its teardown and reports whether the run's directory, its
// qemu-ga socket in it, must stay: a thaw is still open (its VM live, or the engine or the guest cannot say), or
// a marker of the run cannot be read or listed while its VM may still run. keepSettlingRun then goes on in the
// background.
func (d *Driver) settleRunThaws(ctx context.Context, stateDir string, runID uuid.UUID) bool {
	err := d.settleRunThawsOnce(ctx, stateDir, runID)
	if err == nil {
		return false
	}
	slog.Error("docker: a torn-down VM's guest may still be frozen; its run directory is kept until that is settled",
		slog.String("run_id", runID.String()), slog.String("err", err.Error()))
	go d.keepSettlingRun(context.WithoutCancel(ctx), stateDir, runID)
	return true
}

// settleRunThawsOnce reconciles each readable marker of runID (reconcileThaw) and answers nil once none is open.
// A marker it cannot read or decode, or a marker list it cannot read, never leads to a thaw: it is settled only
// once the run's VM is seen stopped or gone (vmEnded), and then the unreadable markers go.
func (d *Driver) settleRunThawsOnce(ctx context.Context, stateDir string, runID uuid.UUID) error {
	marks, bad, err := vmsnapstate.RunThaws(stateDir, runID)
	var errs []error
	for _, m := range marks {
		errs = append(errs, d.reconcileThaw(ctx, m))
	}
	if len(bad) > 0 || err != nil {
		ended, verr := d.vmEnded(ctx, runID)
		switch {
		case verr != nil:
			errs = append(errs, fmt.Errorf("pending-thaw markers that cannot be read (%q, %v), and the VM's state: %w", bad, err, verr))
		case !ended:
			errs = append(errs, fmt.Errorf("pending-thaw markers that cannot be read (%q, %v) while the VM may still run", bad, err))
		default:
			for _, p := range bad {
				errs = append(errs, vmsnapstate.RemoveThaw(p))
			}
		}
	}
	return errors.Join(errs...)
}

// keepSettlingRun tries settleRunThawsOnce again, as keepThawing tries a thaw, until it answers nil or ctx ends.
func (d *Driver) keepSettlingRun(ctx context.Context, stateDir string, runID uuid.UUID) {
	key := "run:" + runID.String()
	if !d.startThawing(key) {
		return
	}
	defer d.stopThawing(key)
	wait := thawRetryFirst
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		err := d.settleRunThawsOnce(ctx, stateDir, runID)
		if err == nil {
			return
		}
		slog.Warn("docker: a torn-down VM's pending thaws are not yet settled", slog.String("run_id", runID.String()),
			slog.String("retry_in", wait.String()), slog.String("err", err.Error()))
		wait = min(2*wait, thawRetryMax)
	}
}

// vmEnded reports whether runID's VM is seen stopped or gone: no container under its name, or one not running.
// Any running container under the name may be that VM; an engine that cannot say answers an error.
func (d *Driver) vmEnded(ctx context.Context, runID uuid.UUID) (bool, error) {
	res, err := d.inspectVM(ctx, runID)
	switch {
	case isNotFound(err):
		return true, nil
	case err != nil:
		return false, err
	case res.Container.State == nil:
		return false, errors.New("the engine did not say whether the VM runs")
	}
	return !res.Container.State.Running, nil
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
// tries doubling from thawRetryFirst up to thawRetryMax, and reports whether it was settled. Each try holds no
// run, so it never waits on a cut and never delays another VM. One loop runs per marker in this process; a
// marker already gone is settled.
func (d *Driver) keepThawing(ctx context.Context, m vmsnapstate.Marker) bool {
	if !d.startThawing(m.Path) {
		return false
	}
	defer d.stopThawing(m.Path)
	wait := thawRetryFirst
	for {
		if _, err := os.Stat(m.Path); errors.Is(err, os.ErrNotExist) {
			return true
		}
		err := d.reconcileThaw(ctx, m)
		if err == nil {
			return true
		}
		slog.Warn("docker: a guest frozen for a snapshot is not yet seen thawed", slog.String("run_id", m.Thaw.RunID.String()),
			slog.String("retry_in", wait.String()), slog.String("err", err.Error()))
		select {
		case <-ctx.Done():
			return false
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
	res, err := d.inspectVM(ctx, m.Thaw.RunID)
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

// startThawing claims key for one retry loop in this process, reporting false when a loop already holds it.
func (d *Driver) startThawing(key string) bool {
	t := d.snaps()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.thawing[key] {
		return false
	}
	t.thawing[key] = true
	return true
}

func (d *Driver) stopThawing(key string) {
	t := d.snaps()
	t.mu.Lock()
	delete(t.thawing, key)
	t.mu.Unlock()
}

// inspectVM inspects runID's QEMU container, bounded by thawInspectWait: an engine that stalls answers an error,
// which a thaw retry tries again, instead of holding that retry for good.
func (d *Driver) inspectVM(ctx context.Context, runID uuid.UUID) (client.ContainerInspectResult, error) {
	ctx, cancel := context.WithTimeout(ctx, thawInspectWait)
	defer cancel()
	return d.cli.ContainerInspect(ctx, agentContainerName(runID), client.ContainerInspectOptions{})
}
