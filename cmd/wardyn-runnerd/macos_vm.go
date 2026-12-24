// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// macOS VM sandboxes on a Mac (machine_kind macos_vm): the runner's side of the host admission ledger,
// the base image and the caps it offers. The VMs themselves are the Docker driver's (EnableMacVM). Off
// unless the operator turns them on: WARDYN_RUNNER_MACOS_VM=1, the managed preference MacOSVM, or
// `wardyn-runnerd setup --macos-vm on`, all of which land in the macos_vm setting.

// macOSVMRecompute is how often the runner recomputes the max it offers, which is how another login's
// VMs reach this runner's offer: the ledger has no change notification. It is the ledger's own interval.
const macOSVMRecompute = admission.OfferRecompute

// The free-space check (design 3.10): every 30 s, a Mac whose VM volume has under 5 GiB free ends this
// runner's newest macOS VM run. Best effort against other programs' writes: the ledger's reservations
// bound Wardyn's own VMs.
const (
	macOSVMDiskEvery = 30 * time.Second
	macOSVMDiskFloor = 5 << 30
)

// macOSVMLedgerDamaged is the refusal the runner's caps carry, in words, when its ledger is missing or
// damaged. Every reason it offers no macOS VM, or can't start or prepare one now, also goes to its own
// organisation as a code with numbers (MacVMCaps.Reason and NoSession; MacVMBase.Step, Wait, Failure).
// Nothing sent names a person or an account; the base's error goes with this login's home as ~ and the
// uid in a socket path as <uid>. The full text, with paths, stays on this Mac, in the log and prepare.log.
const macOSVMLedgerDamaged = "This Mac's macOS VM ledger is missing or damaged. Reinstall the Wardyn runner package."

// macOSVMNoHelper is why a runner with no helper beside it offers no macOS VM: its caps carry the code no_helper, and the words stay in the log and status.
const macOSVMNoHelper = "This Mac's Wardyn runner has no macOS VM helper beside it. Install the Wardyn runner package, then run `wardyn-runnerd setup` again from it."

// macOSVMIdentity is the machine-identifier strategy every macOS VM run uses.
const macOSVMIdentity = macvm.IdentityFresh

// macOSVMs is this runner's handle on the Mac's macOS VMs: the ledger, the base, and the caps last built.
type macOSVMs struct {
	ledger   *admission.Ledger // nil when refusal is set
	host     admission.Host
	layout   macvm.Layout
	runnerID string
	// uid is this login's (os.Getuid()); ledgerDir is the ledger's directory when it is not the
	// package's, which a job's helper is then pointed at.
	uid       int
	ledgerDir string
	// refusal, when set, is the refusal the caps carry; why, when set, is why this runner offers no macOS
	// VM at all (either one turns them off).
	refusal, why string
	// reason, hostOSVersion and hostReason are the codes for why this runner offers no macOS VM at all
	// (MacVMCaps.Reason, HostOSVersion, HostReason); noSession and thermal are the session check's and
	// the probe's last answers (macos_vm_status.go). thermal is under mu; ticks counts run's ticks.
	reason, hostOSVersion, hostReason, thermal string
	noSession                                  bool
	ticks                                      int
	// helper is the wardyn-macvm beside this runner.
	helper string
	// perRunMemory is the runner's per-run memory limit in bytes, which every guest gets, and perRunCPUs
	// its per-run CPUs: the organisation's (setPerRunLimits), under mu. 0 is no limit known, and a guest
	// then gets the base's minimum. defaultPerRunMemory is setup's value, what no limit resets to.
	perRunMemory, defaultPerRunMemory uint64
	perRunCPUs                        int
	// sockRoot is the socket root ("" is admission.DefaultSockDir) and sockFstat replaces fstat(2) in its
	// checks (tests); prepNet brings up a base job's stage-2 network (the driver's StartMacPrepNet), and
	// prepSweep removes those a crash left, but the ones of the ledger entries it keeps (SweepMacPrep);
	// prepRemove removes one job's by its names (RemoveMacPrepNet).
	sockRoot   string
	sockFstat  func(fd int, name string) (unix.Stat_t, error)
	prepNet    func(ctx context.Context, entryID string) (*os.File, func(), error)
	prepSweep  func(ctx context.Context, keep []string) (int, error)
	prepRemove func(ctx context.Context, entryID string) error
	// dockerUp says Docker answers (the check a caps send fails on); nil is unknown. dockerWait marks
	// the jobs whose stage-2 network could not start while it did not (under mu): base() says wait docker.
	dockerUp   func(ctx context.Context) bool
	dockerWait map[string]bool
	// limitsFile, when set, is where setPerRunLimits saves the organisation's limits for `macos-vm prepare`;
	// limitsWarn logs a failed save once.
	limitsFile string
	limitsWarn sync.Once
	// version is the guest agent this runner ships; a base whose agent differs needs a tools update.
	version string
	// toolsUpdate starts that update (design 3.4, guest agent drift) for the base whose manifest it is
	// given, as the Command Line Tools retry (macvm.EnvCLTRetry) when cltRetry; nil only says so in the log.
	toolsUpdate func(man macvm.Manifest, cltRetry bool)
	// reclaim reconciles this runner's run entries whose VM and run directory are gone (the driver's).
	reclaim func() error
	// endNewest ends this runner's newest macOS VM run (the driver's), for the free-space check, given
	// the free bytes the check read.
	endNewest func(ctx context.Context, freeBytes int64) (string, error)
	interval  time.Duration
	kick      chan struct{}
	// ctx is the serve's (start), which the jobs' stage-2 networks live under; nets the jobs being handled.
	ctx  context.Context
	nets map[string]bool

	mu    sync.Mutex
	caps  *runnerwire.MacVMCaps
	drift macOSVMDrift // the tools updates checkAgent asked for (askDrift)
	kept  macOSVMKept  // the driver's kept machines and this Mac's limit for them
	items macOSVMItems
	bases macOSVMBases
	clt   derivedBackoff // checkCLT's retry of a base whose Command Line Tools did not install
	// power is what checkCLT reads before it asks for an update (nil: pmset; tests replace it).
	power macvm.PowerSource
	// toolsStart serialises startToolsUpdateWith's check and start, so two triggers asking at once start one update.
	toolsStart sync.Mutex
	// toolsPending counts tools updates goToolsUpdate has handed to the background that have not yet started or
	// failed to: jobBusy counts them, so a derivation read in the same pass waits.
	toolsPending atomic.Int32
}

// macOSVMSetup is what openMacOSVMs reads.
type macOSVMSetup struct {
	ledgerDir, root, runnerID, version string
	limitsFile                         string
	// settings are the runner settings as the caller resolved them (macOSVMSettings).
	settings                   macOSVMSettings
	uid                        int
	dockerMemory, perRunMemory uint64
	host                       admission.Host
	owner                      func(os.FileInfo) (int, bool)
	// fstat replaces fstat(2) in the ledger's root-ownership checks (tests); nil is the real one.
	fstat func(fd int, name string) (unix.Stat_t, error)
	// ownsInspectionCA is set by serve alone (enableMacOSVM): only it makes and removes this Mac's inspection
	// CA. A macos-vm command resolves its own config, which may not be serve's, so it only reads the CA.
	ownsInspectionCA bool
}

// macVMDriver is what the macOS VM handle takes from the Docker driver; enableMacOSVM hands it the driver.
type macVMDriver interface {
	ReclaimMacVMs() error
	EndNewestMacVM(ctx context.Context, freeBytes int64) (string, error)
	StartMacPrepNet(ctx context.Context, entryID string) (*os.File, func(), error)
	SweepMacPrep(ctx context.Context, keep []string) (int, error)
	RemoveMacPrepNet(ctx context.Context, entryID string) error
}

// useDriver wires the handle to the driver. Without prepSweep a crash leaves stage-2 networks, prep proxies
// and relays that nothing removes, so a test holds every hook it sets.
func (m *macOSVMs) useDriver(d macVMDriver) {
	m.reclaim, m.endNewest = d.ReclaimMacVMs, d.EndNewestMacVM
	m.prepNet, m.prepSweep, m.prepRemove = d.StartMacPrepNet, d.SweepMacPrep, d.RemoveMacPrepNet
	m.kept.driver, _ = d.(keptDriver)
}

// openMacOSVMs opens the ledger and the VM directory. A ledger the package did not install whole (the
// ledger itself checks the directory, its ancestors and its lock are root's, and creates or repairs
// none of them) makes a handle that offers no macOS VM and names the fix.
func openMacOSVMs(s macOSVMSetup) *macOSVMs {
	m := &macOSVMs{host: s.host, layout: macvm.Layout{Root: s.root}, runnerID: s.runnerID, uid: s.uid, version: s.version, perRunMemory: s.perRunMemory, limitsFile: s.limitsFile,
		defaultPerRunMemory: s.perRunMemory, interval: macOSVMRecompute, kick: make(chan struct{}, 1), items: macOSVMItems{file: s.settings.baseFile}, bases: macOSVMBases{dir: s.settings.basesDir}}
	m.openKept(s.settings.keptLimit)
	if s.ledgerDir != admission.DefaultDir {
		m.ledgerDir = s.ledgerDir
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		slog.Warn("macOS VM sandboxes are off on this runner: no VM directory", "error", err.Error())
		m.refusal, m.reason = macOSVMLedgerDamaged, runnerwire.MacVMReasonLedgerDamaged
		return m
	}
	m.openInspectionCA(s.settings.inspectionCA, s.settings.inspectionCAUnknown, s.settings.driveRoots, s.ownsInspectionCA)
	l, err := admission.Open(admission.Config{Dir: s.ledgerDir, UID: s.uid, RunnerID: s.runnerID, Host: s.host,
		DockerMemoryBytes: s.dockerMemory, Volume: s.root, Fstat: s.fstat, FileOwner: func(fi os.FileInfo) int {
			uid, ok := s.owner(fi)
			if !ok {
				return -1
			}
			return uid
		}})
	if err != nil {
		slog.Warn("macOS VM sandboxes are off on this runner: the ledger is missing or damaged", "error", err.Error())
		m.refusal, m.reason = macOSVMLedgerDamaged, runnerwire.MacVMReasonLedgerDamaged
		return m
	}
	m.ledger = l
	return m
}

// dockerMemoryBytes is the memory this login's Docker is set to, which the ledger keeps from macOS VMs: every
// ledger opened here, serve's or a command's, subtracts the same figure. With no answer from Docker it is 0,
// none subtracted, and missing is told so.
func dockerMemoryBytes(ctx context.Context, missing func(why string)) uint64 {
	m, err := measureHost(ctx)
	if err == nil && m.MemoryMiB <= 0 {
		err = errors.New("it gave no figure")
	}
	if err != nil {
		missing(err.Error())
		return 0
	}
	return uint64(m.MemoryMiB) << 20
}

// dockerMemoryMissing is dockerMemoryBytes's missing for a command: a line on out.
func dockerMemoryMissing(out io.Writer) func(string) {
	return func(why string) {
		fmt.Fprintf(out, "Docker did not report its memory (%s), so it is not subtracted from what macOS VMs may use here.\n", why)
	}
}

// changed asks for a recompute now (after one of this runner's own ledger transactions).
func (m *macOSVMs) changed() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// enabled says whether this runner starts macOS VMs at all (a create_vm for one is refused otherwise).
func (m *macOSVMs) enabled() bool { return m != nil && m.ledger != nil }

// current is the caps to send.
func (m *macOSVMs) current() *runnerwire.MacVMCaps {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.caps == nil {
		return nil
	}
	c := *m.caps
	return &c
}

// run recomputes every interval and on every kick until ctx ends, and calls resend whenever the caps
// changed, so the organisation's copy follows this runner's max (and its base) within one interval.
func (m *macOSVMs) run(ctx context.Context, resend func()) {
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.tick(ctx)
		case <-m.kick:
		}
		if m.recompute() {
			resend()
		}
	}
}

// start runs the recompute and, with the driver's end, the free-space check, until ctx ends; resend
// sends the caps after a change. It first sweeps the stage-2 networks a crash left, before watchJobs can
// hand any job one. A nil handle (macOS VMs off) starts nothing.
func (m *macOSVMs) start(ctx context.Context, resend func()) {
	if m == nil {
		return
	}
	m.sweepPrep(ctx)
	m.mu.Lock()
	m.ctx = ctx
	m.mu.Unlock()
	m.sweepKept(ctx)
	if m.endNewest != nil {
		go m.watchDisk(ctx, macOSVMDiskEvery, func() (int64, error) { return m.host.FreeDiskBytes(m.layout.Root) }, m.endNewest)
	}
	go m.run(ctx, resend)
}

// watchDisk is the free-space check until ctx ends: free reads the VM volume's free bytes, and end ends
// this runner's newest macOS VM run (the driver's EndNewestMacVM), one per check while space stays low.
func (m *macOSVMs) watchDisk(ctx context.Context, every time.Duration, free func() (int64, error), end func(context.Context, int64) (string, error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n, err := free()
		if err != nil {
			slog.Warn("macOS VM free-space check", "error", err.Error())
			continue
		}
		if n >= macOSVMDiskFloor {
			continue
		}
		run, err := end(ctx, n)
		switch {
		case err != nil:
			slog.Warn("macOS VM free-space check: end the newest macOS VM run", "run_id", run, "free_bytes", n, "error", err.Error())
		case run != "":
			slog.Warn("This Mac ran low on disk: ended its newest macOS VM run", "run_id", run, "free_bytes", n)
		}
	}
}

// recompute builds the caps and reports whether they differ from the last ones.
func (m *macOSVMs) recompute() bool {
	m.mu.Lock()
	last := m.caps
	m.mu.Unlock()
	c := m.build(last)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.caps != nil && reflect.DeepEqual(*m.caps, c) {
		return false
	}
	m.caps = &c
	return true
}

// build is one pass: the tombstone pass first (the ledger's Sweep), so another login's dead VM stops
// holding a slot, then this runner's own reconciles, then the base and the offer (own live runs plus the
// host's headroom, for guests at the per-run memory, or the base's minimum when that is more). With no
// base ready it offers none. A ledger read that fails keeps the last max, as the organisation already
// has it.
func (m *macOSVMs) build(last *runnerwire.MacVMCaps) runnerwire.MacVMCaps {
	c := runnerwire.MacVMCaps{SignIns: true, Folders: true, Drives: true, DiskDrives: true, Window: true, Base: runnerwire.MacVMBase{State: runnerwire.MacVMBaseNone}}
	reason, hostOS, hostReason, thermal, noSession := m.hostStatus()
	c.NoSession = noSession
	if m.ledger == nil {
		c.Refusal, c.Reason, c.HostOSVersion, c.HostReason = m.refusal, reason, hostOS, hostReason
		return c
	}
	if _, err := m.ledger.Sweep(); err != nil {
		slog.Warn("macOS VM ledger: tombstone pass", "error", err.Error())
	}
	m.reconcilePrepare()
	m.watchJobs()
	m.pruneDockerWait()
	if m.reclaim != nil {
		if err := m.reclaim(); err != nil {
			slog.Warn("macOS VM ledger: reconcile", "error", err.Error())
		}
	}
	m.keptCaps(&c, last)
	man, base := m.base()
	c.Base = base
	if base.State != runnerwire.MacVMBaseReady {
		m.reasonDiskShort(&c)
		m.reasonSlotLeaked(&c)
		return c
	}
	c.MinCPUs, c.MinMemoryMiB = man.MinCPUs, int(man.MinMemoryMiB)
	c.Harnesses, c.Desktop = slices.Clone(man.Harnesses), man.Desktop
	m.checkAgent(man)
	m.checkItems(man)
	m.checkCLT(man)
	c.Bases = m.derivedBases(man)
	if why, refusal, belowReason := m.belowMinimum(man); why != "" {
		// design 3.10: a per-run limit below the base's minimum offers none and names the flag to raise.
		slog.Warn("macOS VM sandboxes: this runner offers none", "reason", why)
		c.Refusal, c.Reason = refusal, belowReason
		return c
	}
	m.reasonSlotLeaked(&c)
	m.reasonsWhenReady(&c, man, thermal)
	off, err := m.ledger.Offer(m.guestMemory(man), admission.RunDiskReservation(cmp.Or(man.DiskBytes, macvm.BaseDiskBytes)))
	switch {
	case err == nil:
		c.Max = off.Max
	case last != nil:
		slog.Warn("macOS VM ledger: offer", "error", err.Error())
		c.Max = last.Max
	}
	return c
}

// setPerRunLimits is runnerwire.RunnerHooks.PerRunLimits: the per-run CPU (milli-CPU) and memory (MiB)
// the organisation sends on every connect, which each guest is sized at, then a recompute. (0, 0) is
// "no per-run limit": the organisation stores a runner's limits whole or not at all (NULL is nil,
// internal/store/store_runner_limits.go limits) and sends 0 for nil (internal/runner/remote/hub.go
// perRunOf), and no write can set 0 (types.RunnerAmounts.validate: per-run CPU >= 1000 milli-CPU,
// memory >= 1 MiB). The guest then gets setup's value, else the base's minimum (guestMemory).
func (m *macOSVMs) setPerRunLimits(cpuMillis, memoryMiB int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.perRunMemory, m.perRunCPUs = m.defaultPerRunMemory, 0
	if memoryMiB > 0 {
		m.perRunMemory = uint64(memoryMiB) << 20
	}
	if cpuMillis > 0 {
		m.perRunCPUs = int(cpuMillis / 1000)
	}
	m.mu.Unlock()
	m.saveLimits(cpuMillis, memoryMiB)
	m.changed()
}

// base is the base image's state for the caps.
func (m *macOSVMs) base() (macvm.Manifest, runnerwire.MacVMBase) {
	man, err := macvm.ReadManifest(m.layout.BaseDir(0))
	b := runnerwire.MacVMBase{State: runnerwire.MacVMBaseNone, GuestOS: man.GuestOS}
	if !man.CreatedAt.IsZero() {
		b.CreatedAt = man.CreatedAt.UTC().Format(time.RFC3339)
	}
	b.BuildVersion = man.BuildVersion
	switch {
	case err == nil && man.Format != macvm.BaseFormat:
		b.State, b.Failure = runnerwire.MacVMBaseUpdateNeeded, runnerwire.MacVMFailureFormat
	case err == nil && man.State == macvm.BaseReady:
		b.State = runnerwire.MacVMBaseReady
		if cause := toolsFailure(m.layout.BaseDir(0)); cause != "" {
			b.Failure, b.Error = runnerwire.MacVMFailureTools, m.scrubError(cause)
		}
		b.Customisation, b.Guest = baseCustomisation(m.layout.BaseDir(0))
		if rec, ok := macvm.ReadEditRecord(m.layout.BaseDir(0), man); ok {
			b.EditedAt, b.EditRecheck = macvm.BaseEditedAt(m.layout.BaseDir(0), man), rec.Recheck
		}
	case m.preparing():
		b.State, b.Progress = runnerwire.MacVMBasePreparing, prepareProgress(m.layout.PrepareLog())
		scanPrepare(m.layout.PrepareLog()).apply(&b, true)
		if setupCodeWaiting(m.layout.Root) != "" {
			b.Wait = runnerwire.MacVMWaitSetupByHand
		}
		if m.pruneDockerWait() {
			b.Wait = runnerwire.MacVMWaitDocker
		}
	case err == nil && man.State == macvm.BaseUpdateNeeded:
		b.State = runnerwire.MacVMBaseUpdateNeeded
	case err == nil && man.State == macvm.BaseFailed:
		b.State = runnerwire.MacVMBaseFailed
		scanPrepare(m.layout.PrepareLog()).apply(&b, false)
	default:
		if msg := prepareFailure(m.layout.PrepareLog()); msg != "" {
			failure, cause := splitFailure(msg)
			b.State, b.Failure, b.Error = runnerwire.MacVMBaseFailed, failure, m.scrubError(cause)
			scanPrepare(m.layout.PrepareLog()).apply(&b, false)
		}
	}
	return man, b
}

// checkAgent is the guest agent drift trigger: a base whose agent is not this runner's needs a tools
// update, asked for while serving until one starts per base agent version (askDrift). The base keeps
// serving meanwhile.
func (m *macOSVMs) checkAgent(man macvm.Manifest) {
	if man.AgentVersion == "" || man.AgentVersion == m.version || !m.askDrift(man.AgentVersion) {
		return
	}
	slog.Warn("macOS VM base: its guest agent is not this runner's; a tools update replaces it", "base_agent", man.AgentVersion, "runner", m.version)
	if m.toolsUpdate != nil {
		m.toolsUpdate(man, false)
	}
}

// own is this runner's counted entries of kind k.
func (m *macOSVMs) own(k admission.Kind) []admission.Entry {
	counted, err := m.ledger.Counted()
	if err != nil {
		return nil
	}
	var out []admission.Entry
	for _, e := range counted {
		if e.Kind == k && m.mine(e) {
			out = append(out, e)
		}
	}
	return out
}

// mine: e is this runner's and its file is this login's. The entries directory is shared (ERRATA E1), so
// another login can write an entry that names this runner.
func (m *macOSVMs) mine(e admission.Entry) bool { return e.RunnerID == m.runnerID && e.UID == m.uid }

// preparing reports a live prepare of this runner's.
func (m *macOSVMs) preparing() bool {
	for _, e := range m.own(admission.KindPrepare) {
		if !m.vmGone(e) {
			return true
		}
	}
	return false
}

// vmGone: nothing can still start or run e's VM.
func (m *macOSVMs) vmGone(e admission.Entry) bool {
	pid, start := e.HelperPID, e.HelperStart
	if pid == 0 {
		pid, start = e.OwnerPID, e.OwnerStart
	}
	got, err := admission.Self(m.host, pid)
	return err != nil || got != start
}

// reconcilePrepare releases this runner's prepare, tools-update, edit and drive open entries whose helper has
// exited (the helper releases nothing, startJob): none has a run directory, and the ledger itself refuses
// while a VM process of this user could still be its VM. A drive open's CLI releases its own entry; this is
// for the one whose CLI was killed, so it cannot hold one of the two VM slots until someone runs it again.
func (m *macOSVMs) reconcilePrepare() {
	for _, k := range []admission.Kind{admission.KindPrepare, admission.KindToolsUpdate, kindEditBase, kindDriveOpen} {
		for _, e := range m.own(k) {
			if !m.vmGone(e) {
				continue
			}
			if err := m.ledger.ReclaimOwn(e.ID, ""); err != nil {
				slog.Warn("macOS VM ledger: release a finished job", "kind", string(k), "error", err.Error())
			}
		}
	}
}

// prepareOrder is the helper's prepare phases in order, for an overall percentage.
// Setup by hand comes between provisioning and stage 1 (setupcode.go), and stage 2's tools after the
// shutdown that ends stage 1 (prepare.go stage2); ready is the end, not a phase of progress.
var prepareOrder = []string{macvm.PhaseCheck, macvm.PhaseDownload, macvm.PhaseValidate, macvm.PhaseCreate,
	macvm.PhaseInstall, macvm.PhaseProvision, macvm.PhaseSetupByHand, macvm.PhaseBootstrap, macvm.PhaseShutdown, macvm.PhaseTools}

// helperFailurePrefix starts the helper's own error line in a job's log.
const helperFailurePrefix = "wardyn-macvm: "

// prepareProgress is the overall percentage of the last progress event in prepare.log.
func prepareProgress(log string) int {
	ev, ok, _, _ := lastHelperLines(log)
	if !ok {
		return 0
	}
	i := slices.Index(prepareOrder, ev.Phase)
	if i < 0 {
		return 0
	}
	return min(int((float64(i)+min(max(ev.Fraction, 0), 1))*100/float64(len(prepareOrder))), 99)
}

// prepareFailure is the helper's error when its last prepare ended with one: the helper writes it, after
// its progress lines, as "wardyn-macvm: <error>". Its last own line decides, so an earlier prepare's
// error in the same log is not this one's.
func prepareFailure(log string) string {
	_, _, last, err := lastHelperLines(log)
	msg, ok := strings.CutPrefix(last, helperFailurePrefix)
	if !ok {
		if err != nil {
			return "the prepare log could not be read to its end: " + err.Error()
		}
		return ""
	}
	return msg
}

// setupCodeWaiting is the file where the helper left the one-time code macOS's Setup Assistant asks for
// (macvm.SetupCodeFile, owner-only 0600, read on this Mac by the person at it) when it is there (a
// non-empty 0600 regular file), else "". The runner never reads the code: it only says where the file
// is, so the code is in no log, no status and nothing sent to the organisation.
func setupCodeWaiting(root string) string {
	p := macvm.Layout{Root: root}.SetupCode()
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 || fi.Size() == 0 {
		return ""
	}
	return p
}

// desktopMode is the base's desktop in status's words.
func desktopMode(mode string) string {
	switch mode {
	case "", "none":
		return "none"
	case "observe":
		return "view only (macOS 26 doesn't keep Screen Sharing control here, even turned on with control in macos-vm edit-base. On a later macOS, run macos-vm edit-base, turn on Screen Sharing with \"VNC viewers may control screen with password\", then close the window)"
	}
	return mode
}

// excludeFromBackups runs `tmutil addexclusion` on Wardyn's own VM directory: a sticky exclusion that
// follows the directory, so Time Machine does not copy bases and run disks to a backup disk. It touches
// no other backup setting. (The .noindex suffix already keeps Spotlight out.)
var excludeFromBackups = func(dir string) error {
	if _, err := os.Stat("/usr/bin/tmutil"); err != nil {
		return nil // not a Mac
	}
	out, err := exec.Command("/usr/bin/tmutil", "addexclusion", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("tmutil addexclusion: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// prepareArgs is what startPrepare runs the helper's prepare with.
type prepareArgs struct {
	helper, runnerID, ledgerDir string
	cpus                        int
	memoryMiB                   uint64
	keepIPSW                    bool
	// ipsw is a restore image the operator downloaded, built from instead of Apple's download ("": download),
	// and sha256 the SHA-256 it must have (required with ipsw; the helper checks it on a copy in the cache).
	ipsw, sha256 string
	// ipswURL is an HTTPS mirror the restore image is downloaded from instead of Apple's, with sha256 the hash
	// it must have; it excludes ipsw. Neither given, the profile's MacOSVMImageURL and MacOSVMImageHash stand
	// for them (setup's prepare has no flags).
	ipswURL string
	// newImage builds a new base from Apple's newest restore image even when one is ready (the helper's
	// --reprepare); without it, a ready base needs no prepare.
	newImage bool
}

// errMacOSBaseReady is startPrepare's answer for a ready base and no request for a new image.
var errMacOSBaseReady = errors.New("this Mac's macOS base is ready; pass --new-image to build a new one from Apple's newest restore image")

// probeReport is the part of `wardyn-macvm probe`'s JSON the runner reads. Thermal is read when the helper
// reports it.
type probeReport struct {
	Host         string `json:"host"`
	Provisioning string `json:"provisioning"`
	Thermal      string `json:"thermal"`
	// Cgo and VZ say the helper was built with cgo and the Virtualization-framework engine; Reason is its
	// code for why first boot cannot (no_virtualization, no_provisioning), when the framework answered.
	Cgo    bool   `json:"cgo"`
	VZ     bool   `json:"vz"`
	Reason string `json:"reason"`
}

// probeWait bounds the helper's probe.
var probeWait = 30 * time.Second

// probeHelper runs `wardyn-macvm probe`, which exits 0 only when this Mac and this build can run macOS
// VMs. Any other end is the reason the runner offers none and starts no prepare.
func probeHelper(ctx context.Context, helper string) (probeReport, error) {
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	out, err := exec.CommandContext(ctx, helper, "probe").Output()
	var r probeReport
	_ = json.Unmarshal(out, &r)
	if err != nil {
		why := err.Error()
		for _, s := range []string{r.Host, r.Provisioning} {
			if s != "" && s != "ok" {
				why = s
				break
			}
		}
		return r, fmt.Errorf("the macOS VM helper's probe: %s", why)
	}
	return r, nil
}

// gate runs the helper's probe and turns macOS VMs off on this runner unless it passes. The caps then
// carry no refusal of their own, only a reason code (host_os_too_old or host_unsupported, when the probe
// says which); the words stay in the log and in `macos-vm status`.
func (m *macOSVMs) gate(ctx context.Context) {
	if m.ledger == nil {
		return
	}
	r, err := probeHelper(ctx, m.helper)
	if err != nil {
		slog.WarnContext(ctx, "macOS VM sandboxes are off on this runner", "reason", err.Error())
		m.ledger, m.why = nil, err.Error()
		m.explainProbe(r)
		return
	}
	m.setThermal(r.Thermal)
}

// macVMHelperPath is the helper beside this wardyn-runnerd (the package installs both in one directory).
func macVMHelperPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return helperBeside(exe), nil
}

// helperBeside is the wardyn-macvm beside the wardyn-runnerd at exe, symlinks resolved: where that runner's
// serve looks for its helper.
func helperBeside(exe string) string {
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return filepath.Join(filepath.Dir(exe), "wardyn-macvm")
}

// noHelperBeside is macOSVMNoHelper, naming where it looked, when the wardyn-runnerd at exe
// has none beside it: its serve then offers no macOS VM (enableMacOSVM, no_helper) and never hands a prepare's
// stage 2 its network. nil when it has one.
func noHelperBeside(exe string) error {
	if _, err := os.Stat(helperBeside(exe)); err != nil {
		return fmt.Errorf("%s (looked beside %s)", macOSVMNoHelper, exe)
	}
	return nil
}

// remove deletes the bases and the download cache, never while this runner holds a VM. Prepare's log,
// the ledger and the VM directory stay.
func (m *macOSVMs) remove(out io.Writer) error {
	if m.ledger != nil {
		held, err := m.ledger.Read()
		if err != nil {
			return err
		}
		if slices.ContainsFunc(held.Counted, m.mine) {
			return errors.New("this runner has a macOS VM or a prepare running; end it first")
		}
		if i := slices.IndexFunc(held.Unreadable, func(u admission.UnreadableEntry) bool { return u.Own }); i >= 0 {
			return held.Unreadable.Err(held.Unreadable[i].ID)
		}
	}
	// The ledger and the Time Machine exclusion stay: the package owns the one, and the other follows
	// the directory, which stays too.
	for _, p := range []string{filepath.Join(m.layout.Root, "bases"), m.layout.CacheDir()} {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Removed this Mac's macOS base images and download cache from %s.\n", m.layout.Root)
	return nil
}
