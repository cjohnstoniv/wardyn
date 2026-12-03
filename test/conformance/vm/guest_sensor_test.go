// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && vm

package vm

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/qemu"
)

// fakeControlPlane is the control plane the run's proxy talks to: one static binary that records each request
// as a JSON line and answers 202 {"accepted":N} for the N events of a forward (201 {"recorded":true} on the silence
// door): the shape the run's proxy takes as a committed batch (proxy.GuestBatchCommitted). TestFakeControlPlaneAnswer
// pins it. ADDR and LOG override the listen address and log file, for that test; it prints the bound address as one
// "listening <addr>" line, so ADDR may end in :0.
const fakeControlPlane = `package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	var mu sync.Mutex
	f, err := os.OpenFile(env("LOG", "/rec/log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		panic(err)
	}
	ln, err := net.Listen("tcp", env("ADDR", "127.0.0.1:8080"))
	if err != nil {
		panic(err)
	}
	_, _ = os.Stdout.WriteString("listening " + ln.Addr().String() + "\n")
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		line, _ := json.Marshal(map[string]string{"path": r.URL.Path, "auth": r.Header.Get("Authorization"),
			"key": r.Header.Get("X-Wardyn-Guest-Sensor-Proxy"), "body": string(b)})
		mu.Lock()
		_, _ = f.Write(append(line, '\n'))
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/silence") {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "{\"recorded\":true}")
			return
		}
		var in struct {
			Events []json.RawMessage ` + "`json:\"events\"`" + `
		}
		_ = json.Unmarshal(b, &in)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "{\"accepted\":"+strconv.Itoa(len(in.Events))+"}")
	}))
}
`

type recordedCall struct{ Path, Auth, Key, Body string }

func secret43() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// startFakeControlPlane builds the recorder and starts it in the proxy's own network namespace, as soon as the
// run's proxy is running, so it answers on the proxy's 127.0.0.1:8080. It returns a reader of what it recorded and
// a reader of why the control plane could not be started, which is nil while it is starting or once it has started.
func startFakeControlPlane(t *testing.T, cli *dockerclient.Client, runID uuid.UUID) (func() []recordedCall, func() error) {
	t.Helper()
	src := t.TempDir()
	for name, body := range map[string]string{"main.go": fakeControlPlane, "go.mod": "module fakecp\n\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	cmd := exec.Command("go", "build", "-o", filepath.Join(bin, "cp"), ".")
	cmd.Dir, cmd.Env = src, append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build the fake control plane: %v\n%s", err, out)
	}
	rec := t.TempDir()
	if err := os.Chmod(rec, 0o777); err != nil {
		t.Fatal(err)
	}
	proxy := "wardyn-proxy-" + runID.String()
	name := "wardyn-vmconf-cp-" + runID.String()[:8]
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), name, dockerclient.ContainerRemoveOptions{Force: true})
	})
	// The worker runs under its own context, cancelled and joined by the first cleanup to run (the last one
	// registered), so it never outlives the test, the helper container's removal or the temp dirs it mounts. It
	// reports through cpErr, which the test reads while it is live, never through t.
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	done := make(chan struct{})
	var workerErr error
	go func() {
		defer close(done)
		last := errors.New("the run's proxy never reached running")
		// Join the proxy only once it is Running: a proxy that was created but is about to be removed and created
		// again (the driver does that when it cannot give the proxy its MAC address) has no namespace to join, so
		// every failure here, including a proxy that vanishes between the inspect and the create, is tried again
		// against whatever proxy is there next, until the deadline.
		for ; wctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
			insp, err := cli.ContainerInspect(wctx, proxy, dockerclient.ContainerInspectOptions{})
			if err != nil {
				last = fmt.Errorf("inspect the proxy: %w", err)
				continue
			}
			if insp.Container.State == nil || !insp.Container.State.Running {
				continue
			}
			c, err := cli.ContainerCreate(wctx, dockerclient.ContainerCreateOptions{Name: name,
				Config: &container.Config{Image: "busybox:latest", Cmd: []string{"/cp/cp"}},
				HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode("container:" + proxy),
					Mounts: []mount.Mount{{Type: mount.TypeBind, Source: bin, Target: "/cp", ReadOnly: true}, {Type: mount.TypeBind, Source: rec, Target: "/rec"}}}})
			if err != nil {
				last = fmt.Errorf("create the fake control plane: %w", err)
				continue
			}
			if _, err = cli.ContainerStart(wctx, c.ID, dockerclient.ContainerStartOptions{}); err == nil {
				return
			}
			last = fmt.Errorf("start the fake control plane: %w", err)
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(wctx), 30*time.Second)
			_, _ = cli.ContainerRemove(rctx, c.ID, dockerclient.ContainerRemoveOptions{Force: true})
			rcancel()
		}
		workerErr = last
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	cpErr := func() error {
		select {
		case <-done:
			return workerErr
		default:
			return nil
		}
	}
	calls := func() []recordedCall {
		b, _ := os.ReadFile(filepath.Join(rec, "log"))
		var out []recordedCall
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var c recordedCall
			if json.Unmarshal([]byte(l), &c) == nil && c.Path != "" {
				out = append(out, c)
			}
		}
		return out
	}
	return calls, cpErr
}

// logSensorEvidence prints what the fake control plane recorded, for a failed start or exec check: one line per call
// with its path, event count, probe flag and whether it carried a bearer and a proxy key. It never prints a token, a
// key or a body. The fake answers every forward 202 and every silence 201, so no status is recorded. The guest's own
// journal and the ingest's log lines are not logged: this harness has no helper that reads them.
func logSensorEvidence(t *testing.T, calls []recordedCall) {
	t.Helper()
	t.Logf("the fake control plane recorded %d call(s); the guest journal is not available to this test", len(calls))
	for i, c := range calls {
		var b struct {
			Events []json.RawMessage `json:"events"`
			Probe  bool              `json:"probe"`
		}
		_ = json.Unmarshal([]byte(c.Body), &b)
		t.Logf("call %d: path %s, %d event(s), probe %v, bearer %v, proxy key %v", i, c.Path, len(b.Events), b.Probe, c.Auth != "", c.Key != "")
	}
}

func hasCall(calls []recordedCall, path, bodyHas string) bool {
	for _, c := range calls {
		if c.Path == path && strings.Contains(c.Body, bodyHas) {
			return true
		}
	}
	return false
}

// TestLinuxVMGuestSensor is the in-guest kernel sensor end to end: real QEMU/KVM, the real reference guest and the
// real proxy. It needs WARDYN_TEST_VM_QEMU_IMAGE, WARDYN_TEST_VM_GUEST_IMAGE (built with the sensor) and
// WARDYN_TEST_VM_PROXY_IMAGE (carrying the guest-sensor label).
func TestLinuxVMGuestSensor(t *testing.T) {
	qemuImage, guestImage, proxyImage := os.Getenv("WARDYN_TEST_VM_QEMU_IMAGE"), os.Getenv("WARDYN_TEST_VM_GUEST_IMAGE"), os.Getenv("WARDYN_TEST_VM_PROXY_IMAGE")
	if qemuImage == "" || guestImage == "" || proxyImage == "" {
		t.Skip("WARDYN_TEST_VM_QEMU_IMAGE, WARDYN_TEST_VM_GUEST_IMAGE and WARDYN_TEST_VM_PROXY_IMAGE not set")
	}
	ctx := context.Background()
	cli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	state, err := os.MkdirTemp("", "wvmgs") // short: unix socket paths are bounded
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	// The proxy joins an existing network, which the driver never creates: one of this test's own, as the other
	// tests here do, in the subnet they use (they run one after another).
	upNet := "wardyn-vmconf-up-" + uuid.NewString()[:8]
	if _, err := cli.NetworkCreate(ctx, upNet, dockerclient.NetworkCreateOptions{Driver: "bridge", Internal: true,
		IPAM: &network.IPAM{Config: []network.IPAMConfig{{Subnet: netip.MustParsePrefix(upSubnet)}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(context.Background(), upNet, dockerclient.NetworkRemoveOptions{}) })

	// start boots a VM and answers how long CreateSandbox took. sensor false sends no guest-sensor keys: the baseline.
	start := func(t *testing.T, image string, sensor bool) (*docker.Driver, runner.Sandbox, uuid.UUID, func() []recordedCall, time.Duration) {
		t.Helper()
		d, err := docker.New(docker.Config{ProxyImage: image, InternalNetwork: upNet})
		if err != nil {
			t.Fatal(err)
		}
		vc, err := d.ProbeVM(ctx, docker.VMConfig{StateDir: state, QEMUImage: qemuImage, CPUModel: cmp.Or(os.Getenv("WARDYN_TEST_VM_CPU_MODEL"), "Haswell-v4")})
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		if err := d.EnableVM(&vc); err != nil {
			t.Fatal(err)
		}
		spec := runner.SandboxSpec{RunID: uuid.New(), Image: guestImage, MachineKind: types.MachineLinuxVM, ConfinementClass: types.CC1,
			Env: map[string]string{"WARDYN_PROXY_URL": "http://wardyn-proxy:3128"},
			ProxyConfig: runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080", GuestSensorToken: sensorSecret(sensor), GuestSensorProxyKey: sensorSecret(sensor),
				Policy: types.RunPolicySpec{FirstUseApproval: types.FirstUseAlwaysDeny, MinConfinementClass: types.CC1}},
			Resources: runner.Resources{CPUMillis: 2000, MemoryMiB: 2048}}
		calls, cpErr := startFakeControlPlane(t, cli, spec.RunID)
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		began := time.Now()
		sb, err := d.CreateSandbox(cctx, spec)
		booted := time.Since(began)
		if err != nil {
			t.Fatalf("create: %v (fake control plane: %v)", err, cpErr())
		}
		t.Cleanup(func() { _ = d.KillSandbox(context.Background(), sb.Ref) })
		if err := cpErr(); err != nil {
			t.Fatalf("the fake control plane did not start: %v", err)
		}
		return d, sb, spec.RunID, calls, booted
	}
	d, sb, runID, calls, booted := start(t, proxyImage, true)
	up := time.Now()

	t.Run("StartsReadyBeforeAgent", func(t *testing.T) {
		defer func() {
			if t.Failed() {
				logSensorEvidence(t, calls())
			}
		}()
		if sb.GuestSensor != runner.GuestSensorReady {
			t.Fatalf("Sandbox.GuestSensor = %q (%s), want ready", sb.GuestSensor, sb.GuestSensorReason)
		}
		if !hasCall(calls(), "/api/v1/internal/guest-sensor", `"probe":true`) {
			t.Fatal("the forward with probe true had not arrived when CreateSandbox returned")
		}
	})
	// The cost is a matched pair: this VM and a second one booted from the same image with no sensor key, each read
	// MemAvailable 30 s after its CreateSandbox returned. The figures go to the hosted run's log, not to a doc here.
	t.Run("CostLogged", func(t *testing.T) {
		memAvailable := func(d *docker.Driver, ref string) string {
			_, out := run(t, d, ref, "grep MemAvailable /proc/meminfo")
			return strings.TrimSpace(out)
		}
		time.Sleep(time.Until(up.Add(30 * time.Second)))
		withSensor := memAvailable(d, sb.Ref)
		dBase, sbBase, _, _, bootedBase := start(t, proxyImage, false)
		baseUp := time.Now()
		time.Sleep(time.Until(baseUp.Add(30 * time.Second)))
		without := memAvailable(dBase, sbBase.Ref)
		t.Logf("cost: CreateSandbox took %s with the sensor, %s without; MemAvailable 30 s after start: %s with, %s without",
			booted.Round(time.Second), bootedBase.Round(time.Second), withSensor, without)
	})
	t.Run("ExecReachesControlPlane", func(t *testing.T) {
		defer func() {
			if t.Failed() {
				logSensorEvidence(t, calls())
			}
		}()
		nonce := "wardyn-nonce-" + strings.ReplaceAll(uuid.NewString(), "-", "")
		run(t, d, sb.Ref, "/usr/bin/env "+nonce+" || true")
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
			for _, c := range calls() {
				if c.Path == "/api/v1/internal/guest-sensor" && strings.Contains(c.Body, nonce) && c.Auth == "Bearer tok" && c.Key != "" {
					return
				}
			}
		}
		t.Fatalf("no kernel.process.exec with %s reached the control plane with the run token and the proxy key", nonce)
	})
	t.Run("SensorDirIsTmpfs", func(t *testing.T) {
		code, out := run(t, d, sb.Ref, "findmnt -no FSTYPE,OPTIONS /run/wardyn-sensor")
		if code != 0 || !strings.HasPrefix(out, "tmpfs") || !strings.Contains(out, "nosuid") || !strings.Contains(out, "nodev") || !strings.Contains(out, "noexec") {
			t.Fatalf("findmnt = %d %q", code, out)
		}
	})
	t.Run("AgentCannotReadOrStop", func(t *testing.T) {
		script := `set -u
id -un | grep -qx agent
! cat /run/wardyn-sensor/token 2>/dev/null
! ls /usr/local/lib/wardyn-sensor >/dev/null 2>&1
pid=$(pgrep -x tetragon | head -1); test -n "$pid"
kill -0 "$pid" 2>&1 | grep -qi "not permitted"
! tr '\0' '\n' </proc/self/environ | grep -qi 'sensor'`
		if code, out := run(t, d, sb.Ref, script); code != 0 {
			t.Fatalf("the agent reached the sensor: %d %q", code, out)
		}
	})
	t.Run("AgentCannotForge", func(t *testing.T) {
		before := len(calls())
		// The guest image has no curl, so the post goes over bash's /dev/tcp.
		script := `hp=${WARDYN_PROXY_URL#*://}; hp=${hp%%/*}
for h in "" "Authorization: Bearer wrong"; do
 exec 3<>"/dev/tcp/${hp%:*}/${hp##*:}" || exit 2
 printf 'POST /wardyn/v1/guest-sensor HTTP/1.0\r\nHost: %s\r\n%bContent-Type: application/json\r\nContent-Length: 13\r\n\r\n{"events":[]}' "$hp" "${h:+$h\r\n}" >&3
 read -r -t 15 _ code _ <&3; exec 3<&-
 test "$code" = 403 || exit 1
done`
		if code, out := run(t, d, sb.Ref, script); code != 0 {
			t.Fatalf("a post with no token or a wrong one was not refused with 403: %d %q", code, out)
		}
		time.Sleep(2 * time.Second)
		for _, c := range calls()[before:] {
			if strings.Contains(c.Body, `"events":[]`) {
				t.Fatalf("a refused post reached the control plane: %+v", c)
			}
		}
	})
	t.Run("NoSensorListener", func(t *testing.T) {
		if code, out := run(t, d, sb.Ref, "! ss -ltnp 2>/dev/null | grep -i tetragon"); code != 0 {
			t.Fatalf("a Tetragon TCP socket is listening: %q", out)
		}
	})
	t.Run("KillIsSilent", func(t *testing.T) {
		conn, err := net.Dial("unix", filepath.Join(state, "runs", runID.String(), "ctl", qemu.QGASocket))
		if err != nil {
			t.Fatal(err)
		}
		qga, err := qemu.NewQGA(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		defer qga.Close()
		var out map[string]any
		if err := qga.Execute(ctx, "guest-exec", map[string]any{"path": "/usr/bin/pkill", "arg": []string{"-9", "-x", "tetragon"}}, &out); err != nil {
			t.Fatalf("kill Tetragon as root: %v", err)
		}
		for deadline := time.Now().Add(150 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			if hasCall(calls(), "/api/v1/internal/guest-sensor/silence", "no_heartbeat") {
				return
			}
		}
		t.Fatal("no no_heartbeat notice reached the silence door within 150 s of the kill")
	})
	t.Run("UnlabelledProxyImage", func(t *testing.T) {
		img := "wardyn-vmconf-unlabelled:" + runID.String()[:8]
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM "+proxyImage+"\nLABEL io.wardyn.proxy.guest-sensor=\"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("docker", "build", "-q", "-t", img, dir).CombinedOutput(); err != nil {
			t.Fatalf("build the unlabelled proxy image: %v\n%s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", img).Run() })
		d2, sb2, _, calls2, _ := start(t, img, true)
		if sb2.GuestSensor != runner.GuestSensorUnsupported {
			t.Fatalf("Sandbox.GuestSensor = %q, want unsupported", sb2.GuestSensor)
		}
		if code, out := run(t, d2, sb2.Ref, "true"); code != 0 {
			t.Fatalf("the agent cannot run: %d %q", code, out)
		}
		for _, c := range calls2() {
			if strings.Contains(c.Path, "guest-sensor") {
				t.Fatalf("an unlabelled proxy image served the sensor: %+v", c)
			}
		}
	})
}

// sensorSecret is a fresh guest-sensor secret, or none for the baseline VM that runs without the sensor.
func sensorSecret(on bool) string {
	if !on {
		return ""
	}
	return secret43()
}
