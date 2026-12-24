// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// The Mac's other macOS bases (macos_vm_bases_dir): what the caps say of each, and their derivation from
// Standard. When Standard changes, each other base is derived from it again, one at a time, under a
// tools-update entry (one of the 2 VM slots), and never while a run on that base lives.

// deriveBaseLog, in the VM directory, is the derivations' output.
const deriveBaseLog = "derive-base.log"

// macOSVMBases is the other bases' state. dir is the setting as the caller resolved it (err: it could not be read);
// asked is the derivation last started ("<name> <stamp> <digest>") and starting says one is being
// started; failed holds, per base, the key a derivation ended at with the base still not current (a guest
// refusal that no retry changes is also kept on disk, macos_vm_bases_failed.go); warned is the last error
// logged. All but start are under macOSVMs.mu.
type macOSVMBases struct {
	dir      string
	err      error
	asked    string
	starting bool
	failed   map[string]string
	warned   string
	// logOff is the size of deriveBaseLog when the derivation last started: what the helper wrote after it is
	// that derivation's.
	logOff int64
	// backoff is, per base, when a derivation that ended in a failure no retry cannot change may be started again;
	// now is the clock it reads (tests replace it).
	backoff map[string]derivedBackoff
	now     func() time.Time
	// start starts a derivation (tests replace it); nil is startDerive under the serve's ctx.
	start func(v macvm.BaseVariant, man macvm.Manifest) error
}

// derivedBackoff is a base's retry state after a transient failure: Key is the derivation that failed, Fails how
// many times in a row it has, and Due when the next attempt may start.
type derivedBackoff struct {
	Key   string
	Fails int
	Due   time.Time
}

// The wait after a transient failure doubles from derivedRetryMin, up to derivedRetryMax, and never gives up.
const (
	derivedRetryMin = time.Minute
	derivedRetryMax = 30 * time.Minute
)

// derivedBases is the caps' other bases, with Standard ready (man is its manifest), and the derivation
// trigger: while no prepare, tools update, edit or derivation of this runner lives and a VM slot is free,
// the first base that is not current, has no live run, and has not failed from this Standard is derived.
func (m *macOSVMs) derivedBases(man macvm.Manifest) []runnerwire.MacVMDerivedBase {
	b := &m.bases
	if b.err != nil || b.dir == "" {
		if b.err != nil {
			m.warnBases("the other bases cannot be read; only Standard is offered", b.err)
		}
		return nil
	}
	vs, err := macvm.LoadBaseVariants(b.dir)
	if err == nil {
		var stamp string
		if stamp, err = macvm.BaseStamp(m.layout.BaseDir(0)); err == nil {
			return m.offerBases(vs, stamp, man)
		}
	}
	m.warnBases("the other bases cannot be read; only Standard is offered", err)
	return nil
}

func (m *macOSVMs) offerBases(vs []macvm.BaseVariant, stamp string, man macvm.Manifest) []runnerwire.MacVMDerivedBase {
	b := &m.bases
	busy := m.jobBusy()
	m.mu.Lock()
	asked, starting := b.asked, b.starting
	m.mu.Unlock()
	var out []runnerwire.MacVMDerivedBase
	var unreadable []error
	next := -1
	for i, v := range vs {
		if v.Err != nil {
			// Its list cannot be used: the caps carry the base as failed, with why.
			unreadable = append(unreadable, v.Err)
			out = append(out, runnerwire.MacVMDerivedBase{Name: v.Name, State: runnerwire.MacVMDerivedFailed, Reason: m.scrubError(v.Err.Error())})
			continue
		}
		dir, digest := m.layout.VariantDir(v.Name), v.List.Digest()
		key := v.Name + " " + stamp + " " + digest
		d := runnerwire.MacVMDerivedBase{Name: v.Name, State: runnerwire.MacVMDerivedRebuilding, Items: len(v.List.Items)}
		m.mu.Lock()
		failed := b.failed[v.Name] == key
		logOff := b.logOff
		m.mu.Unlock()
		rkey := refusalKey(v.Name, digest, man.AgentVersion)
		refusal, refused := m.derivedFailureFor(v.Name, rkey)
		failed = failed || refused
		if failed && !refused && !busy && !starting && m.retryDue(v.Name, key) {
			failed, asked = false, ""
		}
		switch {
		case macvm.VariantCurrent(dir, stamp, digest):
			vm, _ := macvm.ReadManifest(dir)
			d.State, d.GuestOS, d.Harnesses, d.BuildVersion = runnerwire.MacVMDerivedReady, vm.GuestOS, slices.Clone(vm.Harnesses), vm.BuildVersion
			if !vm.CreatedAt.IsZero() {
				d.CreatedAt = vm.CreatedAt.UTC().Format(time.RFC3339)
			}
		case asked == key && (busy || starting):
			if ev, ok, _, _ := lastHelperLines(filepath.Join(m.layout.Root, deriveBaseLog)); ok {
				d.Progress = min(int(max(ev.Fraction, 0)*100), 99)
			}
		case asked == key || failed:
			// Its derivation from this Standard ended, and the base is still not current.
			d.State = runnerwire.MacVMDerivedFailed
			if !failed {
				refusal, refused = m.derivationEnded(v.Name, key, rkey, logOff)
			}
			if refused {
				d.Reason = m.scrubError(refusal.text())
			}
		case next < 0 && !m.runsOn(dir):
			next = i
		}
		out = append(out, d)
	}
	if len(unreadable) > 0 {
		m.warnBases("a base's install list cannot be read; the base is shown as failed", errors.Join(unreadable...))
	}
	if next >= 0 && !busy && !starting {
		m.deriveNext(vs[next], vs[next].Name+" "+stamp+" "+vs[next].List.Digest(), man)
	}
	return out
}

// derivationEnded records that the derivation of the base named name, started at key, ended with the base still
// not current: not derived again from this Standard, and when the guest refused an item for good, that refusal
// is kept on disk under rkey (logOff is the derivation log's size when it started).
func (m *macOSVMs) derivationEnded(name, key, rkey string, logOff int64) (derivedFailure, bool) {
	b := &m.bases
	slog.Warn("macOS VM bases: a derivation from Standard failed; see "+deriveBaseLog, "base", name)
	m.mu.Lock()
	if b.failed == nil {
		b.failed = map[string]string{}
	}
	b.failed[name] = key
	m.mu.Unlock()
	item, why, ok := terminalFailure(failureSince(filepath.Join(m.layout.Root, deriveBaseLog), logOff))
	if !ok {
		m.backOff(name, key)
		return derivedFailure{}, false
	}
	f := derivedFailure{Key: rkey, Item: m.scrubError(item), Reason: m.scrubError(why)}
	if err := m.keepDerivedFailure(name, f); err != nil {
		slog.Warn("macOS VM bases: the refusal could not be kept; it is tried again after a restart", "base", name, "error", err.Error())
	}
	return f, true
}

// backOff schedules the retry of a derivation of the base named name that failed in a way a retry may change.
func (m *macOSVMs) backOff(name, key string) {
	b := &m.bases
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.backoff == nil {
		b.backoff = map[string]derivedBackoff{}
	}
	fails := 1
	if prev := b.backoff[name]; prev.Key == key {
		fails = prev.Fails + 1
	}
	wait := derivedRetryMax
	if fails <= 6 {
		wait = min(derivedRetryMin<<(fails-1), derivedRetryMax)
	}
	now := time.Now
	if b.now != nil {
		now = b.now
	}
	b.backoff[name] = derivedBackoff{Key: key, Fails: fails, Due: now().Add(wait)}
}

// retryDue says the failed derivation of the base named name at key may be started again, and when it may,
// forgets that it failed: the base reads rebuilding, and the trigger derives it when it can.
func (m *macOSVMs) retryDue(name, key string) bool {
	b := &m.bases
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now
	if b.now != nil {
		now = b.now
	}
	bo, ok := b.backoff[name]
	if !ok || bo.Key != key || now().Before(bo.Due) {
		return false
	}
	delete(b.failed, name)
	if b.asked == key {
		b.asked = ""
	}
	return true
}

// deriveNext starts v's derivation in the background (startJob waits for the helper's claim), marking it
// asked once it started.
func (m *macOSVMs) deriveNext(v macvm.BaseVariant, key string, man macvm.Manifest) {
	b := &m.bases
	m.mu.Lock()
	ctx, start := m.ctx, b.start
	m.mu.Unlock()
	if start == nil {
		if ctx == nil {
			return // not serving: nothing starts a job
		}
		start = func(v macvm.BaseVariant, man macvm.Manifest) error {
			return m.startDerive(context.WithoutCancel(ctx), v, man)
		}
	}
	var off int64
	if fi, err := os.Stat(filepath.Join(m.layout.Root, deriveBaseLog)); err == nil {
		off = fi.Size()
	}
	m.mu.Lock()
	b.starting, b.logOff = true, off
	m.mu.Unlock()
	go func() {
		err := start(v, man)
		m.mu.Lock()
		b.starting = false
		if err == nil {
			b.asked = key
		}
		m.mu.Unlock()
		if err != nil {
			slog.Warn("macOS VM bases: the derivation did not start", "base", v.Name, "error", err.Error())
		}
		m.changed()
	}()
}

// startDerive starts the helper's derivation of v from Standard (man is Standard's manifest): update-tools
// --variant under its own tools-update entry, sized as a tools update.
func (m *macOSVMs) startDerive(ctx context.Context, v macvm.BaseVariant, man macvm.Manifest) error {
	if m.ledger == nil {
		return errors.New(cmp.Or(m.refusal, m.why))
	}
	extra := []string{"--" + macvm.FlagVariant, v.Name, "--" + macvm.FlagBaseFile, filepath.Join(m.bases.dir, v.Name+".json")}
	return m.startJob(ctx, helperJob{kind: admission.KindToolsUpdate, extra: extra, disk: admission.RunDiskReservation(cmp.Or(man.DiskBytes, macvm.BaseDiskBytes)),
		log: filepath.Join(m.layout.Root, deriveBaseLog), sub: macvm.UpdateToolsCommand, helper: m.helper, cpus: max(man.MinCPUs, 1),
		memMiB: m.guestMemory(man) >> 20, runner: m.runnerID, ledger: m.ledgerDir, descr: "derivation"})
}

// jobBusy says a derivation must wait: a prepare, tools update (Standard's, or a derivation) or edit of
// this runner lives or is starting (goToolsUpdate), or both VM slots are taken.
func (m *macOSVMs) jobBusy() bool {
	if m.toolsPending.Load() > 0 {
		return true
	}
	for _, k := range []admission.Kind{admission.KindPrepare, admission.KindToolsUpdate, kindEditBase} {
		if slices.ContainsFunc(m.own(k), func(e admission.Entry) bool { return !m.vmGone(e) }) {
			return true
		}
	}
	held, err := m.ledger.Read()
	return err != nil || len(held.Counted)+len(held.Unreadable) >= admission.LicenceCap
}

// runsOn says a live run of this runner may be on the base in dir: its run.json names dir, or cannot be
// read yet, or an entry of this login's, which may be a run's, cannot be read.
func (m *macOSVMs) runsOn(dir string) bool {
	held, err := m.ledger.Read()
	if err != nil || slices.ContainsFunc(held.Unreadable, func(u admission.UnreadableEntry) bool { return u.Own }) {
		return true
	}
	for _, e := range held.Counted {
		if e.Kind != admission.KindRun || !m.mine(e) || m.vmGone(e) {
			continue
		}
		if c, err := macvm.ReadRunConfig(m.layout.RunDir(e.RunID)); err != nil || c.BaseDir == dir {
			return true
		}
	}
	return false
}

// warnBases logs msg with err once, until another error replaces it.
func (m *macOSVMs) warnBases(msg string, err error) {
	m.mu.Lock()
	again := m.bases.warned == err.Error()
	m.bases.warned = err.Error()
	m.mu.Unlock()
	if !again {
		slog.Warn("macOS VM bases: "+msg, "error", err.Error())
	}
}
