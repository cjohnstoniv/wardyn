// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// helperJob is one helper run that holds a ledger entry of its own: a prepare or a tools update.
type helperJob struct {
	kind   admission.Kind
	disk   int64
	log    string
	sub    string // the helper's command
	helper string
	cpus   int
	memMiB uint64
	runner string
	ledger string // the ledger directory ("" is the package's)
	extra  []string
	descr  string // the job in the error words: "prepare", "tools update" or "edit"
	// cltRetry sets macvm.EnvCLTRetry in the helper's environment: the Command Line Tools retry's update only.
	cltRetry bool
	// out, when set, makes the job a foreground one (edit-base): its stdout goes to out as well as to the
	// log, which holds only this run, and startJob returns once the helper has exited.
	out io.Writer
}

// helperEnv is a helper job's environment: base without any macvm.EnvCLTRetry of runnerd's own, and with it set
// to "1" when cltRetry (the Command Line Tools retry's update).
func helperEnv(base []string, cltRetry bool) []string {
	env := slices.DeleteFunc(slices.Clone(base), func(kv string) bool { return strings.HasPrefix(kv, macvm.EnvCLTRetry+"=") })
	if cltRetry {
		env = append(env, macvm.EnvCLTRetry+"=1")
	}
	return env
}

// startPrepare starts the helper's prepare (see startJob), or with newImage and a ready base its
// re-prepare; a ready base and no newImage starts nothing (errMacOSBaseReady). The helper's probe must
// pass first.
func (m *macOSVMs) startPrepare(ctx context.Context, a prepareArgs) error {
	if a.ipsw == "" && a.ipswURL == "" {
		if a.ipswURL = managedPref("MacOSVMImageURL"); a.ipswURL != "" && a.sha256 == "" {
			a.sha256 = managedPref("MacOSVMImageHash")
		}
	}
	sum, err := macvm.CheckImageFlags(a.ipsw, a.ipswURL, a.sha256)
	if err != nil {
		return err
	}
	if m.ledger == nil {
		return errors.New(cmp.Or(m.refusal, m.why))
	}
	var extra []string
	if a.ipsw != "" {
		path, err := checkIPSW(a.ipsw)
		if err != nil {
			return err
		}
		extra = append(extra, "--"+macvm.FlagIPSW, path, "--"+macvm.FlagSHA256, sum)
	}
	if a.ipswURL != "" {
		extra = append(extra, "--"+macvm.FlagIPSWURL, a.ipswURL, "--"+macvm.FlagSHA256, sum)
	}
	if _, err := macvm.ReadyBase(m.layout.BaseDir(0)); err == nil {
		if !a.newImage {
			return errMacOSBaseReady
		}
		extra = append(extra, "--"+macvm.FlagReprepare)
	}
	if a.keepIPSW {
		extra = append(extra, "--"+macvm.FlagKeepIPSW)
	}
	if extra, err = m.baseFileArgs(extra); err != nil {
		return err
	}
	r, err := probeHelper(ctx, a.helper)
	if err != nil {
		return err
	}
	if err := m.setupByHandHere(ctx, r); err != nil {
		return err
	}
	if err := excludeFromBackups(m.layout.Root); err != nil {
		slog.Warn("macOS VM directory: Time Machine exclusion", "error", err.Error())
	}
	return m.startJob(ctx, helperJob{kind: admission.KindPrepare, disk: admission.PrepareDiskReservation(macvm.BaseDiskBytes),
		log: m.layout.PrepareLog(), sub: macvm.PrepareCommand, helper: a.helper, cpus: a.cpus, memMiB: a.memoryMiB, runner: a.runnerID,
		ledger: a.ledgerDir, extra: extra, descr: "prepare"})
}

// processEUID is os.Geteuid (tests replace it).
var processEUID = os.Geteuid

// setupByHandHere refuses a prepare that will need setup by hand (the probe says this Mac has no guest
// provisioning) from where the guest's window cannot open: outside the desktop's GUI session
// (checkSession), or as root. The helper checks the same before it writes anything; this answer stays on
// the command line (`macos-vm prepare`, `setup`) and is not sent anywhere.
func (m *macOSVMs) setupByHandHere(ctx context.Context, r probeReport) error {
	if r.Reason != runnerwire.MacVMHostNoProvisioning {
		return nil
	}
	m.checkSession(ctx)
	if _, _, _, _, noSession := m.hostStatus(); noSession || processEUID() == 0 {
		return fmt.Errorf("this Mac's macOS has no guest provisioning, so its prepare needs setup by hand: %w", macvm.ErrNoDesktopSession)
	}
	return nil
}

// toolsUpdateLog, in the VM directory, is a tools update's output.
const toolsUpdateLog = "tools-update.log"

// startToolsUpdate starts the helper's tools update of the base whose manifest is man (design 3.4, 3.12):
// its own ledger entry, a guest at the base's minimum CPUs and the per-run memory (or the minimum), and
// the helper's `update-tools`, which takes the base's update lock, works on a staging copy and swaps it
// in, so runs keep cloning the old base meanwhile. It is an automatic update, so it passes no --force,
// which is for an update someone asks for (design 3.12, "an update someone asks for retries every pin";
// updateTools): the helper compares the base's agent with its own build (macvm.NeedsBaseToolsUpdate) and pushes its own.
func (m *macOSVMs) startToolsUpdate(ctx context.Context, man macvm.Manifest) error {
	return m.startToolsUpdateWith(ctx, man, false, false)
}

// goToolsUpdate runs start, a tools update's start, in the background, and counts it busy (jobBusy) from now
// until start returns, by when its ledger entry is there or it did not start.
func (m *macOSVMs) goToolsUpdate(start func()) {
	m.toolsPending.Add(1)
	go func() {
		defer m.toolsPending.Add(-1)
		start()
	}()
}

// startToolsUpdateWith is startToolsUpdate, with force for an update someone asked for, and cltRetry for the
// Command Line Tools retry's (checkCLT).
func (m *macOSVMs) startToolsUpdateWith(ctx context.Context, man macvm.Manifest, force, cltRetry bool) error {
	if m.ledger == nil {
		return errors.New(cmp.Or(m.refusal, m.why))
	}
	m.toolsStart.Lock()
	defer m.toolsStart.Unlock()
	if slices.ContainsFunc(m.own(admission.KindToolsUpdate), func(e admission.Entry) bool { return !m.vmGone(e) }) {
		return macvm.ErrToolsUpdateBusy // one at a time, as the helper's update lock has it
	}
	items, err := m.baseFileArgs(nil)
	if err != nil {
		return err
	}
	if force {
		items = append(items, "--"+macvm.FlagForce)
	}
	err = m.startJob(ctx, helperJob{kind: admission.KindToolsUpdate, extra: items, cltRetry: cltRetry, disk: admission.RunDiskReservation(cmp.Or(man.DiskBytes, macvm.BaseDiskBytes)),
		log: filepath.Join(m.layout.Root, toolsUpdateLog), sub: macvm.UpdateToolsCommand, helper: m.helper, cpus: max(man.MinCPUs, 1),
		memMiB: m.guestMemory(man) >> 20, runner: m.runnerID, ledger: m.ledgerDir, descr: "tools update"})
	if err == nil {
		m.driftStarted(m.driftKey(man))
	}
	return err
}

// kindEditBase is an edit's ledger entry: one VM slot for its boots, which run one at a time. serve hands
// it no stage-2 network (the helper gives its guest-agent boots their own); reconcilePrepare releases it.
const kindEditBase admission.Kind = "edit_base"

// editBaseLog, in the VM directory, is the last edit's output.
const editBaseLog = "edit-base.log"

// editBase is `macos-vm edit-base`: it refuses while a prepare, tools update or edit of this runner's runs,
// without a ready base, outside the desktop session or as root (prepare's setup-by-hand checks), and when
// both VM slots are in use, then runs the helper's edit-base in the foreground under its own entry, which
// the helper claims (ClaimHelper). The helper's lines go to out.
func (m *macOSVMs) editBase(ctx context.Context, out io.Writer, runnerID string) error {
	if m.ledger == nil {
		return errors.New(cmp.Or(m.refusal, m.why))
	}
	m.reconcilePrepare()
	for _, k := range []admission.Kind{admission.KindPrepare, admission.KindToolsUpdate, kindEditBase} {
		if slices.ContainsFunc(m.own(k), func(e admission.Entry) bool { return !m.vmGone(e) }) {
			return macvm.ErrEditBusy
		}
	}
	man, err := macvm.ReadyBase(m.layout.BaseDir(0))
	if err != nil {
		return macvm.ErrEditNoBase
	}
	m.checkSession(ctx)
	if _, _, _, _, noSession := m.hostStatus(); noSession || processEUID() == 0 {
		return macvm.ErrEditNoDesktop
	}
	held, err := m.ledger.Read()
	if err != nil {
		return err
	}
	if len(held.Counted)+len(held.Unreadable) >= admission.LicenceCap {
		return macvm.ErrEditSlots
	}
	return m.startJob(ctx, helperJob{kind: kindEditBase, disk: admission.RunDiskReservation(cmp.Or(man.DiskBytes, macvm.BaseDiskBytes)),
		log: filepath.Join(m.layout.Root, editBaseLog), sub: macvm.EditBaseCommand, helper: m.helper, cpus: max(man.MinCPUs, 1),
		memMiB: m.guestMemory(man) >> 20, runner: runnerID, ledger: m.ledgerDir, descr: "edit", out: out, extra: m.editItems()})
}

// startJob takes the job's ledger entry (the tombstone pass first) and starts the helper in its own
// session, its output appended to the job's log, then waits until the helper has claimed the entry, so
// the entry never outlives both. The helper releases nothing: once it exits, the runner's recompute
// reconciles the entry.
func (m *macOSVMs) startJob(ctx context.Context, j helperJob) error {
	if _, err := m.ledger.Sweep(); err != nil {
		return err
	}
	self := os.Getpid()
	start, err := admission.Self(m.host, self)
	if err != nil {
		return err
	}
	e, err := m.ledger.Admit(admission.Request{Kind: j.kind, GuestCPUs: j.cpus, GuestMemory: j.memMiB << 20,
		DiskReserve: j.disk, OwnerPID: self, OwnerStart: start})
	if err != nil {
		return err
	}
	never := func(err error) error {
		// The VM never started: the entry goes at once.
		return errors.Join(err, m.ledger.Release(e.ID, admission.Destroyed{Stopped: true}))
	}
	mode := os.O_APPEND
	if j.out != nil {
		mode = os.O_TRUNC
	}
	logf, err := os.OpenFile(j.log, os.O_WRONLY|os.O_CREATE|mode, 0o600)
	if err != nil {
		return never(err)
	}
	defer logf.Close()
	args := []string{j.sub, "--" + macvm.FlagRoot, m.layout.Root, "--" + macvm.FlagCPUs, strconv.Itoa(j.cpus),
		"--" + macvm.FlagMemoryMiB, strconv.FormatUint(j.memMiB, 10), "--" + macvm.FlagRunnerID, j.runner, "--" + macvm.FlagLedgerEntry, e.ID}
	if j.ledger != "" {
		args = append(args, "--"+macvm.FlagLedgerDir, j.ledger)
	}
	if m.sockRoot != "" {
		args = append(args, "--"+macvm.FlagSockRoot, m.sockRoot)
	}
	cmd := exec.Command(j.helper, append(args, j.extra...)...)
	cmd.Env = helperEnv(os.Environ(), j.cltRetry)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = logf, logf
	if j.out != nil {
		cmd.Stdout = io.MultiWriter(logf, j.out)
	}
	if err := cmd.Start(); err != nil {
		return never(fmt.Errorf("start the macOS VM helper: %w", err))
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); m.noteHelperExit(e.ID); close(exited) }()
	m.changed()
	if err := m.awaitClaim(ctx, e.ID, j, cmd, exited, never); err != nil || j.out == nil {
		return err
	}
	return m.awaitJob(ctx, j, cmd, exited)
}

// awaitJob waits for a foreground job's helper to exit, stopping it with SIGTERM (it ends its boots and
// keeps the old base) if ctx ends first. It then releases the entry, and a helper that failed answers its
// last error line, which a refusal or a discard is.
func (m *macOSVMs) awaitJob(ctx context.Context, j helperJob, cmd *exec.Cmd, exited chan struct{}) error {
	select {
	case <-exited:
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		<-exited
	}
	m.reconcilePrepare()
	if cmd.ProcessState.Success() {
		return nil
	}
	if msg := prepareFailure(j.log); msg != "" {
		return errors.New(msg)
	}
	return fmt.Errorf("the macOS VM helper's %s ended; see %s", j.descr, j.log)
}

// awaitClaim is startJob's wait: a helper that never claimed its entry never built a VM (it claims
// first), so the entry goes.
func (m *macOSVMs) awaitClaim(ctx context.Context, id string, j helperJob, cmd *exec.Cmd, exited chan struct{}, never func(error) error) error {
	for deadline := time.Now().Add(prepareClaimWait); ; {
		if counted, err := m.ledger.Counted(); err == nil {
			i := slices.IndexFunc(counted, func(x admission.Entry) bool { return x.ID == id })
			if i >= 0 && counted[i].HelperPID != 0 {
				return nil
			}
		}
		select {
		case <-exited:
			if err := m.claimed(id, j); err != nil {
				return err
			}
			return never(fmt.Errorf("the macOS VM helper's %s ended at once; see %s", j.descr, j.log))
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			_ = cmd.Process.Kill()
			<-exited
			if err := m.claimed(id, j); err != nil {
				return err
			}
			return never(fmt.Errorf("the macOS VM helper did not take its ledger entry; see %s", j.log))
		}
	}
}

// prepareClaimWait bounds startJob's wait for the helper to claim its entry.
var prepareClaimWait = time.Minute

// claimed is nil when entry id is not claimed by a helper (the entry may go), else why it stays: a helper
// that claimed it, or may have (the entry cannot be read), is the VM's, and the recompute reconciles it once
// that helper has gone.
func (m *macOSVMs) claimed(id string, j helperJob) error {
	held, err := m.ledger.Read()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(held.Counted, func(x admission.Entry) bool { return x.ID == id && x.HelperPID != 0 }) {
		return fmt.Errorf("the macOS VM helper's %s ended; see %s", j.descr, j.log)
	}
	return held.Unreadable.Err(id)
}
