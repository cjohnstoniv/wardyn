// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"github.com/cjohnstoniv/wardyn/internal/agentpolicy"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/macvm/admission"
	"github.com/cjohnstoniv/wardyn/internal/macvm/macvmtest"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// The macOS VM tests drive the driver against the helper's real run loop (macvm.Run) on the fake
// Virtualization engine, in this process, with a fake host process table, a ledger directory two
// simulated logins share, the fake Docker engine (whose relay attach is a real socket) and a guest
// agent answering on the fake machine's vsock.

const macHelperPID = 4242

type macTestHost struct {
	mu    sync.Mutex
	procs map[int]admission.Proc
	// freeDisk is the volume's free space; zero is 500 GiB.
	freeDisk int64
	// onProcesses runs once, at the next process-table read (the next ledger operation).
	onProcesses func()
	// pinned is the pids gone leaves in the table: a helper that outlives its kill.
	pinned map[int]bool
}

func (h *macTestHost) BootTime() (int64, error)              { return 1, nil }
func (h *macTestHost) MemoryBytes() (uint64, error)          { return 64 << 30, nil }
func (h *macTestHost) AvailableMemoryBytes() (uint64, error) { return 48 << 30, nil }
func (h *macTestHost) FreeDiskBytes(string) (int64, error)   { return cmp.Or(h.freeDisk, 500<<30), nil }
func (h *macTestHost) Processes() ([]admission.Proc, error) {
	h.mu.Lock()
	fn := h.onProcesses
	h.onProcesses = nil
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]admission.Proc, 0, len(h.procs))
	for _, p := range h.procs {
		out = append(out, p)
	}
	return out, nil
}
func (h *macTestHost) set(p admission.Proc) { h.mu.Lock(); h.procs[p.PID] = p; h.mu.Unlock() }
func (h *macTestHost) gone(pid int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.pinned[pid] {
		delete(h.procs, pid)
	}
}

// macDocker is the fake engine with the relay's attach a real stream socket, as the engine's is.
type macDocker struct {
	*fakeDocker
	mu    sync.Mutex
	relay []net.Conn // the relay's ends, held open as the relay would
}

func (m *macDocker) ContainerAttach(ctx context.Context, id string, opts client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	m.fakeDocker.mu.Lock()
	c := m.fakeDocker.containers[id]
	m.fakeDocker.mu.Unlock()
	if c == nil || !strings.HasPrefix(c.name, "wardyn-vmnet-") { // a run's relay, or a base job's (StartMacPrepNet)
		return m.fakeDocker.ContainerAttach(ctx, id, opts)
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return client.ContainerAttachResult{}, err
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "attach")
		defer f.Close()
		c, _ := net.FileConn(f)
		return c
	}
	engineSide, relaySide := conn(fds[0]), conn(fds[1])
	m.mu.Lock()
	m.relay = append(m.relay, relaySide)
	m.mu.Unlock()
	return client.ContainerAttachResult{HijackedResponse: client.NewHijackedResponse(engineSide, "application/vnd.docker.raw-stream")}, nil
}

type macRig struct {
	f      *macDocker
	d      *Driver
	c      *MacVMConfig
	host   *macTestHost
	eng    *macvmtest.Engine
	ledger string
	mu     sync.Mutex
	owners map[string]int
	init   *guestagent.Init
	// secret is the run's desktop password the helper serves on ctl.sock (nil: none); setPassword is
	// whether the guest says it set it.
	secret      *macvm.DesktopSecret
	setPassword bool
	// desktop is the helper's shim (nil: none, which is also what a helper that predates the report says).
	desktop macvm.DesktopShim
	// oldAgent makes the guest agent answer Ready as one that predates the trust directory.
	oldAgent bool
	runs     sync.WaitGroup
	stop     context.CancelFunc
}

func newMacRig(t *testing.T) *macRig {
	t.Helper()
	root, err := os.MkdirTemp("", "mvt") // short: unix socket paths are bounded
	if err != nil {
		t.Fatal(err)
	}
	ledgerDir := filepath.Join(root, "ledger")
	if err := os.Mkdir(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(ledgerDir, os.ModeSticky|0o777)
	if err := os.WriteFile(filepath.Join(root, "admission.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := &macRig{f: &macDocker{fakeDocker: newFakeDocker()}, host: &macTestHost{procs: map[int]admission.Proc{}}, eng: &macvmtest.Engine{},
		ledger: ledgerDir, owners: map[string]int{}, setPassword: true}
	r.host.set(admission.Proc{PID: os.Getpid(), UID: 501, Start: 1, Name: "wardyn-runnerd"})
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	t.Cleanup(func() {
		cancel()
		r.runs.Wait()
		r.f.mu.Lock()
		for _, c := range r.f.relay {
			_ = c.Close()
		}
		r.f.mu.Unlock()
		_ = os.RemoveAll(root)
	})
	r.d = newWithClient(r.f, Config{ProxyImage: "wardyn-proxy:dev"})
	layout := macvm.Layout{Root: filepath.Join(root, "vm")}
	makeMacBase(t, layout)
	r.c = &MacVMConfig{Layout: layout, Helper: "/nonexistent/wardyn-macvm", Identity: macvm.IdentityFresh, Ledger: r.open(t, 501, "runner-a"),
		Host: r.host, RunnerID: "runner-a", HostOS: "macOS 26.1 (25B78)", BootTimeout: 20 * time.Second,
		SockRoot: macvmtest.SockRoot(t), ToolsDialFile: filepath.Join(layout.Root, "run-tools-dial"), sockFstat: macvmtest.SockFstat}
	r.c.sweepSock = sweepSockForTest
	r.c.spawn = func(dir string) error { r.helper(ctx, dir); return nil }
	r.c.signal = func(int, unix.Signal) error { cancel(); return nil }
	if r.secret, err = macvm.NewDesktopSecret(); err != nil {
		t.Fatal(err)
	}
	if err := r.d.EnableMacVM(r.c); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *macRig) owner(fi os.FileInfo) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u, ok := r.owners[fi.Name()]; ok {
		return u
	}
	return 501
}

func (r *macRig) open(t *testing.T, uid int, runnerID string) *admission.Ledger {
	t.Helper()
	l, err := admission.Open(admission.Config{Dir: r.ledger, UID: uid, RunnerID: runnerID, Host: r.host, DockerMemoryBytes: 8 << 30, Volume: r.ledger, FileOwner: r.owner,
		Fstat: func(fd int, _ string) (unix.Stat_t, error) { // the package's install: every directory is root's
			var st unix.Stat_t
			err := unix.Fstat(fd, &st)
			st.Uid, st.Gid = 0, 0
			return st, err
		}})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// helper runs the helper's run loop for dir as wardyn-macvm would: it claims its entry first, and is
// in the process table until it returns. Its guest agent answers on the fake machine.
func (r *macRig) helper(ctx context.Context, dir string) {
	r.runs.Add(2)
	r.host.set(admission.Proc{PID: macHelperPID, UID: 501, Start: 7, Name: admission.HelperProcess})
	go func() {
		defer r.runs.Done()
		defer r.host.gone(macHelperPID)
		_ = macvm.Run(ctx, macvm.RunOptions{Engine: r.eng, RunDir: dir, NetWait: 10 * time.Second, Desktop: r.desktop, DesktopPassword: r.secret, SockFstat: macvmtest.SockFstat, Claim: func(cfg macvm.RunConfig) error {
			_, err := r.c.Ledger.ClaimHelper(cfg.LedgerEntry, macHelperPID, 7)
			return err
		}})
	}()
	go func() {
		defer r.runs.Done()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /v1/ready", func(w http.ResponseWriter, _ *http.Request) {
			r.mu.Lock()
			old := r.oldAgent
			r.mu.Unlock()
			_ = json.NewEncoder(w).Encode(guestagent.Ready{Version: "test", TrustDir: !old})
		})
		mux.HandleFunc("POST /v1/init", func(w http.ResponseWriter, req *http.Request) {
			var in guestagent.Init
			_ = json.NewDecoder(req.Body).Decode(&in)
			r.mu.Lock()
			r.init = &in
			res := guestagent.InitResult{}
			// As the guest agent does: a run with no sign-ins kept gets its desktop disabled, so no
			// password is set.
			if in.DesktopPassword != "" || in.SignInsOff {
				set := r.setPassword && !in.SignInsOff
				res.DesktopPasswordSet = &set
			}
			r.mu.Unlock()
			_ = json.NewEncoder(w).Encode(res)
		})
		mux.HandleFunc("GET /v1/dial/tools", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(guestagent.ToolsDial{Class: guestagent.DialRefused, Error: "connection refused", Dials: 1})
		})
		_ = guestagent.ServeVsock(ctx, func(context.Context) (net.Conn, error) {
			ms := r.eng.Machines()
			if len(ms) == 0 {
				return nil, net.ErrClosed
			}
			return ms[len(ms)-1].DialAgent(macvm.AgentPort)
		}, mux)
	}()
}

func makeMacBase(t *testing.T, l macvm.Layout) {
	t.Helper()
	base := l.BaseDir(0)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{macvm.DiskFile: "base-disk", macvm.AuxFile: "base-aux", macvm.MachineIDFile: "base-machine-id", macvm.PairKeyFile: "wardyn-test-pair-key-0123456789!"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMacManifest(t, l, "control")
}

// writeMacManifest writes the base's manifest with the given desktop, stamped when it was prepared as
// every prepare stamps it (a kept machine's record names that time as its base's).
func writeMacManifest(t *testing.T, l macvm.Layout, desktop string) {
	t.Helper()
	m := `{"format":2,"state":"ready","created_at":"` + time.Now().Add(-24*time.Hour).UTC().Format(time.RFC3339) + `","guest_os":"macOS 26.1","min_cpus":2,"min_memory_mib":4096,"hardware_model":"aHc=","desktop":"` + desktop + `","harnesses":["claude-code"]}`
	if err := os.WriteFile(filepath.Join(l.BaseDir(0), macvm.ManifestFile), []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
}

func macSpec() runner.SandboxSpec {
	s := testSpec()
	s.MachineKind = types.MachineMacOSVM
	s.Resources = runner.Resources{CPUMillis: 4000, MemoryMiB: 8192}
	s.ProxyConfig.MITMCACertPEM = "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----"
	s.Env["WARDYN_HARNESSES"] = "claude-code"
	runner.SetSandboxCATrustVars(s.Env, false) // as the dispatcher fills them, with the Linux paths
	return s
}

// The macOS relay's argv for a run that sets no proxy URL override, byte for byte, and with one: the
// relay follows the name the guest's proxy variables carry.
func TestMacVMRelayArgvDefaultAndOverride(t *testing.T) {
	for name, c := range map[string]struct {
		url  string
		want []string
	}{
		"default":  {"", []string{"-stdio", "-proxy", "wardyn-proxy:3128"}},
		"override": {"http://relay-proxy.internal:3128", []string{"-stdio", "-proxy", "relay-proxy.internal:3128"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMacRig(t)
			spec := macSpec()
			if c.url != "" {
				spec.Env["WARDYN_PROXY_URL"] = c.url
			}
			if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			r.f.fakeDocker.mu.Lock()
			relay := r.f.fakeDocker.containers[vmnetName(spec.RunID)]
			r.f.fakeDocker.mu.Unlock()
			if relay == nil || !slices.Equal([]string(relay.cfg.Cmd), c.want) {
				t.Fatalf("relay = %+v, want argv %q", relay, c.want)
			}
		})
	}
}

// A macOS VM run that named CC1 is the CC3 sandbox, and every object its create makes (helper, relay, proxy and
// network) says so.
func TestMacVMCreate_ObjectsCarryTheEnforcedClass(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	if spec.ConfinementClass != types.CC1 {
		t.Fatalf("the fixture names %s, want CC1", spec.ConfinementClass)
	}
	if sb, err := r.d.CreateSandbox(context.Background(), spec); err != nil || sb.EnforcedClass != types.CC3 {
		t.Fatalf("CreateSandbox = %+v, %v; want CC3", sb, err)
	}
	requireClassLabel(t, r.f.fakeDocker, types.CC3)
}

// A macOS VM run: the ledger entry is taken before the helper starts, the relay is the guest's network
// (attached before its start and handed over before the VM starts), the guest agent gets the sandbox
// with the run's CA at its own path and none of the Linux CA paths, and the teardown releases the entry
// only after the helper has gone and the run directory is deleted.
func TestMacVMCreateAndTeardown(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Machine == nil || sb.Machine.Accelerator != types.MacVMAccelerator || sb.Machine.GuestOS != "macOS 26.1" || sb.EnforcedClass != types.CC3 {
		t.Fatalf("sandbox %+v machine %+v", sb, sb.Machine)
	}
	counted, err := r.c.Ledger.Counted()
	if err != nil || len(counted) != 1 || counted[0].HelperPID != macHelperPID || counted[0].RunID != spec.RunID.String() || counted[0].State != admission.StateRunning {
		t.Fatalf("ledger %+v %v", counted, err)
	}
	if ms := r.eng.Machines(); len(ms) != 1 || ms[0].Plan.CPUs != 4 || ms[0].Plan.MemoryBytes != 8<<30 {
		t.Fatalf("machines %+v", ms)
	}
	r.f.fakeDocker.mu.Lock()
	var relay *createdContainer
	for _, c := range r.f.containers {
		if c.cfg.Labels[labelComponent] == componentVMNet {
			relay = c
		}
	}
	r.f.fakeDocker.mu.Unlock()
	if relay == nil || relay.cfg.Labels[labelMachineKind] != string(types.MachineMacOSVM) || !relay.cfg.OpenStdin || relay.cfg.Cmd[0] != "-stdio" {
		t.Fatalf("relay %+v", relay)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil {
		t.Fatal("the guest agent was never handed its sandbox")
	}
	assertMacCA(t, *in)
	if pw := r.password(t); in.DesktopPassword != pw || macDesktopOff(r.c.runDir(spec.RunID)) {
		t.Fatalf("desktop password handed to the guest is not the helper's (%d bytes), desktop off %v", len(in.DesktopPassword), macDesktopOff(r.c.runDir(spec.RunID)))
	}
	if st, err := r.d.Status(context.Background(), sb.Ref); err != nil || st.State != types.RunRunning {
		t.Fatalf("status %+v %v", st, err)
	}
	// The run's clone holds its own copy of the base's pairing key, which goes with the run directory.
	if fi, err := os.Lstat(filepath.Join(r.c.runDir(spec.RunID), macvm.PairKeyFile)); err != nil || fi.Mode() != 0o600 {
		t.Fatalf("the run's pairing key: %v %v", fi, err)
	}

	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
		t.Fatalf("run directory left: %v", err)
	}
	counted, _ = r.c.Ledger.Counted()
	debts, _ := r.c.Ledger.Debts()
	if len(counted)+len(debts) != 0 {
		t.Fatalf("entry left after teardown: %+v %+v", counted, debts)
	}
}

// A macOS VM create fixes no proxy image (startProxy reads one pair), so the proxy container is created from the image
// the sign-in check answered for, even when the driver's image moves as the check answers.
func TestMacVMCreate_ADOCLISignInStartsTheImageItChecked(t *testing.T) {
	r := newMacRig(t)
	release := r.d.cfg.ProxyImage
	var saw []string
	r.d.cfg.ADOCLIProxyOK = func(img string) bool {
		saw = append(saw, img)
		r.d.SetProxyImage("ghcr.io/acme/wardyn-proxy:9.9.9") // an image move between the check and the start
		return img == release
	}
	spec := macSpec()
	spec.ProxyConfig.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "11111111-2222-3333-4444-555555555555"}
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if len(saw) == 0 || slices.ContainsFunc(saw, func(img string) bool { return img != release }) {
		t.Fatalf("the predicate saw %q, want only %q", saw, release)
	}
	r.f.fakeDocker.mu.Lock()
	c := r.f.containers[proxyContainerName(spec.RunID)]
	r.f.fakeDocker.mu.Unlock()
	if c == nil || c.cfg.Image != release {
		t.Fatalf("the proxy container %+v, want one created from %s", c, release)
	}
}

// A call the organisation resets, which cancels its context, cannot cut the destroy short: the run
// directory is still removed and the ledger entry released, not left for the orphan sweep.
func TestMacVMDestroySurvivesACancelledCall(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.host.mu.Lock()
	r.host.onProcesses = cancel // the destroy's first ledger operation
	r.host.mu.Unlock()
	_ = r.d.StopSandbox(ctx, sb.Ref)
	if ctx.Err() == nil {
		t.Fatal("the call was never cancelled")
	}
	if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
		t.Fatalf("run directory left after a cancelled call: %v", err)
	}
	counted, _ := r.c.Ledger.Counted()
	debts, _ := r.c.Ledger.Debts()
	if len(counted)+len(debts) != 0 {
		t.Fatalf("entry left after a cancelled call: %+v %+v", counted, debts)
	}
}

// assertMacCA: none of the dispatcher's Linux CA paths reach a macOS guest, the run's CA does at the
// guest's own path, and the rest of the env is untouched.
func assertMacCA(t *testing.T, in guestagent.Init) {
	t.Helper()
	linux := map[string]string{}
	runner.SetSandboxCATrustVars(linux, false)
	for k, v := range in.Env {
		if lv, ok := linux[k]; ok && v == lv {
			t.Errorf("%s=%s forwarded to the macOS guest", k, v)
		}
	}
	if in.Env["FOO"] != "bar" {
		t.Errorf("env %v lost FOO", in.Env)
	}
	var ca *guestagent.File
	for i := range in.Files {
		if in.Files[i].Path == guestagent.MacCABundlePath {
			ca = &in.Files[i]
		}
	}
	if ca == nil || !strings.Contains(string(ca.Content), "BEGIN CERTIFICATE") || ca.Mode != 0o644 {
		t.Errorf("CA file %+v", ca)
	}
}

func TestMacGuestInitForwardsNoLinuxCAPaths(t *testing.T) {
	spec := macSpec()
	spec.Env["SSL_CERT_FILE"] = "/Users/agent/own.pem" // the operator's own value stays
	in, err := macGuestInit(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	assertMacCA(t, in)
	if in.Env["SSL_CERT_FILE"] != "/Users/agent/own.pem" {
		t.Fatalf("an operator's own CA variable was dropped: %v", in.Env)
	}
}

// The run's CA goes to the trust directory, outside the agent's home. A guest agent that predates it (its Ready
// has no TrustDir) gets the CA in its ~/.wardyn, where it looks for it, and nothing else in its Init changes.
func TestMacLegacyCAForAnOldGuestAgent(t *testing.T) {
	in, err := macGuestInit(macSpec(), "operator-ca")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(guestagent.MacCABundlePath, guestagent.MacTrustDir+"/") || strings.HasPrefix(guestagent.MacCABundlePath, guestagent.MacAgentHome+"/") {
		t.Fatalf("the CA path %s is not in the trust directory", guestagent.MacCABundlePath)
	}
	assertMacCA(t, in)
	before := slices.Clone(in.Files)
	old := macLegacyCA(in)
	if !reflect.DeepEqual(in.Files, before) {
		t.Fatal("macLegacyCA changed the Init it was given")
	}
	if len(old.Files) != len(in.Files) || !reflect.DeepEqual(old.Env, in.Env) {
		t.Fatalf("legacy Init %+v, from %+v", old, in)
	}
	var moved int
	for i, f := range old.Files {
		switch {
		case f.Path == guestagent.MacCABundlePath:
			t.Fatalf("an old guest agent was sent the CA at %s", f.Path)
		case in.Files[i].Path == guestagent.MacCABundlePath:
			if f.Path != guestagent.MacLegacyCABundlePath || !bytes.Equal(f.Content, in.Files[i].Content) || f.Mode != 0o644 {
				t.Fatalf("legacy CA file %+v", f)
			}
			moved++
		case !reflect.DeepEqual(f, in.Files[i]):
			t.Fatalf("file %d changed: %+v, was %+v", i, f, in.Files[i])
		}
	}
	if moved != 1 {
		t.Fatalf("%d CA files moved, want 1", moved)
	}
}

// A run on a guest agent that predates the trust directory (a base not yet updated) hands it the run's CA at
// the path that agent reads, so the run's TLS tools still trust the proxy.
func TestMacVMCreateOldGuestAgentGetsTheLegacyCAPath(t *testing.T) {
	r := newMacRig(t)
	r.mu.Lock()
	r.oldAgent = true
	r.mu.Unlock()
	if _, err := r.d.CreateSandbox(context.Background(), macSpec()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	in := r.init
	r.mu.Unlock()
	if in == nil {
		t.Fatal("the guest agent was never handed its sandbox")
	}
	var paths []string
	for _, f := range in.Files {
		paths = append(paths, f.Path)
	}
	if !slices.Contains(paths, guestagent.MacLegacyCABundlePath) || slices.Contains(paths, guestagent.MacCABundlePath) {
		t.Fatalf("an old guest agent's Init files %q, want the CA at %s", paths, guestagent.MacLegacyCABundlePath)
	}
}

// The owner's return after another login tombstoned its entry: the orphan sweep deletes the run
// directory the dead helper left, then the entry, which clears its disk debt.
func TestMacVMOwnerReturnSweepsTombstonedRun(t *testing.T) {
	r := newMacRig(t)
	runID := uuid.New()
	e, err := r.c.Ledger.Admit(admission.Request{Kind: admission.KindRun, RunID: runID.String(), GuestCPUs: 4, GuestMemory: 8 << 30,
		DiskReserve: admission.RunDiskReservation(macvm.BaseDiskBytes), OwnerPID: os.Getpid(), OwnerStart: 1})
	if err != nil {
		t.Fatal(err)
	}
	r.host.set(admission.Proc{PID: macHelperPID, UID: 501, Start: 7, Name: admission.HelperProcess})
	if _, err := r.c.Ledger.ClaimHelper(e.ID, macHelperPID, 7); err != nil {
		t.Fatal(err)
	}
	dir := r.c.runDir(runID)
	if err := macvm.WriteRunConfig(dir, macvm.RunConfig{RunID: runID.String(), BaseDir: r.c.Layout.BaseDir(0), CPUs: 4, MemoryMiB: 8192,
		Identity: macvm.IdentityFresh, RunnerID: r.c.RunnerID, LedgerEntry: e.ID}); err != nil {
		t.Fatal(err)
	}
	sockDir := r.makeSockResidue(t, runID) // the dead helper's socket directory
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(dir, past, past)
	// The login ended: its helper and runner are gone, and another login tombstones the entry.
	r.host.gone(macHelperPID)
	r.host.gone(os.Getpid())
	if n, err := r.open(t, 502, "runner-b").Sweep(); n != 1 || err != nil {
		t.Fatalf("other login's sweep = %d, %v", n, err)
	}
	tomb := "e-" + e.ID + ".json.tombstone"
	r.mu.Lock()
	r.owners[tomb] = 502
	r.mu.Unlock()
	if debts, _ := r.c.Ledger.Debts(); len(debts) != 1 {
		t.Fatalf("the tombstoned entry's disk is not a debt: %+v", debts)
	}

	// The owner logs in again.
	r.host.set(admission.Proc{PID: os.Getpid(), UID: 501, Start: 2, Name: "wardyn-runnerd"})
	if _, err := r.d.SweepOrphanedSandboxes(context.Background(), 10*time.Minute, func(uuid.UUID) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("the tombstoned run's directory was not swept: %v", err)
	}
	if _, err := os.Lstat(sockDir); !os.IsNotExist(err) {
		t.Fatalf("the swept run's socket directory stayed: %v", err)
	}
	counted, _ := r.c.Ledger.Counted()
	debts, _ := r.c.Ledger.Debts()
	if len(counted)+len(debts) != 0 {
		t.Fatalf("the tombstoned entry was not deleted: %+v %+v", counted, debts)
	}
	if _, err := os.Lstat(filepath.Join(r.ledger, "e-"+e.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("entry file left: %v", err)
	}
}

// ERRATA E5 (run half): on a base with a desktop, a run is ready only once its desktop password is set. A
// helper with no password for the run, or a guest that did not set it, fails the run by name
// (macvm.ErrDesktopPassword), and the failed create leaves no ledger entry, run directory or socket
// directory.
func TestMacVMRunWithoutItsDesktopPasswordFailsByName(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(r *macRig)
		booted bool // the guest was handed its sandbox before the failure
	}{
		{"helper has none", func(r *macRig) { r.secret = nil }, false},
		{"guest did not set it", func(r *macRig) { r.setPassword = false }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMacRig(t)
			tc.setup(r)
			spec := macSpec()
			if _, err := r.d.CreateSandbox(context.Background(), spec); !errors.Is(err, macvm.ErrDesktopPassword) {
				t.Fatalf("create: %v, want the named desktop password failure", err)
			}
			r.mu.Lock()
			booted := r.init != nil
			r.mu.Unlock()
			if booted != tc.booted {
				t.Fatalf("the guest was handed its sandbox: %v, want %v", booted, tc.booted)
			}
			if counted, _ := r.c.Ledger.Counted(); len(counted) != 0 {
				t.Fatalf("the failed run kept its ledger entry: %+v", counted)
			}
			if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
				t.Fatalf("the failed run's directory stayed: %v", err)
			}
			if _, err := os.Lstat(r.c.sockDir(spec.RunID)); !os.IsNotExist(err) {
				t.Fatalf("the failed run's socket directory stayed: %v", err)
			}
		})
	}
}

// A create that fails once its helper runs leaves the run to its destruction: with the helper outliving its
// kill, the run directory (and its run.json) and the ledger entry stay, so the teardown can still end the run.
func TestMacVMFailedCreateKeepsTheRunOfALiveHelper(t *testing.T) {
	r := newMacRig(t)
	r.c.helperWait = 100 * time.Millisecond
	r.setPassword = false
	r.host.mu.Lock()
	r.host.pinned = map[int]bool{macHelperPID: true}
	r.host.mu.Unlock()
	spec := macSpec()
	if _, err := r.d.CreateSandbox(context.Background(), spec); !errors.Is(err, macvm.ErrDesktopPassword) {
		t.Fatalf("create: %v, want the named desktop password failure", err)
	}
	if _, err := os.Lstat(filepath.Join(r.c.runDir(spec.RunID), macvm.RunConfigFile)); err != nil {
		t.Fatalf("the run's config is gone with its helper alive: %v", err)
	}
	if counted, _ := r.c.Ledger.Counted(); len(counted) != 1 {
		t.Fatalf("ledger entries %+v, want the run's kept", counted)
	}
	// Once the helper has exited, the teardown ends the run.
	r.host.mu.Lock()
	r.host.pinned = nil
	r.host.mu.Unlock()
	r.host.gone(macHelperPID)
	if !r.d.teardownMacVM(context.Background(), spec.RunID) {
		t.Fatal("the teardown did not take the run as a macOS VM")
	}
	if _, err := os.Lstat(r.c.runDir(spec.RunID)); !os.IsNotExist(err) {
		t.Fatalf("run directory left after the teardown: %v", err)
	}
	counted, _ := r.c.Ledger.Counted()
	debts, _ := r.c.Ledger.Debts()
	if len(counted)+len(debts) != 0 {
		t.Fatalf("entry left after the teardown: %+v %+v", counted, debts)
	}
}

// A base with no desktop runs with its desktop off: nothing to set, so no failure.
func TestMacVMDesktopOffOnABaseWithNoDesktop(t *testing.T) {
	r := newMacRig(t)
	writeMacManifest(t, r.c.Layout, "none")
	sb, err := r.d.CreateSandbox(context.Background(), macSpec())
	if err != nil {
		t.Fatalf("the run did not start: %v", err)
	}
	if r.init.DesktopPassword != "" {
		t.Fatal("a password reached the guest of a base with no desktop")
	}
	if _, err := r.d.DialDesktop(context.Background(), sb.Ref); !errors.Is(err, errMacDesktopOff) {
		t.Fatalf("desktop of a run with no desktop: %v", err)
	}
	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
}

// A run whose policy keeps no desktop sign-ins runs agent-only on a base with a desktop: the guest disables
// the desktop and sets no password, which is the run's expected state, not its desktop password failure.
func TestMacVMSignInsOffRunsAgentOnly(t *testing.T) {
	r := newMacRig(t)
	spec := macSpec()
	spec.DesktopSignInsOff = true
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("the agent-only run did not start: %v", err)
	}
	if !r.init.SignInsOff || r.init.DesktopPassword != "" {
		t.Fatalf("the guest's sandbox: SignInsOff=%v, a password sent=%v; want sign-ins off and no password", r.init.SignInsOff, r.init.DesktopPassword != "")
	}
	if _, err := r.d.DialDesktop(context.Background(), sb.Ref); !errors.Is(err, errMacDesktopOff) {
		t.Fatalf("desktop of an agent-only run: %v", err)
	}
	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
}

// The desktop password reaches the guest agent only: nothing the runner logs and no file the run or the
// ledger leaves carries it, including when the guest does not take it.
func TestMacVMDesktopPasswordNeverLoggedOrWritten(t *testing.T) {
	for _, set := range []bool{true, false} {
		logs := &syncWriter{w: &bytes.Buffer{}}
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		r := newMacRig(t)
		r.setPassword = set
		pw := r.password(t)
		spec := macSpec()
		sb, err := r.d.CreateSandbox(context.Background(), spec)
		if (err == nil) != set {
			slog.SetDefault(prev)
			t.Fatal(err)
		}
		var files []string
		for _, root := range []string{r.c.runDir(spec.RunID), r.ledger} {
			_ = filepath.WalkDir(root, func(p string, de os.DirEntry, err error) error {
				if err == nil && de.Type().IsRegular() {
					if b, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(b), pw) {
						files = append(files, p)
					}
				}
				return nil
			})
		}
		slog.Info("the guest's sandbox", "init", *r.init)
		if set {
			_ = r.d.StopSandbox(context.Background(), sb.Ref)
		}
		slog.SetDefault(prev)
		if strings.Contains(logs.String(), pw) {
			t.Fatalf("set=%v: the desktop password is in the runner's log:\n%s", set, logs.String())
		}
		if len(files) > 0 {
			t.Fatalf("set=%v: the desktop password was written to %v", set, files)
		}
		if !strings.Contains(logs.String(), "[redacted]") {
			t.Fatalf("set=%v: the Init dump was not redacted:\n%s", set, logs.String())
		}
	}
}

// The runner's free-space check ends the newest macOS VM run: its VM stops, the run reports the low disk,
// and the teardown deletes it as any other.
func TestMacVMEndNewestForLowDisk(t *testing.T) {
	r := newMacRig(t)
	if run, err := r.d.EndNewestMacVM(context.Background(), 3<<30); run != "" || err != nil {
		t.Fatalf("with no VM: %q %v", run, err)
	}
	spec := macSpec()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// A stop that never reached the helper is no end: the VM still reads as running, and once it does stop, its
	// reason is not the low disk.
	ctl := filepath.Join(r.c.sockDir(spec.RunID), macvm.ControlSock)
	if err := os.Rename(ctl, ctl+".off"); err != nil {
		t.Fatal(err)
	}
	if run, err := r.d.EndNewestMacVM(context.Background(), 3<<30); run != spec.RunID.String() || err == nil {
		t.Fatalf("with no helper socket: ended %q, %v; want an error", run, err)
	}
	mark := filepath.Join(r.c.runDir(spec.RunID), macLowDiskFile)
	if _, err := os.Lstat(mark); !os.IsNotExist(err) {
		t.Fatalf("a failed stop left its reason: %v", err)
	}
	if err := os.Rename(ctl+".off", ctl); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mark, []byte("3"), 0o600); err != nil { // as a runner that died in the stop leaves it
		t.Fatal(err)
	}
	if st, err := r.d.Status(context.Background(), sb.Ref); err != nil || st.State != types.RunRunning {
		t.Fatalf("a running VM with a low-disk reason written = %+v, %v; want running", st, err)
	}
	if run, err := r.d.EndNewestMacVM(context.Background(), 3<<30); run != spec.RunID.String() || err != nil {
		t.Fatalf("ended %q, %v", run, err)
	}
	if st := r.waitStopped(t, sb.Ref); st.Message != "This Mac ran low on disk (3 GB free), so the macOS VM was stopped." {
		t.Fatalf("status %+v", st)
	}
	if err := r.d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatal(err)
	}
	if counted, _ := r.c.Ledger.Counted(); len(counted) != 0 {
		t.Fatalf("entry left: %+v", counted)
	}
}

// waitStopped waits for ref's status to read stopped: the helper answers its stop before it has exited.
func (r *macRig) waitStopped(t *testing.T, ref string) runner.Status {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := r.d.Status(context.Background(), ref)
		if err == nil && st.State == types.RunStopped {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not read as stopped: %+v %v", ref, st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// password is the helper's desktop password for the run.
func (r *macRig) password(t *testing.T) string {
	t.Helper()
	pw, err := r.secret.Credential(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

// sweepSockForTest is macvm.SweepSockResidue with the test's root-ownership stand-in: a key whose run
// directory is gone is removed.
func sweepSockForTest(l macvm.Layout, sockRoot string) ([]string, error) {
	sc := macvm.SockConfig(sockRoot)
	sc.Fstat = macvmtest.SockFstat
	return sc.SweepRunDirs(func(k string) bool {
		_, err := os.Lstat(filepath.Join(l.RunsDir(), k))
		return errors.Is(err, os.ErrNotExist)
	})
}

// CoversKind says which kinds Status can enumerate: containers and Linux VMs always, macOS VMs only
// while they are on, so a runnerd with them off reports its macOS VM runs unknown, not gone (#3667).
func TestDriverCoversKind(t *testing.T) {
	r := newMacRig(t)
	for _, kind := range []types.MachineKind{"", types.MachineContainer, types.MachineLinuxVM, types.MachineMacOSVM} {
		if !r.d.CoversKind(kind) {
			t.Errorf("CoversKind(%q) = false with macOS VMs on", kind)
		}
	}
	if r.d.CoversKind(types.MachineKind("zx_vm")) {
		t.Error("CoversKind answered true for an unknown kind")
	}
	if err := r.d.EnableMacVM(nil); err != nil {
		t.Fatal(err)
	}
	if r.d.CoversKind(types.MachineMacOSVM) {
		t.Error("CoversKind(macos_vm) = true with macOS VMs off")
	}
	for _, kind := range []types.MachineKind{"", types.MachineLinuxVM} {
		if !r.d.CoversKind(kind) {
			t.Errorf("CoversKind(%q) = false with macOS VMs off", kind)
		}
	}
}

// The guest Init goes through the path table: Bedrock's AWS config lands under /Users/agent and the
// managed settings where Claude Code reads them on macOS; a managed file the table cannot place refuses
// the run instead of reaching the guest at its Linux path.
func TestMacGuestInitTranslatesLinuxPaths(t *testing.T) {
	spec := macSpec()
	spec.Env["AWS_CONFIG_FILE"] = "/home/agent/.aws/config"
	spec.ManagedFiles = []runner.ManagedFile{{Path: agentpolicy.ClaudeCodeManagedSettingsPath, Content: []byte("{}")}}
	spec.ProxyConfig.MITMCACertPEM = "run-ca\n"
	in, err := macGuestInit(spec, "operator-ca")
	if err != nil {
		t.Fatal(err)
	}
	if in.Env["AWS_CONFIG_FILE"] != "/Users/agent/.aws/config" {
		t.Errorf("AWS_CONFIG_FILE = %q", in.Env["AWS_CONFIG_FILE"])
	}
	// The keychain is given the run proxy's CA alone, never the operator's.
	if in.RunCA != "run-ca" {
		t.Errorf("RunCA = %q, want the run CA alone", in.RunCA)
	}
	if len(in.Files) == 0 || in.Files[0].Path != guestagent.MacClaudeCodeManagedSettingsPath {
		t.Errorf("files %+v", in.Files)
	}
	if !strings.Contains(in.Env[guestagent.EnvManagedFiles], guestagent.MacClaudeCodeManagedSettingsPath) {
		t.Errorf("the launcher's pre-start check is not told the managed files: %q", in.Env[guestagent.EnvManagedFiles])
	}
	spec.ManagedFiles = append(spec.ManagedFiles, runner.ManagedFile{Path: "/etc/claude-code/other.json"})
	if _, err := macGuestInit(spec, ""); err == nil || !strings.Contains(err.Error(), "/etc/claude-code/other.json") {
		t.Fatalf("an unmapped managed file reached the guest: %v", err)
	}
}

// TestMacGuestInit_DropsJavaTrustEnv: the guest encodes its own store from its CA file, so neither the server's store
// nor its fingerprints ride in the guest's env.
func TestMacGuestInit_DropsJavaTrustEnv(t *testing.T) {
	spec := macSpec()
	spec.Env[runner.JavaTrustEnv], spec.Env[runner.JavaTrustSumsEnv] = "p12", "fp"
	in, err := macGuestInit(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{runner.JavaTrustEnv, runner.JavaTrustSumsEnv} {
		if _, ok := in.Env[k]; ok {
			t.Errorf("%s reached the guest's env", k)
		}
	}
}
