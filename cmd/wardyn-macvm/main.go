// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-macvm is the per-VM helper behind macOS VM sandboxes. runnerd
// starts one per macOS VM, in a new session so the VM outlives a runnerd
// restart:
//
//	wardyn-macvm run --dir <run-dir>     run one VM from <run-dir>/run.json
//	wardyn-macvm status --dir <run-dir>  print a running helper's status (JSON)
//	wardyn-macvm prepare --root <dir> --cpus N --memory-mib M
//	                                     build this Mac's macOS base image
//	wardyn-macvm update-tools --root <dir> --cpus N --memory-mib M
//	                                     bring the base up to the shipped tool pins
//	wardyn-macvm edit-base --root <dir> --cpus N --memory-mib M --ledger-entry E
//	                                     open the base in a window for a person to change
//	wardyn-macvm drive-open --root <dir> --cpus N --memory-mib M --runner-id R --ledger-entry E --drive O --drive-label L
//	                                     boot a throwaway guest with one disk drive; stops when stdin ends
//	wardyn-macvm install-base            one install for prepare, in a process of its own (only prepare starts it)
//	wardyn-macvm probe                   say (JSON) whether this Mac and build can run macOS VMs
//	wardyn-macvm ledger-setup <base directory>
//	                                     make the admission ledger exact (the runner package's postinstall, as root)
//	wardyn-macvm device-identity --state-dir <dir> --org-sha256 <hex> --signed-at <time>
//	                                     sign a device-certificate proof with each keychain identity (JSON)
//	wardyn-macvm version
//
// It is the only Wardyn binary that uses Virtualization.framework (and the
// only one signed with its entitlement); runnerd itself stays cgo-free.
package main

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/macvm/stage1"
	"github.com/cjohnstoniv/wardyn/internal/version"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
	"golang.org/x/sys/unix"
	glog "gvisor.dev/gvisor/pkg/log"
)

// deps are what main wires and tests replace.
type deps struct {
	engine func() (macvm.Engine, error)
	host   admission.Host
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	// prepare supplies prepare's first-boot provisioner, prep network and
	// stage 1, which other parts of the build provide; relayLog is the prep
	// network's log.
	prepare func(o *macvm.PrepareOptions, relayLog *slog.Logger) error
	// firstBoot is the provisioning first boot (macvm.NewProvisioner), which
	// probe asks whether this host can run it, and prepare whether its setup
	// by hand could show the guest's window, before it writes anything.
	firstBoot macvm.FirstBooter
	// fstat replaces fstat(2) in the ledger's ownership checks (tests).
	fstat func(fd int, name string) (unix.Stat_t, error)
	// getuid replaces os.Getuid (tests).
	getuid func() int
	// sockFstat replaces fstat(2) in the socket directory checks (tests).
	sockFstat func(fd int, name string) (unix.Stat_t, error)
	// powerSource replaces pmset for a tools update (tests).
	powerSource macvm.PowerSource
	// editScreen replaces the Mac's edit-base window (tests).
	editScreen macvm.WindowScreen
	// identities replaces the System keychain's MDM identities and now the clock, for device-identity (tests).
	identities identitySource
	now        func() time.Time
}

func (d deps) power() macvm.PowerSource {
	if d.powerSource != nil {
		return d.powerSource
	}
	return macvm.PmsetPower{}
}

// main runs the command off the main thread, which macvm.ServeScreens keeps for the guest's window
// during a prepare's setup by hand.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(macvm.ServeScreens(func() int { return run(ctx, os.Args[1:], mainDeps()) }))
}

// mainDeps are the helper's real deps.
func mainDeps() deps {
	return deps{
		engine: platformEngine, host: admission.SystemHost(), stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		prepare: prepareDeps, firstBoot: macvm.NewProvisioner(),
	}
}

func run(ctx context.Context, args []string, d deps) int {
	if len(args) == 0 {
		fmt.Fprintln(d.stderr, "usage: wardyn-macvm run|status|prepare|update-tools|edit-base|drive-open|probe|ledger-setup|device-identity|version [flags]")
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(d.stdout, version.String())
		return 0
	case "run":
		return cmdRun(ctx, args[1:], d)
	case "status":
		return cmdStatus(ctx, args[1:], d)
	case macvm.PrepareCommand:
		return cmdPrepare(ctx, args[1:], d)
	case macvm.UpdateToolsCommand:
		return cmdUpdateTools(ctx, args[1:], d)
	case macvm.EditBaseCommand:
		return cmdEditBase(ctx, args[1:], d)
	case macvm.DriveOpenCommand:
		return cmdDriveOpen(ctx, args[1:], d)
	case macvm.InstallCommand:
		return cmdInstall(ctx, d)
	case "probe":
		return cmdProbe(d)
	case "ledger-setup":
		return cmdLedgerSetup(args[1:], d)
	case "device-identity":
		return cmdDeviceIdentity(args[1:], d)
	}
	fmt.Fprintf(d.stderr, "wardyn-macvm: unknown command %q\n", args[0])
	return 2
}

// cmdLedgerSetup is the runner package postinstall's step, as root: make the
// macOS VM admission ledger under the base directory exact (admission.Setup).
func cmdLedgerSetup(args []string, d deps) int {
	if len(args) != 1 {
		fmt.Fprintln(d.stderr, "usage: wardyn-macvm ledger-setup <base directory>")
		return 2
	}
	uid := os.Getuid
	if d.getuid != nil {
		uid = d.getuid
	}
	if uid() != 0 {
		fmt.Fprintln(d.stderr, "wardyn-macvm ledger-setup: must run as root (the runner package's installer runs it)")
		return 1
	}
	if err := admission.Setup(admission.SetupConfig{Base: args[0], Fstat: d.fstat}); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm ledger-setup: %v\n", err)
		return 1
	}
	return 0
}

// runShim is the run's desktop shim: view only unless the run's base has desktop control, read here so
// the rule holds whatever the gateway in front of the runner lets through. A run the control plane forces
// view only (macvm.RunConfig.DesktopViewOnly) is so whatever its base says; a run.json it cannot read
// forces nothing, and BaseViewOnly then keeps the desktop view only.
func runShim(dir string, pw *macvm.DesktopSecret, log *slog.Logger) *macvm.RFBShim {
	cfg, err := macvm.ReadRunConfig(dir)
	forced := err == nil && cfg.DesktopViewOnly
	return &macvm.RFBShim{Credential: pw.Credential, ViewOnly: forced || macvm.BaseViewOnly(dir), ForceViewOnly: forced, Log: log}
}

func cmdRun(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	dir := fs.String("dir", "", "the run directory runnerd prepared (holds run.json)")
	if fs.Parse(args) != nil || *dir == "" {
		fmt.Fprintln(d.stderr, "wardyn-macvm run: --dir is required")
		return 2
	}
	logf, err := macvm.OpenRotatingLog(filepath.Join(*dir, macvm.HelperLog), macvm.HelperLogMax)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	defer logf.Close()
	log := slog.New(slog.NewJSONHandler(logf, nil))
	eng, err := d.engine()
	if err != nil {
		log.Error("wardyn-macvm: engine", "err", err.Error())
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	// The run's VNC password: runnerd reads it from ctl.sock for the guest agent's Init, and the shim
	// logs in to the guest's Screen Sharing with it.
	pw, err := macvm.NewDesktopSecret()
	if err != nil {
		log.Error("wardyn-macvm: desktop password", "err", err.Error())
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	err = macvm.Run(ctx, macvm.RunOptions{
		Engine: eng, RunDir: *dir, Log: log, SockFstat: d.sockFstat,
		Desktop:         runShim(*dir, pw, log),
		DesktopPassword: pw,
		Claim: func(c macvm.RunConfig) error {
			if c.LedgerEntry == "" || c.RunnerID == "" {
				return errors.New("run.json names no admission entry")
			}
			return claim(c, d)
		},
		Leaked:        func(c macvm.RunConfig) error { return leaked(c, d) },
		HoldIdleSleep: holdIdleSleep,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("wardyn-macvm: run ended", "err", err.Error())
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	return 0
}

// claim records this helper in its admission entry before the VM is built.
// Every macOS VM holds one; callers refuse a missing entry in their own words.
func claim(c macvm.RunConfig, d deps) error {
	l, start, err := openRunLedger(c, d)
	if err != nil {
		return err
	}
	_, err = l.ClaimHelper(c.LedgerEntry, os.Getpid(), start)
	return err
}

// leaked records the framework slot a refused start left behind (the VM limit, code 6, while the ledger
// counts fewer VMs than the cap). The refused run's own entry, still counted, is left out of that check.
func leaked(c macvm.RunConfig, d deps) error {
	l, start, err := openRunLedger(c, d)
	if err != nil {
		return err
	}
	_, err = l.AddLeaked(c.LedgerEntry, os.Getpid(), start)
	return err
}

// openRunLedger opens the run's ledger as this runner's helper, and reads this process's start time.
func openRunLedger(c macvm.RunConfig, d deps) (*admission.Ledger, int64, error) {
	dir := c.LedgerDir
	if dir == "" {
		dir = admission.DefaultDir
	}
	l, err := admission.Open(admission.Config{Dir: dir, UID: os.Getuid(), RunnerID: c.RunnerID, Host: d.host, Fstat: d.fstat})
	if err != nil {
		return nil, 0, err
	}
	start, err := admission.Self(d.host, os.Getpid())
	if err != nil {
		return nil, 0, err
	}
	return l, start, nil
}

// holdIdleSleep holds an idle-sleep assertion while the VM runs (macOS only).
func holdIdleSleep(pid int) func() {
	if runtime.GOOS != "darwin" {
		return func() {}
	}
	argv := macvm.IdleSleepCommand(pid)
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		return func() {}
	}
	return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }
}

func cmdStatus(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	dir := fs.String("dir", "", "the run directory")
	if fs.Parse(args) != nil || *dir == "" {
		fmt.Fprintln(d.stderr, "wardyn-macvm status: --dir is required")
		return 2
	}
	cfg, err := macvm.ReadRunConfig(*dir)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	sock, err := macvm.RunSockDir(cfg, d.sockFstat)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	cc, err := macvm.DialControl(ctx, filepath.Join(sock, macvm.ControlSock))
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	defer cc.Close()
	st, err := cc.Status(ctx)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(d.stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(st)
	return 0
}

// jobFlags are the flags prepare, update-tools, edit-base and drive-open share.
type jobFlags struct {
	root, runner, entry, ledgerDir, sockRoot *string
	slot, cpus                               *int
	memMiB                                   *uint64
	baseFile, inspCA                         *string
}

func newJobFlags(fs *flag.FlagSet) jobFlags {
	return jobFlags{
		root:      fs.String(macvm.FlagRoot, "", "the macos-vm.noindex directory (default: the user's)"),
		slot:      fs.Int(macvm.FlagSlot, 0, "the base slot"),
		cpus:      fs.Int(macvm.FlagCPUs, 0, "the runner's per-run CPU limit (never raised)"),
		memMiB:    fs.Uint64(macvm.FlagMemoryMiB, 0, "the runner's per-run memory limit in MiB (never raised)"),
		runner:    fs.String(macvm.FlagRunnerID, "", "the runner whose admission entry this job holds"),
		entry:     fs.String(macvm.FlagLedgerEntry, "", "the admission entry runnerd took for this job"),
		ledgerDir: fs.String(macvm.FlagLedgerDir, "", "the admission ledger directory (default: the package's)"),
		sockRoot:  fs.String(macvm.FlagSockRoot, "", "the socket root (default: the package's)"),
		baseFile:  fs.String(macvm.FlagBaseFile, "", "the install list stage 2 installs into the base as admin (the runner setting macos_vm_base_file)"),
		inspCA:    fs.String(macvm.FlagInspectionCA, "", "this Mac's inspection CA certificate, which stage 2 adds to the install list (the runner setting macos_vm_inspection_ca)"),
	}
}

// parse parses args and fills the default root; it prints the usage error
// and returns its exit code, or 0.
func (j jobFlags) parse(fs *flag.FlagSet, args []string, d deps) int {
	if fs.Parse(args) != nil || *j.cpus <= 0 || *j.memMiB == 0 {
		fmt.Fprintf(d.stderr, "wardyn-macvm %s: --%s and --%s are required\n", fs.Name(), macvm.FlagCPUs, macvm.FlagMemoryMiB)
		return 2
	}
	if *j.root == "" {
		r, err := macvm.DefaultRoot()
		if err != nil {
			fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
			return 1
		}
		*j.root = r
	}
	return 0
}

// admit is the job's Admit: runnerd took the entry; the helper claims it
// before any VM exists, and runnerd releases it after verified destruction.
func (j jobFlags) admit(name string, d deps) func(context.Context) (func(), error) {
	return func(context.Context) (func(), error) {
		if *j.runner == "" || *j.entry == "" {
			return nil, fmt.Errorf("%s needs --%s and --%s: runnerd takes the admission entry before it starts %s", name, macvm.FlagRunnerID, macvm.FlagLedgerEntry, name)
		}
		err := claim(macvm.RunConfig{RunnerID: *j.runner, LedgerEntry: *j.entry, LedgerDir: *j.ledgerDir}, d)
		return func() {}, err
	}
}

// leaked is the hook that records the framework slot a refused VM start of this job left behind.
func (j jobFlags) leaked(d deps) func() error {
	return func() error {
		return leaked(macvm.RunConfig{RunnerID: *j.runner, LedgerEntry: *j.entry, LedgerDir: *j.ledgerDir}, d)
	}
}

// stage2Agent is what a stage-2 boot needs of this helper, checked before the job's root is written: the
// ledger entry its socket directory is named by, and the wardyn-guest-agent beside the helper.
func (j jobFlags) stage2Agent() (string, error) {
	if *j.entry == "" {
		return "", fmt.Errorf("a stage-2 boot needs --%s: its socket directory is named by the entry", macvm.FlagLedgerEntry)
	}
	agent, err := guestAgentPath()
	if err != nil {
		return "", err
	}
	// Refused before anything boots: an update that cannot install
	// the agent would leave the base drifted, and every start would boot it.
	if _, err := os.Stat(agent); err != nil {
		return "", fmt.Errorf("stage 2 needs the wardyn-guest-agent beside this helper: %w", err)
	}
	return agent, nil
}

// stage2 is the job's stage 2: the shipped pins, applied over a stage-2 boot
// whose ctl.sock (JobControlSock) takes runnerd's net_fd. agent is stage2Agent's.
func (j jobFlags) stage2(eng macvm.Engine, d deps, relayLog *slog.Logger, agent string) (*macvm.ToolsStage, error) {
	t, err := macvm.ShippedTooling()
	if err != nil {
		return nil, err
	}
	var items macvm.BaseList
	if *j.baseFile != "" {
		if items, err = macvm.LoadBaseList(*j.baseFile); err != nil {
			return nil, err
		}
	}
	if *j.inspCA != "" {
		if items, err = macvm.WithInspectionCA(items, *j.inspCA); err != nil {
			return nil, err
		}
	}
	boot := macvm.Stage2BootConfig{Engine: eng, SockRoot: *j.sockRoot, SockKey: macvm.JobSockKey(*j.entry), SockFstat: d.sockFstat,
		Leaked: j.leaked(d), Log: relayLog}
	// Stage 2's warnings (a harness withheld, the agent signed ad hoc and how to recover) go to the job's
	// log, as the command's own do, not nowhere.
	log := slog.New(slog.NewTextHandler(d.stderr, nil))
	return &macvm.ToolsStage{Boot: boot.ToolsBoot(), ToolsOptions: macvm.ToolsOptions{
		Log:     log,
		Tooling: t, Cache: filepath.Join(macvm.Layout{Root: *j.root}.CacheDir(), "tools"),
		// Stage 2 replaces the guest agent where stage 1 installed it, with
		// the build beside this helper (§3.4, guest agent drift).
		Agent: &macvm.AgentPin{Version: version.String(), Path: agent, Dest: guestagent.MacAgentBinaryPath},
		// Signed with this Mac's identity first, so the agent keeps Full Disk Access through updates.
		Signer: &macvm.HostAgentSigner{Dir: macvm.Layout{Root: *j.root}.AgentSigningDir(), Log: log},
		Items:  items,
	}}, nil
}

func cmdPrepare(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet(macvm.PrepareCommand, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	j := newJobFlags(fs)
	keep := fs.Bool(macvm.FlagKeepIPSW, false, "keep the downloaded restore image")
	ipsw := fs.String(macvm.FlagIPSW, "", "build from this restore image (.ipsw) instead of downloading Apple's; needs --sha256. Ignored when a base is ready, unless --reprepare; with --reprepare it builds the new base from this file")
	ipswURL := fs.String(macvm.FlagIPSWURL, "", "download the restore image from this HTTPS mirror (it must answer HTTP Range requests) instead of Apple's; needs --sha256, and Apple's image is never the fallback")
	wantSHA := fs.String(macvm.FlagSHA256, "", "the SHA-256 (64 hex digits) the --ipsw file or the --ipsw-url image must have, from a source you trust; checked before anything uses it")
	reprepare := fs.Bool(macvm.FlagReprepare, false, "build a new base even when one is ready (a newer restore image), and swap it in")
	byHand := fs.Duration("setup-by-hand-wait", macvm.DefaultSetupByHandWait, "how long to wait for macOS's setup by hand (0: stop instead)")
	if code := j.parse(fs, args, d); code != 0 {
		return code
	}
	if _, err := macvm.CheckImageFlags(*ipsw, *ipswURL, *wantSHA); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 2
	}
	// A setup by hand this process could not show stops before anything is written, the relay log under
	// root included. d.firstBoot is the same provisioner prepareDeps wires; Prepare checks again.
	if d.firstBoot != nil {
		if err := macvm.SetupByHandReady(d.firstBoot, *byHand); err != nil {
			fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
			return 1
		}
	}
	var agent string
	if *j.entry != "" {
		var err error
		if agent, err = j.stage2Agent(); err != nil {
			fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
			return 1
		}
	}
	relayLog, closeLog, err := openRelayLog(*j.root)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	defer closeLog()
	eng, err := d.engine()
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	enc := json.NewEncoder(d.stdout)
	o := macvm.PrepareOptions{
		Engine: eng, Layout: macvm.Layout{Root: *j.root}, Slot: *j.slot, Power: d.power(),
		CPUs: *j.cpus, MemoryMiB: *j.memMiB, KeepIPSW: *keep, IPSW: *ipsw, IPSWURL: *ipswURL, IPSWSHA256: *wantSHA, Reprepare: *reprepare, HelperVersion: version.String(),
		SetupByHandWait: *byHand,
		Progress:        func(ev macvm.PrepareEvent) { _ = enc.Encode(ev) },
		Admit:           j.admit(macvm.PrepareCommand, d),
		Leaked:          j.leaked(d),
	}
	if *j.entry != "" {
		st, err := j.stage2(eng, d, relayLog, agent)
		if err != nil {
			fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
			return 1
		}
		o.Stage2 = st
	}
	// The install runs in a helper process of its own, whose exit releases
	// the installer's VM and its aux storage before the first boot.
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	o.InstallProcess = []string{exe, macvm.InstallCommand}
	if err := d.prepare(&o, relayLog); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	if _, err := macvm.Prepare(ctx, o); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	return 0
}

// cmdInstall is `wardyn-macvm install-base`, which only prepare starts: one
// install in a process of its own (macvm.RunInstall), its request on stdin and
// its progress on stdout.
func cmdInstall(ctx context.Context, d deps) int {
	eng, err := d.engine()
	if err != nil {
		fmt.Fprintln(d.stderr, err)
		return 1
	}
	if err := macvm.RunInstall(ctx, eng, d.stdin, d.stdout); err != nil {
		fmt.Fprintln(d.stderr, err)
		return macvm.InstallExit(err)
	}
	return 0
}

// cmdUpdateTools is `wardyn-macvm update-tools`, which runnerd starts under
// a tools_update ledger entry: macvm.UpdateTools with the shipped pins, its
// stage 2 on a stage-2 boot that takes runnerd's net_fd.
func cmdUpdateTools(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet(macvm.UpdateToolsCommand, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	j := newJobFlags(fs)
	force := fs.Bool(macvm.FlagForce, false, "update even when the base looks current, and retry every withheld harness")
	kept := fs.String(macvm.FlagKept, "", "update the kept machine in this folder instead of the base")
	variant := fs.String(macvm.FlagVariant, "", "derive this macOS base from Standard instead, with --"+macvm.FlagBaseFile+" its own install list")
	if code := j.parse(fs, args, d); code != 0 {
		return code
	}
	if *kept != "" && *variant != "" {
		fmt.Fprintf(d.stderr, "wardyn-macvm %s: --%s and --%s cannot be used together\n", fs.Name(), macvm.FlagKept, macvm.FlagVariant)
		return 2
	}
	if *variant != "" && !macvm.ValidBaseName(*variant) {
		fmt.Fprintf(d.stderr, "wardyn-macvm %s: --%s %q is not a macOS base name\n", fs.Name(), macvm.FlagVariant, *variant)
		return 2
	}
	agent, err := j.stage2Agent()
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	relayLog, closeLog, err := openRelayLog(*j.root)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	defer closeLog()
	eng, err := d.engine()
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	st, err := j.stage2(eng, d, relayLog, agent)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	// A derived base's list holds no profile item, as runnerd's LoadBaseVariants refuses: nothing would remove it.
	if *variant != "" {
		if i := slices.IndexFunc(st.Items.Items, func(it macvm.BaseItem) bool { return it.Kind == macvm.ItemKindProfile }); i >= 0 {
			fmt.Fprintf(d.stderr, "wardyn-macvm %s: --%s %s: item %q is a profile, which only Standard's list can hold\n", fs.Name(), macvm.FlagVariant, *variant, st.Items.Items[i].Name)
			return 2
		}
	}
	enc := json.NewEncoder(d.stdout)
	o := macvm.UpdateOptions{
		Engine: eng, Layout: macvm.Layout{Root: *j.root}, Slot: *j.slot, KeptDir: *kept, Power: d.power(), Admit: j.admit(macvm.UpdateToolsCommand, d),
		Stage: st, Tooling: st.Tooling, AgentVersion: version.String(), ItemsDigest: st.Items.Digest(), Force: *force, CLTRetry: os.Getenv(macvm.EnvCLTRetry) == "1", CPUs: *j.cpus, MemoryMiB: *j.memMiB, HelperVersion: version.String(),
		Progress: func(ev macvm.PrepareEvent) { _ = enc.Encode(ev) },
		// The staging-cleanup warning goes to the job's log (runnerd's tools-update.log), not nowhere.
		Log: slog.New(slog.NewTextHandler(d.stderr, nil)),
	}
	update := macvm.UpdateTools
	if *variant != "" {
		update = func(ctx context.Context, o macvm.UpdateOptions) (macvm.Manifest, bool, error) {
			return macvm.DeriveBase(ctx, o, *variant)
		}
	}
	if _, _, err := update(ctx, o); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	return 0
}

// cmdEditBase is `wardyn-macvm edit-base`, which `wardyn-runnerd macos-vm edit-base` starts under an
// edit_base ledger entry: macvm.EditBase, its two headless guest-agent boots on stage-2 boots whose network
// this helper hands them itself (silentNet), and its window on a third stage-2 boot on prepare's prep
// network. The person's lines go to stdout; an error, a refusal or a discard is the last stderr line.
func cmdEditBase(ctx context.Context, args []string, d deps) int {
	fs := flag.NewFlagSet(macvm.EditBaseCommand, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	j := newJobFlags(fs)
	if code := j.parse(fs, args, d); code != 0 {
		return code
	}
	if *j.entry == "" {
		fmt.Fprintf(d.stderr, "wardyn-macvm: edit-base needs --%s: runnerd takes the admission entry before it starts edit-base\n", macvm.FlagLedgerEntry)
		return 2
	}
	relayLog, closeLog, err := openRelayLog(*j.root)
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	defer closeLog()
	eng, err := d.engine()
	if err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	boot := macvm.Stage2BootConfig{Engine: eng, SockRoot: *j.sockRoot, SockKey: macvm.JobSockKey(*j.entry), SockFstat: d.sockFstat,
		Leaked: j.leaked(d), Log: relayLog}
	o := macvm.EditOptions{
		Engine: eng, Layout: macvm.Layout{Root: *j.root}, Slot: *j.slot, Admit: j.admit(macvm.EditBaseCommand, d),
		Guest:      silentNet(boot.ToolsBoot(), macvm.JobControlSock(*j.sockRoot, *j.entry)),
		WindowBoot: boot.WindowBoot(), PrepNet: func() (macvm.PrepNetwork, error) { return newPrepNet(relayLog) }, Screen: d.editScreen,
		CPUs: *j.cpus, MemoryMiB: *j.memMiB, Out: d.stdout, Log: slog.New(slog.NewTextHandler(d.stderr, nil)),
	}
	if *j.baseFile != "" {
		// A list that cannot be read stages no profile again: the edit offers none, and they stay staged.
		if o.Items, err = macvm.LoadBaseList(*j.baseFile); err != nil {
			o.Log.Warn("wardyn-macvm: edit-base offers no staged profile: the install list could not be read", "err", err.Error())
		}
	}
	if *j.inspCA != "" {
		// edit-base prints this Mac's CA's subject beside its fingerprint when the base does not trust it yet.
		if l, caErr := macvm.WithInspectionCA(o.Items, *j.inspCA); caErr != nil {
			o.Log.Warn("wardyn-macvm: edit-base prints no subject for this Mac's inspection CA: its certificate could not be read", "err", caErr.Error())
		} else {
			o.Items = l
		}
	}
	if _, err := macvm.EditBase(ctx, o); err != nil {
		fmt.Fprintf(d.stderr, "wardyn-macvm: %v\n", err)
		return 1
	}
	return 0
}

// silentNet gives boot's stage-2 boots their network itself: one end of a stream socket pair that carries
// nothing, sent to the boot's ctl.sock as net_fd, as runnerd sends a prepare's. Nothing in an edit
// downloads, so its guest-agent boots reach nothing, and edit-base needs no runnerd network for them.
func silentNet(boot macvm.ToolsBoot, sock string) macvm.ToolsBoot {
	return func(ctx context.Context, spec macvm.MachineSpec) (macvm.ToolsGuest, func(context.Context) error, error) {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("wardyn-macvm: socketpair: %w", err)
		}
		unix.CloseOnExec(fds[0])
		unix.CloseOnExec(fds[1])
		attach, peer := os.NewFile(uintptr(fds[0]), "edit-net"), os.NewFile(uintptr(fds[1]), "edit-net-peer")
		sctx, cancel := context.WithCancel(ctx)
		sent := make(chan struct{})
		go func() { defer close(sent); defer attach.Close(); sendNet(sctx, sock, attach) }()
		g, stop, err := boot(ctx, spec)
		cancel()
		<-sent
		if err != nil {
			_ = peer.Close()
			return nil, nil, err
		}
		return g, func(c context.Context) error { defer peer.Close(); return stop(c) }, nil
	}
}

// sendNet sends f to the stage-2 boot listening on sock, once it listens, until ctx ends.
func sendNet(ctx context.Context, sock string, f *os.File) {
	for {
		if cc, err := macvm.DialControl(ctx, sock); err == nil {
			_ = cc.SendNetFD(ctx, f)
			_ = cc.Close()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// prepareDeps wires prepare's first-boot provisioner (macvm.NewProvisioner),
// prep network (internal/vmnet) and stage 1. Stage 1 installs the
// wardyn-guest-agent that sits beside this helper. Where this build or host
// cannot boot a first boot at all, prepare is refused with the provisioner's
// reason; a host with no guest provisioning prepares with setup by hand.
func prepareDeps(o *macvm.PrepareOptions, relayLog *slog.Logger) error {
	if o.FirstBoot == nil {
		o.FirstBoot = macvm.NewProvisioner()
	}
	if o.PrepNet == nil {
		o.PrepNet = func() (macvm.PrepNetwork, error) { return newPrepNet(relayLog) }
	}
	if o.Bootstrap == nil {
		agent, err := guestAgentPath()
		if err != nil {
			return err
		}
		o.Bootstrap = stage1.New(stage1.Config{AgentPath: agent, AgentVersion: version.String()})
	}
	if err := o.FirstBoot.Supported(); err != nil && !errors.Is(err, macvm.ErrNoProvisioning) {
		return fmt.Errorf("%w; prepare is not available", err)
	}
	return nil
}

// openRelayLog opens the in-helper relays' log, prep-relay.log in root
// (macvm.PrepRelayLogFile), never stderr: runnerd reads prepare.log's last
// line, which the helper's stdout and stderr fill, as progress.
func openRelayLog(root string) (*slog.Logger, func(), error) {
	// The root's parents are made 0700, as the base dir's are.
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil, fmt.Errorf("the prep relay's log: %w", err)
	}
	f, err := macvm.OpenRotatingLog(macvm.Layout{Root: root}.PrepRelayLog(), macvm.HelperLogMax)
	if err != nil {
		return nil, nil, fmt.Errorf("the prep relay's log: %w", err)
	}
	// gVisor's netstack logs to stderr by default; send it here too.
	glog.SetTarget(glog.JSONEmitter{Writer: &glog.Writer{Next: f}})
	return slog.New(slog.NewJSONHandler(f, nil)), func() {
		// A netstack line after the close is dropped, not written to the closed file.
		glog.SetTarget(glog.JSONEmitter{Writer: &glog.Writer{Next: io.Discard}})
		_ = f.Close()
	}, nil
}

// guestAgentPath is the darwin/arm64 wardyn-guest-agent beside this helper:
// stage 1 installs it, and stage 2 replaces the guest's copy with it.
func guestAgentPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("this helper's own path: %w", err)
	}
	return filepath.Join(filepath.Dir(self), "wardyn-guest-agent"), nil
}

// probeReport is what probe prints.
type probeReport struct {
	Supported     bool   `json:"supported"`
	GOOS          string `json:"goos"`
	GOARCH        string `json:"goarch"`
	Cgo           bool   `json:"cgo"`
	VZ            bool   `json:"vz"` // the Virtualization-framework engine is linked
	HelperVersion string `json:"helper_version"`
	Host          string `json:"host"`         // "ok" or why this Mac cannot
	Provisioning  string `json:"provisioning"` // "ok" or why first boot cannot provision (then: setup by hand)
	// GuestAgent is the wardyn-guest-agent beside this helper, which stage 1
	// installs: "ok", "missing", or "mismatch" (another build than this
	// helper's). It does not change Supported.
	GuestAgent string `json:"guest_agent"`
	// Thermal is the Mac's thermal state (nominal, fair, serious, critical;
	// at serious and above no new VM starts), when the engine can read it.
	Thermal string `json:"thermal,omitempty"`
	// Reason says, as a code, why first boot cannot provision, when the Virtualization framework itself
	// answered: no_virtualization, or no_provisioning (still supported: the base is set up by hand).
	// Absent for a build without the framework (the stub's answer).
	Reason string `json:"reason,omitempty"`
}

// Probe reasons.
const (
	probeNoVirtualization = "no_virtualization"
	probeNoProvisioning   = "no_provisioning"
)

// cmdProbe prints whether this Mac and this build can run macOS VMs, and
// exits 0 only when they can. A Mac without guest provisioning can: its
// prepare asks for setup by hand.
func cmdProbe(d deps) int {
	r := probeReport{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Cgo: cgoEnabled, VZ: vzLinked, HelperVersion: version.String(), GuestAgent: guestAgentState()}
	var hostErr error
	if eng, err := d.engine(); err != nil {
		hostErr = err
	} else {
		hostErr = eng.HostCheck()
		r.Thermal = eng.ThermalState().String()
	}
	provErr := errors.New("this build has no guest provisioning")
	if d.firstBoot != nil {
		provErr = d.firstBoot.Supported()
	}
	r.Host, r.Provisioning = okOr(hostErr), okOr(provErr)
	if provErr != nil && d.firstBoot != nil && !errors.Is(provErr, macvm.ErrProvisionUnsupported) {
		r.Reason = probeNoProvisioning
		if errors.Is(provErr, macvm.ErrNoVirtualization) {
			r.Reason = probeNoVirtualization
		}
	}
	r.Supported = hostErr == nil && (provErr == nil || errors.Is(provErr, macvm.ErrNoProvisioning))
	enc := json.NewEncoder(d.stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(r)
	if !r.Supported {
		return 1
	}
	return 0
}

// guestAgentState is probe's guest_agent: whether the agent beside this
// helper is there, executable, and the same build (buildID) as the helper.
func guestAgentState() string {
	p, err := guestAgentPath()
	if err != nil {
		return "missing"
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return "missing"
	}
	agent, err := buildinfo.ReadFile(p)
	self, ok := debug.ReadBuildInfo()
	if err != nil || !ok || buildID(agent) != buildID(self) {
		return "mismatch"
	}
	return "ok"
}

// buildID is what version.String reads of a build, which the agent's binary
// carries too: module version, commit, a dirty tree, and the release stamp.
func buildID(bi *debug.BuildInfo) string {
	id := []string{bi.Main.Version}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision", "vcs.modified":
			id = append(id, s.Key+"="+s.Value)
		case "-ldflags":
			id = append(id, fmt.Sprintf("release=%t", strings.Contains(s.Value, "internal/version.releaseBuild=true")))
		}
	}
	return strings.Join(id, ";")
}

func okOr(err error) string {
	if err != nil {
		return err.Error()
	}
	return "ok"
}
