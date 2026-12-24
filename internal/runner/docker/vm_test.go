// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent/guestagenttest"
	"github.com/cjohnstoniv/wardyn/internal/vm/qemu"
)

const vmTestImage = "vm-linux-test"

// vmRig is a driver with VMs on over the fake Docker API, whose QEMU container start brings up a
// fake QEMU: the real guest agent handler on ctl/agent.sock (running execs as this test's user),
// and canned qemu-ga and QMP answers on their sockets.
type vmRig struct {
	f      *fakeDocker
	d      *Driver
	vc     *VMConfig
	mu     sync.Mutex
	qmp    []string // QMP commands, in order
	qga    []string // qemu-ga commands, in order
	mounts []guestagent.Mount
	init   *guestagent.Init
	lns    []net.Listener

	// frozen is each qemu-ga socket's guest filesystems, frozen or not.
	frozen map[string]bool
	// qgaConns numbers the connections served; qgaAnswer, when set, may delay a qemu-ga answer (its effect applied
	// first), drop a command (no effect, no answer) or fail it (an error answer, no effect). It runs under mu.
	qgaConns  int
	qgaAnswer func(conn int, cmd string) (delay time.Duration, drop, fail bool)
	// connPath is the socket each numbered connection came in on.
	connPath map[int]string
}

func newVMRig(t *testing.T) *vmRig {
	t.Helper()
	state, err := os.MkdirTemp("", "vmt") // short: unix socket paths are bounded
	if err != nil {
		t.Fatal(err)
	}
	r := &vmRig{f: newFakeDocker()}
	t.Cleanup(func() {
		r.mu.Lock()
		for _, ln := range r.lns {
			_ = ln.Close()
		}
		r.mu.Unlock()
		_ = os.RemoveAll(state)
	})
	r.f.images["wardyn/vm-qemu:test"] = true
	r.f.images[vmTestImage] = true
	r.f.exportTar = []byte("a tar")
	r.d = newTestDriver(r.f)
	r.vc = &VMConfig{StateDir: state, QEMUImage: "wardyn/vm-qemu:test", CPUModel: "Haswell-v4", MachineType: "pc-q35-10.0",
		QEMUVersion: "10.0.13", UID: os.Getuid(), GID: os.Getgid(), KVMGID: "992", BootTimeout: 20 * time.Second, Virtiofs: true}
	if r.vc.UID == 0 {
		r.vc.UID, r.vc.GID = 65532, 65532
	}
	if err := r.d.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	r.f.onStart = func(c *createdContainer) { r.start(t, c) }
	return r
}

func mountSource(c *createdContainer, target string) string {
	for _, m := range c.host.Mounts {
		if m.Target == target {
			return m.Source
		}
	}
	return ""
}

func (r *vmRig) listen(t *testing.T, path string) net.Listener {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Errorf("listen %s: %v", path, err)
		return nil
	}
	r.mu.Lock()
	r.lns = append(r.lns, ln)
	r.mu.Unlock()
	return ln
}

// start plays each container's part: prep steps write their outputs, virtiofsd its socket, and
// QEMU its sockets.
func (r *vmRig) start(t *testing.T, c *createdContainer) {
	switch {
	case strings.HasSuffix(c.name, "-image") && strings.HasPrefix(c.name, "wardyn-vmprep-"):
		out := mountSource(c, "/out")
		if b, _ := os.ReadFile(filepath.Join(out, "rootfs.tar")); string(b) != "a tar" {
			t.Errorf("the image step got %q, not the export", b)
		}
		for _, f := range []string{qemu.RootFS, qemu.Kernel, qemu.Initrd} {
			_ = os.WriteFile(filepath.Join(out, f), []byte(f), 0o600)
		}
	case strings.HasSuffix(c.name, "-overlay"):
		_ = os.WriteFile(filepath.Join(mountSource(c, qemu.DiskDir), qemu.Overlay), nil, 0o600)
	case strings.HasPrefix(c.name, "wardyn-vmnet-"):
		r.listen(t, filepath.Join(mountSource(c, qemu.NetDir), qemu.NetSocket))
	case strings.HasPrefix(c.name, "wardyn-vmfs-"):
		n := c.name[strings.LastIndex(c.name, "-")+1:]
		r.listen(t, filepath.Join(mountSource(c, qemu.FSDir), n+".sock"))
	case strings.HasPrefix(c.name, agentNamePrefix) && c.cfg.Labels[labelMachineKind] == "linux_vm":
		ctl := mountSource(c, qemu.CtlDir)
		r.serveAgent(t, filepath.Join(ctl, qemu.AgentSocket))
		r.serveLines(t, filepath.Join(ctl, qemu.QGASocket), false)
		r.serveLines(t, filepath.Join(ctl, qemu.QMPSocket), true)
	}
}

func (r *vmRig) serveAgent(t *testing.T, path string) {
	home := t.TempDir()
	srv := &guestagent.Server{Version: "test", Home: home, OutDir: t.TempDir(), MarkerDir: t.TempDir(), SignInStore: func(bool) error { return nil }, Mount: func(m guestagent.Mount) error {
		r.mu.Lock()
		r.mounts = append(r.mounts, m)
		r.mu.Unlock()
		return nil
	}}
	h, err := srv.Handler()
	if err != nil {
		t.Fatal(err)
	}
	spy := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/init" {
			var in guestagent.Init
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(req.Body)
			_ = json.Unmarshal(b.Bytes(), &in)
			r.mu.Lock()
			r.init = &in
			r.mu.Unlock()
			req.Body = readCloser{bytes.NewReader(b.Bytes())}
		}
		h.ServeHTTP(w, req)
	})
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	hs := &http.Server{Handler: spy, Protocols: &p, ReadHeaderTimeout: 5 * time.Second}
	if ln := r.listen(t, path); ln != nil {
		go func() { _ = hs.Serve(guestagenttest.Listener(ln)) }()
	}
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }

// serveLines answers qemu-ga (echoing guest-sync's id) or QMP (greeting first) line by line.
func (r *vmRig) serveLines(t *testing.T, path string, qmp bool) {
	ln := r.listen(t, path)
	if ln == nil {
		return
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			r.qgaConns++
			n := r.qgaConns
			if r.connPath == nil {
				r.connPath = map[int]string{}
			}
			r.connPath[n] = path
			r.mu.Unlock()
			go func() {
				defer conn.Close()
				if qmp {
					_, _ = conn.Write([]byte(`{"QMP": {"version": {}, "capabilities": []}}` + "\n"))
				}
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					var req struct {
						Execute   string          `json:"execute"`
						Arguments json.RawMessage `json:"arguments"`
					}
					_ = json.Unmarshal(sc.Bytes(), &req)
					r.mu.Lock()
					if qmp {
						r.qmp = append(r.qmp, req.Execute)
					} else {
						r.qga = append(r.qga, req.Execute)
					}
					var delay time.Duration
					var drop, fail bool
					if r.qgaAnswer != nil && !qmp { // under r.mu, so a test's answer needs no lock of its own
						delay, drop, fail = r.qgaAnswer(n, req.Execute)
					}
					r.mu.Unlock()
					if drop {
						continue
					}
					if fail {
						_, _ = conn.Write([]byte(`{"error": {"class": "GenericError", "desc": "fake: refused"}}` + "\n"))
						continue
					}
					ret := `{}`
					switch req.Execute {
					case "guest-sync":
						var a struct {
							ID int64 `json:"id"`
						}
						_ = json.Unmarshal(req.Arguments, &a)
						b, _ := json.Marshal(a.ID)
						ret = string(b)
					case "query-kvm":
						ret = `{"enabled": true, "present": true}`
					case "guest-fsfreeze-freeze", "guest-fsfreeze-thaw":
						r.setFrozen(path, req.Execute == "guest-fsfreeze-freeze")
					case "guest-fsfreeze-status":
						ret = map[bool]string{true: `"frozen"`, false: `"thawed"`}[r.isFrozen(path)]
					}
					time.Sleep(delay)
					_, _ = conn.Write([]byte(`{"return": ` + ret + "}\n"))
				}
			}()
		}
	}()
}

func (r *vmRig) setFrozen(path string, frozen bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen == nil {
		r.frozen = map[string]bool{}
	}
	r.frozen[path] = frozen
}

func (r *vmRig) isFrozen(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frozen[path]
}

func vmSpec() runner.SandboxSpec {
	s := testSpec()
	s.MachineKind = types.MachineLinuxVM
	s.Image = vmTestImage
	s.Resources = runner.Resources{CPUMillis: 1500, MemoryMiB: 4096}
	s.ProxyConfig.MITMCACertPEM = "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----"
	return s
}

func (r *vmRig) container(t *testing.T, name string) *createdContainer {
	t.Helper()
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	c := r.f.containers[name]
	if c == nil {
		t.Fatalf("no container %s", name)
	}
	return c
}

func TestVMCreateHardensEveryContainerAndRecordsTheMachine(t *testing.T) {
	r := newVMRig(t)
	ws := t.TempDir()
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: ws, Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/workspace/ref", ReadOnly: true}}
	out := &syncWriter{w: &bytes.Buffer{}}
	spec.ExecOutput = out
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb.Ref != agentContainerName(spec.RunID) || sb.EnforcedClass != types.CC3 {
		t.Fatalf("sandbox %+v: the VM is the run's agent ref, a hardware (CC3-family) boundary", sb)
	}
	if !sb.Machine.Complete() || *sb.Machine != (types.VMMachine{MachineType: "pc-q35-10.0", CPUModel: "Haswell-v4", Accelerator: "kvm", QEMUVersion: "10.0.13"}) {
		t.Fatalf("machine %+v: the run records what QEMU was started with", sb.Machine)
	}

	dir := r.vc.runDir(spec.RunID)
	user := r.vc.user()
	q := r.container(t, sb.Ref)
	for name, c := range map[string]*createdContainer{"qemu": q, "vmfs0": r.container(t, vmfsName(spec.RunID, 0)), "vmfs1": r.container(t, vmfsName(spec.RunID, 1)),
		"overlay": r.container(t, vmPrepName(spec.RunID, "overlay")), "image": r.container(t, vmPrepName(spec.RunID, "image"))} {
		h := c.host
		if c.cfg.User != user || c.cfg.User == "0" || strings.HasPrefix(c.cfg.User, "0:") {
			t.Errorf("%s runs as %q, not the runner's own uid", name, c.cfg.User)
		}
		if h.Privileged || !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Contains(h.SecurityOpt, "no-new-privileges") ||
			string(h.NetworkMode) != "none" || !h.ReadonlyRootfs || h.PidsLimit == nil || h.Memory == 0 {
			t.Errorf("%s host config not hardened: %+v", name, h)
		}
		for _, m := range h.Mounts {
			if m.Source == filepath.Join(dir, "ctl") && name != "qemu" {
				t.Errorf("%s mounts ctl/ (QMP and the unauthenticated VNC socket)", name)
			}
		}
		if name != "qemu" && (len(h.Devices) != 0 || len(h.GroupAdd) != 0) {
			t.Errorf("%s got a device or group: only QEMU opens /dev/kvm", name)
		}
	}
	if len(q.host.Devices) != 1 || q.host.Devices[0].PathOnHost != "/dev/kvm" || !slices.Equal(q.host.GroupAdd, []string{"992"}) {
		t.Fatalf("QEMU devices %+v groups %v: /dev/kvm and its group, nothing else", q.host.Devices, q.host.GroupAdd)
	}
	if q.host.Memory != 4096<<20 || q.cfg.Labels[labelMachineKind] != "linux_vm" || q.cfg.Labels[labelRun] != spec.RunID.String() {
		t.Fatalf("QEMU memory %d labels %v: the container's limit is the run's cap", q.host.Memory, q.cfg.Labels)
	}
	cmd := strings.Join(q.cfg.Cmd, " ")
	for _, want := range []string{"-machine pc-q35-10.0,accel=kvm", "-cpu Haswell-v4,enforce", "-smp 2", "-m 3277",
		"tag=wardyn0", "tag=wardyn1", "name=" + qemu.FWCfgCA} {
		if !strings.Contains(cmd, want) {
			t.Errorf("QEMU argv lacks %q: %s", want, cmd)
		}
	}
	ro := map[string]bool{}
	for _, m := range q.host.Mounts {
		ro[m.Target] = m.ReadOnly
	}
	if !ro[qemu.BaseDir] || !ro[qemu.FWCfgDir] || ro[qemu.CtlDir] || ro[qemu.DiskDir] {
		t.Fatalf("QEMU mounts %v: the base and fw_cfg are read-only", ro)
	}
	if fs := r.container(t, vmfsName(spec.RunID, 1)); !slices.Contains(fs.cfg.Cmd, "--readonly") || mountSource(fs, "/share") == "" {
		t.Fatalf("a read-only mount is served read-only: %v", fs.cfg.Cmd)
	}

	// The run directory's mode is the control over VNC and QMP.
	for _, p := range append([]string{""}, runParts...) {
		fi, err := os.Stat(filepath.Join(dir, p))
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("run dir part %q: %v %v, want 0700", p, fi.Mode(), err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "fwcfg", qemu.CAFile)); err != nil || fi.Mode().Perm() != 0o400 {
		t.Fatalf("ca.pem: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "fwcfg", qemu.CAFile)); strings.Contains(string(b), "PRIVATE") || !strings.Contains(string(b), "CERTIFICATE") {
		t.Fatalf("fw_cfg carries %q: the certificate only", b)
	}

	r.mu.Lock()
	if !slices.Contains(r.qga, "guest-set-time") || !slices.Contains(r.qmp, "query-kvm") || r.init == nil ||
		r.init.Env["FOO"] != "bar" || len(r.mounts) != 2 || r.mounts[0] != (guestagent.Mount{Tag: "wardyn0", Target: "/home/agent/work"}) || !r.mounts[1].ReadOnly {
		t.Fatalf("boot: qga %v qmp %v init %+v mounts %+v", r.qga, r.qmp, r.init, r.mounts)
	}
	r.mu.Unlock()

	// The agent process runs through the guest agent, never docker exec.
	id, err := r.d.Exec(ctx, sb.Ref, []string{"sh", "-c", "echo from-the-guest; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if code, err := r.d.Wait(wctx, sb.Ref); err != nil || code != 3 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	if st, err := r.d.AgentStatus(ctx, sb.Ref, id); err != nil || st.State != types.RunStopped || st.ExitCode == nil || *st.ExitCode != 3 {
		t.Fatalf("AgentStatus = %+v, %v", st, err)
	}
	if r.f.lastExecCmd != nil {
		t.Fatalf("a VM ref got a docker exec: %v", r.f.lastExecCmd)
	}
	waitFor(t, func() bool { return strings.Contains(out.String(), "from-the-guest") })

	es, err := r.d.ExecStream(ctx, sb.Ref, runner.ExecSpec{Argv: []string{"sh", "-c", "cat; echo done >&2"}})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = es.Stdin.Write([]byte("ping\n")); _ = es.Stdin.Close() }()
	var so, se bytes.Buffer
	done := make(chan struct{})
	go func() { _, _ = se.ReadFrom(es.Stderr); close(done) }()
	_, _ = so.ReadFrom(es.Stdout)
	<-done
	if code, err := es.Wait(); err != nil || code != 0 || so.String() != "ping\n" || se.String() != "done\n" {
		t.Fatalf("exec stream: %d %v %q %q", code, err, so.String(), se.String())
	}

	if err := r.d.StopSandbox(ctx, sb.Ref); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	powered := slices.Contains(r.qmp, "system_powerdown")
	r.mu.Unlock()
	if !powered {
		t.Fatal("stop pulled the plug without asking the guest to power down")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("teardown left the run directory: %v", err)
	}
	for _, n := range []string{sb.Ref, vmfsName(spec.RunID, 0), vmfsName(spec.RunID, 1), proxyContainerName(spec.RunID)} {
		if c := r.container(t, n); !c.removed {
			t.Errorf("teardown left %s", n)
		}
	}
	if _, ok := r.f.networks[internalNetName(spec.RunID)]; ok {
		t.Error("teardown left the run's network")
	}
}

func TestVMImageIsConvertedOncePerImage(t *testing.T) {
	r := newVMRig(t)
	ctx := context.Background()
	for i := range 2 {
		spec := vmSpec()
		spec.RunID = uuid.New()
		sb, err := r.d.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if err := r.d.KillSandbox(ctx, sb.Ref); err != nil {
			t.Fatal(err)
		}
	}
	if r.f.exports != 1 {
		t.Fatalf("%d exports: the converted base is cached by image id", r.f.exports)
	}
	if _, err := os.Stat(filepath.Join(r.vc.imageDir(vmTestImage), qemu.RootFS)); err != nil {
		t.Fatal(err)
	}
}

// agentStart is an interactive run that opens its terminal in the agent CLI.
func agentStart(s *runner.SandboxSpec) {
	s.Interactive, s.Env = true, map[string]string{envInteractiveStart: "agent"}
}

func TestVMSpecRefusalsCreateNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		off  bool
		rec  bool // the runner records sessions
		mut  func(*runner.SandboxSpec)
		want string
	}{
		"VMs off":      {off: true, want: "does not offer Linux VM"},
		"unknown kind": {mut: func(s *runner.SandboxSpec) { s.MachineKind = "plan9_vm" }, want: "unknown machine kind"},
		"a volume drive": {mut: func(s *runner.SandboxSpec) {
			s.Drives = []types.DriveMount{{ObjectName: "d", Backend: types.DriveBackendDockerVolume}}
		}, want: "only a drive bound to this runner"},
		"a disk drive": {mut: func(s *runner.SandboxSpec) {
			s.Drives = []types.DriveMount{{ObjectName: "d", Backend: types.DriveBackendMacDisk}}
		}, want: "only a drive bound to this runner"},
		"a bound drive, no virtiofs": {mut: func(s *runner.SandboxSpec) {
			s.Drives = []types.DriveMount{{ObjectName: "/srv/share/alice", Backend: types.DriveBackendHostPath}}
		}, want: "cannot share a folder"},
		"record":             {rec: true, want: "not recorded"},
		"agent start":        {mut: agentStart, want: "not the agent CLI"},
		"tiny":               {mut: func(s *runner.SandboxSpec) { s.Resources.MemoryMiB = 512 }, want: "256 MiB"},
		"a policy disk size": {mut: func(s *runner.SandboxSpec) { s.Resources.DiskMiB = 2048 }, want: "can't enforce a disk limit yet"},
		"folder, no virtiofs": {mut: func(s *runner.SandboxSpec) {
			s.Mounts = []runner.Mount{{Source: "/home/me/project", Target: "/home/agent/work", MemberAuthored: true}}
		}, want: "cannot share a folder"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDocker()
			d := newTestDriver(f)
			d.cfg.Record = tc.rec
			if !tc.off {
				if err := d.EnableVM(&VMConfig{StateDir: "/tmp/vmx", QEMUImage: "q", CPUModel: "Haswell-v4", MachineType: "pc-q35-10.0", UID: 1000, GID: 1000, KVMGID: "1"}); err != nil {
					t.Fatal(err)
				}
			}
			spec := vmSpec()
			if tc.mut != nil {
				tc.mut(&spec)
			}
			if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(f.containers) != 0 || len(f.networks) != 0 {
				t.Fatalf("a refused VM created %d containers, %d networks", len(f.containers), len(f.networks))
			}
		})
	}
}

func TestVMConfigRefusesRootAndLongPaths(t *testing.T) {
	ok := VMConfig{StateDir: "/var/lib/wardyn-runner/vm", QEMUImage: "q", CPUModel: "Haswell-v4", MachineType: "pc-q35-10.0", UID: 1000, GID: 1000, KVMGID: "1"}
	if err := ok.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*VMConfig){
		"root":     func(c *VMConfig) { c.UID = 0 },
		"relative": func(c *VMConfig) { c.StateDir = "vm" },
		"long":     func(c *VMConfig) { c.StateDir = "/" + strings.Repeat("x", 60) },
		"root gid": func(c *VMConfig) { c.KVMGID = "0" },
		"cpu":      func(c *VMConfig) { c.CPUModel = "host" + ",+x" },
	} {
		c := ok
		mut(&c)
		if err := c.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// After a runner restart the driver finds the VM again by its container's label, and refuses the
// verbs a VM does not serve.
func TestVMRefFoundAgainAndUnsupportedVerbsRefused(t *testing.T) {
	r := newVMRig(t)
	ctx := context.Background()
	spec := vmSpec()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d2 := newTestDriver(r.f)
	if err := d2.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	if v := d2.vmFor(ctx, sb.Ref); v == nil || v.runID != spec.RunID {
		t.Fatal("a restarted driver did not find the VM by its label")
	}
	for name, err := range map[string]error{
		"start":             d2.StartSandbox(ctx, sb.Ref),
		"can_replace_proxy": d2.CanReplaceProxy(ctx, sb.Ref),
		"replace_proxy":     d2.ReplaceProxy(ctx, sb.Ref, []byte("{}")),
		"recover_output":    d2.RecoverOutput(ctx, sb.Ref, &bytes.Buffer{}),
	} {
		if !errors.Is(err, errVMUnsupported) {
			t.Errorf("%s on a VM = %v", name, err)
		}
	}
	// Output recovery is a refusal with a reason, not a failed read.
	if err := d2.RecoverOutput(ctx, sb.Ref, &bytes.Buffer{}); !errors.Is(err, runner.ErrOutputUnrecoverable) {
		t.Errorf("recover_output on a VM = %v, want runner.ErrOutputUnrecoverable", err)
	}
	// The container desktop sign-in verbs never reach a VM: SIGSTOP would stop QEMU, and an exec as
	// the person would run as the guest agent's user.
	if err := d2.SignalMain(ctx, sb.Ref, "SIGSTOP"); !errors.Is(err, runner.ErrSigninUnsupported) {
		t.Errorf("SignalMain on a VM = %v, want runner.ErrSigninUnsupported", err)
	}
	if _, err := d2.ExecStreamAs(ctx, sb.Ref, runner.SigninPersonUser, runner.ExecSpec{Argv: []string{"true"}}); !errors.Is(err, runner.ErrSigninUnsupported) {
		t.Errorf("ExecStreamAs on a VM = %v, want runner.ErrSigninUnsupported", err)
	}
	if c := r.container(t, sb.Ref); !c.state.Running || c.state.Paused {
		t.Errorf("the QEMU container after the refused sign-in verbs = %+v, want running", c.state)
	}
	// A container ref on the same driver is untouched by the VM path.
	if d2.vmFor(ctx, proxyContainerName(spec.RunID)) != nil {
		t.Fatal("a container that is not a VM was taken for one")
	}
	if err := r.d.KillSandbox(ctx, sb.Ref); err != nil {
		t.Fatal(err)
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.String()
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 10s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A probe VM that opened its QMP socket and then exited (QEMU checks the CPU model after it creates
// its sockets) is reported with the fix its log names, not as a bare QMP read error.
func TestVMProbeQMPFailureNamesTheFixFromQEMUsLog(t *testing.T) {
	f := newFakeDocker()
	d := newTestDriver(f)
	created, err := f.ContainerCreate(context.Background(), client.ContainerCreateOptions{Name: "wardyn-vmprobe-x", Config: &container.Config{Image: "q"}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.logs = map[string][]byte{created.ID: muxFrame(2, "qemu-system-x86_64: Host doesn't support requested features: CPUID.07H:EDX.spec-ctrl [bit 26]\nqemu-system-x86_64: host doesn't support requested feature")}
	f.mu.Unlock()
	qmpErr := errors.New("qemu: QMP qmp_capabilities: read: connection reset by peer")
	if err := d.probeExited(context.Background(), created.ID, qmpErr); err == nil || !strings.Contains(err.Error(), "WARDYN_RUNNER_VM_CPU_MODEL") {
		t.Fatalf("probe error = %v, want the CPU model fix", err)
	}
}

// A teardown that fails part-way (here the proxy's removal) still removes the VM's virtiofsd
// sidecars, which hold the member's folders, and its run directory.
func TestVMTeardownRemovesSidecarsAndDirWhenProxyRemovalFails(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}}
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.failRemove = map[string]int{proxyContainerName(spec.RunID): 1}
	r.f.mu.Unlock()
	if err := r.d.KillSandbox(ctx, sb.Ref); err == nil || !strings.Contains(err.Error(), "remove proxy") {
		t.Fatalf("kill = %v, want the proxy removal's failure", err)
	}
	if c := r.container(t, vmfsName(spec.RunID, 0)); !c.removed {
		t.Fatal("the virtiofsd sidecar survived a teardown whose proxy removal failed")
	}
	if _, err := os.Stat(r.vc.runDir(spec.RunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the run directory survived a teardown whose proxy removal failed: %v", err)
	}
}

// The sweep removes a crashed VM's sidecars and run directory, labelled as createVM labels them,
// once its run has no QEMU container and isOrphan says the run owns nothing; never while the run
// is live (a create in flight has residue and no QEMU container yet), however old, and never
// another runner's.
func TestVMSweepRemovesOrphanedSidecarsAndRunDirs(t *testing.T) {
	r := newVMRig(t)
	rid := uuid.NewString()
	r.d.cfg.RunnerID, r.d.cfg.DecisionSink, r.d.cfg.Evidence = rid, newFakeSink(), &memEvidence{m: map[uuid.UUID][]byte{}}
	spec := vmSpec()
	spec.Labels = map[string]string{runner.LabelRunnerID: rid} // as runneragent fills them
	// A runner binds only a member's folder bound to it, inside its owner's --drive-root.
	work := t.TempDir()
	r.d.cfg.UserDriveHostRoots = []string{work}
	spec.UserMountRoots, spec.UserWritable = []string{work}, &runner.UserWritableCeiling{Roots: []string{work}}
	spec.Mounts = []runner.Mount{{Source: work, Target: "/home/agent/work", MemberAuthored: true, BoundRunner: rid}}
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	// The runner crashed: the sidecars createVM made are all still there, the QEMU container is not.
	past := time.Now().Add(-time.Hour)
	theirs := uuid.New()
	r.f.mu.Lock()
	var items []container.Summary
	comps := map[string]bool{}
	seen := map[*createdContainer]bool{}
	for name, c := range r.f.containers {
		comp := c.cfg.Labels[labelComponent]
		if seen[c] || name != c.name || (comp != componentVMFS && comp != componentVMPrep && comp != componentVMNet) {
			continue
		}
		seen[c], c.removed, comps[comp] = true, false, true
		items = append(items, container.Summary{ID: name, Created: past.Unix(), Labels: c.cfg.Labels})
	}
	other := maps.Clone(r.f.containers[vmfsName(spec.RunID, 0)].cfg.Labels)
	other[labelRun], other[runner.LabelRunnerID] = theirs.String(), uuid.NewString()
	r.f.containers[vmfsName(theirs, 0)] = &createdContainer{name: vmfsName(theirs, 0)}
	items = append(items, container.Summary{ID: vmfsName(theirs, 0), Created: past.Unix(), Labels: other})
	r.f.containers[sb.Ref].removed = true
	r.f.listItems = items
	r.f.mu.Unlock()
	if !comps[componentVMFS] || !comps[componentVMPrep] || !comps[componentVMNet] {
		t.Fatalf("createVM made sidecars of %v, want virtiofsd, prep and the network relay", comps)
	}
	dir := r.vc.runDir(spec.RunID)
	if err := os.Chtimes(dir, past, past); err != nil {
		t.Fatal(err)
	}
	removed := func() (n int) {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		for _, it := range items {
			if r.f.containers[it.ID].removed {
				n++
			}
		}
		return n
	}

	// A live run (a create in flight, or one whose QEMU container is being made) keeps everything,
	// even with no minimum age, as the on-connect sweep passes.
	if n, err := r.d.SweepOrphanedSandboxes(context.Background(), 0, func(uuid.UUID) bool { return false }); err != nil || n != 0 || removed() != 0 {
		t.Fatalf("sweep of a live run = %d, %v, %d removed; want nothing", n, err, removed())
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a live run's directory was removed: %v", err)
	}

	n, err := r.d.SweepOrphanedSandboxes(context.Background(), 10*time.Minute, func(uuid.UUID) bool { return true })
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want the one orphaned run", n, err)
	}
	r.f.mu.Lock()
	for _, it := range items {
		if r.f.containers[it.ID].removed != (it.Labels[labelRun] == spec.RunID.String()) {
			t.Errorf("%s removed = %v", it.ID, r.f.containers[it.ID].removed)
		}
	}
	r.f.mu.Unlock()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the orphaned run's directory survived: %v", err)
	}
}

// A container's ref is inspected once while VMs are on, not on every per-ref call, and forgotten
// at its teardown.
func TestVMForRemembersAContainerUntilItsTeardown(t *testing.T) {
	f := newFakeDocker()
	d := newTestDriver(f)
	if err := d.EnableVM(&VMConfig{StateDir: "/tmp/vmx", QEMUImage: "q", CPUModel: "Haswell-v4", MachineType: "pc-q35-10.0", UID: 1000, GID: 1000, KVMGID: "1"}); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	seedSandbox(f, id)
	ref := agentContainerName(id)
	for range 3 {
		if v := d.vmFor(context.Background(), ref); v != nil {
			t.Fatal("a container was taken for a VM")
		}
	}
	f.mu.Lock()
	calls := f.inspectCalls[ref]
	f.mu.Unlock()
	if calls != 1 {
		t.Fatalf("%d inspects of a container's ref, want 1", calls)
	}
	if err := d.KillSandbox(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.notVMs.Load(ref); ok {
		t.Fatal("a torn-down ref is still remembered as a container")
	}
}

// A VM's terminal is its own shell: a watcher would get a shell, not a view of the run's terminal,
// so a watching attach is refused.
func TestVMAttachRefusesAWatcher(t *testing.T) {
	r := newVMRig(t)
	sb, err := r.d.CreateSandbox(context.Background(), vmSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Attach(context.Background(), sb.Ref, runner.AttachOptions{Observer: true}); !errors.Is(err, errVMUnsupported) || !errors.Is(err, runner.ErrObserveUnsupported) {
		t.Fatalf("watching attach = %v, want refused", err)
	}
}

// One sidecar that will not go does not keep the others: each is tried, and every failure is told.
func TestVMSidecarRemovalContinuesPastAFailure(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/workspace/ref", ReadOnly: true}}
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.failRemove = map[string]int{vmfsName(spec.RunID, 0): 1}
	r.f.mu.Unlock()
	err := r.d.removeVMSidecars(context.Background(), spec.RunID)
	if err == nil || !strings.Contains(err.Error(), vmfsName(spec.RunID, 0)) {
		t.Fatalf("removal = %v, want the first share's failure", err)
	}
	if !r.container(t, vmfsName(spec.RunID, 1)).removed || !r.container(t, vmPrepName(spec.RunID, "overlay")).removed {
		t.Fatal("a failed share removal stopped the rest")
	}
}

// bindAt is one folder as a sandbox gets it: its host source and its mode.
type bindAt struct {
	source   string
	readOnly bool
}

// A VM gets exactly the folders a container gets for the same spec: the same sources at the same
// targets with the same read-only or read-write mode, each served by its own virtiofsd (read-only
// both in its bind and in virtiofsd's own flag) and mounted by the guest agent with that mode. No
// VM container binds any other host path than the runner's own VM state and those folders.
func TestVMFolderSharesMatchTheContainerBinds(t *testing.T) {
	root, project := memberSandboxRoot(t)
	ref := filepath.Join(root, "ref")
	if err := os.MkdirAll(ref, 0o755); err != nil {
		t.Fatal(err)
	}
	mounts := []runner.Mount{
		{Source: project, Target: "/home/agent/work", MemberAuthored: true},
		{Source: ref, Target: "/workspace/ref", ReadOnly: true, MemberAuthored: true},
	}

	f := newFakeDocker()
	f.images["busybox:latest"] = true
	cspec := testSpec()
	cspec.Mounts, cspec.UserMountRoots = mounts, []string{root}
	csb, err := newTestDriver(f).CreateSandbox(context.Background(), cspec)
	if err != nil {
		t.Fatal(err)
	}
	container := map[string]bindAt{}
	for _, m := range f.containers[csb.Ref].host.Mounts {
		if m.Type == mount.TypeBind {
			container[m.Target] = bindAt{m.Source, m.ReadOnly}
		}
	}

	r := newVMRig(t)
	spec := vmSpec()
	spec.Mounts, spec.UserMountRoots = mounts, []string{root}
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	vm := map[string]bindAt{}
	for n, gm := range r.mounts {
		fs := r.container(t, vmfsName(spec.RunID, n))
		var share mount.Mount
		for _, m := range fs.host.Mounts {
			if m.Target == "/share" {
				share = m
			}
		}
		if gm.Tag != qemu.ShareTag(n) || share.ReadOnly != gm.ReadOnly || slices.Contains(fs.cfg.Cmd, "--readonly") != gm.ReadOnly {
			t.Fatalf("share %d: guest %+v, bind %+v, virtiofsd %v: one mode everywhere", n, gm, share, fs.cfg.Cmd)
		}
		vm[gm.Target] = bindAt{share.Source, gm.ReadOnly}
	}
	if len(container) != len(mounts) || !maps.Equal(vm, container) {
		t.Fatalf("the VM's folders %v differ from the container's binds %v", vm, container)
	}

	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, c := range r.f.containers {
		if c.cfg.Labels[labelRun] != spec.RunID.String() || strings.HasPrefix(c.name, "wardyn-proxy-") {
			continue
		}
		for _, m := range c.host.Mounts {
			if m.Type == mount.TypeBind && !strings.HasPrefix(m.Source, r.vc.StateDir+"/") && m.Source != project && m.Source != ref {
				t.Errorf("%s binds the host path %s, which is neither the VM's state nor the run's folders", c.name, m.Source)
			}
		}
	}
}

// A folder the container path refuses (the host deny-list, a member folder outside its roots, a
// member run whose roots are gone) is refused for a VM with the container path's own sentence,
// before anything is created.
func TestVMFolderRefusalsAreTheContainerPaths(t *testing.T) {
	root, project := memberSandboxRoot(t)
	outside := filepath.Join(filepath.Dir(root), "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mounts []runner.Mount
		roots  []string
	}{
		"deny-listed source": {mounts: []runner.Mount{{Source: "/var/run/docker.sock", Target: "/home/agent/work"}}},
		"outside its roots":  {mounts: []runner.Mount{{Source: outside, Target: "/home/agent/work", MemberAuthored: true}}, roots: []string{root}},
		"no roots left":      {mounts: []runner.Mount{{Source: project, Target: "/home/agent/work", MemberAuthored: true}}, roots: []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			cspec := testSpec()
			cspec.Mounts, cspec.UserMountRoots = tc.mounts, tc.roots
			_, cerr := newTestDriver(f).CreateSandbox(context.Background(), cspec)

			r := newVMRig(t)
			spec := vmSpec()
			spec.Mounts, spec.UserMountRoots = tc.mounts, tc.roots
			_, err := r.d.CreateSandbox(context.Background(), spec)
			if cerr == nil || err == nil || err.Error() != cerr.Error() {
				t.Fatalf("VM refusal %v, want the container path's %v", err, cerr)
			}
			if len(r.f.containers) != 0 || len(r.f.networks) != 0 {
				t.Fatalf("a refused VM created %d containers, %d networks", len(r.f.containers), len(r.f.networks))
			}
		})
	}
}

// A drive bound to the runner is shared as a folder is: its own virtiofsd, holding only the person's
// home, read-only in the bind, in virtiofsd's flag and in the guest's mount. A runtime that declares
// a recursive read-only bind gets one; one that does not gets a plain read-only bind and no warning
// that a submount could be writable, because virtiofsd's flag covers it.
func TestVMDriveShareIsReadOnlyAtEveryLayer(t *testing.T) {
	for name, rro := range map[string]bool{"a runtime with recursive binds": true, "a runtime without": false} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			was := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(was) })

			root, home := driveHostRoot(t)
			r := newVMRig(t)
			r.d.cfg.UserDriveHostRoots = []string{root}
			if !rro {
				r.f.info = infoWithRuntimes(runtimeRunsc)
				r.f.info.DefaultRuntime = runtimeRunsc
			}
			spec := vmSpec()
			spec.Drives = []types.DriveMount{*hostPathDrive(home)}
			if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			if len(r.mounts) != 1 || r.mounts[0] != (guestagent.Mount{Tag: qemu.ShareTag(0), Target: runner.DriveTarget, ReadOnly: true}) {
				t.Fatalf("guest mounts %+v, want the drive, read-only, at its target", r.mounts)
			}
			fs := r.container(t, vmfsName(spec.RunID, 0))
			if !slices.Contains(fs.cfg.Cmd, "--readonly") || mountSource(fs, "/share") != home {
				t.Fatalf("virtiofsd %v with %+v, want --readonly over the home alone", fs.cfg.Cmd, fs.host.Mounts)
			}
			for _, m := range fs.host.Mounts {
				if m.Target != "/share" {
					continue
				}
				recursive := m.BindOptions != nil && m.BindOptions.ReadOnlyForceRecursive
				if !m.ReadOnly || recursive != rro {
					t.Fatalf("the share's bind %+v, want read-only, recursive %v", m, rro)
				}
			}
			if strings.Contains(logged.String(), "could be writable") {
				t.Fatalf("a VM's read-only drive warned of a writable submount: %s", logged.String())
			}
		})
	}
}

// A home the container path refuses (a link at a sibling's home, a link out of the drive's root, a
// runner with no drive roots) is refused for a VM too, before anything is created.
func TestVMDriveRefusalsCreateNothing(t *testing.T) {
	root, home := driveHostRoot(t)
	outside := t.TempDir()
	for link, to := range map[string]string{"carol": home, "dave": outside} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	at := func(name string) types.DriveMount {
		d := hostPathDrive(filepath.Join(root, name))
		d.HomeName = name
		return *d
	}
	for name, tc := range map[string]struct {
		drive types.DriveMount
		roots []string
	}{
		"a link at a sibling's home":   {drive: at("carol"), roots: []string{root}},
		"a link out of the root":       {drive: at("dave"), roots: []string{root}},
		"a runner with no drive roots": {drive: at("alice")},
	} {
		t.Run(name, func(t *testing.T) {
			r := newVMRig(t)
			r.d.cfg.UserDriveHostRoots = tc.roots
			spec := vmSpec()
			spec.Drives = []types.DriveMount{tc.drive}
			if _, err := r.d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "denied user drive") {
				t.Fatalf("err = %v, want denied user drive", err)
			}
			if len(r.f.containers) != 0 || len(r.f.networks) != 0 {
				t.Fatalf("a refused VM created %d containers, %d networks", len(r.f.containers), len(r.f.networks))
			}
		})
	}
}

// The virtiofsd probe runs the QEMU image's virtiofsd as hardened as a share's container, and only
// its clean exit lets the runner share folders into VMs.
func TestVMProbeVirtiofsdNeedsItsCleanExit(t *testing.T) {
	for _, code := range []int{0, 127} {
		f := newFakeDocker()
		f.images["q"] = true
		var probe *createdContainer
		f.onStart = func(c *createdContainer) {
			probe = c
			c.state = &container.State{Status: "exited", ExitCode: code}
		}
		err := newTestDriver(f).probeVirtiofsd(context.Background(), VMConfig{QEMUImage: "q", UID: 1000, GID: 1000})
		if (err == nil) != (code == 0) {
			t.Fatalf("virtiofsd exit %d: probe = %v", code, err)
		}
		if probe == nil || !slices.Equal(probe.cfg.Cmd, []string{qemu.VirtiofsdArgs(0, false, 1000, 1000)[0], "--version"}) || probe.cfg.User != "1000:1000" ||
			string(probe.host.NetworkMode) != "none" || !probe.host.ReadonlyRootfs || !slices.Equal(probe.host.CapDrop, []string{"ALL"}) || len(probe.host.Mounts) != 0 {
			t.Fatalf("the probe container %+v %+v: virtiofsd --version, unprivileged, no network, no mount", probe.cfg, probe.host)
		}
		if !probe.removed {
			t.Fatal("the probe container was left behind")
		}
	}
}

// A lapsed lease stops a VM's proxy and nothing else: the guest keeps running with no network path
// (OFFLINE-VM rule b), and the proxy's decisions are settled.
func TestVMStopProxyLeavesTheGuestRunning(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.d.StopProxy(ctx, sb.Ref); err != nil {
		t.Fatal(err)
	}
	if c := r.container(t, proxyContainerName(spec.RunID)); !c.removed {
		t.Fatal("StopProxy left the VM's proxy")
	}
	if c := r.container(t, sb.Ref); c.removed || c.state == nil || !c.state.Running {
		t.Fatalf("StopProxy touched the VM: %+v", c.state)
	}
	r.mu.Lock()
	powered := slices.Contains(r.qmp, "system_powerdown")
	r.mu.Unlock()
	if powered {
		t.Fatal("StopProxy powered the guest down")
	}
}

// EndVM, which the runner calls when a VM run's audit spool is full, ends a VM as the lease end
// does: the guest is powered down, the QEMU container stopped but kept, the proxy removed. A container
// run and an unknown run are left alone (OFFLINE-VM rule c).
func TestVMEndVMEndsOnlyAVM(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if isVM, err := r.d.EndVM(ctx, uuid.New()); isVM || err != nil {
		t.Fatalf("EndVM of an unknown run = %v, %v; want false, nil", isVM, err)
	}
	if c := r.container(t, sb.Ref); !c.state.Running {
		t.Fatal("EndVM of another run touched this VM")
	}
	if isVM, err := r.d.EndVM(ctx, spec.RunID); !isVM || err != nil {
		t.Fatalf("EndVM = %v, %v; want true, nil", isVM, err)
	}
	r.mu.Lock()
	powered := slices.Contains(r.qmp, "system_powerdown")
	r.mu.Unlock()
	if !powered {
		t.Fatal("EndVM stopped the guest without asking it to power down")
	}
	if c := r.container(t, sb.Ref); c.removed || c.state.Running {
		t.Fatalf("the VM after EndVM: removed %v, state %+v; want stopped and kept", c.removed, c.state)
	}
	if c := r.container(t, proxyContainerName(spec.RunID)); !c.removed {
		t.Fatal("EndVM left the VM's proxy")
	}
	if c := r.container(t, vmnetName(spec.RunID)); !c.removed {
		t.Fatal("EndVM left the VM's network relay")
	}
}

func TestVMEndVMLeavesAContainerRunAlone(t *testing.T) {
	r := newVMRig(t)
	r.f.images["busybox:latest"] = true
	spec := testSpec()
	spec.RunID = uuid.New()
	sb, err := r.d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if isVM, err := r.d.EndVM(context.Background(), spec.RunID); isVM || err != nil {
		t.Fatalf("EndVM of a container run = %v, %v; want false, nil", isVM, err)
	}
	if c := r.container(t, sb.Ref); c.removed || !c.state.Running {
		t.Fatalf("EndVM touched a container run: %+v", c.state)
	}
	if c := r.container(t, proxyContainerName(spec.RunID)); c.removed {
		t.Fatal("EndVM removed a container run's proxy")
	}
}

// An engine that cannot say what a run is never reads as "not a VM": EndVM answers the error and
// touches nothing, so the runner's next pass ends the VM once the engine answers.
func TestVMEndVMFailsClosedWhenTheEngineCannotInspect(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d2 := newTestDriver(r.f) // a restarted driver: it must inspect to find the VM
	if err := d2.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.inspectFailures = 1
	r.f.mu.Unlock()
	if isVM, err := d2.EndVM(ctx, spec.RunID); isVM || err == nil {
		t.Fatalf("EndVM with the engine failing = %v, %v; want an error", isVM, err)
	}
	if c := r.container(t, sb.Ref); !c.state.Running {
		t.Fatal("a failed inspect still stopped the VM")
	}
	if isVM, err := d2.EndVM(ctx, spec.RunID); !isVM || err != nil {
		t.Fatalf("EndVM once the engine answers = %v, %v; want true, nil", isVM, err)
	}
	if c := r.container(t, sb.Ref); c.state.Running {
		t.Fatal("the VM kept running after EndVM succeeded")
	}
}

// vmExecCreates counts the docker execs the fake engine was asked to create.
func (r *vmRig) vmExecCreates() int {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	return len(r.f.execLog)
}

func (r *vmRig) failNextInspect() {
	r.f.mu.Lock()
	r.f.inspectFailures = 1
	r.f.mu.Unlock()
}

// A restarted driver whose one inspect of a VM fails never takes the VM for a container: every
// guest verb answers an error and creates no docker exec in the QEMU container, and once the engine
// answers, the verbs reach the guest. A stop needs no answer.
func TestVMVerbsFailClosedWhenTheLookupFails(t *testing.T) {
	r := newVMRig(t)
	ctx := context.Background()
	spec := vmSpec()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d2 := newTestDriver(r.f) // a restarted driver: it must inspect to find the VM
	if err := d2.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	before := r.vmExecCreates()
	for name, verb := range map[string]func() error{
		"attach": func() error { _, err := d2.Attach(ctx, sb.Ref, runner.AttachOptions{}); return err },
		"exec":   func() error { _, err := d2.Exec(ctx, sb.Ref, []string{"true"}); return err },
		"exec_stream": func() error {
			_, err := d2.ExecStream(ctx, sb.Ref, runner.ExecSpec{Argv: []string{"true"}})
			return err
		},
		"start":             func() error { return d2.StartSandbox(ctx, sb.Ref) },
		"can_replace_proxy": func() error { return d2.CanReplaceProxy(ctx, sb.Ref) },
		"replace_proxy":     func() error { return d2.ReplaceProxy(ctx, sb.Ref, []byte("{}")) },
	} {
		r.failNextInspect()
		if err := verb(); err == nil || errors.Is(err, errVMUnsupported) {
			t.Errorf("%s with the engine failing = %v, want the engine's error", name, err)
		}
	}
	if n := r.vmExecCreates(); n != before {
		t.Fatalf("%d docker execs created in the QEMU container, want 0", n-before)
	}

	// The engine answers again: the same driver finds the VM and the verbs go to the guest agent.
	if _, err := d2.Attach(ctx, sb.Ref, runner.AttachOptions{Observer: true}); !errors.Is(err, runner.ErrObserveUnsupported) {
		t.Fatalf("watching attach after the engine answered = %v, want the VM's own refusal", err)
	}
	es, err := d2.ExecStream(ctx, sb.Ref, runner.ExecSpec{Argv: []string{"sh", "-c", "echo from-the-guest"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = es.Stdin.Close()
	var so, se bytes.Buffer
	done := make(chan struct{})
	go func() { _, _ = se.ReadFrom(es.Stderr); close(done) }()
	_, _ = so.ReadFrom(es.Stdout)
	<-done
	if code, err := es.Wait(); err != nil || code != 0 || so.String() != "from-the-guest\n" {
		t.Fatalf("exec stream after the engine answered: %d %v %q", code, err, so.String())
	}
	if _, err := d2.Exec(ctx, sb.Ref, []string{"sh", "-c", "exit 4"}); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if code, err := d2.Wait(wctx, sb.Ref); err != nil || code != 4 {
		t.Fatalf("Wait after the engine answered = %d, %v", code, err)
	}
	if n := r.vmExecCreates(); n != before {
		t.Fatalf("%d docker execs created in the QEMU container, want 0", n-before)
	}

	d3 := newTestDriver(r.f) // restarted again: its stop meets a failed inspect
	if err := d3.EnableVM(r.vc); err != nil {
		t.Fatal(err)
	}
	r.failNextInspect()
	if err := d3.StopSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("stop after a failed inspect = %v", err)
	}
	if c := r.container(t, sb.Ref); !c.removed {
		t.Fatal("a stop that met a failed inspect left the VM")
	}
}

// A runner restarted with Linux VM sandboxes off still knows a VM it made by its container: every
// guest verb is refused with a plain sentence and creates no docker exec in the QEMU container, and
// the VM can still be ended and stopped.
func TestVMVerbsRefusedWhenVMsWentOff(t *testing.T) {
	r := newVMRig(t)
	ctx := context.Background()
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}} // a folder share for EndVM to remove
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d2 := newTestDriver(r.f) // restarted with Linux VM sandboxes off: no EnableVM
	before := r.vmExecCreates()
	for name, verb := range map[string]func() error{
		"attach": func() error { _, err := d2.Attach(ctx, sb.Ref, runner.AttachOptions{}); return err },
		"exec":   func() error { _, err := d2.Exec(ctx, sb.Ref, []string{"true"}); return err },
		"exec_stream": func() error {
			_, err := d2.ExecStream(ctx, sb.Ref, runner.ExecSpec{Argv: []string{"true"}})
			return err
		},
		"start":             func() error { return d2.StartSandbox(ctx, sb.Ref) },
		"can_replace_proxy": func() error { return d2.CanReplaceProxy(ctx, sb.Ref) },
		"replace_proxy":     func() error { return d2.ReplaceProxy(ctx, sb.Ref, []byte("{}")) },
	} {
		if err := verb(); !errors.Is(err, errVMUnreachable) {
			t.Errorf("%s on a VM with VM sandboxes off = %v, want refused", name, err)
		}
	}
	if err := d2.RecoverOutput(ctx, sb.Ref, &bytes.Buffer{}); !errors.Is(err, runner.ErrOutputUnrecoverable) {
		t.Errorf("recover output on a VM with VM sandboxes off = %v, want unrecoverable", err)
	}
	if n := r.vmExecCreates(); n != before {
		t.Fatalf("%d docker execs created in the QEMU container, want 0", n-before)
	}
	if _, err := d2.vmLookup(ctx, sb.Ref); !errors.Is(err, errVMUnreachable) {
		t.Fatalf("a second lookup = %v: a VM must never be remembered as a container", err)
	}

	if c := r.container(t, vmfsName(spec.RunID, 0)); c.removed {
		t.Fatal("the VM's file share was gone before EndVM")
	}
	if isVM, err := d2.EndVM(ctx, spec.RunID); !isVM || err != nil {
		t.Fatalf("EndVM with VM sandboxes off = %v, %v; want true, nil", isVM, err)
	}
	if c := r.container(t, sb.Ref); c.removed || c.state.Running {
		t.Fatalf("the VM after EndVM: removed %v, state %+v; want stopped and kept", c.removed, c.state)
	}
	if c := r.container(t, proxyContainerName(spec.RunID)); !c.removed {
		t.Fatal("EndVM left the VM's proxy")
	}
	if c := r.container(t, vmfsName(spec.RunID, 0)); !c.removed {
		t.Fatal("EndVM with VM sandboxes off left the VM's file share")
	}
	if err := d2.StopSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("stop with VM sandboxes off = %v", err)
	}
	if c := r.container(t, sb.Ref); !c.removed {
		t.Fatal("a stop with VM sandboxes off left the VM")
	}
}

// Both lease ends of a VM made while Linux VM sandboxes were on remove its network relay and file shares once they
// are off, and answer a sidecar that would not go, so the end is asked again.
func TestVMEndWithVMsOffRemovesItsSidecars(t *testing.T) {
	for name, end := range map[string]func(d *Driver, ref string) error{
		"end":    func(d *Driver, ref string) error { return d.EndSandbox(context.Background(), ref) },
		"end at": func(d *Driver, ref string) error { return d.EndSandboxAt(context.Background(), ref, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newVMRig(t)
			spec := vmSpec()
			spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}}
			sb, err := r.d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			d := newTestDriver(r.f) // restarted with Linux VM sandboxes off: no EnableVM
			r.f.failRemove = map[string]int{vmnetName(spec.RunID): 1}
			if err := end(d, sb.Ref); err == nil || !strings.Contains(err.Error(), vmnetName(spec.RunID)) {
				t.Fatalf("an end whose relay would not go = %v, want its removal error", err)
			}
			if err := end(d, sb.Ref); err != nil {
				t.Fatalf("the end asked again = %v", err)
			}
			for _, sidecar := range []string{vmnetName(spec.RunID), vmfsName(spec.RunID, 0)} {
				if c := r.container(t, sidecar); !c.removed {
					t.Errorf("the end left %s", sidecar)
				}
			}
			if c := r.container(t, sb.Ref); c.removed || c.state.Running {
				t.Errorf("the VM after its end: removed %v, state %+v; want stopped and kept", c.removed, c.state)
			}
		})
	}
}

// An end during which the engine could not say whether the ref is a VM is done only once the VM's sidecars are gone:
// the ref is asked again, and an engine that still cannot say leaves the end unanswered.
func TestVMEndWithFailedLookupsNeverLeavesASidecar(t *testing.T) {
	const never = 1000 // more than an end asks
	for _, failures := range []int{1, 2, 3, 4, 5, never} {
		r := newVMRig(t)
		spec := vmSpec()
		spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}}
		ctx := context.Background()
		sb, err := r.d.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		d := newTestDriver(r.f)
		if err := d.EnableVM(r.vc); err != nil {
			t.Fatal(err)
		}
		fail := func(n int) {
			r.f.mu.Lock()
			r.f.inspectFailures = n
			r.f.mu.Unlock()
		}
		fail(failures)
		err = runner.KeptDespiteAWSCacheWipe(ctx, sb.Ref, d.EndSandbox(ctx, sb.Ref))
		if failures == never && err == nil {
			t.Error("the end was answered as done by an engine that never said what the ref is")
		}
		fail(0)
		if err != nil {
			if err := d.EndSandbox(ctx, sb.Ref); err != nil {
				t.Fatalf("%d failed inspects: the end asked again = %v", failures, err)
			}
		}
		for _, sidecar := range []string{vmnetName(spec.RunID), vmfsName(spec.RunID, 0)} {
			if !r.container(t, sidecar).removed {
				t.Errorf("%d failed inspects: a finished end left %s", failures, sidecar)
			}
		}
	}
}

// An end cut short (the runner stopping, a cancelled pass) can leave the guest asked to power down, the
// proxy running and the producer unsettled. The next EndVM finishes it: the proxy is removed, the
// producer settled, the stopped VM kept, and an end of a VM already ended answers nothing wrong.
func TestVMEndVMConvergesAfterAPartialEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  func(t *testing.T, r *vmRig, d *Driver, runID uuid.UUID, agent string)
	}{
		{"the agent stop is cancelled", func(t *testing.T, r *vmRig, d *Driver, runID uuid.UUID, agent string) {
			r.f.stopFailures = map[string]int{agent: 1}
			if isVM, err := d.EndVM(context.Background(), runID); !isVM || err == nil {
				t.Fatalf("EndVM with its agent stop cancelled = %v, %v; want true and an error", isVM, err)
			}
		}},
		{"the agent stopped, the proxy not yet", func(t *testing.T, r *vmRig, _ *Driver, _ uuid.UUID, agent string) {
			if _, err := r.f.ContainerStop(context.Background(), agent, client.ContainerStopOptions{}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newVMRig(t)
			rid, sink := uuid.NewString(), newFakeSink()
			r.d.cfg.RunnerID, r.d.cfg.DecisionSink, r.d.cfg.Evidence = rid, sink, &memEvidence{m: map[uuid.UUID][]byte{}}
			spec := vmSpec()
			spec.Labels = map[string]string{runner.LabelRunnerID: rid}
			ctx := context.Background()
			sb, err := r.d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			settled := func() bool {
				sink.mu.Lock()
				defer sink.mu.Unlock()
				return slices.Contains(sink.calls, "gone")
			}
			tc.cut(t, r, r.d, spec.RunID, sb.Ref)
			if c := r.container(t, proxyContainerName(spec.RunID)); c.removed || settled() {
				t.Fatalf("the partial end already removed the proxy (%v) or settled the producer (%v)", c.removed, settled())
			}
			for _, step := range []string{"finishing", "repeating"} {
				if isVM, err := r.d.EndVM(ctx, spec.RunID); !isVM || err != nil {
					t.Fatalf("EndVM %s = %v, %v; want true, nil", step, isVM, err)
				}
				if c := r.container(t, sb.Ref); c.removed || c.state.Running {
					t.Fatalf("after %s: the VM removed %v, state %+v; want stopped and kept", step, c.removed, c.state)
				}
				if c := r.container(t, proxyContainerName(spec.RunID)); !c.removed {
					t.Fatalf("after %s: the VM's proxy is still there", step)
				}
				if !settled() {
					t.Fatalf("after %s: the producer was never settled (ProducerGone)", step)
				}
			}
		})
	}
}

// A managed file with no mode reaches the guest at the default, never 0000; a set mode is kept.
func TestVMGuestFilesResolveAnUnsetMode(t *testing.T) {
	got := vmGuestFiles([]runner.ManagedFile{
		{Path: "/etc/claude-code/managed-settings.json", Content: []byte("{}")},
		{Path: "/etc/claude-code/other.json", Mode: 0o600, AgentOwned: true},
	})
	if len(got) != 2 {
		t.Fatalf("files = %d, want 2", len(got))
	}
	if got[0].Mode != runner.DefaultManagedFileMode {
		t.Errorf("unset mode reached the guest as %04o, want %04o", got[0].Mode, runner.DefaultManagedFileMode)
	}
	if got[1].Mode != 0o600 || !got[1].AgentOwned {
		t.Errorf("a set mode or owner was changed: %+v", got[1])
	}
}

// A requested or default (soft) disk size is advisory for a VM: the run starts.
func TestVMSoftDiskSizeStillCreates(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	spec.Resources.DiskMiB, spec.Resources.DiskMiBSoft = 2048, true
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("a soft disk size refused a VM run: %v", err)
	}
}

// A kept end of a VM wipes the AWS credential caches in the guest before powering down, for a run
// staged an AWS profile; a failed wipe is answered; a run with no profile runs no wipe.
func TestVMEndWipesAWSCachesInTheGuest(t *testing.T) {
	for name, tc := range map[string]struct {
		profile bool
		script  string
		wiped   bool
		failed  bool
	}{
		"staged profile":    {profile: true, script: `echo wiped > "$MARK"`, wiped: true},
		"the wipe fails":    {profile: true, script: `exit 3`, failed: true},
		"no staged profile": {script: `echo wiped > "$MARK"`},
	} {
		t.Run(name, func(t *testing.T) {
			mark := filepath.Join(t.TempDir(), "mark")
			old := awsCacheWipeArgv
			awsCacheWipeArgv = []string{"sh", "-c", "MARK=" + mark + "; " + tc.script}
			t.Cleanup(func() { awsCacheWipeArgv = old })
			r := newVMRig(t)
			spec := vmSpec()
			if tc.profile {
				spec.Env = map[string]string{runner.AWSProfileRecordEnv: "cHJvZmlsZQ=="}
			}
			sb, err := r.d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			err = r.d.EndSandbox(context.Background(), sb.Ref)
			if got := errors.Is(err, runner.ErrAWSCacheWipeFailed); got != tc.failed || (err != nil && !tc.failed) {
				t.Fatalf("EndSandbox = %v, want ErrAWSCacheWipeFailed %v", err, tc.failed)
			}
			if _, serr := os.Stat(mark); (serr == nil) != tc.wiped {
				t.Errorf("wipe ran = %v, want %v", serr == nil, tc.wiped)
			}
			r.mu.Lock()
			powered := slices.Contains(r.qmp, "system_powerdown")
			r.mu.Unlock()
			if !powered {
				t.Error("a wipe outcome stopped the end before the guest was powered down")
			}
		})
	}
}

// A share cleanup that fails once is answered by the end and finished by its retry, with the QEMU
// container (and so the kept disk) retained throughout.
func TestVMEndRetriesAShareCleanup(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/workspace/ref", ReadOnly: true}}
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	second := vmfsName(spec.RunID, 1)
	r.f.mu.Lock()
	r.f.failRemove = map[string]int{second: 1}
	r.f.mu.Unlock()
	if err := r.d.EndSandbox(ctx, sb.Ref); err == nil || !strings.Contains(err.Error(), second) {
		t.Fatalf("EndSandbox = %v, want the second share's failure", err)
	}
	if !r.container(t, vmfsName(spec.RunID, 0)).removed || r.container(t, second).removed {
		t.Fatal("the first end did not remove share 0 and leave share 1")
	}
	if err := r.d.EndSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("the retry = %v, want it to converge", err)
	}
	if !r.container(t, second).removed {
		t.Fatal("the retry left share 1")
	}
	if c := r.container(t, sb.Ref); c.removed || c.state.Running {
		t.Fatalf("the QEMU container after the end = removed %v, %+v; want stopped and kept", c.removed, c.state)
	}
}

// A restarted driver that cannot classify a ref (the engine's inspect fails) never takes it for a
// container: the sign-in verbs and the AWS wipe fail closed, run nothing in the QEMU container, and
// a retry once the engine answers reaches the right place.
func TestVMLookupFailureFailsTheSigninVerbsAndWipeClosed(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	old := awsCacheWipeArgv
	awsCacheWipeArgv = []string{"sh", "-c", "echo wiped > " + mark}
	t.Cleanup(func() { awsCacheWipeArgv = old })
	r := newVMRig(t)
	spec := vmSpec()
	spec.Env = map[string]string{runner.AWSProfileRecordEnv: "cHJvZmlsZQ=="}
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	fail := func(n int) {
		r.f.mu.Lock()
		r.f.inspectFailures = n
		r.f.mu.Unlock()
	}
	fresh := func() *Driver {
		d := newTestDriver(r.f)
		if err := d.EnableVM(r.vc); err != nil {
			t.Fatal(err)
		}
		return d
	}

	d := fresh()
	fail(1)
	if err := d.SignalMain(ctx, sb.Ref, "SIGSTOP"); err == nil || errors.Is(err, runner.ErrSigninUnsupported) {
		t.Errorf("SignalMain with the lookup failing = %v, want the lookup's error", err)
	}
	d = fresh()
	fail(1)
	if _, err := d.ExecStreamAs(ctx, sb.Ref, runner.SigninPersonUser, runner.ExecSpec{Argv: []string{"true"}}); err == nil || errors.Is(err, runner.ErrSigninUnsupported) {
		t.Errorf("ExecStreamAs with the lookup failing = %v, want the lookup's error", err)
	}
	if c := r.container(t, sb.Ref); !c.state.Running || c.state.Paused {
		t.Errorf("the QEMU container after the failed lookups = %+v, want untouched", c.state)
	}
	d = fresh()
	if err := d.SignalMain(ctx, sb.Ref, "SIGSTOP"); !errors.Is(err, runner.ErrSigninUnsupported) {
		t.Errorf("SignalMain once the lookup answers = %v, want ErrSigninUnsupported", err)
	}

	d = fresh()
	fail(2) // the wipe's own inspect, then the lookup's
	if err := d.wipeAWSCaches(ctx, sb.Ref); !errors.Is(err, runner.ErrAWSCacheWipeFailed) {
		t.Errorf("wipe with the lookup failing = %v, want ErrAWSCacheWipeFailed", err)
	}
	r.f.mu.Lock()
	execs := len(r.f.execLog)
	r.f.mu.Unlock()
	if _, serr := os.Stat(mark); serr == nil || execs != 0 {
		t.Errorf("the failed lookup ran a wipe: guest wrote %v, %d container execs", serr == nil, execs)
	}
	if err := d.wipeAWSCaches(ctx, sb.Ref); err != nil {
		t.Fatalf("wipe once the lookup answers = %v", err)
	}
	if _, serr := os.Stat(mark); serr != nil {
		t.Errorf("the retry did not wipe in the guest: %v", serr)
	}
}

// An end whose lookups fail still stops the QEMU container: the wipe reports failed (so the audit
// row says so), and containment never waits on a lookup or a wipe.
func TestVMEndStopsTheContainerWhenTheLookupFails(t *testing.T) {
	for name, failures := range map[string]int{
		"the wipe's lookup fails":                   2,
		"the wipe's and the end's own lookups fail": 3,
	} {
		t.Run(name, func(t *testing.T) {
			r := newVMRig(t)
			spec := vmSpec()
			spec.Env = map[string]string{runner.AWSProfileRecordEnv: "cHJvZmlsZQ=="}
			ctx := context.Background()
			sb, err := r.d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			d := newTestDriver(r.f)
			if err := d.EnableVM(r.vc); err != nil {
				t.Fatal(err)
			}
			r.f.mu.Lock()
			r.f.inspectFailures = failures
			r.f.mu.Unlock()
			if err := d.EndSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrAWSCacheWipeFailed) {
				t.Fatalf("EndSandbox = %v, want ErrAWSCacheWipeFailed", err)
			}
			if c := r.container(t, sb.Ref); c.removed || c.state.Running {
				t.Fatalf("the QEMU container after the end = removed %v, %+v; want stopped and kept", c.removed, c.state)
			}
			if !r.container(t, proxyContainerName(spec.RunID)).removed {
				t.Error("the end left the run's proxy")
			}
		})
	}
}

// An end whose AWS cache wipe failed and whose share cleanup failed too has not finished: the cleanup's
// failure reaches the caller with no wipe warning that would make it a success, and the retry that clears
// the share answers the warning alone, which the runner takes as a finished end.
func TestVMEndWithAFailedWipeStillAnswersAShareCleanup(t *testing.T) {
	old := awsCacheWipeArgv
	awsCacheWipeArgv = []string{"sh", "-c", "exit 3"}
	t.Cleanup(func() { awsCacheWipeArgv = old })
	r := newVMRig(t)
	spec := vmSpec()
	spec.Env = map[string]string{runner.AWSProfileRecordEnv: "cHJvZmlsZQ=="}
	spec.Mounts = []runner.Mount{{Source: t.TempDir(), Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/workspace/ref", ReadOnly: true}}
	ctx := context.Background()
	sb, err := r.d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	second := vmfsName(spec.RunID, 1)
	r.f.mu.Lock()
	r.f.failRemove = map[string]int{second: 1}
	r.f.mu.Unlock()
	err = r.d.EndSandbox(ctx, sb.Ref)
	if err == nil || !strings.Contains(err.Error(), second) || errors.Is(err, runner.ErrAWSCacheWipeFailed) {
		t.Fatalf("EndSandbox = %v, want the second share's failure and no wipe warning", err)
	}
	if runner.KeptDespiteAWSCacheWipe(ctx, sb.Ref, err) == nil {
		t.Fatal("the runner answered an end that left a share as finished")
	}
	err = r.d.EndSandbox(ctx, sb.Ref)
	if !errors.Is(err, runner.ErrAWSCacheWipeFailed) || runner.KeptDespiteAWSCacheWipe(ctx, sb.Ref, err) != nil {
		t.Fatalf("the retry = %v, want the wipe warning alone", err)
	}
	if !r.container(t, second).removed {
		t.Fatal("the retry left share 1")
	}
}

// A folder inside another writable folder gets its mountpoint made in that folder on the host, as a container's
// runtime makes it, since the guest's root may not create there. One inside a read-only folder gets none, and a
// link inside the outer folder cannot carry the mountpoint out of it.
func TestVMNestedShareGetsItsMountpointOnTheHost(t *testing.T) {
	ws, ro := t.TempDir(), t.TempDir()
	r := newVMRig(t)
	spec := vmSpec()
	spec.Mounts = []runner.Mount{{Source: ws, Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/home/agent/work/ref/data", ReadOnly: true},
		{Source: ro, Target: "/workspace/ref", ReadOnly: true}, {Source: t.TempDir(), Target: "/workspace/ref/in"}}
	if _, err := r.d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(ws, "ref", "data")); err != nil || !fi.IsDir() {
		t.Fatalf("the nested folder's mountpoint in the outer folder: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(ro, "in")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mountpoint was made in a read-only folder: %v", err)
	}

	outside, ws2 := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws2, "link")); err != nil {
		t.Fatal(err)
	}
	spec = vmSpec()
	spec.Mounts = []runner.Mount{{Source: ws2, Target: "/home/agent/work"}, {Source: t.TempDir(), Target: "/home/agent/work/link/in"}}
	if _, err := newVMRig(t).d.CreateSandbox(context.Background(), spec); err == nil {
		t.Fatal("a mountpoint behind a link out of the outer folder was accepted")
	}
	if _, err := os.Lstat(filepath.Join(outside, "in")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the mountpoint was made outside the outer folder: %v", err)
	}
}

// requireClassLabel fails unless every container and network of the run the fake holds carries the class label class,
// and the fake holds some of each: a VM run's helper and proxy containers are labelled as its agent is. The short-lived
// disk-prep containers and the probes are not the run's sandbox and carry no class label.
func requireClassLabel(t *testing.T, f *fakeDocker, class types.ConfinementClass) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.containers) < 2 || len(f.networks) == 0 {
		t.Fatalf("the create made %d containers and %d networks, want its agent, a proxy and a network", len(f.containers), len(f.networks))
	}
	for name, c := range f.containers {
		if c.cfg.Labels[labelRun] == "" || c.cfg.Labels[labelComponent] == componentVMPrep {
			continue
		}
		if got := c.cfg.Labels[labelConfinementClass]; got != string(class) {
			t.Errorf("container %s class label = %q, want %s", name, got, class)
		}
	}
	for name, n := range f.networks {
		if got := n.Labels[labelConfinementClass]; got != string(class) {
			t.Errorf("network %s class label = %q, want %s", name, got, class)
		}
	}
}

// A Linux VM run that named CC1 is the CC3 sandbox, and every object its create makes says so.
func TestCreateVM_ObjectsCarryTheEnforcedClass(t *testing.T) {
	r := newVMRig(t)
	spec := vmSpec()
	if spec.ConfinementClass != types.CC1 {
		t.Fatalf("the fixture names %s, want CC1", spec.ConfinementClass)
	}
	if sb, err := r.d.CreateSandbox(context.Background(), spec); err != nil || sb.EnforcedClass != types.CC3 {
		t.Fatalf("CreateSandbox = %+v, %v; want CC3", sb, err)
	}
	requireClassLabel(t, r.f, types.CC3)
}
