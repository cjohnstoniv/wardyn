// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// A macOS VM sandbox (machine_kind macos_vm) runs on the Mac itself, not in Docker: one wardyn-macvm
// helper per VM, started in its own session so the VM outlives a runnerd restart or upgrade, with the
// run's usual network and proxy in Docker and the run's wardyn-vmnet relay as the guest's only network.
// The relay's attach stream is handed to the helper as a file descriptor, so the helper owns the bridge.
// Every VM holds an entry in the host-wide admission ledger from before its helper starts until its
// destruction is verified. A macOS VM has no agent container: its ref is the agent container name all
// the same, and it is found again after a restart by its run directory.

// macHelperExitWait bounds the wait for a helper to exit after its VM stopped, before it is killed.
const macHelperExitWait = 15 * time.Second

// macDestroyTimeout bounds a macOS VM destroy, which runs apart from the call that asked for it: the stop
// (its timeout, and one helper wait for the dial), then a helper wait before the kill and one after it, plus
// slack for the ledger reads and poll overshoot so the wait after the kill keeps its whole bound.
const macDestroyTimeout = macvm.DefaultStopTimeout + 3*macHelperExitWait + 5*time.Second

// MacVMConfig turns macOS VM sandboxes on. wardyn-runnerd fills it on a Mac whose operator turned them on.
type MacVMConfig struct {
	// Layout is the user's macos-vm.noindex tree: the base in bases/0, run directories in runs/.
	Layout macvm.Layout
	// Helper is the wardyn-macvm binary.
	Helper string
	// Identity is the machine-identifier strategy every run uses.
	Identity macvm.IdentityStrategy
	// SockRoot is the socket root the helper makes each run's socket directory under ("" is
	// admission.DefaultSockDir), written into each run's run.json (macvm_sock.go).
	SockRoot string
	// ToolsDialFile, when set, is where the last run boot's tools-port dial class is kept for
	// `macos-vm status` (recordToolsDial).
	ToolsDialFile string
	// Ledger is this runner's handle on the host admission ledger; LedgerDir is its directory, written
	// into each run's run.json for the helper ("" is the package default).
	Ledger    *admission.Ledger
	LedgerDir string
	// EndOnly is a runner that offers no macOS VM (turned off, or a start-up check failed) but still finds,
	// reports and ends the ones it started before: every start is refused. Its Ledger is nil when the ledger
	// could not be opened, and an end then answers that the VM is not known to have stopped.
	EndOnly bool
	// Host reads the Mac's process table, so a helper is known gone by its pid and start time.
	Host     admission.Host
	RunnerID string
	// HostOS is the Mac's own macOS build, recorded on every run's machine.
	HostOS string
	// BootTimeout bounds a VM's boot to its guest agent's first answer; zero is ten minutes.
	BootTimeout time.Duration
	// Changed is called after each ledger transaction the driver makes, so the runner recomputes the
	// max it offers and resends its caps.
	Changed func()
	// OnUnexpectedWindow, when set, hears of a window the helper opened with a grant this runner did not issue.
	OnUnexpectedWindow func(runID uuid.UUID, grant string, at time.Time)
	// InspectionCA is this Mac's inspection CA (the runner setting macos_vm_inspection_ca), which re-issues a
	// run's proxy CA when the run's base trusts it (macVMInspection); nil when the setting is off.
	InspectionCA *macvm.InspectionCA
	// KeptConfig turns kept machines on (macvm_kept.go); its zero value keeps none.
	KeptConfig

	// spawn starts the helper for a run dir and signal signals a helper; tests replace both.
	spawn  func(runDir string) error
	signal func(pid int, sig syscall.Signal) error
	// sockFstat replaces fstat(2) in the socket directory checks and sweepSock the socket residue sweep
	// (macvm.SweepSockResidue); tests replace both.
	sockFstat func(fd int, name string) (unix.Stat_t, error)
	sweepSock func(l macvm.Layout, sockRoot string) ([]string, error)
	// removeAll deletes a run directory (os.RemoveAll), and helperWait bounds the wait for a helper's exit
	// (zero is macHelperExitWait); tests replace both.
	removeAll  func(path string) error
	helperWait time.Duration
	// helperExits holds, per run dir, a channel the default spawn closes when the helper it started exits,
	// so a create stops waiting for a helper that is gone (waitMacVMHelper).
	helperExits *sync.Map
}

// runDir is the run's directory, named by its run key (the run id's first 12 hex digits).
func (c *MacVMConfig) runDir(runID uuid.UUID) string { return c.Layout.RunDir(runID.String()) }

func (c *MacVMConfig) changed() {
	if c.Changed != nil {
		c.Changed()
	}
}

// EnableMacVM turns macOS VM sandboxes on; a nil config turns them off.
func (d *Driver) EnableMacVM(c *MacVMConfig) error {
	if c != nil {
		if c.Host == nil || c.Layout.Root == "" || c.RunnerID == "" || !c.EndOnly && (c.Ledger == nil || c.Helper == "") {
			return errors.New("docker: macOS VMs need a ledger, a host, the helper, a VM directory and the runner id")
		}
		// The sockets live in the socket directory, not the run directory: the guard is its length.
		if n := len(filepath.Join(c.sockDir(uuid.Nil), macvm.DesktopSock)); n > macvm.MaxSocketPath {
			return fmt.Errorf("docker: the macOS VM socket directory %q is too long for its sockets' paths (%d bytes, at most %d)", c.sockDir(uuid.Nil), n, macvm.MaxSocketPath)
		}
		if c.BootTimeout == 0 {
			c.BootTimeout = 10 * time.Minute
		}
		if c.spawn == nil {
			c.helperExits = &sync.Map{}
			c.spawn = func(dir string) error {
				exited := make(chan struct{})
				c.helperExits.Store(dir, exited)
				err := startHelper(c.Helper, dir, func() { close(exited) })
				if err != nil {
					c.helperExits.Delete(dir)
				}
				return err
			}
		}
		if c.signal == nil {
			c.signal = syscall.Kill
		}
		if c.sweepSock == nil {
			c.sweepSock = macvm.SweepSockResidue
		}
		if c.removeAll == nil {
			c.removeAll = os.RemoveAll
		}
	}
	d.macCfg.Store(c)
	return nil
}

func (d *Driver) macVMConfig() *MacVMConfig { return d.macCfg.Load() }

var _ runner.KindCoverer = (*Driver)(nil)

// CoversKind is runner.KindCoverer: containers and Linux VMs are inspected as containers, and macOS
// VMs only with a config to find them by (macVMConfig, one that only ends them included); without one,
// Status would read every one as absent.
func (d *Driver) CoversKind(kind types.MachineKind) bool {
	switch kind.Normalize() {
	case "", types.MachineLinuxVM:
		return true
	case types.MachineMacOSVM:
		return d.macVMConfig() != nil
	case types.MachineWindowsVM:
		return d.winVMConfig() != nil
	}
	return false
}

// ReclaimMacVMs reconciles this runner's macOS VM ledger entries whose VM and run directory are gone
// (reclaimGone); wardyn-runnerd runs it with every recompute of its offer.
func (d *Driver) ReclaimMacVMs() error {
	c := d.macVMConfig()
	if c == nil {
		return nil
	}
	return c.reclaimGone()
}

// startHelper starts `wardyn-macvm run --dir <runDir>` in a new session: launchd ends the job's process
// group when runnerd's job ends, and the VM must outlive that. exited is called when it exits while this
// runnerd lives.
func startHelper(helper, runDir string, exited func()) error {
	cmd := exec.Command(helper, "run", "--dir", runDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("docker: start the macOS VM helper: %w", err)
	}
	go func() { _ = cmd.Wait(); exited() }() // reaped here while this runnerd lives; launchd adopts it after
	return nil
}

// macHelperStartWait bounds the wait for a new helper's control socket.
const macHelperStartWait = 2 * time.Minute

// waitMacVMHelper waits for the helper started for dir to make its control socket. It stops early when that
// helper has exited (one this runnerd started), or has refused a kept machine's boot, which it records in
// the run dir before it exits (macvm.ReadKeptRefusal); keptStartErr words that refusal. A kept machine's
// helper has cloned by the time it listens, so the disk it cloned is checked against the reservation then.
func (c *MacVMConfig) waitMacVMHelper(ctx context.Context, dir string, runID uuid.UUID) error {
	var exited <-chan struct{}
	if c.helperExits != nil {
		if ch, ok := c.helperExits.LoadAndDelete(dir); ok {
			exited = ch.(chan struct{})
		}
	}
	sock := filepath.Join(c.sockDir(runID), macvm.ControlSock)
	deadline := time.Now().Add(macHelperStartWait)
	for {
		if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return c.keptConfirmReserve(dir, runID)
		}
		if code, _ := macvm.ReadKeptRefusal(dir); code != "" {
			return fmt.Errorf("the helper refused the kept machine (%s)", code)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no socket at %s after %s", sock, macHelperStartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return errors.New("the helper exited before it started the VM")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// newMacVMRun is a macOS VM run's handle: its guest agent is dialled on agent.sock in the run's socket
// directory, checked on every dial.
func newMacVMRun(c *MacVMConfig, runID uuid.UUID, dir string) *vmRun {
	ctx, stop := context.WithCancel(context.Background())
	var nd net.Dialer
	if c.OnUnexpectedWindow != nil {
		go c.watchWindows(ctx, runID)
	}
	return &vmRun{runID: runID, dir: dir, mac: true, ctx: ctx, stop: stop,
		agent: guestagent.NewClient(func(ctx context.Context) (net.Conn, error) {
			sock, err := c.sockPath(runID, macvm.AgentSock)
			if err != nil {
				return nil, err
			}
			return nd.DialContext(ctx, "unix", sock)
		})}
}

// macVMLookup finds a macOS VM by its run directory, as a runner restart leaves it: the ref names the run,
// and the directory's run.json names the same run. Nil with no macOS VM config, or when the ref is no such run.
func (d *Driver) macVMLookup(ref string) *vmRun {
	c := d.macVMConfig()
	if c == nil {
		return nil
	}
	id, err := runIDFromAgentName(ref)
	if err != nil {
		return nil
	}
	dir := c.runDir(id)
	if _, err := readMacRun(dir, id); err != nil {
		return nil
	}
	if v, ok := d.vms.Load(ref); ok {
		return v.(*vmRun)
	}
	nv := newMacVMRun(c, id, dir)
	v, loaded := d.vms.LoadOrStore(ref, nv)
	if loaded { // another caller stored it first: this one's context and client go
		nv.stop()
		nv.agent.Close()
	}
	return v.(*vmRun)
}

// readMacRun reads a run directory's run.json and checks it names runID in full: the directory's name is
// only the run id's first 12 hex digits, so every open checks the whole id.
func readMacRun(dir string, runID uuid.UUID) (macvm.RunConfig, error) {
	cfg, err := macvm.ReadRunConfig(dir)
	if err == nil && cfg.RunID != runID.String() {
		err = fmt.Errorf("docker: the macOS VM run directory %s belongs to run %s, not %s", dir, cfg.RunID, runID)
	}
	return cfg, err
}

// The texts a macOS VM run ends with: a helper gone for no reason the runner knows is macVMHelperStopped,
// and a VM that stopped with no error of its own is macVMStopped.
const (
	macVMLostNetwork   = "The macOS VM lost its network."
	macVMRestarted     = "The Mac restarted, so the macOS VM was lost."
	macVMHelperStopped = "The macOS VM's helper stopped."
	macVMStopped       = "The macOS VM stopped."
	macVMUpgraded      = "This Mac's runner was upgraded while the macOS VM ran, so the run was ended."
)

// macVMLowDisk is the text of a run the low-disk check ended; freeGB is what the check read (the run's
// macLowDiskFile). A file that does not hold a number leaves the free space out rather than guess it.
func macVMLowDisk(freeGB string) string {
	if n, err := strconv.Atoi(strings.TrimSpace(freeGB)); err == nil {
		return fmt.Sprintf("This Mac ran low on disk (%d GB free), so the macOS VM was stopped.", n)
	}
	return "This Mac ran low on disk, so the macOS VM was stopped."
}

// refuseMacVMSpec refuses, before anything is created, what a macOS VM cannot honour, and a run that a
// stale cap let through: the base must be ready, serve every harness the run starts, and fit the run's
// size, checked again here against the base's own manifest. A kept machine's resume boots the machine's
// own disk, not the base: the Mac's base may since be replaced, or gone, and the resume is checked against
// the machine's own manifest instead (keptStart). Its answer is then the zero manifest.
func (d *Driver) refuseMacVMSpec(spec runner.SandboxSpec) (macvm.Manifest, error) {
	c := d.macVMConfig()
	switch {
	case c == nil || c.EndOnly:
		return macvm.Manifest{}, errors.New("docker: this runner does not offer macOS VM sandboxes")
	case hasNonShareDrive(nonDiskDrives(spec.Drives)):
		// A share drive is a shared folder (macShares) and a disk drive a disk (macDiskDrives); no other is opened.
		//lint:ignore ST1005 the sentence the person reads, as written in the approved copy
		return macvm.Manifest{}, errors.New("A macOS VM sandbox has no drives in this release.")
	case spec.RecordWithin(d.cfg.Record):
		//lint:ignore ST1005 the sentence the person reads, as written in the approved copy
		return macvm.Manifest{}, errors.New("A macOS VM sandbox's terminal isn't recorded in this release, and the organisation asked to record this run.")
	case spec.Interactive && spec.Env[envInteractiveStart] == "agent":
		//lint:ignore ST1005 the sentence the person reads, as written in the approved copy
		return macvm.Manifest{}, errors.New(runner.MacVMAgentStart)
	}
	if err := cmp.Or(refuseKeptSpec(c, spec), d.preflightSpec(spec)); err != nil {
		return macvm.Manifest{}, err
	}
	// The base the run names: Standard, or one of the Mac's others (macvm.NamedBaseDir).
	base, err := c.Layout.NamedBaseDir(spec.MacOSBase)
	if err != nil {
		return macvm.Manifest{}, fmt.Errorf("docker: %w", err)
	}
	if spec.KeptMachine != nil && spec.KeptMachine.Mode == macvm.KeptResume {
		return macvm.Manifest{}, nil
	}
	man, err := macvm.ReadyBase(base)
	if err != nil {
		return man, fmt.Errorf("docker: %w", err)
	}
	return man, macVMFits(spec, man)
}

// macVMFits is the start's own check of the run against the base (the org checked the caps).
func macVMFits(spec runner.SandboxSpec, man macvm.Manifest) error {
	harnesses := strings.Fields(spec.Env["WARDYN_HARNESSES"])
	for _, h := range harnesses {
		if h != "none" && !slices.Contains(man.Harnesses, h) {
			//lint:ignore ST1005 the sentence the run's owner reads, as the organisation's own refusal words it
			return fmt.Errorf("This Mac's macOS base can't run %s right now.", h)
		}
	}
	// The size refusals say the shortfall only: how to raise a limit is the organisation's to word.
	if cpus := int(spec.Resources.CPUMillis / 1000); spec.Resources.CPUMillis > 0 && cpus < man.MinCPUs {
		//lint:ignore ST1005 as above
		return fmt.Errorf("Per-run CPUs on this runner are %d; a macOS VM needs at least %d.", cpus, man.MinCPUs)
	}
	if mem := uint64(max(spec.Resources.MemoryMiB, 0)); spec.Resources.MemoryMiB > 0 && mem < man.MinMemoryMiB {
		need := (man.MinMemoryMiB + 1023) / 1024
		//lint:ignore ST1005 as above
		return fmt.Errorf("Per-run memory on this runner is %d GB; a macOS VM needs at least %d GB.", mem/1024, need)
	}
	return nil
}

// macGuestInit is what a macOS guest's agent is handed: the sandbox's env and files, and the run's CA as a
// file at the guest's own CA path, whose variables the agent sets. The Linux paths the dispatcher put in
// the CA variables (/tmp/wardyn) are not forwarded: no such file exists in a macOS guest, and a tool
// pointed at one fails every TLS handshake. Every other path, in the env and the managed files, goes
// through the guest path table (macvm_guestpaths.go); one it cannot place refuses the run.
func macGuestInit(spec runner.SandboxSpec, trustedPEM string) (guestagent.Init, error) {
	linux := map[string]string{}
	runner.SetSandboxCATrustVars(linux, false)
	env := make(map[string]string, len(spec.Env))
	for k, v := range spec.Env {
		if lv, ok := linux[k]; ok && v == lv {
			continue
		}
		// The guest encodes its own store from its CA file, and these ride only on a container.
		if k == runner.JavaTrustEnv || k == runner.JavaTrustSumsEnv {
			continue
		}
		env[k] = v
	}
	// The pinned harness CLIs are root's under /usr/local/bin, so the run's agent user cannot update them:
	// an update comes only from a new pin (a tools update), as on the Linux images.
	env["DISABLE_AUTOUPDATER"] = "1"
	if err := macGuestEnv(env); err != nil {
		return guestagent.Init{}, err
	}
	files, err := macGuestFiles(spec.ManagedFiles)
	if err != nil {
		return guestagent.Init{}, err
	}
	if v := macGuestFilesEnv(files); v != "" {
		env[guestagent.EnvManagedFiles] = v
	}
	// RunCA is the run proxy's own CA alone, which the guest trusts in its System keychain; the
	// operator's CAs reach the guest only in the bundle file below.
	in := guestagent.Init{Env: env, SecretEnv: spec.SecretEnv, SignInsOff: spec.DesktopSignInsOff, Files: files,
		RunCA: strings.TrimSpace(spec.ProxyConfig.MITMCACertPEM)}
	if ca := vmCA(spec, trustedPEM); ca != "" {
		in.Files = append(in.Files, guestagent.File{Path: guestagent.MacCABundlePath, Mode: 0o644, Content: []byte(ca)})
	}
	return in, nil
}

// macLegacyCA is in for a guest agent that predates the trust directory (its Ready has no TrustDir), as a kept
// machine or a base not yet updated has: the run's CA goes where that agent looks for it, in the agent's ~/.wardyn,
// so its TLS tools still trust the run's proxy. That agent also leaves ~/.wardyn root's, so a drive's agent config
// does not install there until a tools update replaces it.
func macLegacyCA(in guestagent.Init) guestagent.Init {
	files := slices.Clone(in.Files)
	for i := range files {
		if files[i].Path == guestagent.MacCABundlePath {
			files[i].Path = guestagent.MacLegacyCABundlePath
		}
	}
	in.Files = files
	return in
}

// admitMacVM takes the run's ledger entry: the tombstone pass first, so another login's dead VM no longer
// holds the slot, then the admission, which is the authority on host capacity.
func (c *MacVMConfig) admitMacVM(req admission.Request) (admission.Entry, error) {
	if _, err := c.Ledger.Sweep(); err != nil {
		return admission.Entry{}, fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}
	e, err := c.Ledger.Admit(req)
	c.changed()
	if err != nil {
		return e, fmt.Errorf("docker: %w", err)
	}
	return e, nil
}

// createMacVM is CreateSandbox for a macOS VM. Everything created before an error is rolled back; the
// ledger entry goes last, and only by the rule every teardown follows (destroyMacVM).
//
//nolint:funlen // One linear assembly sequence whose rollback must stay in one scope, as createVM's.
func (d *Driver) createMacVM(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	man, kept, release, err := d.refuseMacVMStart(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	defer release()
	// Folders are checked before anything exists, as createVM checks its mounts, and disk drives with them.
	shares, guestMounts, disks, guestDisks, err := d.macDrives(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	c := d.macVMConfig()
	cpus := cmp.Or(int(spec.Resources.CPUMillis/1000), man.MinCPUs)
	memMiB := cmp.Or(uint64(max(spec.Resources.MemoryMiB, 0)), man.MinMemoryMiB)
	self := os.Getpid()
	start, err := admission.Self(c.Host, self)
	if err != nil {
		return runner.Sandbox{}, fmt.Errorf("docker: the macOS VM ledger: %w", err)
	}

	var rollback []func()
	// failed is the failure token of the start phase the create is in (runner.MacOS*Failed): an error
	// says the start stopped there, as the run's last status line, before anything is rolled back.
	failed := ""
	phase := func(reason, failure string) {
		spec.NotifyWaiting(runner.MacOSStartDetail(reason))
		failed = failure
	}
	fail := func(err error) (runner.Sandbox, error) {
		err = c.keptStartErr(spec, err)
		if failed != "" {
			spec.NotifyWaiting(runner.MacOSStartDetail(failed))
		}
		for i := len(rollback) - 1; i >= 0; i-- {
			rollback[i]()
		}
		return runner.Sandbox{}, err
	}
	dir, err := c.makeRunDir(spec.RunID)
	if err != nil {
		return runner.Sandbox{}, err
	}
	// Until the VM's destruction joins the rollback, the run directory is this create's to delete. From then on
	// destroyMacVM alone decides: it keeps the directory, and the ledger entry, while the helper may be alive.
	destroys := false
	rollback = append(rollback, func() {
		if !destroys {
			_ = os.RemoveAll(dir)
		}
	}, func() { c.undoKeptNew(spec) })
	// The run's network and proxy are what the start hands the VM (MacOSStarting), so a failure here is
	// the start's, said before any clone began.
	failed = runner.MacOSStartFailed
	insp, err := c.macVMInspection(spec, kept)
	if err != nil {
		return fail(err)
	}
	version, err := d.engineVersion(ctx)
	if err != nil {
		return fail(err)
	}
	_, proxyIP, proxySHA, undoNet, err := d.runNetworkAndProxy(ctx, insp.proxy, "", false, version)
	if err != nil {
		return fail(err)
	}
	rollback = append(rollback, undoNet)
	phase(runner.MacOSCloning, runner.MacOSCloneFailed)
	entry, err := c.admitMacVM(admission.Request{Kind: admission.KindRun, RunID: spec.RunID.String(), GuestCPUs: cpus,
		GuestMemory: memMiB << 20, DiskReserve: admission.RunDiskReservation(cmp.Or(man.DiskBytes, macvm.BaseDiskBytes)) + macvm.DiskGrowth(disks), OwnerPID: self, OwnerStart: start})
	if err != nil {
		if macVMDiskShortSaid(spec, err) {
			failed = ""
		}
		return fail(c.keptDiskSaid(err))
	}
	v := newMacVMRun(c, spec.RunID, dir)
	ref := agentContainerName(spec.RunID)
	// From here the VM (or its helper) may exist: the rollback is the teardown's own destruction.
	destroys = true
	rollback = append(rollback, func() {
		v.stop()
		v.agent.Close()
		d.destroyMacVM(context.Background(), v, entry.ID, false)
	})
	base, _ := c.Layout.NamedBaseDir(spec.MacOSBase) // refuseMacVMSpec checked the name
	if err := macvm.WriteRunConfig(dir, macvm.RunConfig{RunID: spec.RunID.String(), BaseDir: base, CPUs: cpus, MemoryMiB: memMiB,
		Identity: c.Identity, RunnerID: c.RunnerID, LedgerEntry: entry.ID, LedgerDir: c.LedgerDir, SockRoot: c.SockRoot,
		Shares: shares, Disks: disks, DesktopViewOnly: spec.DesktopViewOnly, Kept: kept}); err != nil {
		return fail(fmt.Errorf("docker: macOS VM run directory: %w", err))
	}
	if err := c.spawn(dir); err != nil {
		return fail(err)
	}
	// The clone comes first. The socket is waited for where the helper makes it, and its directory is
	// checked before the dial (dialControl).
	if err := c.waitMacVMHelper(ctx, dir, spec.RunID); err != nil {
		return fail(fmt.Errorf("docker: the macOS VM helper did not start: %w", err))
	}
	cc, err := c.dialControl(ctx, spec.RunID)
	if err != nil {
		return fail(fmt.Errorf("docker: the macOS VM helper: %w", err))
	}
	defer cc.Close()
	phase(runner.MacOSStarting, runner.MacOSStartFailed)
	// The guest's only network: the run's relay, whose attach stream the helper bridges. The VM starts
	// only once the helper holds it.
	attach, err := d.startMacVMNet(ctx, spec, proxyIP)
	if err != nil {
		return fail(err)
	}
	err = cc.SendNetFD(ctx, attach)
	_ = attach.Close()
	if err != nil {
		return fail(fmt.Errorf("docker: hand the macOS VM its network: %w", err))
	}
	bctx, cancel := context.WithTimeout(ctx, c.BootTimeout)
	defer cancel()
	if err := waitMacVMRunning(bctx, cc); err != nil {
		return fail(err)
	}
	if _, err := c.Ledger.Update(entry.ID, func(e *admission.Entry) { e.State = admission.StateRunning }); err != nil {
		slog.Warn("docker: mark a macOS VM running in the ledger", slog.String("run_id", spec.RunID.String()), slog.String("err", err.Error()))
	}
	c.changed()
	phase(runner.MacOSConnecting, runner.MacOSConnectFailed)
	// The desktop's per-run password: from the helper to the guest agent, in memory only (never logged,
	// never written). A base with a desktop publishes the run ready only once the guest set it (ERRATA E5):
	// a helper that gives none, or a guest that did not set it, is the run's named failure
	// (macvm.ErrDesktopPassword), never a ready run without its password. A run that wants no sign-ins
	// kept has no desktop at all (the guest disables it and sets no password), so it runs agent-only.
	var password string
	desktop := man.Desktop != "" && man.Desktop != "none" && !spec.DesktopSignInsOff
	if desktop {
		if password, err = cc.DesktopPassword(bctx); err != nil {
			slog.Warn("docker: the macOS VM's helper gave no desktop password", slog.String("run_id", spec.RunID.String()), slog.String("err", err.Error()))
			return fail(fmt.Errorf("docker: %w", macvm.ErrDesktopPassword))
		}
	}
	res, err := d.bootMacVM(bctx, v, cc, spec, guestMounts, guestDisks, password, insp.signed)
	password = ""
	if err != nil {
		return fail(err)
	}
	set, err := macVMBooted(disks, res, desktop)
	if err != nil {
		return fail(err)
	}
	go c.recordToolsDial(v.ctx, v.agent)
	if !set {
		if err := os.WriteFile(filepath.Join(dir, macDesktopOffFile), nil, 0o600); err != nil {
			return fail(fmt.Errorf("docker: macOS VM run directory: %w", err))
		}
	}
	signIns := res.SignIns
	// What the helper's running filter does, asked of this boot's helper. No answer reads as not forced.
	st, err := cc.Status(bctx)
	if err != nil {
		slog.Warn("docker: read the macOS VM helper's desktop filter", slog.String("run_id", spec.RunID.String()), slog.String("err", err.Error()))
	}
	machine := &types.VMMachine{Accelerator: types.MacVMAccelerator, MachineType: types.MacVMMachineType,
		GuestOS: cmp.Or(man.GuestOS, "macOS "+man.BuildVersion), HostOS: c.HostOS, BaseEditedAt: macvm.BaseEditedAt(c.Layout.BaseDir(0), man)}
	machine.MacOSBase = cmp.Or(spec.MacOSBase, macvm.StandardBase)
	machine.InspectionCA, machine.InspectionCASHA256 = insp.state, insp.sha256
	d.notVMs.Delete(ref)
	d.vms.Store(ref, v)
	d.keepExecOutput(ref, spec.ExecOutput)
	return runner.Sandbox{Ref: ref, Driver: driverName, EnforcedClass: types.CC3, Machine: machine, SignIns: signIns,
		KeychainTrust: macKeychainTrust(res), DesktopForcedViewOnly: st.DesktopForcedViewOnly, KeptScrub: keptBootScrub(spec, res),
		KeptBase: c.keptBootBase(spec), ProxyConfigSHA256: proxySHA, ProxyAddr: proxyIP}, nil
}

// makeRunDir creates a run's directory, new: a directory already there (another run's whose id shares
// the first 12 hex digits, or one a crash left) is refused, never reused. It appears under the run's name
// already saying whose create it is, so a crash leaves either that or a macNewDirName directory.
func (c *MacVMConfig) makeRunDir(runID uuid.UUID) (string, error) {
	if err := os.MkdirAll(c.Layout.RunsDir(), 0o700); err != nil {
		return "", fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	pid := os.Getpid()
	start, err := admission.Self(c.Host, pid)
	if err != nil {
		return "", fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	dir := c.runDir(runID)
	tmp, err := os.MkdirTemp(c.Layout.RunsDir(), macNewDirPrefix(filepath.Base(dir), pid, start))
	if err != nil {
		return "", fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	err = writeMacCreate(tmp, macCreate{RunID: runID.String(), RunnerID: c.RunnerID, OwnerPID: pid, OwnerStart: start})
	if err == nil {
		// os.Rename refuses a directory that is there, and the system one that holds anything if it came since.
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("docker: a macOS VM run directory is already at %s", dir)
		}
		return "", fmt.Errorf("docker: macOS VM run directory: %w", err)
	}
	return dir, nil
}

// waitMacVMRunning waits for the helper to report the VM running.
func waitMacVMRunning(ctx context.Context, cc *macvm.ControlClient) error {
	for {
		st, err := cc.Status(ctx)
		if err != nil {
			return fmt.Errorf("docker: the macOS VM helper: %w", err)
		}
		// Until the helper has the network and starts the VM, it reports stopped with no error and no
		// start time; stopped after that, or with an error, is a VM that ended.
		ended := st.State == macvm.StateError ||
			st.State == macvm.StateStopped && (st.Error != "" || !st.StartedAt.IsZero() || st.Network == macvm.NetLost)
		switch {
		case st.State == macvm.StateRunning:
			return nil
		case ended:
			return fmt.Errorf("docker: the macOS VM did not start: %s", cmp.Or(st.Error, string(st.State)))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker: the macOS VM did not start: %w", ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// bootMacVM waits for the guest agent and hands it its sandbox; it answers what the guest made of its
// sign-in store.
func (d *Driver) bootMacVM(ctx context.Context, v *vmRun, cc *macvm.ControlClient, spec runner.SandboxSpec, mounts []guestagent.Mount, disks []guestagent.Disk,
	desktopPassword string, signed bool) (guestagent.InitResult, error) {
	var none guestagent.InitResult
	if err := waitForSocket(ctx, filepath.Join(d.macVMConfig().sockDir(v.runID), macvm.AgentSock), 30*time.Second); err != nil {
		return none, fmt.Errorf("docker: the macOS VM's guest agent: %w", err)
	}
	var ready guestagent.Ready
	for {
		attempt, stop := context.WithTimeout(ctx, 20*time.Second)
		r, err := v.agent.Ready(attempt)
		stop()
		if err == nil {
			ready = r
			break
		}
		if st, serr := cc.Status(ctx); serr == nil && st.State != macvm.StateRunning {
			return none, fmt.Errorf("docker: the macOS VM stopped while booting: %s", cmp.Or(st.Error, string(st.State)))
		}
		if ctx.Err() != nil {
			return none, fmt.Errorf("docker: the macOS VM's guest agent did not answer: %w", err)
		}
	}
	in, err := macGuestInit(spec, d.cfg.TrustedCAPEM)
	if err != nil {
		return none, err
	}
	if !ready.TrustDir {
		in = macLegacyCA(in)
	}
	in = withMacInspection(in, signed)
	in.Mounts, in.Disks = mounts, disks
	in.DesktopPassword = desktopPassword
	res, err := v.agent.Init(ctx, in)
	in.DesktopPassword = "" // best effort: this copy is dropped once Init returns
	if err != nil {
		return none, fmt.Errorf("docker: hand the macOS VM its sandbox: %w", err)
	}
	return res, nil
}

// macDesktopOffFile, in a run directory, marks a run whose guest did not set its desktop password: its
// desktop stays off for the run, across a runner restart too. It holds nothing.
const macDesktopOffFile = "desktop-off"

// errMacDesktopOff is DialDesktop's refusal for such a run: the runner's own words for a sandbox with no
// desktop.
var errMacDesktopOff = runner.ErrDesktopUnsupported

// macDesktopOff reports a run whose desktop is off.
func macDesktopOff(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, macDesktopOffFile))
	return err == nil
}

// startMacRelay is startMacVMNet's relay on id's internal network, -proxy at proxyIP: a run's, or a
// base job's stage-2 one (StartMacPrepNet). guestProxy is the proxy as the guest's variables name it.
func (d *Driver) startMacRelay(ctx context.Context, id uuid.UUID, labels map[string]string, proxyIP, guestProxy string) (*os.File, error) {
	info, err := d.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nil, fmt.Errorf("docker: info: %w", err)
	}
	host := hardenedHostConfig(internalNetName(id), "", runner.Resources{MemoryMiB: 256, PidsLimit: vmPidsLimit}, info.Info)
	host.ReadonlyRootfs = true
	host.RestartPolicy = container.RestartPolicy{Name: container.RestartPolicyDisabled}
	host.ExtraHosts = relayProxyHosts(guestProxy, proxyIP)
	uid, gid := vmUser(os.Getuid(), os.Getgid())
	created, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: vmnetName(id),
		Config: &container.Config{Image: d.proxyImage(), User: strconv.Itoa(uid) + ":" + strconv.Itoa(gid), Entrypoint: []string{vmnetEntrypoint},
			Cmd:       []string{"-stdio", "-proxy", guestProxy},
			OpenStdin: true, AttachStdin: true, AttachStdout: true, AttachStderr: true, Labels: labels},
		HostConfig: host,
	})
	if err != nil {
		return nil, fmt.Errorf("docker: create the macOS VM's network relay: %w", err)
	}
	att, err := d.cli.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	if err != nil {
		return nil, fmt.Errorf("docker: attach to the macOS VM's network relay: %w", err)
	}
	f, err := attachFile(att.HijackedResponse)
	att.Close()
	if err != nil {
		return nil, err
	}
	if _, err := d.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("docker: start the macOS VM's network relay: %w", err)
	}
	return f, nil
}

// attachFile is a duplicate of the attach connection's descriptor. Bytes the client already buffered
// would be lost to the helper, so a connection with any is refused; so is one with no descriptor (an
// engine reached through something other than a socket).
func attachFile(h client.HijackedResponse) (*os.File, error) {
	if h.Reader != nil && h.Reader.Buffered() > 0 {
		return nil, errors.New("docker: the macOS VM's network relay spoke before it started")
	}
	fc, ok := h.Conn.(interface{ File() (*os.File, error) })
	if !ok {
		return nil, errors.New("docker: this Docker engine's attach connection cannot be handed to the macOS VM helper; it needs a unix socket or TCP engine")
	}
	f, err := fc.File()
	if err != nil {
		return nil, fmt.Errorf("docker: the macOS VM's network relay: %w", err)
	}
	return f, nil
}

// macVMStatus is Status for a macOS VM: what its helper says. A helper nobody answers for is gone (the
// Mac restarted, or the helper died) once the ledger says so (macVMEnded), and one that speaks another
// control protocol is ended cleanly.
func (d *Driver) macVMStatus(ctx context.Context, v *vmRun) (runner.Status, error) {
	c := d.macVMConfig()
	if c == nil {
		return runner.Status{}, nil // nothing here can say
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cc, err := c.dialControl(ctx, v.runID)
	var proto *macvm.ErrProto
	switch {
	case errors.As(err, &proto):
		d.endMacVMHelper(v, syscall.SIGTERM)
		v.macEnd.Store(macVMUpgraded)
		return d.macVMEnded(v, macVMUpgraded), nil
	case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED):
		return d.macVMEnded(v, d.macVMGoneReason(v)), nil
	case err != nil:
		return runner.Status{}, fmt.Errorf("docker: the macOS VM helper: %w", err)
	}
	defer cc.Close()
	st, err := cc.Status(ctx)
	if err != nil {
		return runner.Status{}, fmt.Errorf("docker: the macOS VM helper: %w", err)
	}
	why := cmp.Or(st.Error, macVMStopped)
	if st.Network == macvm.NetLost {
		why = macVMLostNetwork
	}
	switch {
	case st.State == macvm.StateStopped:
		return macVMStoppedFor(v, why), nil
	case st.Network == macvm.NetLost || st.State == macvm.StateError:
		// The helper is stopping the VM, or could not; its exit ends the VM (macVMEnded).
		v.macEnd.Store(why)
		return runner.Status{Message: why}, nil
	}
	return runner.Status{State: types.RunRunning}, nil
}

// macVMEnded is the status of a VM whose helper does not serve it: stopped, for message, once that helper is
// known gone. Until then it has no state, which reads as neither running nor stopped.
func (d *Driver) macVMEnded(v *vmRun, message string) runner.Status {
	if err := d.macVMStopUnconfirmed(v.runID); err != nil {
		return runner.Status{Message: err.Error()}
	}
	return macVMStoppedFor(v, message)
}

// macVMStoppedFor is a stopped VM's status: the low disk EndNewestMacVM stopped it for, else why it was last seen
// ending, else message.
func macVMStoppedFor(v *vmRun, message string) runner.Status {
	if why, ok := v.macEnd.Load().(string); ok {
		message = why
	}
	if _, err := os.Lstat(filepath.Join(v.dir, macLowDiskFile)); err == nil {
		free, _ := os.ReadFile(filepath.Join(v.dir, macLowDiskFile))
		message = macVMLowDisk(string(free))
	}
	return runner.Status{State: types.RunStopped, Message: message}
}
