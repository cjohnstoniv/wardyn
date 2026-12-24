// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// macLowDiskFile, in a run directory, marks a run the runner's low-disk check ended. It holds the free
// GB the check read.
const macLowDiskFile = "ended-low-disk"

// EndNewestMacVM ends this runner's newest running macOS VM, for wardyn-runnerd's free-space check: the
// helper stops the VM hard, the run reports macVMLowDisk, and its teardown deletes it as any other. It
// answers the run's id, "" when no macOS VM of this runner runs. freeBytes is the free space the check
// read, which the run's end reports.
func (d *Driver) EndNewestMacVM(ctx context.Context, freeBytes int64) (string, error) {
	c := d.macVMConfig()
	if c == nil {
		return "", nil
	}
	counted, err := c.Ledger.Counted()
	if err != nil {
		return "", fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}
	var newest *admission.Entry
	var runID uuid.UUID
	for i, e := range counted {
		if e.RunnerID != c.RunnerID || e.Kind != admission.KindRun || c.vmGone(e) || newest != nil && !e.Created.After(newest.Created) {
			continue
		}
		id, err := uuid.Parse(e.RunID)
		if err != nil {
			continue
		}
		// A reserved entry whose create has not written its run directory yet has no VM to end.
		if _, err := readMacRun(c.runDir(id), id); err != nil {
			continue
		}
		newest, runID = &counted[i], id
	}
	if newest == nil {
		return "", nil
	}
	dir := c.runDir(runID)
	if err := os.WriteFile(filepath.Join(dir, macLowDiskFile), []byte(strconv.FormatInt(max(freeBytes, 0)>>30, 10)), 0o600); err != nil {
		return runID.String(), fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	cc, err := c.dialControl(ctx, runID)
	if err != nil {
		return runID.String(), fmt.Errorf("docker: the macOS VM helper: %w", err)
	}
	defer cc.Close()
	if err := cc.Stop(ctx, false, 0); err != nil {
		return runID.String(), fmt.Errorf("docker: stop the macOS VM: %w", err)
	}
	c.changed()
	return runID.String(), nil
}

// macVMGoneReason says why a helper is gone: a ledger entry from an earlier boot (by its boot session, as
// the ledger tells boots apart) means the Mac restarted; any other gone helper simply stopped.
func (d *Driver) macVMGoneReason(v *vmRun) string {
	c := d.macVMConfig()
	cfg, err := readMacRun(v.dir, v.runID)
	if c == nil || err != nil {
		return macVMHelperStopped
	}
	if e, ok, _ := c.entry(cfg.LedgerEntry); ok && admission.EarlierBoot(c.Host, e) {
		return macVMRestarted
	}
	return macVMHelperStopped
}

// entries is this runner's ledger entries, counted or held as a disk debt.
func (c *MacVMConfig) entries() ([]admission.Entry, error) {
	if c.Ledger == nil {
		return nil, errors.New("docker: this Mac's macOS VM ledger could not be opened; reinstall the Wardyn runner package")
	}
	counted, err := c.Ledger.Counted()
	if err != nil {
		return nil, fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}
	debts, err := c.Ledger.Debts()
	if err != nil {
		return nil, fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}
	return slices.DeleteFunc(append(counted, debts...), func(e admission.Entry) bool { return e.RunnerID != c.RunnerID }), nil
}

// entry is one of this runner's ledger entries; false when there is none. A ledger that cannot be read is
// an error, never "no entry": the VM may still run.
func (c *MacVMConfig) entry(id string) (admission.Entry, bool, error) {
	es, err := c.entries()
	if i := slices.IndexFunc(es, func(e admission.Entry) bool { return e.ID == id }); i >= 0 {
		return es[i], true, nil
	}
	return admission.Entry{}, false, err
}

// helperAlive reports whether e's helper is still the process the ledger recorded.
func (c *MacVMConfig) helperAlive(e admission.Entry) bool { return c.alive(e.HelperPID, e.HelperStart) }

// vmGone reports whether nothing can still start or run e's VM: its helper, or for an entry no helper has
// claimed yet, the runnerd that took it, is no longer the process it was.
func (c *MacVMConfig) vmGone(e admission.Entry) bool {
	if e.HelperPID != 0 {
		return !c.helperAlive(e)
	}
	return !c.alive(e.OwnerPID, e.OwnerStart)
}

// alive reports whether pid is still the process that started at start. A process table that cannot be read
// answers yes: nothing is known gone by it.
func (c *MacVMConfig) alive(pid int, start int64) bool {
	if pid == 0 {
		return false
	}
	procs, err := c.Host.Processes()
	return err != nil || slices.ContainsFunc(procs, func(p admission.Proc) bool { return p.PID == pid && p.Start == start })
}

// endMacVMHelper signals the run's helper, found by the pid and start time its ledger entry holds.
func (d *Driver) endMacVMHelper(v *vmRun, sig syscall.Signal) {
	c := d.macVMConfig()
	cfg, err := readMacRun(v.dir, v.runID)
	if c == nil || err != nil {
		return
	}
	e, ok, _ := c.entry(cfg.LedgerEntry)
	if !ok || e.HelperPID == 0 {
		return
	}
	// Read here and not by helperAlive: only a process seen to be the helper is signalled.
	if start, err := admission.Self(c.Host, e.HelperPID); err == nil && start == e.HelperStart {
		if err := c.signal(e.HelperPID, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			slog.Warn("docker: signal a macOS VM helper", slog.String("run_id", v.runID.String()), slog.String("err", err.Error()))
		}
	}
}

// sweepMacVMOrphans is the macOS VM part of the orphan sweep, and the owner's return after another login
// tombstoned this runner's entries: a run directory with no live helper, older than cutoff, whose run
// isOrphan says owns no sandbox, is deleted and its entry released by the ledger's own check. An in-flight
// create has a live helper or a young directory, so neither the age gate nor a missing helper alone
// sweeps it. Then every entry of this runner whose VM is gone and whose run directory is gone too is
// reconciled, which also clears a tombstoned entry's disk debt.
func (d *Driver) sweepMacVMOrphans(ctx context.Context, cutoff time.Time, isOrphan func(uuid.UUID) bool) (int, error) {
	c := d.macVMConfig()
	if c == nil || c.Ledger == nil { // no ledger, so nothing shows a helper gone
		return 0, nil
	}
	var errs []error
	cleaned := 0
	des, err := os.ReadDir(c.Layout.RunsDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("docker: read macOS VM run directories: %w", err))
	}
	for _, de := range des {
		dir := filepath.Join(c.Layout.RunsDir(), de.Name())
		cfg, cerr := macvm.ReadRunConfig(dir)
		runID, perr := uuid.Parse(cfg.RunID)
		fi, ierr := de.Info()
		if errors.Is(cerr, os.ErrNotExist) && ierr == nil && !fi.ModTime().After(cutoff) {
			// Its reservation goes with reclaimGone below, once the directory has.
			if id, ok := c.unlaunchedRun(de.Name()); ok && isOrphan(id) {
				if err := c.removeAll(dir); err != nil {
					errs = append(errs, fmt.Errorf("docker: remove orphaned macOS VM run directory %s: %w", id, err))
				} else {
					cleaned++
				}
			}
			continue
		}
		if cerr != nil || perr != nil || ierr != nil || dir != c.runDir(runID) || fi.ModTime().After(cutoff) || !isOrphan(runID) {
			continue
		}
		if e, ok, err := c.entry(cfg.LedgerEntry); err != nil || ok && !c.vmGone(e) {
			continue // a live VM, or a create in flight; its run's own teardown ends it. Unread, it may be either
		}
		dctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		cc, derr := c.dialControl(dctx, runID)
		cancel()
		if derr == nil {
			_ = cc.Close()
			continue
		}
		if err := c.removeAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("docker: remove orphaned macOS VM run directory %s: %w", runID, err))
			continue
		}
		cleaned++
		d.recordMacOSVMDisk(runID, runner.MacOSVMDiskRemoved, "") // a kept disk the sweep now removed
		c.sweepSockResidue()
		if err := c.Ledger.ReclaimOwn(cfg.LedgerEntry, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("docker: release orphaned macOS VM %s: %w", runID, err))
		}
	}
	errs = append(errs, c.reclaimGone())
	c.changed()
	return cleaned, errors.Join(errs...)
}

// unlaunchedRun is the run whose create died between its ledger entry and its run.json, with key the name of its
// run directory: no helper claimed the entry, none can be started without that file, and the runnerd that took
// the entry is gone.
func (c *MacVMConfig) unlaunchedRun(key string) (uuid.UUID, bool) {
	es, _ := c.entries()
	for _, e := range es {
		id, err := uuid.Parse(e.RunID)
		if err == nil && e.Kind == admission.KindRun && e.HelperPID == 0 && macvm.RunKey(e.RunID) == key && c.vmGone(e) {
			return id, true
		}
	}
	return uuid.Nil, false
}

// reclaimGone reconciles this runner's run entries whose helper is gone and whose run directory is gone:
// a teardown that could not release, or a login's return after another login tombstoned its entries.
// The ledger itself refuses while any VM process of this user could still be the entry's VM.
func (c *MacVMConfig) reclaimGone() error {
	es, err := c.entries()
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range es {
		if e.Kind != admission.KindRun || !c.vmGone(e) {
			continue
		}
		runID, err := uuid.Parse(e.RunID)
		if err != nil {
			continue
		}
		dir := c.runDir(runID)
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			continue // its run's teardown, or the orphan sweep above, deletes it first
		}
		if err := c.Ledger.ReclaimOwn(e.ID, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("docker: reconcile macOS VM ledger entry for run %s: %w", runID, err))
		}
	}
	return errors.Join(errs...)
}
