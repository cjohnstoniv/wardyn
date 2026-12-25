// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// macLowDiskFile, in a run directory, marks a run the runner's low-disk check is ending: its reason once the VM
// has stopped, never proof that it has. It holds the free GB the check read.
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
	// Written first, so whoever sees the VM stop reads why; a stop that failed takes it back.
	mark := filepath.Join(c.runDir(runID), macLowDiskFile)
	if err := os.WriteFile(mark, []byte(strconv.FormatInt(max(freeBytes, 0)>>30, 10)), 0o600); err != nil {
		return runID.String(), fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	cc, err := c.dialControl(ctx, runID)
	if err != nil {
		_ = os.Remove(mark)
		return runID.String(), fmt.Errorf("docker: the macOS VM helper: %w", err)
	}
	defer cc.Close()
	if err := cc.Stop(ctx, false, 0); err != nil {
		_ = os.Remove(mark)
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

// entries is this runner's ledger entries, counted or held as a disk debt, and the entry files on this Mac
// that cannot be read, which may be this runner's too.
func (c *MacVMConfig) entries() ([]admission.Entry, admission.Unreadable, error) {
	if c.Ledger == nil {
		return nil, nil, errors.New("docker: this Mac's macOS VM ledger could not be opened; reinstall the Wardyn runner package")
	}
	l, err := c.Ledger.Read()
	if err != nil {
		return nil, nil, fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}
	return slices.DeleteFunc(append(l.Counted, l.Debts...), func(e admission.Entry) bool { return e.RunnerID != c.RunnerID }), l.Unreadable, nil
}

// entry is one of this runner's ledger entries; false when there is none. A ledger, or an entry
// file, that cannot be read is an error, never "no entry": the VM may still run.
func (c *MacVMConfig) entry(id string) (admission.Entry, bool, error) {
	es, unread, err := c.entries()
	if i := slices.IndexFunc(es, func(e admission.Entry) bool { return e.ID == id }); i >= 0 {
		return es[i], true, nil
	}
	return admission.Entry{}, false, cmp.Or(err, unread.Err(id))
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
		if c.deadNewDir(de.Name()) { // never a run, so not counted as one
			if err := c.removeAll(dir); err != nil {
				errs = append(errs, fmt.Errorf("docker: remove unfinished macOS VM run directory: %w", err))
			}
			continue
		}
		cfg, cerr := macvm.ReadRunConfig(dir)
		runID, perr := uuid.Parse(cfg.RunID)
		fi, ierr := de.Info()
		if errors.Is(cerr, os.ErrNotExist) && ierr == nil && !fi.ModTime().After(cutoff) {
			// Its reservation, if it took one, goes with reclaimGone below, once the directory has.
			if id, ok := c.unlaunchedRun(de.Name()); ok && isOrphan(id) && d.macVMStopUnconfirmed(id) == nil {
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

// macCreateFile, in a run directory, says whose create made it (macCreate), so a create that died before it
// took a ledger entry can still be told from a directory nothing accounts for.
const macCreateFile = "create.json"

type macCreate struct {
	RunID      string `json:"run_id"`
	RunnerID   string `json:"runner_id"`
	OwnerPID   int    `json:"owner_pid"`
	OwnerStart int64  `json:"owner_start"`
}

func writeMacCreate(dir string, m macCreate) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, macCreateFile), b, 0o600)
}

// macNewDirPrefix starts the name a run directory has until its macCreateFile is written: the run's key, then
// the pid and start time of the runnerd making it. os.MkdirTemp adds its own digits.
func macNewDirPrefix(key string, pid int, start int64) string {
	return fmt.Sprintf("%s.new-%d-%d-", key, pid, start)
}

// macNewDirName is that whole name. It is never a run's: a run directory is named by the key alone.
var macNewDirName = regexp.MustCompile(`^[0-9a-f]{12}\.new-([0-9]+)-([0-9]+)-[0-9]+$`)

// deadNewDir says whether name is a directory makeRunDir was still making when its runnerd ended.
func (c *MacVMConfig) deadNewDir(name string) bool {
	m := macNewDirName.FindStringSubmatch(name)
	if m == nil {
		return false
	}
	pid, perr := strconv.Atoi(m[1])
	start, serr := strconv.ParseInt(m[2], 10, 64)
	return perr == nil && serr == nil && pid != 0 && !c.alive(pid, start)
}

// unlaunchedRun is the run whose create died before its run.json, with key the name of its run directory: no
// helper can be started without that file, and the runnerd that made the create, as the run's unclaimed ledger
// entry or else the directory's macCreateFile names it, is gone. False when neither says whose the directory is.
func (c *MacVMConfig) unlaunchedRun(key string) (uuid.UUID, bool) {
	es, _, _ := c.entries()
	for _, e := range es {
		id, err := uuid.Parse(e.RunID)
		if err == nil && e.Kind == admission.KindRun && e.HelperPID == 0 && macvm.RunKey(e.RunID) == key && c.vmGone(e) {
			return id, true
		}
	}
	var m macCreate
	b, err := os.ReadFile(filepath.Join(c.Layout.RunsDir(), key, macCreateFile))
	if err != nil || json.Unmarshal(b, &m) != nil || m.RunnerID != c.RunnerID || macvm.RunKey(m.RunID) != key ||
		m.OwnerPID == 0 || c.alive(m.OwnerPID, m.OwnerStart) {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(m.RunID)
	return id, err == nil
}

// reclaimGone reconciles this runner's run entries whose helper is gone and whose run directory is gone:
// a teardown that could not release, or a login's return after another login tombstoned its entries.
// The ledger itself refuses while any VM process of this user could still be the entry's VM.
func (c *MacVMConfig) reclaimGone() error {
	es, _, err := c.entries()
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
