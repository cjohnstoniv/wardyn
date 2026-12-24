// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CreateSandbox provisions the per-run network, the wardyn-proxy sidecar, and
// the agent container with L0 confinement. Order matters for fail-closed
// teardown: anything created before an error is rolled back.
//
//nolint:funlen // Deliberate: one linear container-assembly sequence whose teardown-on-failure compensations must stay in one scope; low branching, just long.
func (d *Driver) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (sb runner.Sandbox, err error) {
	ctx = pinTracedProxyImage(ctx, spec)
	if len(spec.Containers) > 0 {
		return runner.Sandbox{}, runner.ErrExtraContainersUnsupported
	}
	if spec.MachineKind.IsMacOSVM() {
		return d.createMacVM(ctx, spec)
	}
	if spec.MachineKind == types.MachineWindowsVM {
		return d.createWinVM(ctx, spec)
	}
	if spec.MachineKind.Normalize() != "" {
		return d.createVM(ctx, spec)
	}
	// Timed from here: the VM paths above bring up differently and are not timed.
	steps := newStartSteps()
	defer func() { steps.log("create", spec.RunID.String(), err) }()
	infoRes, err := d.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return runner.Sandbox{}, fmt.Errorf("docker: info: %w", err)
	}
	info := infoRes.Info

	// Resolve confinement runtime FIRST and fail closed before creating
	// anything if the demanded class cannot be enforced (invariant 5).
	runtimeName, gpu, err := d.resolveAgentRuntime(spec, info)
	if err != nil {
		return runner.Sandbox{}, err
	}
	// An exec-less runtime runs a workload only as the container's main process (below), so there is
	// never a container for an interactive run to open a shell in: refuse it before creating anything.
	if spec.Interactive && !runtimeSupportsExec(runtimeName) {
		return runner.Sandbox{}, fmt.Errorf("docker: an interactive run needs a runtime Wardyn can open a shell in, and class %s resolves to %s on this host, which runs only a task: install the Kata runtime for interactive %s runs, or start this run with a task", spec.ConfinementClass, runtimeName, spec.ConfinementClass)
	}

	enforced := spec.ConfinementClass
	if enforced == "" {
		// Class-less floor for direct driver callers only: every wardynd dispatch path resolves a
		// concrete class from the policy's min_confinement_class before reaching here.
		enforced = types.CC1
	}

	if err := d.preflightSpec(spec); err != nil {
		return runner.Sandbox{}, err
	}

	// Best-effort image presence: pull the agent image if absent.
	if err := d.ensureImageTimed(ctx, spec.Image, runtimeName, func() { spec.NotifyWaiting("image: Pulling: " + spec.Image) }, steps); err != nil {
		return runner.Sandbox{}, err
	}
	// ...and the proxy sidecar image, which nothing else fetches: only a repo checkout or CI (which
	// build it) have it resident already. The compose file parks the proxy-image stanza in a
	// build-only profile, so `docker compose pull` never resolves it and `--no-build` can't build
	// it — without this pull, the one-line install and desktop tier reach a healthy console and then
	// fail the FIRST RUN with an unresolvable ref. No-ops where the image is already resident; k8s is
	// untouched, since kubelet pulls the sidecar there.
	proxyImgDone := steps.step("proxy_image")
	proxyImg, err := d.ensureProxyImage(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	proxyImgDone()

	// (1) Per-run internal network and (2) the wardyn-proxy sidecar on it.
	intNetID, proxyIP, proxySHA, undoNet, err := d.runNetworkAndProxyTimed(ctx, spec, proxyImg, d.resolvConfMountSupported(info.ServerVersion), info.ServerVersion, steps)
	if err != nil {
		return runner.Sandbox{}, err
	}
	rb := &createRollback{undoNet: undoNet}
	fail := func(err error) (runner.Sandbox, error) {
		steps.halt() // the failed step ends here, not after the rollback
		return runner.Sandbox{}, rb.run(err)
	}

	// (3) Agent container: attached ONLY to the per-run internal network, which (Internal=true) has
	// NO gateway, so the agent gets no default route (L0) and its sole egress path is the
	// wardyn-proxy sidecar on the same segment. Attached AT CREATE TIME via NetworkMode +
	// NetworkingConfig rather than created in "none" mode and then connected, since Docker refuses to
	// NetworkConnect a container whose primary NetworkMode is private "none". Attaching at create
	// keeps the agent off the host bridge while preserving the no-default-route guarantee.
	//
	// Idle main process (holds the container open for Exec/attach). An INTERACTIVE run — which never
	// Exec's agent-run — uses `agent-run --idle`, which prepares the workspace then idles so the
	// attach shell isn't empty. Every other run keeps the minimal CA-only idle script, since cloning
	// on the shared idle PID would drop the clone out of the task's recording.
	idleCmd := taskIdleCmd()
	if spec.Interactive {
		idleCmd = []string{"agent-run", "--idle"}
	}
	spec.Env = d.javaTrustEnv(ctx, spec, runtimeName)
	env := envSlice(spec.Env)
	// SandboxSpec.SecretEnv rides plain container env HERE — the honest posture on this substrate: a
	// docker container's config is reachable only through the daemon socket, the same
	// root-equivalent trust boundary proxyEnv documents for the run token (the k8s driver must route
	// it through a Secret instead, since a Pod spec is readable by anyone holding pods/get).
	// Concatenation needs no dedup: dispatch's splitSecretEnv keeps the two maps disjoint.
	env = append(env, envSlice(spec.SecretEnv)...)
	record := spec.RecordWithin(d.cfg.Record)
	if record {
		// The one in-sandbox signal that session recording is configured; boot_seed_rec_wrap keys its
		// wrap on this rather than on the /var/log/wardyn dir a one-shot root exec creates, since that
		// exec can race the interactive boot-seed pane and silently ship an unrecorded seed session.
		// Split literal: the envdoc guard scans raw file bytes for the quote-delimited var name alone.
		env = append(env, "WARDYN_RECORDING"+"=1")
	}
	agentLabels := withRecordLabel(d.specLabels(spec, componentAgent), record)
	if spec.Resources.DiskMiB > 0 && spec.Resources.DiskMiBSoft {
		agentLabels[labelDiskSoft] = "true" // read by a revive: see checkKeptVolumesUnderCap
	}
	agentCfg := &container.Config{
		Image:    spec.Image,
		Hostname: "agent",
		Env:      env,
		Labels:   agentLabels,
		Tty:      true, // keep a TTY so Exec can attach a PTY for recording.
		Cmd:      idleCmd,
	}
	// NetworkMode is the per-run internal network (NOT "none"): it is gatewayless, so it provides no
	// default route. The endpoint carries the "agent" alias so the proxy can identify its segment.
	agentHost := hardenedHostConfig(internalNetName(spec.RunID), runtimeName, spec.Resources, info)
	gpu.apply(agentHost)
	withInputsTmpfs(agentHost, spec.InputBytes)
	if spec.DesktopSignins {
		agentHost.Tmpfs[runner.SigninStorePath] = runner.SigninStoreTmpfs
	}
	// Pin the proxy's IP ("wardyn-proxy:<ip>", and the sandbox proxy URL's own name at the same IP when it names
	// another) so the agent resolves it without the embedded DNS (required under gVisor). The ONLY host entries the
	// agent gets — NOT host.docker.internal, proxy-only.
	for _, name := range runner.ProxyHostnames(spec.Env) {
		agentHost.ExtraHosts = append(agentHost.ExtraHosts, name+":"+proxyIP)
	}
	// The drive's read-only bind asks for a RECURSIVELY read-only mount only where the runtime this
	// container will actually run on declares support; under one that doesn't (gVisor, CC2), asking
	// refuses the create outright — see driveBindOptions.
	rb.add(func() { d.dropDrivePin(spec.RunID) })
	seedDone := steps.step("seed")
	agentMounts, err := d.agentMounts(ctx, spec, runtimeSupportsRecursiveReadOnly(info, runtimeName))
	if err != nil {
		return fail(err)
	}
	seedDone()
	agentHost.Mounts = append(agentHost.Mounts, agentMounts...)
	recordBindSources(agentLabels, agentMounts)
	if d.cfg.TrustedCAFile != "" {
		agentHost.Mounts = append(agentHost.Mounts, mount.Mount{Type: mount.TypeBind, Source: d.cfg.TrustedCAFile, Target: runner.TrustedCAMountPath, ReadOnly: true})
	}
	// The agent's only nameserver is its proxy. Added before the exec-less stash below, so a deferred
	// agent carries the mount too.
	dnsSeedDone := steps.step("dns_seed")
	undoDNS, err := d.mountProxyResolver(ctx, spec.RunID, proxyIP, info.ServerVersion, agentHost)
	rb.addResolver(undoDNS)
	if err != nil {
		return fail(err)
	}
	dnsSeedDone()
	// Before the exec / exec-less split, so both paths answer an image VOLUME the disk limit cannot reach.
	if err := d.checkImageVolumesUnderCap(ctx, spec.Image, spec.Resources, agentHost, info); err != nil {
		return fail(err)
	}

	agentNetCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			internalNetName(spec.RunID): {
				NetworkID: intNetID,
				Aliases:   []string{"agent"},
			},
		},
	}
	// EXEC-LESS runtimes (krun/libkrun) cannot `docker exec` a workload into a running microVM, so
	// there is no keep-alive container to create here: the workload must be the container's MAIN
	// process. Defer agent creation to Exec (which knows the argv), stashing the fully-built +
	// hardened config. The proxy and per-run network ARE up already, so egress + recording upload
	// work the moment the agent starts. The ref is the deterministic agent NAME; Status and Teardown
	// already resolve the agent by name.
	if !runtimeSupportsExec(runtimeName) {
		// libkrun runs the guest init as ROOT with HOME=/ — it does NOT apply the image's USER (the
		// microVM boundary, not the uid, is CC3's isolation guarantee). An agent that resolves ~/…
		// then breaks, so pin HOME to the Wardyn agent-image home; docker-exec runtimes get this for
		// free from /etc/passwd. Respect an explicit HOME from policy env.
		ensureEnv(&agentCfg.Env, "HOME", agentImageHome)
		name := agentContainerName(spec.RunID)
		d.mu.Lock()
		d.pending[name] = &pendingAgent{cfg: agentCfg, host: agentHost, netcfg: agentNetCfg, managed: spec.ManagedFiles}
		d.mu.Unlock()
		d.keepExecOutput(name, spec.ExecOutput)
		d.execLess.Store(name, runtimeName)
		return runner.Sandbox{Ref: name, Driver: driverName, EnforcedClass: enforced, ProxyConfigSHA256: proxySHA, ProxyAddr: proxyIP}, nil
	}

	agentCreateDone := steps.step("agent_create")
	agentResp, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           agentCfg,
		HostConfig:       agentHost,
		NetworkingConfig: agentNetCfg,
		Name:             agentContainerName(spec.RunID),
	})
	if err != nil {
		return fail(fmt.Errorf("docker: create agent: %w", err))
	}
	agentCreateDone()
	rb.add(func() {
		_, _ = d.cli.ContainerRemove(context.Background(), agentResp.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})

	// Fail closed if the daemon DISCARDED a resource limit we requested (a cgroup controller
	// missing/not delegated) — an untrusted sandbox must not run effectively uncapped. Gated BEFORE
	// ContainerStart, not after: the warning is already in the create response, so starting first
	// would run the untrusted workload uncapped for the lifetime of the check. Opt out on a trusted
	// host with WARDYN_ALLOW_UNENFORCEABLE_CAPS=1; rollback tears down agent + proxy + network.
	if capErr := verifyCapsEnforced(agentResp.Warnings); capErr != nil {
		if d.cfg.AllowUnenforceableCaps {
			slog.Warn("wardynd: the daemon discarded a resource limit — proceeding because WARDYN_ALLOW_UNENFORCEABLE_CAPS=1; the sandbox may run without CPU/memory/pids limits",
				slog.String("detail", capErr.Error()))
		} else {
			return fail(capErr)
		}
	}

	agentStartDone := steps.step("agent_start")
	if err := d.deliverManagedFilesAndStart(ctx, agentResp.ID, spec.ManagedFiles, agentLabels, agentMounts); err != nil {
		return fail(err)
	}
	agentStartDone()

	// Recording requires an agent-writable CastDir (root-owned 0755 under /var/log), which does NOT
	// exist writably for a non-root agent user; a run with no run id, whose container has the
	// RecordingMount, also needs its target (a fresh named volume the daemon creates root-owned 0755).
	// mkdir and chmod run as root right after start. Best-effort: a failure here
	// only impairs recording, surfaced separately.
	if record {
		d.prepareRecordingDirs(ctx, agentResp.ID, spec.RunID)
	}
	d.keepExecOutput(agentContainerName(spec.RunID), spec.ExecOutput)
	d.notVMs.Store(agentContainerName(spec.RunID), struct{}{}) // made as a container: no VM lookup needs to ask the engine

	return runner.Sandbox{
		// The deterministic name, not agentResp.ID: Docker's API accepts either for every call this
		// driver makes on Ref, but teardown's not-found fallback (runIDFromAgentName) can only
		// recover a run id from THIS form — a raw daemon-assigned ID would leak the proxy sidecar +
		// per-run network whenever the agent container was already gone at teardown.
		Ref:               agentContainerName(spec.RunID),
		Driver:            driverName,
		EnforcedClass:     enforced,
		ProxyConfigSHA256: proxySHA,
		ProxyAddr:         proxyIP,
	}, nil
}

// runNetworkAndProxy brings up a run's per-run internal network and its wardyn-proxy sidecar, for a
// container and a VM alike. It returns the network's id, the proxy's IP on it, the hash of the
// config written to the proxy (startProxy), and the undo that removes both; on an error it has
// already undone them. dnsListen has the proxy answer DNS on :53 (proxy.DNSListenEnv): only for a container
// run whose agent resolver is mounted to point at it, since a proxy told to open the listener exits when it
// cannot bind. engineVersion is the engine's version, read once by the caller for this create.
func (d *Driver) runNetworkAndProxy(ctx context.Context, spec runner.SandboxSpec, proxyImage string, dnsListen bool, engineVersion string) (intNetID, proxyIP, proxySHA string, undo func(), err error) {
	return d.runNetworkAndProxyTimed(ctx, spec, proxyImage, dnsListen, engineVersion, nil)
}

// runNetworkAndProxyTimed is runNetworkAndProxy that times its network and proxy steps on steps (nil times nothing).
func (d *Driver) runNetworkAndProxyTimed(ctx context.Context, spec runner.SandboxSpec, proxyImage string, dnsListen bool, engineVersion string, steps *startSteps) (intNetID, proxyIP, proxySHA string, undo func(), err error) {
	// (1) Per-run internal network. Internal=true takes away its route off the host, and the isolated
	// gateway mode leaves no address on the host's side (run_network_shape.go): together these uphold
	// L0 even though the agent is *connected* to it.
	netDone := steps.step("network")
	intNetID, err = d.createRunNetwork(ctx, spec.RunID, d.specLabels(spec, componentNetwork), engineVersion)
	if err != nil {
		return "", "", "", nil, err
	}
	netDone()
	// rollback collects teardown steps to run on any later failure.
	var rollback []func()
	rollback = append(rollback, func() { _, _ = d.cli.NetworkRemove(context.Background(), intNetID, client.NetworkRemoveOptions{}) })
	undo = func() {
		for i := len(rollback) - 1; i >= 0; i-- {
			rollback[i]()
		}
	}
	fail := func(err error) (string, string, string, func(), error) {
		steps.halt() // the failed step ends here, not after the rollback
		undo()
		return "", "", "", nil, err
	}

	// (2) wardyn-proxy sidecar: attached to the per-run internal network now; the control-plane-facing
	// network is joined after create. Its config reaches it on stdin, never in its environment.
	proxyEnvs, proxyCfg, err := proxyEnv(spec.RunID, spec.ProxyConfig, runner.ProxyListenPort)
	if err != nil {
		return fail(err)
	}
	if dnsListen {
		proxyEnvs = withDNSListen(proxyEnvs)
	}
	proxyDone := steps.step("proxy_start")
	prep, err := d.prepareProxy(ctx, spec.RunID, proxyCfg, spec.MachineKind.IsVM())
	prep.image = proxyImage
	var proxyID string
	if err == nil {
		proxyID, proxySHA, err = d.startProxy(ctx, spec.RunID, d.specLabels(spec, componentProxy),
			proxyEnvs, prep, netip.Addr{})
	}
	if err != nil {
		// startProxy's own exit-watch failure deliberately leaves the container behind so its logs
		// still name the cause; it holds no config, so on CREATE nothing needs it kept, and THIS
		// caller removes it before rolling back the rest.
		steps.halt()
		_ = d.removeProxy(context.Background(), spec.RunID, "")
		return fail(err)
	}
	rollback = append(rollback, func() { _ = d.removeProxy(context.Background(), spec.RunID, "") })
	proxyDone()

	// Resolve the proxy's IP on the per-run internal network so the agent can reach it via a static
	// /etc/hosts entry instead of Docker's embedded DNS: gVisor's netstack (CC2/runsc) does NOT
	// traverse the embedded resolver at 127.0.0.11, so resolving the "wardyn-proxy" alias fails under
	// runsc. A static hosts entry works under every runtime and weakens nothing — the agent still has
	// no default route, so the proxy remains its sole egress path.
	proxyInspectRes, err := d.cli.ContainerInspect(ctx, proxyID, client.ContainerInspectOptions{})
	if err != nil {
		return fail(fmt.Errorf("docker: inspect proxy for its network IP: %w", err))
	}
	proxyInspect := proxyInspectRes.Container
	proxyIP = ""
	if proxyInspect.NetworkSettings != nil {
		// v29: IPAddress is a netip.Addr. Guard on IsValid so the zero Addr maps to "" (fail closed
		// below), not the "invalid IP" string a zero Addr would stringify to.
		if ep := proxyInspect.NetworkSettings.Networks[internalNetName(spec.RunID)]; ep != nil && ep.IPAddress.IsValid() {
			proxyIP = ep.IPAddress.String()
		}
	}
	if proxyIP == "" {
		return fail(fmt.Errorf("docker: proxy has no IP on the per-run internal network %q", internalNetName(spec.RunID)))
	}
	return intNetID, proxyIP, proxySHA, undo, nil
}

// createRunNetwork creates runID's internal network with a user-specified IPv4 subnet and returns
// its id. ReplaceProxy pins the proxy's address on this network, and Docker only accepts a pinned
// address on a network created with a subnet in the request (a daemon-assigned subnet, even read
// back, doesn't satisfy IpamConf.IsStatic). So the daemon picks a subnet on a network it is then
// asked to remove, and the network is created asking for that subnet; a race that takes it in
// between makes the create fail on the overlap, and the pick is retried.
//
// Both ways of picking the subnet create the same shape (runNetworkOptions), and the created network is
// read back and checked (checkRunNetwork) before anything joins it.
func (d *Driver) createRunNetwork(ctx context.Context, runID uuid.UUID, labels map[string]string, engineVersion string) (string, error) {
	return d.createNamedRunNetwork(ctx, internalNetName(runID), labels, engineVersion)
}

// createNamedRunNetwork is createRunNetwork under the name given: the shape, the requested subnet and the check
// are the same for an MCP sandbox's network and the run's relay link (mcp_sandbox.go).
func (d *Driver) createNamedRunNetwork(ctx context.Context, name string, labels map[string]string, engineVersion string) (string, error) {
	isolated, err := d.runNetworkIsolation(engineVersion)
	if err != nil {
		return "", err
	}
	var id string
	if d.cfg.RunSubnetPool.IsValid() {
		id, err = d.createPoolRunNetwork(ctx, name, runNetworkOptions(labels, isolated))
	} else {
		id, err = d.createDaemonRunNetwork(ctx, name, runNetworkOptions(labels, isolated))
	}
	if err != nil {
		return "", err
	}
	if err := d.checkRunNetwork(ctx, id, remedyDaemon); err != nil {
		// Background, like CreateSandbox's rollback: a cancelled dispatch must not strand it. Bounded as the subnet
		// probe's removal is (probeRemoveBound).
		rmCtx, cancel := context.WithTimeout(context.Background(), probeRemoveBound)
		defer cancel()
		_, _ = d.cli.NetworkRemove(rmCtx, id, client.NetworkRemoveOptions{})
		return "", err
	}
	return id, nil
}

// createDaemonRunNetwork creates network name as base asks, on a subnet the daemon picks.
func (d *Driver) createDaemonRunNetwork(ctx context.Context, name string, base client.NetworkCreateOptions) (string, error) {
	// The subnet the probe reads back is free only until another create takes it. The lock keeps this driver's own
	// creates out of that window; a create another process makes on the daemon can still take it, and the pick is
	// then retried below.
	d.subnetMu.Lock()
	defer d.subnetMu.Unlock()
	var err error
	for range 3 {
		opts := base
		var subnet netip.Prefix
		if subnet, err = d.daemonSubnet(ctx, name, opts); err != nil {
			break
		}
		opts.IPAM = &network.IPAM{Config: []network.IPAMConfig{{Subnet: subnet}}}
		var res client.NetworkCreateResult
		if res, err = d.cli.NetworkCreate(ctx, name, opts); err == nil {
			return res.ID, nil
		}
	}
	if err != nil && strings.Contains(err.Error(), "non-overlapping IPv4 address pool") {
		// Each run holds one subnet of the daemon's default address pools; the defaults hold about 30.
		return "", fmt.Errorf("docker: create internal network: the Docker daemon has no free subnet left for this run's network (each sandbox holds one): "+
			"give the daemon small per-network subnets with default-address-pools in daemon.json, for example base 10.200.0.0/16 with size 28, "+
			"then restart it (docs/OPERATIONS.md, \"Docker host: one subnet per run\"): %w", err)
	}
	return "", fmt.Errorf("docker: create internal network: %w", err)
}

// probeRemoveBound bounds the removal of a subnet probe network; a var so a test can shorten it.
var probeRemoveBound = 30 * time.Second

// daemonSubnet creates network name as opts asks, with no subnet, reads back
// the IPv4 subnet the daemon gave it and removes it again.
func (d *Driver) daemonSubnet(ctx context.Context, name string, opts client.NetworkCreateOptions) (netip.Prefix, error) {
	res, err := d.cli.NetworkCreate(ctx, name, opts)
	if err != nil {
		return netip.Prefix{}, err
	}
	insp, ierr := d.cli.NetworkInspect(ctx, res.ID, client.NetworkInspectOptions{})
	// Background, like CreateSandbox's rollback: a cancelled dispatch must not strand the probe network holding a
	// pool subnet. Bounded, because the caller holds subnetMu: a removal the daemon never answers must not hold
	// every other start.
	rmCtx, cancel := context.WithTimeout(context.Background(), probeRemoveBound)
	defer cancel()
	if _, err := d.cli.NetworkRemove(rmCtx, res.ID, client.NetworkRemoveOptions{}); err != nil {
		return netip.Prefix{}, fmt.Errorf("remove the subnet probe: %w", err)
	}
	if ierr != nil {
		return netip.Prefix{}, fmt.Errorf("inspect the subnet probe: %w", ierr)
	}
	for _, c := range insp.Network.IPAM.Config {
		if c.Subnet.Addr().Is4() {
			return c.Subnet, nil
		}
	}
	return netip.Prefix{}, fmt.Errorf("the daemon gave network %s no IPv4 subnet", name)
}

// stopSandboxBudget bounds a StopSandbox, which runs apart from the call that asked for it: the agent's
// stop, the proxy's drain and stop, and the removals. It is 60 s, the bound the local callers put on a
// teardown (boundedTeardown, teardownCtx), which the detached context would otherwise drop.
const stopSandboxBudget = 60 * time.Second

// StopSandbox is the graceful path: SIGTERM, then SIGKILL after the timeout,
// then remove. Idempotent on a missing sandbox. It runs on a context cut loose from the call's,
// which the organisation cancels when it gives up on a slow call, and bounded by stopSandboxBudget
// instead: a stop cancelled half-way would leave the proxy sidecar and the relay for the orphan sweep.
func (d *Driver) StopSandbox(ctx context.Context, ref string) error {
	ctx, done := context.WithTimeout(context.WithoutCancel(ctx), stopSandboxBudget)
	defer done()
	if v := d.vmFor(ctx, ref); v != nil {
		d.vmPowerdown(ctx, v, ref)
	}
	timeout := int(stopTimeout.Seconds())
	if _, err := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: stop: %w", err)
	}
	return d.teardown(ctx, ref)
}

// EndSandbox is the lease end (runner.SandboxEnder): stop the agent as StopSandbox does but leave
// the container in place, so its writable layer survives, then stop and remove the proxy sidecar.
// Agent first, so anything the stop lets it deliver still goes through the proxy. The stop signals
// only the idle script (runner.AgentIdleScript), which exits and takes the exec'd recorder with it
// unflushed; what a stop keeps of a recording is the parts wardyn-rec already uploaded on its interval.
// Fails closed: a run id it cannot resolve is an error, never a success that left the proxy up.
// The AWS credential caches are wiped first (wipeAWSCaches): the kept layer must not hold them.
// A wipe that failed is answered, once the end itself has succeeded, as runner.ErrAWSCacheWipeFailed.
func (d *Driver) EndSandbox(ctx context.Context, ref string) (endErr error) {
	wipeErr := d.wipeAWSCaches(ctx, ref)
	if v := d.vmFor(ctx, ref); v != nil {
		d.vmPowerdown(ctx, v, ref)
		// A sidecar that would not go, or a macOS VM helper still running, is answered, not only logged: the
		// end is retried until it converges.
		defer func() {
			endErr = endAnswer(endErr, errors.Join(d.removeVMSidecars(ctx, v.runID), d.macVMStopUnconfirmed(v.runID)))
		}()
	}
	timeout := int(stopTimeout.Seconds())
	if _, err := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: stop agent: %w", err)
	}
	if err := d.stopProxy(ctx, ref); err != nil {
		return err
	}
	return wipeErr
}

// StopProxy stops and removes the agent ref's proxy sidecar and nothing else (runner.ProxyStopper):
// the agent keeps running with no network path. A revive rebuilds the proxy from the control
// plane's stored config, so no stopped container is kept for it. Fails closed like EndSandbox: when
// the proxy can be neither stopped nor killed, the agent is stopped too (kept, not removed), so no
// work runs while its egress is unconfirmed, and the proxy's error is still returned.
func (d *Driver) StopProxy(ctx context.Context, ref string) error {
	err := d.stopProxy(ctx, ref)
	if err == nil {
		return nil
	}
	timeout := int(stopTimeout.Seconds())
	if _, aerr := d.cli.ContainerStop(ctx, ref, client.ContainerStopOptions{Timeout: &timeout}); aerr != nil && !isNotFound(aerr) {
		return errors.Join(err, fmt.Errorf("docker: stop agent: %w", aerr))
	}
	return err
}

// stopProxy stops the agent ref's proxy sidecar, escalating to SIGKILL when the graceful stop
// fails, then removes it: a drain (on a runner) and the graceful stop first let it deliver its last
// decisions, and nothing a revive needs is kept in the container. A kill refused because the proxy is
// already stopped is that stop confirmed; a missing proxy is already gone. A failed remove is an
// error to retry. Once the container is gone, its decisions are settled (removeProxy). It stops and
// removes by name, but drains and settles only the producer of the proxy the name held at its start, and
// that of a proxy a revive started since, which the remove by name took (settleRemovedByName).
func (d *Driver) stopProxy(ctx context.Context, ref string) error {
	id, err := d.proxyRunID(ctx, ref)
	if err != nil {
		return err
	}
	name := proxyContainerName(id)
	producer := d.namedProducer(ctx, id)
	d.drainSink(ctx, id, producer)
	timeout := int(stopTimeout.Seconds())
	_, err = d.cli.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &timeout})
	if err != nil && !isNotFound(err) {
		if _, kerr := d.cli.ContainerKill(ctx, name, client.ContainerKillOptions{Signal: "KILL"}); kerr != nil && !isNotFound(kerr) && !isNotRunning(kerr) {
			return fmt.Errorf("docker: stop proxy: %w; kill proxy: %w", err, kerr)
		}
	}
	if err := d.removeProxy(ctx, id, producer); err != nil {
		return err
	}
	return d.settleRemovedByName(ctx, id, producer)
}

// proxyRunID resolves the run id of the agent ref's proxy sidecar: from the
// deterministic agent name, else from the agent's run-id label.
func (d *Driver) proxyRunID(ctx context.Context, ref string) (uuid.UUID, error) {
	if id, err := runIDFromAgentName(ref); err == nil {
		return id, nil
	}
	res, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil || res.Container.Config == nil {
		return uuid.Nil, fmt.Errorf("docker: proxy of agent %s: %w", ref, errTeardownUnresolved)
	}
	id, err := parseRunID(res.Container.Config.Labels[labelRun])
	if err != nil {
		return uuid.Nil, fmt.Errorf("docker: proxy of agent %s: %w", ref, errTeardownUnresolved)
	}
	return id, nil
}

// FreezeSandbox is runner Freeze/Thaw's pause half (runner.Freezer): ContainerPause on the AGENT ref
// only — never the proxy sidecar, which keeps renewing and answering egress decisions while the
// agent is frozen. Verified against runc (cgroup v2): a paused container refuses a new exec, its
// established TCP stays ESTABLISHED, and its timers fire at thaw. Idempotent: a missing or
// already-paused container is not an error, so a retried freeze after a lost response can't fail.
//
// The per-class Capabilities.Freeze check is the caller's, but the driver enforces the same rule on
// the container itself: a ref whose effective runtime is not runc is refused with
// runner.ErrFreezeUnsupported and never paused. A macOS VM is no container and has no pause in this
// release, so it gets the same answer rather than the "missing container" success.
func (d *Driver) FreezeSandbox(ctx context.Context, ref string) error {
	if d.macVMLookup(ref) != nil {
		return runner.ErrFreezeUnsupported
	}
	res, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("docker: pause: inspect: %w", err)
	}
	rt := ""
	if res.Container.HostConfig != nil {
		rt = res.Container.HostConfig.Runtime
	}
	if rt == "" { // "" is the daemon's default runtime
		info, err := d.cli.Info(ctx, client.InfoOptions{})
		if err != nil {
			return fmt.Errorf("docker: pause: info: %w", err)
		}
		rt = info.Info.DefaultRuntime
	}
	if rt != "runc" {
		return runner.ErrFreezeUnsupported
	}
	if _, err := d.cli.ContainerPause(ctx, ref, client.ContainerPauseOptions{}); err != nil && !isNotFound(err) && !isAlreadyPaused(err) {
		return fmt.Errorf("docker: pause: %w", err)
	}
	return nil
}

// ThawSandbox is runner Freeze/Thaw's resume half (runner.Freezer):
// ContainerUnpause on the agent ref. Idempotent: a missing container, or one
// that is not paused, is not an error. A macOS VM is never paused, so it is refused as FreezeSandbox does.
func (d *Driver) ThawSandbox(ctx context.Context, ref string) error {
	if d.macVMLookup(ref) != nil {
		return runner.ErrFreezeUnsupported
	}
	if _, err := d.cli.ContainerUnpause(ctx, ref, client.ContainerUnpauseOptions{}); err != nil && !isNotFound(err) && !isNotPaused(err) {
		return fmt.Errorf("docker: unpause: %w", err)
	}
	return nil
}

// KillSandbox is the kill-switch path: immediate SIGKILL + force remove. The
// control plane cascades identity/credential revocation around this call.
func (d *Driver) KillSandbox(ctx context.Context, ref string) error {
	if _, err := d.cli.ContainerKill(ctx, ref, client.ContainerKillOptions{Signal: "KILL"}); err != nil && !isNotFound(err) {
		// A stopped container cannot be killed; treat "not running" as benign
		// and proceed to force-remove below.
		if !isNotRunning(err) {
			return fmt.Errorf("docker: kill: %w", err)
		}
	}
	return d.teardown(ctx, ref)
}

// teardown force-removes the agent container, then the proxy and per-run internal network for the
// same run. The run id is recovered from the agent's run-id label, or — if missing OR corrupt —
// from the deterministic agent container name, so the sibling proxy and network are never orphaned.
// A found-and-removed agent whose run id cannot be resolved either way returns
// errTeardownUnresolved (fail closed, no false success). A macOS VM whose helper outlived its kill
// returns errMacVMHelperAlive, as the VM is not known to have stopped. Every step is idempotent.
func (d *Driver) teardown(ctx context.Context, agentRef string) (tdErr error) {
	// Drop any tracked agent exec for this ref: the container is going away, so a pending Wait (if
	// any) will observe the inspect error/ctx and return. Dropping creating[agentRef] tells an
	// in-flight runAsMainProcess that its ref was torn down mid-create, so IT must remove the
	// container it is about to make, since it won't be visible to the ContainerRemove below.
	d.mu.Lock()
	delete(d.agentExecs, agentRef)
	delete(d.pending, agentRef)
	delete(d.mainProc, agentRef)
	delete(d.creating, agentRef)
	d.mu.Unlock()
	d.execOutputs.Delete(agentRef)
	d.notVMs.Delete(agentRef)
	d.execLess.Delete(agentRef)

	var id uuid.UUID
	res, err := d.cli.ContainerInspect(ctx, agentRef, client.ContainerInspectOptions{})
	switch {
	case err == nil:
		insp := res.Container
		var runID string
		if insp.Config != nil {
			runID = insp.Config.Labels[labelRun]
		}
		if parsed, perr := parseRunID(runID); perr == nil {
			id = parsed
		} else if insp.Name != "" {
			// Label missing OR corrupt (non-UUID): recover the run id from the deterministic agent
			// container name so the sibling proxy and per-run network are not orphaned.
			if nid, nerr := runIDFromAgentName(insp.Name); nerr == nil {
				id = nid
			}
		}
	case !isNotFound(err):
		return fmt.Errorf("docker: inspect for teardown: %w", err)
	}

	// A VM's sidecars (virtiofsd holds the member's folders) and run directory go on every return
	// from here, whatever fails below; the closure reads id as resolved by then.
	defer func() {
		if id != uuid.Nil {
			d.teardownVM(ctx, agentRef, id)
			if tdErr == nil {
				tdErr = d.macVMStopUnconfirmed(id)
			}
		}
	}()
	// The run's MCP sandboxes and its relay link go on every return too, the link once the agent's proxy is off it.
	defer func() {
		if id != uuid.Nil {
			tdErr = errors.Join(tdErr, d.removeRunMCPSandboxes(ctx, id))
		}
	}()
	if _, err := d.cli.ContainerRemove(ctx, agentRef, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: remove agent: %w", err)
	}

	if id == uuid.Nil && isNotFound(err) {
		// The agent container is already gone (crashed, OOM-killed, or a concurrent teardown beat us
		// to it), so ContainerInspect never ran the label/name recovery above — id stayed uuid.Nil.
		// Reporting success without resolving the run id would leak the sibling proxy sidecar (still
		// holding the run's credentials) and the per-run network, so recover it from agentRef, which
		// IS the deterministic agent name on both substrates. A ref this parse still can't recognize
		// (e.g. an older persisted ref predating deterministic naming) falls through unchanged.
		if nid, nerr := runIDFromAgentName(agentRef); nerr == nil {
			id = nid
		} else {
			return nil
		}
	}
	if id == uuid.Nil {
		// A found-and-removed agent whose run id could not be resolved: its proxy + network may now
		// be orphaned — surface that honestly rather than a false success (fail closed). NOTE: a
		// retry then sees the agent not-found and returns success, so callers must act on this FIRST
		// error; a second teardown cannot re-detect the orphan.
		return fmt.Errorf("docker: teardown of agent %s: %w", agentRef, errTeardownUnresolved)
	}

	d.drainSink(ctx, id, "")
	// The run's resolver volume, which the agent mounted and is gone by now. Before the proxy, so that a crash
	// or a failure here leaves the proxy for the orphan sweep to key a retry on.
	if err := d.removeDNSVolume(ctx, id); err != nil {
		return err
	}
	// The agent is gone, so every proxy of the run goes with whatever key it holds: a revive needs the agent.
	if err := d.removeProxy(ctx, id, ""); err != nil {
		return err
	}
	// A VM's network relay is on the run's network, which Docker removes only once it is gone. A removal of it
	// that another teardown of the run already has in progress is waited out, not failed (#3886).
	if _, err := d.cli.ContainerRemove(ctx, vmnetName(id), client.ContainerRemoveOptions{Force: true}); err != nil && !isNotFound(err) &&
		!d.removedElsewhere(ctx, vmnetName(id), err) {
		return fmt.Errorf("docker: remove the VM's network relay: %w", err)
	}
	if _, err := d.cli.NetworkRemove(ctx, internalNetName(id), client.NetworkRemoveOptions{}); err != nil && !isNotFound(err) {
		return fmt.Errorf("docker: remove internal network: %w", err)
	}
	// The run's hold on its drive volumes (pinDriveVolumes), and a drive seed left by a crash between its create
	// and its removal, which holds its drive's volume too. A container under either name that is not this run's
	// is left in place.
	for _, c := range [][2]string{{drivePinName(id), componentDrivePin}, {driveSeedName(id), componentDriveSeed}} {
		if err := d.removeRunContainer(ctx, c[0], id, c[1]); errors.Is(err, errRunContainerNotOurs) {
			slog.Warn("docker: leaving a container that is not this run's in place", "container", c[0], "reason", err.Error())
		} else if err != nil {
			return err
		}
	}
	return nil
}

// removedElsewhere reports whether err is Docker refusing to remove the container name because another call
// is already removing it, and that removal then ended within ctx with the container gone.
func (d *Driver) removedElsewhere(ctx context.Context, name string, err error) bool {
	if !errdefs.IsConflict(err) || !strings.Contains(err.Error(), "already in progress") {
		return false
	}
	wait := d.cli.ContainerWait(ctx, name, client.ContainerWaitOptions{Condition: container.WaitConditionRemoved})
	select {
	case <-wait.Result:
		return true
	case werr := <-wait.Error:
		return isNotFound(werr)
	case <-ctx.Done():
		return false
	}
}

// sweepDriveSeeds removes drive seed containers (seedDriveVolume) and DNS seed
// containers (seedResolvConf) older than minAge. A seed lives for one create and
// remove, never started, so one that old outlived a crash between the two; it
// holds its volume, so a reclaim would answer "in use" until it is gone. Keyed
// on the component label the seed carries, never on a run's state: no live run
// owns a seed that long. Only this runner's and this deployment's are removed.
// The DNS volume itself is removed by the run's teardown, never swept by age.
func (d *Driver) sweepDriveSeeds(ctx context.Context, lister containerListerAPI, minAge time.Duration) (int, error) {
	cutoff := time.Now().Add(-minAge)
	var swept int
	var errs []error
	for _, component := range []string{componentDriveSeed, componentDNSSeed} {
		res, err := lister.ContainerList(ctx, client.ContainerListOptions{
			All:     true,
			Filters: client.Filters{}.Add("label", labelComponent+"="+component),
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("docker: list %s containers for orphan sweep: %w", component, err))
			continue
		}
		for _, c := range res.Items {
			if c.Labels[labelComponent] != component || c.Labels[labelManaged] != "true" || c.Labels[runner.LabelRunnerID] != d.cfg.RunnerID ||
				d.otherDeployment(c.Labels) || time.Unix(c.Created, 0).After(cutoff) {
				continue
			}
			// A DNS seed is removed only on the same label test as its teardown: a deployment label that is
			// present and ours, and a valid run id. The drive seed keeps its older rule above.
			if component == componentDNSSeed {
				if runID, perr := uuid.Parse(c.Labels[labelRun]); perr != nil || !d.runContainerLabelsOwned(c.Labels, runID, componentDNSSeed) {
					continue
				}
			}
			if _, err := d.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !isNotFound(err) {
				errs = append(errs, fmt.Errorf("docker: remove leftover %s %s: %w", component, c.ID, err))
				continue
			}
			swept++
		}
	}
	return swept, errors.Join(errs...)
}

// containerListerAPI is the narrow docker-client slice SweepOrphanedSandboxes needs beyond
// dockerAPI's own methods, kept separate so the main seam does not grow ContainerList until
// something else needs to list. A client that doesn't implement it is simply not swept.
type containerListerAPI interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
}

// the real client must implement it.
var _ containerListerAPI = (*client.Client)(nil)

// SweepOrphanedSandboxes removes leftover drive seeds (sweepDriveSeeds) and VM residue (sweepVMOrphans), then tears down the sandbox objects (agent container + sibling proxy + per-run
// internal network) of every run whose row no longer owns them — the residue of a crash BETWEEN
// CreateSandbox and SetSandboxRef, which leaves those containers running under a run row with no
// sandbox_ref, so no ref-keyed teardown ever revisits them. isOrphan (supplied by the control plane,
// the only layer that can read run rows) answers "does this run id still legitimately own live
// sandbox containers?"; minAge is the reaper AGE GATE below which a container is assumed to belong
// to a dispatch still in flight and is left alone — a younger container may be another replica's
// live dispatch that hasn't yet written its ref. Reuses the existing deterministic-name teardown, so
// a partially-created sandbox is torn down whole from the run id alone.
//
// Keyed on the agent, the proxy and the drive hold, one teardown per run: a create that failed or crashed
// after the proxy started and before the agent existed (or a rollback whose proxy removal the daemon
// refused) leaves a proxy holding the run's config, an exec-less sandbox has no agent until its
// first Exec, and a teardown cut short after the proxy went leaves only the hold. A crash between network-create and proxy-start leaves a network with no container to
// key on; sweepRunNetworks removes it, with or without Config.RunSubnetPool.
func (d *Driver) SweepOrphanedSandboxes(ctx context.Context, minAge time.Duration, isOrphan func(runID uuid.UUID) bool) (int, error) {
	n, _, err := d.sweepOrphans(ctx, minAge, isOrphan, nil)
	return n, err
}

// sweepOrphans is SweepOrphanedSandboxes with an optional hold: an orphan held(runID) names is stopped and kept
// (holdOrphan) instead of torn down, and counted in heldN. A nil held is the plain sweep. A held run's VM residue
// and per-run network are left alone; a hold that cannot be confirmed falls through to the teardown.
func (d *Driver) sweepOrphans(ctx context.Context, minAge time.Duration, isOrphan, held func(runID uuid.UUID) bool) (swept, heldN int, err error) {
	lister, ok := d.cli.(containerListerAPI)
	if !ok {
		return 0, 0, nil
	}
	keep := func(id uuid.UUID) bool { return held != nil && held(id) }
	sweepable := func(id uuid.UUID) bool { return isOrphan(id) && !keep(id) }
	seeds, seedErr := d.sweepDriveSeeds(ctx, lister, minAge)
	cutoff := time.Now().Add(-minAge)
	vms, vmErr := d.sweepVMOrphans(ctx, lister, cutoff, sweepable)
	res, err := lister.ContainerList(ctx, client.ContainerListOptions{
		All: true, // a crashed sandbox's agent may be exited, not running
		// Values of one label key are ANDed, so the component is matched below.
		Filters: client.Filters{}.Add("label", labelComponent),
	})
	if err != nil {
		return 0, 0, fmt.Errorf("docker: list containers for orphan sweep: %w", err)
	}
	swept, errs := seeds+vms, []error{seedErr, vmErr}
	seen := map[uuid.UUID]bool{}
	for _, c := range res.Items {
		if comp := c.Labels[labelComponent]; !slices.Contains([]string{componentAgent, componentProxy, componentDrivePin, componentMCP, componentMCPProxy}, comp) {
			continue
		}
		runID, perr := parseRunID(c.Labels[labelRun])
		if perr != nil || seen[runID] {
			continue // not a wardyn sandbox container we can key teardown on, or its run is done
		}
		if c.Labels[runner.LabelRunnerID] != d.cfg.RunnerID || d.otherDeployment(c.Labels) {
			continue // another runner's or deployment's sandbox, or one this runner did not create
		}
		if time.Unix(c.Created, 0).After(cutoff) {
			continue // too young: a dispatch may still be about to SetSandboxRef
		}
		if !isOrphan(runID) {
			continue // a live run legitimately owns it
		}
		seen[runID] = true
		if keep(runID) && d.holdOrphan(ctx, runID) {
			// A held machine keeps its agent's files, never a running MCP server: no row is left to end it.
			if err := d.KillRunMCPSandboxes(ctx, runID); err != nil {
				errs = append(errs, fmt.Errorf("docker: kill held run %s's MCP sandboxes: %w", runID, err))
			}
			heldN++
			continue
		}
		if terr := d.teardown(ctx, agentContainerName(runID)); terr != nil {
			errs = append(errs, fmt.Errorf("docker: teardown orphaned run %s: %w", runID, terr))
			continue
		}
		swept++
	}
	nets, nerr := d.sweepRunNetworks(ctx, cutoff, sweepable)
	swept += nets
	errs = append(errs, nerr)
	return swept, heldN, errors.Join(errs...)
}

// javaTrustEnv is the spec's env with the Java trust store variables for this create: the runner's CA added and the
// idle entrypoint named. An exec-less runtime runs the task itself as the container's main process and never the idle
// script, so it names JavaIdleInline instead: the task's agent-run builds the store before the task starts.
func (d *Driver) javaTrustEnv(ctx context.Context, spec runner.SandboxSpec, runtimeName string) map[string]string {
	env := runner.WithJavaIdle(d.withRunnerTrustedCA(d.javaTrustFreshTmp(ctx, spec)), spec.Interactive, false)
	if _, ok := env[runner.JavaIdleEnv]; ok && !runtimeSupportsExec(runtimeName) {
		env[runner.JavaIdleEnv] = runner.JavaIdleInline
	}
	return env
}

// withRunnerTrustedCA adds this runner's own roots to a sandbox's CA trust after whatever the
// organisation staged (Config.TrustedCAPEM); it returns a copy, never the caller's map.
func (d *Driver) withRunnerTrustedCA(env map[string]string) map[string]string {
	if d.cfg.TrustedCAPEM == "" {
		return env
	}
	env = maps.Clone(env)
	if env == nil {
		env = map[string]string{}
	}
	if len(env["WARDYN_MITM_CA_PEM"])+len(d.cfg.TrustedCAPEM) <= runner.MaxEnvTrustedCAPEM {
		runner.InstallSandboxTrustedCA(d.cfg.TrustedCAPEM, env)
	} else {
		// Too big for one environment string with the PEM the organisation
		// staged (runnerd refuses a bundle that is too big alone): the mounted
		// file carries it, and an agent image older than 0.9.3 trusts only the
		// staged roots. Even an older image's install_mitm_ca builds the file
		// the trust variables name from the staged PEM.
		runner.SetSandboxCATrustVars(env, true)
	}

	return env
}
