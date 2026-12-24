// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/testfloor"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestCreateSandbox_FailsClosedOnUnenforceableCaps: when the daemon discards a
// requested resource limit (surfaced as a create-response warning, the way real
// Moby reports a cgroup-v1-rootless host), CreateSandbox must refuse the run —
// an untrusted sandbox must not run uncapped — and roll the sandbox back, unless
// the operator opts out on a trusted host.
func TestCreateSandbox_FailsClosedOnUnenforceableCaps(t *testing.T) {
	discard := []string{"Your kernel does not support memory limit capabilities or the cgroup is not mounted. Limitation discarded."}

	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.createWarnings = discard
	d := newTestDriver(f)
	_, err := d.CreateSandbox(context.Background(), testSpec())
	if err == nil {
		t.Fatal("CreateSandbox must fail closed when the daemon discards a cap, got nil")
	}
	if !errors.Is(err, errCapsUnenforceable) {
		t.Errorf("error must wrap errCapsUnenforceable, got %v", err)
	}
	// Rollback must have torn down the per-run network (nothing left behind).
	if _, ok := f.networks[internalNetName(testSpec().RunID)]; ok {
		t.Errorf("fail-closed must roll back the per-run network")
	}
	// The agent must NEVER have been started. The discard warning arrives in the
	// CREATE response, so the gate belongs before ContainerStart — starting first
	// and reaping after would run an untrusted workload uncapped for the duration
	// of the check. startedNames survives rollback, so this distinguishes
	// "never launched" from "launched, then torn down".
	agentName := agentContainerName(testSpec().RunID)
	for _, n := range f.startedNames {
		if n == agentName {
			t.Errorf("agent container was STARTED before the cap check; an unenforceable-caps host must never launch the sandbox (started: %v)", f.startedNames)
		}
	}

	// Opt-out: WARDYN_ALLOW_UNENFORCEABLE_CAPS on a trusted host lets it proceed.
	f2 := newFakeDocker()
	f2.images["busybox:latest"] = true
	f2.createWarnings = discard
	d2 := newWithClient(f2, Config{ProxyImage: "wardyn-proxy:dev", AllowUnenforceableCaps: true})
	if _, err := d2.CreateSandbox(context.Background(), testSpec()); err != nil {
		t.Errorf("AllowUnenforceableCaps must let the run proceed, got %v", err)
	}
}

// TestExecLess_FailsClosedOnUnenforceableCaps is the exec-less (krun/CC3)
// counterpart of TestCreateSandbox_FailsClosedOnUnenforceableCaps: the
// exec-based path checks verifyCapsEnforced right after ContainerCreate
// (in CreateSandbox), but the exec-less path defers ContainerCreate+Start to
// runAsMainProcess (invoked from Exec), which must not skip the check and
// start the untrusted workload uncapped. Locks in that
// runAsMainProcess applies the identical fail-closed gate (and honors the
// same AllowUnenforceableCaps override) before ever starting the container.
func TestExecLess_FailsClosedOnUnenforceableCaps(t *testing.T) {
	discard := []string{"Your kernel does not support memory limit capabilities or the cgroup is not mounted. Limitation discarded."}

	f := newFakeDocker()
	f.info = infoWithRuntimes("krun") // CC3 via krun: exec-less path
	f.images["busybox:latest"] = true
	f.createWarnings = discard
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})

	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	_, execErr := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"})
	if execErr == nil {
		t.Fatal("Exec (main-process create) must fail closed when the daemon discards a cap, got nil")
	}
	if !errors.Is(execErr, errCapsUnenforceable) {
		t.Errorf("error must wrap errCapsUnenforceable, got %v", execErr)
	}

	// The agent must NEVER have been started, and the container the failed cap
	// check created must be cleaned up (not left running uncapped).
	agentName := agentContainerName(spec.RunID)
	for _, n := range f.startedNames {
		if n == agentName {
			t.Errorf("exec-less agent container was STARTED before the cap check; an unenforceable-caps host must never launch it (started: %v)", f.startedNames)
		}
	}
	if c, exists := f.containers[agentName]; exists && !c.removed {
		t.Errorf("exec-less agent container must be removed after a failed cap check, still present: %v", c)
	}

	// Opt-out: WARDYN_ALLOW_UNENFORCEABLE_CAPS on a trusted host lets it proceed.
	f2 := newFakeDocker()
	f2.info = infoWithRuntimes("krun")
	f2.images["busybox:latest"] = true
	f2.createWarnings = discard
	d2 := newWithClient(f2, Config{ProxyImage: "wardyn-proxy:dev", AllowUnenforceableCaps: true})
	sb2, err := d2.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox (allow-unenforceable): %v", err)
	}
	if _, err := d2.Exec(ctx, sb2.Ref, []string{"agent-run", "task"}); err != nil {
		t.Errorf("AllowUnenforceableCaps must let the exec-less run proceed, got %v", err)
	}
}

func testSpec() runner.SandboxSpec {
	return runner.SandboxSpec{
		RunID:            uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Image:            "busybox:latest",
		ConfinementClass: types.CC1,
		Env:              map[string]string{"FOO": "bar"},
		ProxyConfig:      runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:8080"},
		Resources:        runner.Resources{CPUMillis: 1000, MemoryMiB: 256},
	}
}

func newTestDriver(f *fakeDocker) *Driver {
	return newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})
}

// TestDriver_ImageRemove pins image reclaim at the driver
// level: runner.ImageRemover must actually reclaim a present image and treat
// an already-absent one as a no-op (idempotent, same StopSandbox-style
// contract), never surfacing "not found" as an error to a best-effort caller.
func TestDriver_ImageRemove(t *testing.T) {
	f := newFakeDocker()
	f.images["wardyn-workspace/w:old"] = true
	d := newTestDriver(f)

	if err := d.ImageRemove(context.Background(), "wardyn-workspace/w:old"); err != nil {
		t.Fatalf("ImageRemove on a present image: %v", err)
	}
	if f.images["wardyn-workspace/w:old"] {
		t.Error("image still present after ImageRemove")
	}
	// Already absent (raced by a manual prune, or a repeat call) must be a
	// silent no-op, not an error.
	if err := d.ImageRemove(context.Background(), "wardyn-workspace/w:old"); err != nil {
		t.Errorf("ImageRemove on an already-absent image must be a no-op, got: %v", err)
	}
}

// TestEnsureImage_MissingHintsMakeTarget locks in the actionable error: when an
// agent image is absent locally and cannot be pulled (the demo tags live in no
// registry), the failure names the fix rather than leaking a bare
// "registry: denied".
func TestEnsureImage_MissingHintsMakeTarget(t *testing.T) {
	f := newFakeDocker()
	f.failImagePull = true // absent + unpullable
	d := newTestDriver(f)

	err := d.ensureImage(context.Background(), "wardyn/agent-oracle:local", "", nil)
	if err == nil {
		t.Fatal("ensureImage on an absent, unpullable image: got nil error")
	}
	if !strings.Contains(err.Error(), "make agent-images") {
		t.Errorf("error missing the fix hint: %v", err)
	}
	if !strings.Contains(err.Error(), "wardyn/agent-oracle:local") {
		t.Errorf("error missing the image ref: %v", err)
	}
}

// TestEnsureImage_MissingDoesNotHintMakeTargetForANonDemoRef is the
// hint is only true for the demo tags `make agent-images` actually builds. On
// any OTHER ref — an operator's own registry image, a workspace-built
// wardyn-workspace/... tag — it is advice that cannot work, and it buries the
// daemon's real answer (an auth failure, an unreachable registry, a typo in the
// ref) under a make target that has nothing to do with it. The pull error
// itself still has to survive either way; that is the whole point of wrapping.
func TestEnsureImage_MissingDoesNotHintMakeTargetForANonDemoRef(t *testing.T) {
	for _, ref := range []string{
		"registry.corp.example/team/base:1.2",
		"wardyn-workspace/w-abc:latest",
		"ubuntu:24.04",
	} {
		f := newFakeDocker()
		f.failImagePull = true // absent + unpullable
		d := newTestDriver(f)

		err := d.ensureImage(context.Background(), ref, "", nil)
		if err == nil {
			t.Fatalf("ensureImage(%q) on an absent, unpullable image: got nil error", ref)
		}
		if strings.Contains(err.Error(), "make agent-images") {
			t.Errorf("ensureImage(%q) hinted a make target that does not build it: %v", ref, err)
		}
		if !strings.Contains(err.Error(), ref) {
			t.Errorf("ensureImage(%q) error lost the image ref: %v", ref, err)
		}
	}
}

func TestCreateSandbox_TopologyPreservesL0(t *testing.T) {
	testfloor.Mark(t, "docker")
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sb.Driver != driverName {
		t.Errorf("Driver = %q", sb.Driver)
	}
	if sb.EnforcedClass != types.CC1 {
		t.Errorf("EnforcedClass = %q, want CC1", sb.EnforcedClass)
	}

	runID := testSpec().RunID
	intNet := internalNetName(runID)

	// (1) Per-run network must be Internal=true (no gateway => L0 upheld).
	opts, ok := f.networks[intNet]
	if !ok {
		t.Fatalf("internal network %q not created", intNet)
	}
	if !opts.Internal {
		t.Error("per-run network must be Internal=true so it has no gateway (L0)")
	}

	// (2) Agent must be attached ONLY to the per-run internal network at create
	// time. That network is Internal=true (gatewayless), so the agent has no
	// default route (L0). We attach via NetworkMode+NetworkingConfig rather than
	// "none"+NetworkConnect because Docker forbids connecting a "none"-mode
	// container to another network; the no-default-route guarantee is identical.
	agent := f.containers[agentContainerName(runID)]
	if agent == nil {
		t.Fatal("agent container not created")
	}
	if string(agent.host.NetworkMode) != intNet {
		t.Errorf("agent NetworkMode = %q, want %q (gatewayless internal net => no default route)", agent.host.NetworkMode, intNet)
	}
	if string(agent.host.NetworkMode) == "default" || string(agent.host.NetworkMode) == "bridge" {
		t.Error("agent must NEVER use the default/bridge network (would grant a default route, breaking L0)")
	}
	// Agent is placed on exactly the per-run internal network via NetworkingConfig
	// at create — never the control-plane network.
	if agent.net == nil || agent.net.EndpointsConfig == nil {
		t.Fatal("agent must be attached to the per-run internal network at create (NetworkingConfig)")
	}
	if _, ok := agent.net.EndpointsConfig[intNet]; !ok {
		t.Errorf("agent NetworkingConfig endpoints = %v, want key %q", agent.net.EndpointsConfig, intNet)
	}
	if _, ok := agent.net.EndpointsConfig[d.cfg.InternalNetwork]; ok {
		t.Error("agent must NEVER join the control-plane network (would break L0)")
	}
	// The agent uses no post-create NetworkConnect (the Docker 29.x restriction).
	if len(agent.connectedTo) != 0 {
		t.Errorf("agent connectedTo = %v, want [] (attached at create, not via NetworkConnect)", agent.connectedTo)
	}

	// (3) Proxy is on the per-run internal net AND the control-plane net.
	proxy := f.containers[proxyContainerName(runID)]
	if proxy == nil {
		t.Fatal("proxy container not created")
	}
	if string(proxy.host.NetworkMode) != intNet {
		t.Errorf("proxy NetworkMode = %q, want %q", proxy.host.NetworkMode, intNet)
	}
	if !slices.Contains(proxy.connectedTo, d.cfg.InternalNetwork) {
		t.Errorf("proxy must connect to control-plane network %q, connectedTo=%v", d.cfg.InternalNetwork, proxy.connectedTo)
	}

	// Agent hardening sanity (full matrix tested in hardening_test.go).
	if len(agent.host.CapDrop) != 1 || agent.host.CapDrop[0] != "ALL" {
		t.Errorf("agent CapDrop = %v, want [ALL]", agent.host.CapDrop)
	}

	// The proxy gets the FULL sidecar config on stdin (#1176): run token,
	// control-plane URL, and the run's egress policy (a proxy without a
	// policy fails closed, which this guards). Its env holds only the marker.
	cfgJSON := string(f.stdinOf(proxyContainerName(runID)))
	if cfgJSON == "" {
		t.Fatalf("proxy got no config on stdin; env %v", proxy.cfg.Env)
	}
	if !slices.Contains(proxy.cfg.Env, proxyConfigStdinEnv+"=1") || !proxy.cfg.OpenStdin || !proxy.cfg.StdinOnce {
		t.Errorf("proxy env %v, OpenStdin %v, StdinOnce %v; want the stdin marker and a once-only open stdin",
			proxy.cfg.Env, proxy.cfg.OpenStdin, proxy.cfg.StdinOnce)
	}
	for _, e := range proxy.cfg.Env {
		if strings.Contains(e, "tok") {
			t.Errorf("proxy env carries the run token: %s", e)
		}
	}
	var pcfg struct {
		RunToken        string         `json:"run_token"`
		ControlPlaneURL string         `json:"control_plane_url"`
		Policy          map[string]any `json:"policy"`
	}
	if err := json.Unmarshal([]byte(cfgJSON), &pcfg); err != nil {
		t.Fatalf("proxy config json invalid: %v", err)
	}
	if pcfg.RunToken != "tok" {
		t.Errorf("proxy config run_token = %q, want tok", pcfg.RunToken)
	}
	if pcfg.ControlPlaneURL != "http://127.0.0.1:8080" {
		t.Errorf("proxy config control_plane_url = %q", pcfg.ControlPlaneURL)
	}
	if pcfg.Policy == nil {
		t.Error("proxy config missing the run's egress policy")
	}

	// No secret env leaked into the agent (invariant 1): the run token must
	// not appear in ANY agent env var, including embedded in JSON.
	for _, e := range agent.cfg.Env {
		if strings.Contains(e, "tok") && !strings.HasPrefix(e, "FOO=") {
			t.Errorf("run token must NOT appear in agent env: %s", e)
		}
	}
}

// TestCreateSandbox_TopologyPreservesL0UnderGVisor is the CC2-specific sibling
// of TestCreateSandbox_TopologyPreservesL0. It locks in that egress confinement
// under gVisor (CC2/runsc) is the SAME gatewayless-network + static-hosts
// mechanism as CC1 — never an iptables REDIRECT/NAT rule, which would
// crash-loop under gVisor's netstack (no nat table). If a future change tried
// to add a REDIRECT-based path for CC2, the Internal=true / no-default-route
// assertions here would still need to hold, and the runsc runtime pin proves
// this test actually exercised the gVisor branch (not silently CC1).
func TestCreateSandbox_TopologyPreservesL0UnderGVisor(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.info = infoWithRuntimes("runsc")
	d := newTestDriver(f)

	spec := testSpec()
	spec.ConfinementClass = types.CC2

	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sb.EnforcedClass != types.CC2 {
		t.Fatalf("EnforcedClass = %q, want CC2 (test must exercise the gVisor branch)", sb.EnforcedClass)
	}

	runID := spec.RunID
	intNet := internalNetName(runID)

	// Same L0 topology as CC1: Internal=true (no gateway), not iptables/REDIRECT.
	opts, ok := f.networks[intNet]
	if !ok {
		t.Fatalf("internal network %q not created", intNet)
	}
	if !opts.Internal {
		t.Error("per-run network must be Internal=true under CC2 too — egress confinement is structural, not an in-sandbox iptables rule")
	}

	agent := f.containers[agentContainerName(runID)]
	if agent == nil {
		t.Fatal("agent container not created")
	}
	if agent.host.Runtime != "runsc" {
		t.Errorf("agent Runtime = %q, want runsc (CC2)", agent.host.Runtime)
	}
	if string(agent.host.NetworkMode) != intNet {
		t.Errorf("agent NetworkMode = %q, want %q (gatewayless internal net => no default route)", agent.host.NetworkMode, intNet)
	}

	// The gVisor-specific adaptation: a static ExtraHosts entry for wardyn-proxy,
	// because gVisor's netstack does not traverse Docker's embedded DNS resolver
	// (driver.go). Losing this would break the agent's only egress path under CC2.
	found := false
	for _, h := range agent.host.ExtraHosts {
		if strings.HasPrefix(h, "wardyn-proxy:") {
			found = true
		}
	}
	if !found {
		t.Errorf("agent ExtraHosts = %v, want a static wardyn-proxy:<ip> entry (gVisor does not resolve the container alias via embedded DNS)", agent.host.ExtraHosts)
	}
}

func TestCreateSandbox_FailClosedOnMissingRuntime(t *testing.T) {
	testfloor.Mark(t, "docker")
	f := newFakeDocker() // runc only, no runsc
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	spec := testSpec()
	spec.ConfinementClass = types.CC2 // demands gVisor

	_, err := d.CreateSandbox(context.Background(), spec)
	if err == nil {
		t.Fatal("CC2 without runsc must fail closed, got nil")
	}
	if !errors.Is(err, errRuntimeUnavailable) {
		t.Errorf("error must wrap errRuntimeUnavailable, got %v", err)
	}
	// Nothing must have been created (fail closed before provisioning).
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Errorf("no objects must be created on fail-closed: containers=%d networks=%d", len(f.containers), len(f.networks))
	}
}

func TestCreateSandbox_RollsBackOnAgentFailure(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.failCreateContainer = "wardyn-agent-" // agent create fails
	d := newTestDriver(f)

	_, err := d.CreateSandbox(context.Background(), testSpec())
	if err == nil {
		t.Fatal("expected agent create failure")
	}
	runID := testSpec().RunID
	// Proxy must have been removed and the network cleaned up.
	if proxy := f.containers[proxyContainerName(runID)]; proxy != nil && !proxy.removed {
		t.Error("proxy must be rolled back when agent create fails")
	}
	if _, ok := f.networks[internalNetName(runID)]; ok {
		t.Error("internal network must be rolled back when agent create fails")
	}
}

func TestCreateSandbox_RequiresProxyImage(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{}) // no ProxyImage
	_, err := d.CreateSandbox(context.Background(), testSpec())
	if !errors.Is(err, errProxyImageUnset) {
		t.Errorf("want errProxyImageUnset, got %v", err)
	}
}

// TestCreateSandbox_ProxyExitsAtConfigLoad pins #894/#984: when the proxy
// sidecar exits right back out after start (it refused its own rendered
// config — a strict-decode error under the docker-Env-slice delivery),
// CreateSandbox must fail with the NAMED cause instead of pressing on to the
// IP lookup and reporting only the generic "proxy has no IP…" while the run
// sits at STARTING forever. Both the proxy and the per-run network must come
// back down, and the agent must never have been started on top of a dead
// proxy.
//
// exitAfterInspects=2 (Running for two inspects, THEN exited) pins F1: Docker
// reports a container Running the instant ContainerStart returns, but a real
// proxy that refuses its config dies a beat later — a watch that trusted the
// first Running sighting would return nil here and miss the failure entirely.
func TestCreateSandbox_ProxyExitsAtConfigLoad(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	runID := testSpec().RunID
	f.exitAfterInspects = map[string]int{proxyContainerName(runID): 3} // the listen lookup takes the first inspect
	f.logs = map[string][]byte{proxyContainerName(runID): muxFrame(1, `unknown field "x"`)}

	_, err := d.CreateSandbox(context.Background(), testSpec())
	if err == nil {
		t.Fatal("expected the proxy's config-load failure")
	}
	if !strings.Contains(err.Error(), "proxy exited at config load (exit 1)") || !strings.Contains(err.Error(), `unknown field "x"`) {
		t.Errorf("error = %v; want the named cause and log tail", err)
	}
	// The log tail must be stdcopy-demuxed clean text, not the raw
	// multiplexed frame (byte 0x01 is stdout's stream-type header byte, which
	// never appears in the plain-text log line itself).
	if strings.ContainsRune(err.Error(), '\x01') {
		t.Errorf("error = %q; want the stdcopy frame header stripped from the log tail", err.Error())
	}
	if p := f.containers[proxyContainerName(runID)]; p != nil && !p.removed {
		t.Error("the dead proxy must be removed")
	}
	if _, ok := f.networks[internalNetName(runID)]; ok {
		t.Error("the per-run network must be rolled back")
	}
	agentName := agentContainerName(runID)
	if slices.Contains(f.startedNames, agentName) {
		t.Errorf("the agent must never start behind a proxy that died at config load (started: %v)", f.startedNames)
	}
}

// TestCreateSandbox_OlderProxyImageNamesTheFix: a proxy image older than this runner refuses a
// setting it does not know at config load. The failure names that cause and its fix, then keeps the
// proxy's own output; a config-load failure of any other kind keeps the plain message.
func TestCreateSandbox_OlderProxyImageNamesTheFix(t *testing.T) {
	for _, tc := range []struct{ name, log, want string }{
		{"escaped in a log attribute", `ERROR wardyn-proxy: load config failed err="parse config: json: unknown field \"decision_sink\""`,
			"the proxy image is older than this runner (it refused setting decision_sink): upgrade the organisation before its runners, " +
				"or pin a proxy image at least as new as this runner; proxy exited at config load (exit 1): "},
		{"plain", `unknown field "x"`, "(it refused setting x): upgrade the organisation before its runners"},
		{"another refusal", `parse config: unexpected end of JSON input`, "docker: proxy exited at config load (exit 1): parse config"},
		{"a quote that spans lines", "unknown field \"\nnext line\"", "docker: proxy exited at config load (exit 1): unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			d := newTestDriver(f)
			runID := testSpec().RunID
			f.exitAfterInspects = map[string]int{proxyContainerName(runID): 3}
			f.logs = map[string][]byte{proxyContainerName(runID): muxFrame(1, tc.log)}
			_, err := d.CreateSandbox(context.Background(), testSpec())
			if err == nil {
				t.Fatal("expected the proxy's config-load failure")
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.HasSuffix(err.Error(), tc.log) {
				t.Errorf("error = %v; want %q and the proxy's output last", err, tc.want)
			}
			if !strings.HasPrefix(tc.want, "docker: proxy exited") {
				return
			}
			if strings.Contains(err.Error(), "older than this runner") {
				t.Errorf("error = %v; only a named unknown setting on one line means an older proxy image", err)
			}
		})
	}
}

// TestCreateSandbox_ProxyExitsAtConfigLoad_ClockSkew pins L1 (PR #1051's
// second review): a daemon whose clock lags the host's — a remote daemon, or
// Docker Desktop's VM clock after the host sleeps — can report a StartedAt
// already SEVERAL SECONDS in the past on the very first inspect. Measuring the
// settle window from that skewed StartedAt alone would make the proxy look
// already "settled" immediately, reopening F1 exactly the way a genuinely-fast
// exit does. watchProxyExit must measure from max(StartedAt, the watch's own
// start) instead, so a skewed clock never counts time before the watch itself
// began.
func TestCreateSandbox_ProxyExitsAtConfigLoad_ClockSkew(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	d.proxySettle = proxyStartSettle                                // exercise the real settle window
	f.legacyProxyImages = map[string]bool{"wardyn-proxy:dev": true} // the exit-watch is the path for an image without the marker
	runID := testSpec().RunID
	name := proxyContainerName(runID)
	f.startedAtOverride = map[string]time.Time{name: time.Now().Add(-5 * time.Second)}
	f.exitAfterInspects = map[string]int{name: 2} // the listen lookup, then Running once, then exited
	f.logs = map[string][]byte{name: muxFrame(1, `unknown field "z"`)}

	_, err := d.CreateSandbox(context.Background(), testSpec())
	if err == nil {
		t.Fatal("expected the proxy's config-load failure despite a clock-skewed StartedAt")
	}
	if !strings.Contains(err.Error(), "proxy exited at config load (exit 1)") {
		t.Errorf("error = %v; want the named cause", err)
	}
}

func TestTeardown_Idempotent(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	// First kill tears everything down.
	if err := d.KillSandbox(context.Background(), sb.Ref); err != nil {
		t.Fatalf("KillSandbox: %v", err)
	}
	runID := testSpec().RunID
	if _, ok := f.networks[internalNetName(runID)]; ok {
		t.Error("internal network must be removed on kill")
	}
	// Second kill on the now-gone sandbox must be a no-op (idempotent).
	if err := d.KillSandbox(context.Background(), sb.Ref); err != nil {
		t.Errorf("second KillSandbox must be idempotent, got %v", err)
	}
	// Stop on a gone sandbox is also idempotent.
	if err := d.StopSandbox(context.Background(), sb.Ref); err != nil {
		t.Errorf("StopSandbox on gone sandbox must be nil, got %v", err)
	}
}

// ITEM 35: when the agent's wardyn.run-id label is unreadable — missing, or
// present but non-UUID (corrupt) — teardown must recover the run id from the
// deterministic agent container name and still tear down the sibling proxy
// (routable network, run token) + per-run network, rather than orphaning them
// and reporting a false success.
func TestTeardown_RecoversRunIDFromName(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
	}{
		{"label missing", map[string]string{}},
		{"label corrupt", map[string]string{labelRun: "not-a-uuid"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			d := newTestDriver(f)

			sb, err := d.CreateSandbox(context.Background(), testSpec())
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			runID := testSpec().RunID
			f.containers[sb.Ref].cfg.Labels = tc.labels

			if err := d.teardown(context.Background(), sb.Ref); err != nil {
				t.Fatalf("teardown must succeed via name-recovered run id, got %v", err)
			}
			if p := f.containers[proxyContainerName(runID)]; p == nil || !p.removed {
				t.Errorf("proxy sidecar must be torn down via name-recovered run id (removed=%v)", p != nil && p.removed)
			}
			if _, ok := f.networks[internalNetName(runID)]; ok {
				t.Error("per-run network must be removed via name-recovered run id")
			}
		})
	}
}

// ITEM 35: if teardown removed the agent but can resolve NEITHER the run-id label
// NOR the run id from a deterministic name, it must report the teardown error
// honestly (sibling proxy/network may be orphaned) — never a false success.
func TestTeardown_UnresolvableRunReportsError(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	// Neither a run-id label nor a recoverable wardyn-agent-<uuid> name.
	f.containers[sb.Ref].cfg.Labels = map[string]string{}
	f.containers[sb.Ref].name = "mystery-container"

	if err := d.teardown(context.Background(), sb.Ref); !errors.Is(err, errTeardownUnresolved) {
		t.Fatalf("unresolvable run id must report errTeardownUnresolved, got %v", err)
	}
}

// TestTeardown_AgentAlreadyGoneStillSweepsProxyAndNetwork: when the agent
// container is already gone (crashed, OOM-killed, or a concurrent teardown
// beat this one to it), ContainerInspect returns not-found and the label/name
// recovery on the err==nil branch never runs at all — so teardown must still
// resolve the run id, or it reports success while leaking the sibling proxy
// sidecar (still holding the run's credentials) and the per-run network. Ref
// must recover via runIDFromAgentName(ref) on both substrates:
//   - krun (exec-less/CC3): ref is the deterministic agent name
//     (agentContainerName(runID)).
//   - runc/gVisor (exec-based, the DEFAULT/common substrate): CreateSandbox
//     must return that name as Ref too, not the daemon's own opaque
//     agentResp.ID — unrelated to the run id — or this fallback silently
//     no-ops for every ordinary run. createIDOverride makes the fake hand
//     back an ID that actually diverges from the name (fakeDocker's default
//     id==name simplification would otherwise mask exactly that).
func TestTeardown_AgentAlreadyGoneStillSweepsProxyAndNetwork(t *testing.T) {
	cases := []struct {
		name     string
		runtime  string
		cc       types.ConfinementClass
		daemonID string // non-empty => fake hands back an opaque ID, distinct from the deterministic name, like a real daemon does
	}{
		{name: "krun (exec-less)", runtime: "krun", cc: types.CC3},
		{name: "runc (exec-based, default)", runtime: "", cc: types.CC1, daemonID: "sha256:realdaemonopaqueid0123456789abcdef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			if tc.runtime != "" {
				f.info = infoWithRuntimes(tc.runtime)
			}
			f.createIDOverride = tc.daemonID
			f.images["busybox:latest"] = true
			d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})

			spec := testSpec()
			spec.ConfinementClass = tc.cc
			ctx := context.Background()

			sb, err := d.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if tc.runtime == "krun" {
				// Exec-less: the container isn't created until Exec runs.
				if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"}); err != nil {
					t.Fatalf("Exec (main process): %v", err)
				}
			}
			runID := spec.RunID
			if _, ok := f.containers[proxyContainerName(runID)]; !ok {
				t.Fatal("proxy sidecar must exist before teardown")
			}
			if _, ok := f.networks[internalNetName(runID)]; !ok {
				t.Fatal("per-run network must exist before teardown")
			}

			// The agent container is ALREADY GONE — ContainerInspect(sb.Ref) 404s,
			// exactly like a host-level crash/OOM-kill outside teardown's control.
			f.containers[sb.Ref].removed = true

			if err := d.teardown(ctx, sb.Ref); err != nil {
				t.Fatalf("teardown must recover the run id from the ref itself, got %v", err)
			}
			if p := f.containers[proxyContainerName(runID)]; p == nil || !p.removed {
				t.Errorf("proxy sidecar must be torn down (removed=%v) — it must not be orphaned", p != nil && p.removed)
			}
			if _, ok := f.networks[internalNetName(runID)]; ok {
				t.Error("per-run network must be removed — it must not be orphaned")
			}
		})
	}
}

// TestCreateSandbox_RefIsDeterministicNameNotDaemonID is a narrower, more
// direct lock on the same defect: assert the STRUCTURAL property teardown's
// fallback depends on — Ref must literally be agentContainerName(spec.RunID)
// — for the default (exec-based) runtime, independent of whatever teardown
// itself does with it.
func TestCreateSandbox_RefIsDeterministicNameNotDaemonID(t *testing.T) {
	f := newFakeDocker()
	f.createIDOverride = "sha256:realdaemonopaqueid0123456789abcdef"
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	spec := testSpec()
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	want := agentContainerName(spec.RunID)
	if sb.Ref != want {
		t.Fatalf("Ref = %q, want the deterministic agent name %q — teardown's not-found fallback (runIDFromAgentName) can only recover a run id from this form", sb.Ref, want)
	}
}

// TestCreateSandbox_SecretEnvReachesContainerEnv pins the docker half of the
// F9-H1 split. runner.SandboxSpec grew a SecretEnv map so the k8s driver can
// route credential material through the per-run Secret instead of an
// API-readable Pod spec; on docker the honest answer is that no such split is
// needed — a container's config is reachable only through the daemon socket,
// i.e. by a principal already root-equivalent on this host (the same boundary
// proxyEnv documents for the run token). So SecretEnv rides plain container
// env HERE, and the property worth pinning is that it still ARRIVES: a driver
// that read only spec.Env after the split would silently strip every
// env_secret grant and every resident Bedrock credential from docker runs,
// which no k8s test could catch.
func TestCreateSandbox_SecretEnvReachesContainerEnv(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	spec := testSpec() // Env: {"FOO": "bar"}
	spec.SecretEnv = map[string]string{"CORP_API_TOKEN": "ghp_live_stored_secret_9f2c"}
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	c, ok := f.containers[sb.Ref]
	if !ok {
		t.Fatalf("no container recorded for ref %q", sb.Ref)
	}
	want := map[string]bool{"FOO=bar": false, "CORP_API_TOKEN=ghp_live_stored_secret_9f2c": false}
	seen := 0
	for _, e := range c.cfg.Env {
		if _, tracked := want[e]; tracked {
			want[e] = true
		}
		if strings.HasPrefix(e, "CORP_API_TOKEN=") {
			seen++
		}
	}
	for e, found := range want {
		if !found {
			t.Errorf("agent container env is missing %q: got %v", e, c.cfg.Env)
		}
	}
	// Exactly once: Env and SecretEnv are disjoint by dispatch contract, so the
	// driver concatenates without dedup and a duplicate would mean the contract
	// broke rather than the driver.
	if seen != 1 {
		t.Errorf("CORP_API_TOKEN appears %d times in the container env, want exactly 1: %v", seen, c.cfg.Env)
	}
}

func TestStatus_Mapping(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	st, err := d.Status(context.Background(), sb.Ref)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != types.RunRunning {
		t.Errorf("running container State = %q, want RUNNING", st.State)
	}

	// Gone container reports STOPPED, not an error.
	st, err = d.Status(context.Background(), "wardyn-agent-deadbeef")
	if err != nil {
		t.Fatalf("Status on missing: %v", err)
	}
	if st.State != types.RunStopped {
		t.Errorf("missing container State = %q, want STOPPED", st.State)
	}
}

func TestExec_WrapsWithRecorderWhenEnabled(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})

	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"claude", "code"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	cmd := f.lastExecCmd
	if len(cmd) == 0 || cmd[0] != "wardyn-rec" {
		t.Fatalf("recording exec must start with wardyn-rec, got %v", cmd)
	}
	if !slices.Contains(cmd, "claude") || !slices.Contains(cmd, "code") {
		t.Errorf("agent argv must be preserved after wrapping, got %v", cmd)
	}
	// run id must be threaded through for deterministic recording filename.
	if !slices.Contains(cmd, testSpec().RunID.String()) {
		t.Errorf("recorder argv must carry run id, got %v", cmd)
	}
}

// The recording choice comes from the agent's labels. An inspect that fails once
// is retried and the exec then takes the ordinary path; one that fails again
// refuses with the named reason rather than guess the choice either way. A
// driver that records nothing never inspects.
func TestExec_RecordingChoiceInspectFailure(t *testing.T) {
	start := func(t *testing.T, record bool, failures int) (*fakeDocker, error) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: record})
		sb, err := d.CreateSandbox(context.Background(), testSpec())
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		f.mu.Lock()
		f.inspectFailures = failures
		f.lastExecCmd = nil // CreateSandbox's own setup exec
		f.mu.Unlock()
		_, err = d.Exec(context.Background(), sb.Ref, []string{"claude"})
		return f, err
	}
	t.Run("one failure is retried", func(t *testing.T) {
		f, err := start(t, true, 1)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if cmd := f.lastExecCmd; len(cmd) == 0 || cmd[0] != "wardyn-rec" || !slices.Contains(cmd, testSpec().RunID.String()) {
			t.Fatalf("exec after a retried inspect = %v, want the recorder with the run id", cmd)
		}
	})
	t.Run("a second failure refuses", func(t *testing.T) {
		f, err := start(t, true, 2)
		if !errors.Is(err, runner.ErrRecordingChoiceUnknown) {
			t.Fatalf("Exec = %v, want ErrRecordingChoiceUnknown", err)
		}
		if f.lastExecCmd != nil {
			t.Fatalf("a refused exec still created %v", f.lastExecCmd)
		}
	})
	t.Run("an answer with no config refuses", func(t *testing.T) {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})
		sb, err := d.CreateSandbox(context.Background(), testSpec())
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		f.mu.Lock()
		f.containers[sb.Ref].cfg = nil
		f.lastExecCmd = nil
		f.mu.Unlock()
		if _, err := d.Exec(context.Background(), sb.Ref, []string{"claude"}); !errors.Is(err, runner.ErrRecordingChoiceUnknown) {
			t.Fatalf("Exec = %v, want ErrRecordingChoiceUnknown", err)
		}
		if f.lastExecCmd != nil {
			t.Fatalf("the refused exec still created %v", f.lastExecCmd)
		}
	})
	t.Run("recording off never inspects", func(t *testing.T) {
		f, err := start(t, false, 2)
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if got := f.lastExecCmd; len(got) != 1 || got[0] != "claude" {
			t.Fatalf("exec = %v, want the bare argv", got)
		}
	})
}

func TestExec_NoRecorderWhenDisabled(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f) // Record defaults false
	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"bash"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if got := f.lastExecCmd; len(got) != 1 || got[0] != "bash" {
		t.Errorf("argv must be unwrapped when recording disabled, got %v", got)
	}
}

// An EXEC-LESS runtime (krun) cannot docker-exec a workload into its microVM, so
// CreateSandbox must DEFER agent creation and Exec must create the container with
// the (recorder-wrapped) workload as its MAIN process; Wait then returns the
// container's own exit code. This is the CC3/Vault execution path.
// TestCreateSandbox_NamesTheSubnetRemedy: every sandbox holds one subnet of the daemon's default address
// pools, which run out near 30; the raw daemon error says nothing about the daemon.json remedy.
func TestCreateSandbox_NamesTheSubnetRemedy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.networkCreateErr = errors.New("could not find an available, non-overlapping IPv4 address pool among the defaults to assign to the network")
	_, err := newTestDriver(f).CreateSandbox(context.Background(), testSpec())
	if err == nil || !strings.Contains(err.Error(), "default-address-pools in daemon.json") || !strings.Contains(err.Error(), "non-overlapping IPv4 address pool") {
		t.Fatalf("CreateSandbox = %v, want the remedy and the daemon's own words", err)
	}
}

// TestExecLess_RefusesAnInteractiveRun: an exec-less runtime defers the agent to the first Exec, and
// an interactive run never makes one, so it used to read RUNNING with no container to attach to. It is
// refused before anything is created, with the remedy.
func TestExecLess_RefusesAnInteractiveRun(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun")
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})
	spec := testSpec()
	spec.ConfinementClass = types.CC3
	spec.Interactive = true
	_, err := d.CreateSandbox(context.Background(), spec)
	if err == nil || !strings.Contains(err.Error(), "install the Kata runtime") || !strings.Contains(err.Error(), "with a task") {
		t.Fatalf("CreateSandbox = %v, want the interactive refusal naming the remedy", err)
	}
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Fatalf("the refusal left %d container(s) and %d network(s) behind", len(f.containers), len(f.networks))
	}
}

func TestExecLess_MainProcessLifecycle(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun") // CC3 via krun; krun has no docker exec
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})

	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sb.EnforcedClass != types.CC3 {
		t.Errorf("EnforcedClass = %q, want CC3", sb.EnforcedClass)
	}
	agentName := agentContainerName(spec.RunID)
	if sb.Ref != agentName {
		t.Errorf("exec-less ref = %q, want agent name %q", sb.Ref, agentName)
	}
	// Agent container is DEFERRED — only the proxy exists at CreateSandbox.
	if _, exists := f.containers[agentName]; exists {
		t.Fatal("exec-less agent container must be deferred, but it was created at CreateSandbox")
	}

	// Exec creates the agent with the workload as its main process (no docker exec).
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec (main process): %v", err)
	}
	c, ok := f.containers[agentName]
	if !ok {
		t.Fatal("Exec must create the deferred agent container")
	}
	if c.cfg == nil || len(c.cfg.Cmd) == 0 || c.cfg.Cmd[0] != "wardyn-rec" {
		t.Fatalf("main-process Cmd must be recorder-wrapped, got %v", c.cfg.Cmd)
	}
	if !slices.Contains(c.cfg.Cmd, "agent-run") || !slices.Contains(c.cfg.Cmd, "task") {
		t.Errorf("workload argv must be preserved in main-process Cmd, got %v", c.cfg.Cmd)
	}
	if len(f.lastExecCmd) != 0 {
		t.Errorf("exec-less path must NOT docker-exec, got lastExecCmd=%v", f.lastExecCmd)
	}

	// Wait returns the container's exit code (main process exit == container exit).
	f.mu.Lock()
	f.containers[agentName].state = &container.State{Status: "exited", ExitCode: 7}
	f.mu.Unlock()
	code, werr := d.Wait(ctx, sb.Ref)
	if werr != nil {
		t.Fatalf("Wait (main process): %v", werr)
	}
	if code != 7 {
		t.Errorf("Wait code = %d, want 7 (container exit)", code)
	}
}

// TestAgentStatus_MainProcessSentinelFallsBackToContainerStatus pins
// driver.go's half of the exec-less sentinel: AgentStatus must treat
// mainProcessExecID exactly like "" — fall back to container Status — never
// probe it as a real docker exec id, since "main-process" is never actually
// passed to ExecCreate. f.execGone models that truthfully (the daemon has
// never heard of this id).
//
// Counterfactual: without the sentinel case AgentStatus tries
// ExecInspect("main-process"), the fake reports it not-found, and — because
// the container is still RUNNING — the ambiguous-404 branch (GAP-RECONCILE-1)
// returns an ERROR instead of a live status, so this test's `err != nil` check
// fails red.
func TestAgentStatus_MainProcessSentinelFallsBackToContainerStatus(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun") // CC3 via krun; krun has no docker exec
	f.images["busybox:latest"] = true
	f.execGone = mainProcessExecID
	d := newTestDriver(f)

	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec (main process): %v", err)
	}

	st, err := d.AgentStatus(ctx, sb.Ref, mainProcessExecID)
	if err != nil {
		t.Fatalf("AgentStatus with the main-process sentinel must fall back to container Status, not probe a never-created exec id: %v", err)
	}
	if st.State != types.RunRunning {
		t.Errorf("container is running (main process is the agent); AgentStatus = %q, want RUNNING", st.State)
	}

	// And once the container actually exits, the sentinel path must track THAT
	// live, not just report healthy once at the RUNNING instant.
	f.mu.Lock()
	f.containers[sb.Ref].state = &container.State{Status: "exited", ExitCode: 3}
	f.mu.Unlock()
	st2, err := d.AgentStatus(ctx, sb.Ref, mainProcessExecID)
	if err != nil {
		t.Fatalf("AgentStatus after exit: %v", err)
	}
	if st2.State != types.RunFailed || st2.ExitCode == nil || *st2.ExitCode != 3 {
		t.Errorf("AgentStatus after main-process exit = %+v, want RunFailed exit 3", st2)
	}
}

func TestExec_RejectsEmptyArgv(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	sb, _ := d.CreateSandbox(context.Background(), testSpec())
	if _, err := d.Exec(context.Background(), sb.Ref, nil); err == nil {
		t.Error("empty argv must error")
	}
}

func TestAttach_OpensInteractiveShellNotTrackedAsAgentExec(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)

	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	// Attach opens a fresh interactive shell exec.
	sess, err := d.Attach(context.Background(), sb.Ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer sess.Close()

	// Attach opens the persistent interactive shell session (tmux/bash wrapper),
	// not a bare /bin/sh. The exact command is the package's attachShell.
	if got := f.lastExecCmd; !slices.Equal(got, attachShell) {
		t.Errorf("attach must exec the interactive shell %v, got %v", attachShell, got)
	}
	// Pin the GOTMPDIR prep guard on the RECORDED exec argv itself — not just
	// against the attachShell var (which the check above already compares
	// against itself and so can never catch a change in attachShell's own
	// content). Session prep in agent-run-lib.sh does the same work, but only
	// after slower steps, so this shell must run it too or `go build` fails in
	// the attach terminal on an envbuilt/BYO image whose GOTMPDIR dir was never
	// pre-created.
	if len(f.lastExecCmd) < 3 || !strings.Contains(f.lastExecCmd[2], `mkdir -p "$GOTMPDIR"`) {
		t.Errorf("attach exec argv must run the GOTMPDIR mkdir guard, got %v", f.lastExecCmd)
	}

	// CRITICAL: the attach exec must NOT be registered as the agent exec — that
	// map is exclusively the agent process Wait tracks. Attaching before any
	// Exec must leave Wait with nothing to observe (a separate, human stream).
	d.mu.Lock()
	_, tracked := d.agentExecs[sb.Ref]
	d.mu.Unlock()
	if tracked {
		t.Error("attach exec must NOT be registered in agentExecs (it is a human shell, not the agent process)")
	}

	// Read/Write round-trip through the fake hijack (fakeConn: read EOF, write ok).
	if _, err := sess.Write([]byte("echo hi\n")); err != nil {
		t.Errorf("Session.Write: %v", err)
	}

	// Resize must drive ContainerExecResize with rows->Height, cols->Width.
	if err := sess.Resize(context.Background(), 120, 40); err != nil {
		t.Errorf("Session.Resize: %v", err)
	}
	if f.lastResize == nil {
		t.Fatal("Resize must call ContainerExecResize")
	}
	if f.lastResize.Height != 40 || f.lastResize.Width != 120 {
		t.Errorf("Resize options = %+v, want Height=40 Width=120", *f.lastResize)
	}

	// Close must not error and must be idempotent.
	if err := sess.Close(); err != nil {
		t.Errorf("Session.Close: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Errorf("second Session.Close must be idempotent, got %v", err)
	}
}

func TestAttach_RejectsEmptyRef(t *testing.T) {
	f := newFakeDocker()
	d := newTestDriver(f)
	if _, err := d.Attach(context.Background(), "", runner.AttachOptions{}); err == nil {
		t.Error("Attach with empty ref must error")
	}
}

func TestCapabilities_FromDaemonInfo(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("runsc")
	d := newTestDriver(f)
	caps, err := d.Classes(context.Background())
	if err != nil {
		t.Fatalf("Classes: %v", err)
	}
	if !slices.Equal(caps.Classes, []types.ConfinementClass{types.CC1, types.CC2}) {
		t.Errorf("Classes = %v", caps.Classes)
	}
}

// TestExecLess_KillDuringAgentCreate_RemovesResurrectedAgent locks the atomicity
// of the pending->created transition on the EXEC-LESS (krun/CC3) path. A kill
// that lands while runAsMainProcess is inside ContainerCreate finds no container
// to remove and reports idempotent success — so the create must NOT leave a live
// agent behind. Before the claim/tombstone, the container was created after the
// kill, mainProc[ref] was re-added behind teardown's back, and the agent ran the
// task to completion on a KILLED run.
func TestExecLess_KillDuringAgentCreate_RemovesResurrectedAgent(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun") // CC3 via krun: exec-less, agent creation deferred
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})

	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	agentName := agentContainerName(spec.RunID)

	// Kill lands in the window between Exec claiming the pending config and the
	// agent container existing on the daemon.
	var killErr error
	f.mu.Lock()
	f.onCreate = func(name string) {
		if name != agentName {
			return
		}
		f.mu.Lock()
		f.onCreate = nil // once: the cleanup remove must not re-enter
		f.mu.Unlock()
		killErr = d.KillSandbox(context.Background(), sb.Ref)
	}
	f.mu.Unlock()

	_, execErr := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"})

	if killErr != nil {
		t.Fatalf("KillSandbox during agent create: %v", killErr)
	}
	if execErr == nil {
		t.Error("Exec must fail once its sandbox was torn down mid-create, got nil")
	}
	// The invariant: a killed sandbox has no live agent, whoever created it.
	f.mu.Lock()
	c, exists := f.containers[agentName]
	removed := exists && c.removed
	f.mu.Unlock()
	if exists && !removed {
		t.Fatal("agent container created during a kill survived: a KILLED run is running the task")
	}
	// And the driver's own state must not resurrect the ref.
	d.mu.Lock()
	live := d.mainProc[sb.Ref] || d.creating[sb.Ref] || d.pending[sb.Ref] != nil
	d.mu.Unlock()
	if live {
		t.Error("driver still tracks a torn-down ref as live")
	}
}

// TestWait_TolerantOfTransientProbeErrors: a docker API blip is NOT "the agent
// exited". Wait's error is terminal for the completion watcher (it stops
// watching, stranding a RUNNING run with a live sandbox), so a transient
// ExecInspect error must be retried, not returned. Not-found stays authoritative
// (asserted by the sibling test) so a kill still unblocks Wait promptly.
func TestWait_TolerantOfTransientProbeErrors(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	f.mu.Lock()
	f.execInspectErrs = 3 // daemon blip across three polls, then the exec is visible again
	f.execExited = true
	f.execExitCode = 5
	f.mu.Unlock()

	code, err := d.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait must ride out a transient probe error, got: %v", err)
	}
	if code != 5 {
		t.Errorf("Wait code = %d, want 5", code)
	}
}

// TestWait_UnstartedExecIsNotAnExit: the daemon answers the attach before it
// starts the exec, so the first inspects after Exec can see an exec that is not
// running and has no exit code and no pid. Wait must poll past that state: it
// used to return exit 0 for a process that had not run yet, which the control
// plane records as COMPLETED.
func TestWait_UnstartedExecIsNotAnExit(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	f.mu.Lock()
	f.execUnstarted = 2 // two inspects land before the daemon starts the exec
	f.execExited = true
	f.execExitCode = 42
	f.mu.Unlock()

	code, err := d.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 42 {
		t.Errorf("Wait code = %d, want 42 (0 is the unstarted exec read as an exit)", code)
	}
}

// TestAgentStatus_UnstartedExecIsRunning: the same unstarted state read by the
// reconciler's probe. Reported as an exit 0 it finalizes the run COMPLETED
// before the agent has run. A start the daemon refused is a different answer
// (its code, no pid) and must stay an exit, or the run would read as running
// for as long as its sandbox lives.
func TestAgentStatus_UnstartedExecIsRunning(t *testing.T) {
	ctx := context.Background()
	t.Run("created, not started yet", func(t *testing.T) {
		f := newFakeDocker()
		f.execUnstarted = 1
		f.execExited, f.execExitCode = true, 42
		d := newTestDriver(f)
		st, err := d.AgentStatus(ctx, "wardyn-agent-x", "exec-1")
		if err != nil {
			t.Fatalf("AgentStatus: %v", err)
		}
		if st.State != types.RunRunning || st.ExitCode != nil {
			t.Errorf("unstarted exec = %+v, want RUNNING with no exit code", st)
		}
		// Once it has started and exited, the next probe carries its code.
		st, err = d.AgentStatus(ctx, "wardyn-agent-x", "exec-1")
		if err != nil {
			t.Fatalf("AgentStatus: %v", err)
		}
		if st.State != types.RunStopped || st.ExitCode == nil || *st.ExitCode != 42 {
			t.Errorf("exited exec = %+v, want STOPPED with exit 42", st)
		}
	})
	t.Run("start refused by the daemon", func(t *testing.T) {
		f := newFakeDocker()
		f.execStartRefused, f.execExitCode = true, 127
		st, err := newTestDriver(f).AgentStatus(ctx, "wardyn-agent-x", "exec-1")
		if err != nil {
			t.Fatalf("AgentStatus: %v", err)
		}
		if st.State != types.RunStopped || st.ExitCode == nil || *st.ExitCode != 127 {
			t.Errorf("refused start = %+v, want STOPPED with exit 127", st)
		}
	})
}

// TestWaitExec_PollsPastAnUnstartedExec: the setup execs' bounded wait must not
// take "not started yet" for "finished", and must still give up on an exec
// that never starts.
func TestWaitExec_PollsPastAnUnstartedExec(t *testing.T) {
	remaining := func(f *fakeDocker) int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.execUnstarted
	}
	t.Run("waits for the start", func(t *testing.T) {
		f := newFakeDocker()
		f.execUnstarted = 2
		f.execExited = true
		newTestDriver(f).waitExec(context.Background(), "exec-1")
		if got := remaining(f); got != 0 {
			t.Errorf("waitExec returned with %d unstarted inspects unread, want 0", got)
		}
	})
	t.Run("gives up on an exec that never starts", func(t *testing.T) {
		f := newFakeDocker()
		f.execUnstarted = 1000
		newTestDriver(f).waitExec(context.Background(), "exec-1")
		if got := remaining(f); got != 950 {
			t.Errorf("waitExec made %d inspects of an exec that never started, want its bound of 50", 1000-got)
		}
	})
}

// TestExecExit_ReadFromTheExitCodeNotThePid: whether an exec has exited is read
// from the exit code the daemon reports, absent until the exit, and never from
// the pid. Podman's Docker-compatible API zeroes the pid when an exec exits, so
// a pid rule read every clean exit there as an exec that had not started: Wait
// errored after its budget and the status probe reported running for good.
func TestExecExit_ReadFromTheExitCodeNotThePid(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		pidZeroed bool
		code      int
	}{
		{"Podman: exit 0, pid zeroed", true, 0},
		{"Podman: exit 3, pid zeroed", true, 3},
		{"Docker: exit 0, pid kept", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newExited := func() *fakeDocker {
				f := newFakeDocker()
				f.images["busybox:latest"] = true
				f.execPIDZeroedOnExit, f.execExited, f.execExitCode = tc.pidZeroed, true, tc.code
				return f
			}

			d := newTestDriver(newExited())
			sb, err := d.CreateSandbox(ctx, testSpec())
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			code, err := d.Wait(wctx, sb.Ref)
			if err != nil || code != tc.code {
				t.Errorf("Wait = %d, %v; want %d promptly", code, err, tc.code)
			}

			st, err := newTestDriver(newExited()).AgentStatus(ctx, "wardyn-agent-x", "exec-1")
			if err != nil {
				t.Fatalf("AgentStatus: %v", err)
			}
			if st.State != types.RunStopped || st.ExitCode == nil || *st.ExitCode != tc.code {
				t.Errorf("AgentStatus = %+v, want STOPPED with exit %d", st, tc.code)
			}

			f := newExited()
			newTestDriver(f).waitExec(ctx, "exec-1")
			f.mu.Lock()
			got := f.execInspects
			f.mu.Unlock()
			if got != 1 {
				t.Errorf("waitExec made %d inspects of an exited exec, want 1", got)
			}
		})
	}
}

// TestWait_NotFoundFailsFast: the retry budget must not blunt teardown. A
// not-found exec is authoritative (the container is gone), so Wait returns at
// once rather than polling out its transient-error budget.
func TestWait_NotFoundFailsFast(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	// Re-point the agent exec at an id the fake reports as gone.
	d.mu.Lock()
	d.agentExecs[sb.Ref] = "vanished"
	d.mu.Unlock()
	f.mu.Lock()
	f.execGone = "vanished"
	f.mu.Unlock()

	done := make(chan error, 1)
	go func() { _, werr := d.Wait(ctx, sb.Ref); done <- werr }()
	select {
	case werr := <-done:
		if werr == nil {
			t.Fatal("Wait must return an error for a vanished exec")
		}
		// The daemon drops a container's execs with it, so callers (the sftp launch note) must read
		// this end as the sandbox gone, not as the exec's own failure.
		if !errors.Is(werr, runner.ErrSandboxGone) {
			t.Errorf("Wait = %v, want it to wrap runner.ErrSandboxGone", werr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait retried a not-found exec instead of failing fast")
	}
}

// TestWaitMainProcess_TolerantOfTransientProbeErrors: the exec-less (krun/CC3)
// sibling of TestWait_TolerantOfTransientProbeErrors — same root cause, same
// rule, the other Wait path.
func TestWaitMainProcess_TolerantOfTransientProbeErrors(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun")
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})

	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()

	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}

	f.mu.Lock()
	f.waitErrs = 3
	f.containers[agentContainerName(spec.RunID)].state = &container.State{Status: "exited", ExitCode: 9}
	f.mu.Unlock()

	code, err := d.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait (main process) must ride out a transient probe error, got: %v", err)
	}
	if code != 9 {
		t.Errorf("Wait code = %d, want 9", code)
	}
}

// TestCreateSandbox_PullsAnAbsentProxyImage: the proxy sidecar's image is fetched
// by nothing else, so a host holding only the agent image pulls the proxy's before
// the first run, and says so. The agent image being resident must not make the
// proxy's tag read present.
func TestCreateSandbox_PullsAnAbsentProxyImage(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	var pulled, said []string
	f.onPull = func(ref string) { pulled = append(pulled, ref) }
	spec := testSpec()
	spec.OnWaiting = func(msg string) { said = append(said, msg) }
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if !slices.Equal(pulled, []string{"wardyn-proxy:dev"}) {
		t.Errorf("pulled %v, want only the proxy image (the agent image was resident)", pulled)
	}
	if !slices.Equal(said, []string{"image: Pulling: wardyn-proxy:dev"}) {
		t.Errorf("OnWaiting said %v, want the proxy image's pull reported once", said)
	}
}

// TestEnsureImage_ReportsPullingOnlyWhenAbsent is the one place a FIRST PULL can
// be ASSERTED rather than hedged: imagePresent has just said the host does not
// have this image, so the wait the person is sitting through IS the download.
// The kubelet's ContainerCreating covers a pull and everything else it does
// before a container runs, which is why the k8s sentence stays conditional and
// this one does not.
func TestEnsureImage_ReportsPullingOnlyWhenAbsent(t *testing.T) {
	t.Run("present: nothing is downloading, so nothing is said", func(t *testing.T) {
		f := newFakeDocker()
		f.images["wardyn/agent-claude:local"] = true
		d := newTestDriver(f)
		pulls := 0
		if err := d.ensureImage(context.Background(), "wardyn/agent-claude:local", "", func() { pulls++ }); err != nil {
			t.Fatalf("ensureImage on a present image: %v", err)
		}
		if pulls != 0 {
			t.Errorf("onPulling fired %d times for an image the host already has", pulls)
		}
	})

	t.Run("absent: said once, BEFORE the pull that blocks", func(t *testing.T) {
		f := newFakeDocker()
		d := newTestDriver(f)
		var order []string
		f.onPull = func(string) { order = append(order, "pull") }
		if err := d.ensureImage(context.Background(), "wardyn/agent-claude:local", "", func() {
			order = append(order, "report")
		}); err != nil {
			t.Fatalf("ensureImage on an absent, pullable image: %v", err)
		}
		if !slices.Equal(order, []string{"report", "pull"}) {
			t.Fatalf("order = %v, want the report BEFORE the pull — after it, the sentence arrives when the wait is over", order)
		}
	})

	// A nil callback is the driver-level caller (the conformance suite,
	// cmd/wardyn-runner): no control plane, nothing to write to, no panic.
	t.Run("nil callback", func(t *testing.T) {
		f := newFakeDocker()
		d := newTestDriver(f)
		if err := d.ensureImage(context.Background(), "wardyn/agent-claude:local", "", nil); err != nil {
			t.Fatalf("ensureImage with a nil callback: %v", err)
		}
	})
}

// TestEndSandbox_StopsTheAgentKeepsItAndRemovesTheProxy is the lease end on
// Docker: the agent container is stopped but NOT removed (its writable layer is
// the kept files), the proxy sidecar is removed (no network path), and the
// per-run network stays. A second end is a no-op, and a later kill still tears
// the kept sandbox down completely.
func TestEndSandbox_StopsTheAgentAndTheProxyAndKeepsThem(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	runID := testSpec().RunID

	for i := range 2 {
		if err := d.EndSandbox(ctx, sb.Ref); err != nil {
			t.Fatalf("EndSandbox #%d: %v", i+1, err)
		}
	}
	agent := f.containers[sb.Ref]
	if agent == nil || agent.removed || agent.state == nil || agent.state.Status != "exited" {
		t.Fatalf("agent after the end = %+v; want stopped and still present", agent)
	}
	if p := f.containers[proxyContainerName(runID)]; p == nil || !p.removed {
		t.Error("the proxy sidecar must be stopped and removed at the end: it is the agent's only network path, and nothing a revive needs is in it (#1176)")
	}
	if _, ok := f.networks[internalNetName(runID)]; !ok {
		t.Error("the per-run network was removed at the end; teardown owns it")
	}

	if err := d.KillSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("KillSandbox of the kept sandbox: %v", err)
	}
	if !f.containers[sb.Ref].removed || !f.containers[proxyContainerName(runID)].removed {
		t.Error("a kill after the end must remove the kept agent and proxy containers")
	}
	if _, ok := f.networks[internalNetName(runID)]; ok {
		t.Error("a kill after the end must remove the per-run network")
	}
}

// TestStopProxy_StopsOnlyTheProxy is a run lost to a control-plane outage
// on Docker: the proxy sidecar, the agent's only network path, is stopped and
// removed (a revive rebuilds it from the control plane's stored config,
// #1176), while the agent container keeps running so a proxy-only revive can
// pick it up. A second stop is a no-op.
func TestStopProxy_StopsOnlyTheProxy(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	runID := testSpec().RunID

	for i := range 2 {
		if err := d.StopProxy(ctx, sb.Ref); err != nil {
			t.Fatalf("StopProxy #%d: %v", i+1, err)
		}
	}
	if p := f.containers[proxyContainerName(runID)]; p == nil || !p.removed || (p.state != nil && p.state.Running) {
		t.Errorf("proxy after StopProxy = %+v; want it stopped and removed", p)
	}
	if agent := f.containers[sb.Ref]; agent == nil || agent.removed || agent.state == nil || !agent.state.Running {
		t.Fatalf("agent after StopProxy = %+v; want it still running", agent)
	}
}

// TestFreezeSandbox_PausesTheAgentOnly is runner Freeze/Thaw on Docker
// (runner.Freezer, long-holds design rev 4 §3.1): FreezeSandbox pauses the
// agent container and leaves the proxy sidecar untouched (it must keep
// renewing/answering decisions while the agent is frozen). A second freeze is
// idempotent (the daemon's "already paused" conflict must not surface).
// ThawSandbox resumes it, and a second thaw is likewise idempotent. Status
// keeps reporting RUNNING throughout — a pause never invents a new RunState.
func TestFreezeSandbox_PausesTheAgentOnly(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	runID := testSpec().RunID
	proxyRef := proxyContainerName(runID)

	for i := range 2 {
		if err := d.FreezeSandbox(ctx, sb.Ref); err != nil {
			t.Fatalf("FreezeSandbox #%d: %v", i+1, err)
		}
	}
	agent := f.containers[sb.Ref]
	if agent == nil || agent.state == nil || !agent.state.Paused {
		t.Fatalf("agent after freeze = %+v; want paused", agent)
	}
	if st, err := d.Status(ctx, sb.Ref); err != nil || st.State != types.RunRunning {
		t.Errorf("Status of a paused agent = %+v, %v; want RunRunning (paused must not be a new RunState)", st, err)
	}
	proxy := f.containers[proxyRef]
	if proxy == nil || (proxy.state != nil && proxy.state.Paused) {
		t.Errorf("proxy after freeze = %+v; the proxy must never be paused", proxy)
	}

	for i := range 2 {
		if err := d.ThawSandbox(ctx, sb.Ref); err != nil {
			t.Fatalf("ThawSandbox #%d: %v", i+1, err)
		}
	}
	if agent = f.containers[sb.Ref]; agent == nil || agent.state == nil || agent.state.Paused {
		t.Fatalf("agent after thaw = %+v; want not paused", agent)
	}
}

// TestFreezeSandbox_MissingRefIsIdempotent mirrors the Stop/Kill/End
// contract: Freeze/Thaw of a ref that no longer exists is success, not an
// error, so a pause that races a teardown never turns into a caller-visible
// failure.
func TestFreezeSandbox_MissingRefIsIdempotent(t *testing.T) {
	f := newFakeDocker()
	d := newTestDriver(f)
	ctx := context.Background()
	if err := d.FreezeSandbox(ctx, "no-such-ref"); err != nil {
		t.Errorf("FreezeSandbox of a missing ref: %v", err)
	}
	if err := d.ThawSandbox(ctx, "no-such-ref"); err != nil {
		t.Errorf("ThawSandbox of a missing ref: %v", err)
	}
}

// TestFreezeSandbox_RefusesARuntimeOtherThanRunc: the driver enforces the
// per-class freeze rule on the container itself, not only by contract. A ref
// whose effective runtime is not runc — pinned to runsc, or a default runtime
// that is not runc — is refused with runner.ErrFreezeUnsupported and left
// running; a caller that skipped Capabilities.Freeze still cannot pause it.
func TestFreezeSandbox_RefusesARuntimeOtherThanRunc(t *testing.T) {
	for _, tc := range []struct {
		name, pinned, daemonDefault string
	}{
		{"pinned runsc", "runsc", "runc"},
		{"default runtime runsc", "", "runsc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeDocker()
			f.images["busybox:latest"] = true
			d := newTestDriver(f)
			ctx := context.Background()
			sb, err := d.CreateSandbox(ctx, testSpec())
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			f.mu.Lock()
			f.containers[sb.Ref].host.Runtime = tc.pinned
			f.info.DefaultRuntime = tc.daemonDefault
			f.mu.Unlock()
			if err := d.FreezeSandbox(ctx, sb.Ref); !errors.Is(err, runner.ErrFreezeUnsupported) {
				t.Fatalf("FreezeSandbox = %v, want runner.ErrFreezeUnsupported", err)
			}
			if agent := f.containers[sb.Ref]; agent.state != nil && agent.state.Paused {
				t.Fatal("a non-runc container was paused")
			}
		})
	}
}

// TestExecStream_ExecLessRuntimeIsUnsupported: a sandbox on an exec-less runtime (krun) runs its task as the
// container's only process, so ExecStream refuses it with runner.ErrExecStreamUnsupported before any docker exec:
// before its task starts, after, and on a driver that did not create it (a restarted runner), which reads the
// container's runtime.
func TestExecStream_ExecLessRuntimeIsUnsupported(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun")
	f.images["busybox:latest"] = true
	d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"})
	spec := testSpec()
	spec.ConfinementClass = types.CC3
	ctx := context.Background()
	sb, err := d.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	refused := func(when string, d *Driver) {
		t.Helper()
		execs := len(f.execLog)
		if _, err := d.ExecStream(ctx, sb.Ref, runner.ExecSpec{Argv: []string{"id"}}); !errors.Is(err, runner.ErrExecStreamUnsupported) {
			t.Fatalf("ExecStream %s = %v, want ErrExecStreamUnsupported", when, err)
		}
		if n := len(f.execLog) - execs; n != 0 {
			t.Fatalf("ExecStream %s made %d docker exec(s)", when, n)
		}
	}
	refused("before the task started", d)
	if _, err := d.Exec(ctx, sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec (main process): %v", err)
	}
	refused("while the task runs", d)
	refused("on a driver that did not create the sandbox", newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev"}))
}
