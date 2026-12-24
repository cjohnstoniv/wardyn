// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/cjohnstoniv/wardyn/internal/dockerutil"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Config configures the Docker driver.
type Config struct {
	// RunnerID, set only by wardyn-runnerd, is the self-hosted runner this
	// driver serves. The orphan sweep removes only sandboxes labelled with it,
	// so an empty id never sweeps a runner's sandboxes.
	RunnerID string
	// DecisionSink and Evidence, set only by wardyn-runnerd, are its decision
	// sink and its per-run record store. In runner mode (RunnerID set) every
	// proxy sends its decisions to the sink with a key of its own, whose hash
	// the run's record keeps; a create refuses while either is missing.
	DecisionSink DecisionSink
	Evidence     EvidenceStore
	// ProxyImage is the OCI image for the wardyn-proxy sidecar. For v0 it may
	// be a minimal image with the locally-built wardyn-proxy binary
	// bind-mounted in via ProxyBinaryHostPath.
	ProxyImage string
	// ProxyBinaryHostPath, when set, bind-mounts a host path to
	// /usr/local/bin/wardyn-proxy inside the sidecar (v0 dev convenience). The
	// sidecar's entrypoint is then forced to run it.
	ProxyBinaryHostPath string
	// RunInputsProxyOK says whether an effective proxy image is known to serve a run's inputs
	// (SandboxSpec.ProxyConfig.RunInputs). CreateSandbox reads the image once, refuses a run with inputs when this is
	// false for it (or nil, on a runner: RunnerID set), and starts the sidecar on that same string. Set only by
	// wardyn-runnerd; this server's own driver leaves it nil and trusts its configured image.
	RunInputsProxyOK func(image string) bool
	// ADOCLIProxyOK says whether an effective proxy image is known to load the Azure CLI sign-in's key
	// (ado_grant.cli_tenant_id), under RunInputsProxyOK's rules: read once, checked, and started on. Set only by
	// wardyn-runnerd; this server's own driver leaves it nil and trusts its configured image.
	ADOCLIProxyOK func(image string) bool
	// ProxyCmd, when set, overrides the proxy sidecar container command. Empty in
	// production (the wardyn-proxy image's own long-running entrypoint runs). Used
	// by the conformance gate to keep a bare placeholder proxy image (e.g. busybox,
	// whose default `sh` exits immediately) alive long enough to obtain a per-run
	// network IP, so the runner contract can be exercised without a real proxy.
	ProxyCmd []string
	// InternalNetwork is the name of the pre-existing bridge network that
	// connects the wardyn-proxy sidecars to the control plane. The proxy joins
	// it; the agent never does. Defaults to "wardyn-internal".
	InternalNetwork string
	// Record enables PTY session recording: Exec wraps the agent argv with
	// wardyn-rec (which execs asciinema or falls back to a .log).
	Record bool
	// RecordingMount, when set, is a named Docker volume (or an absolute host
	// path, which is bind-mounted) shared with the control plane's recording
	// store. It is mounted at RecordingMountTarget only in the agent container
	// of a recorded run with no run id, which has no masked upload, and
	// wardyn-rec delivers that run's finished cast there (-out-dir). Every
	// other recorded run uploads through the proxy (recordCmd).
	RecordingMount string
	// ConfinementRuntimes optionally pins, per Confinement Class, the exact
	// Docker runtime family that must back it — the operator knob that makes
	// CC3 substrate-pluggable across OCI runtimes. An empty/absent entry uses
	// the built-in default mapping (CC2->runsc, CC3->kata*); a pinned runtime
	// is still probed against `docker info` and FAILS CLOSED when absent
	// (never downgrades). Non-OCI VMM substrates are a future Runner driver.
	ConfinementRuntimes map[types.ConfinementClass]string
	// AllowUnenforceableCaps downgrades the fail-closed resource-cap probe to
	// a warning when the daemon can't enforce CPU/memory/pids limits (cgroup
	// controller missing/not delegated). OFF by default — an untrusted
	// sandbox must not run uncapped. Set only on a trusted host.
	AllowUnenforceableCaps bool
	// AllowHostReachableRunNetwork (WARDYN_ALLOW_HOST_REACHABLE_RUN_NETWORK, default off) starts runs on
	// a Docker Engine too old to give a run's network no address on the Docker host, and accepts a run
	// network kept from before that change (run_network_shape.go). Its agent can then reach services on
	// the Docker host. Set only on a trusted host.
	AllowHostReachableRunNetwork bool
	// ProxyServesAnyPeer (WARDYN_DOCKER_PROXY_SANDBOX_PEERS_ONLY set off) has
	// each run's proxy serve any caller. The zero value (the default) serves
	// only callers on the run's own network, on create and on revive (proxy
	// Config.AllowedPeers).
	ProxyServesAnyPeer bool
	// ProxyPeersOnlyByDefault (wardyn-runnerd, WARDYN_DOCKER_PROXY_SANDBOX_PEERS_ONLY unset) has a proxy
	// image that refuses allowed_peers, one older than this runner, started again without them: it serves
	// any peer, as it did before peers-only. The zero value, and the switch set on, refuse that run.
	ProxyPeersOnlyByDefault bool
	// PeersOnlyFallback, when set, is told the proxy image whose runs serve any peer because it refused
	// allowed_peers, and "" once a proxy takes them again; each change once.
	PeersOnlyFallback func(image string)
	// UserDriveHostRoots is the deployment's WARDYN_USER_DRIVE_HOST_ROOTS
	// ceiling over host_path USER DRIVES, parsed once at boot and handed to
	// the substrate constructor, so the driver's bind-time re-check and the
	// API's authoring-time check are the same operator-set list.
	//
	// DRIVER CONFIG rather than a SandboxSpec field, deliberately the opposite
	// of UserMountRoots: a drive's ceiling is per DEPLOYMENT (where this
	// daemon's operator mounted shares), not per-run like member roots. Empty
	// (the default) refuses every host_path drive — the whole posture.
	UserDriveHostRoots []string
	// DriveProbeImage is the OCI image ProbeDrive runs its short-lived
	// readability check in. Empty uses defaultDriveProbeImage (busybox-class).
	DriveProbeImage string
	// ControlPlaneRelay, set only by wardyn-runnerd, makes sure the runner's
	// local relay listens for a run's control-plane URL and returns the address
	// the relay is reachable at from a container: "host-gateway" or a unicast,
	// non-loopback IP (a VM engine whose host-gateway does not reach this host).
	// The PROXY's hosts map both that URL's hostname and host.docker.internal to
	// the target, so the proxy's control-plane clamp covers one address, and an
	// IP-literal URL (which no hosts entry can remap) refuses the create.
	ControlPlaneRelay func(controlPlaneURL *url.URL) (target string, err error)
	// LocalModelRelay, set only by wardyn-runnerd beside ControlPlaneRelay, serves a laptop local
	// model's port at the relay target to a flagged run's proxy alone, forwarded to this computer's
	// loopback at that port (withRunnerLocalModels). Nil refuses a run that needs one.
	LocalModelRelay LocalModelRelay
	// TrustedCAPEM, set only by wardyn-runnerd, is the runner's own validated
	// corporate CA bundle (--trusted-ca-file, runner.TrustedCABundle). It
	// becomes every proxy's trusted_ca_pem, on create and on revive, in place
	// of the organisation's (never sent to a runner), and is appended to the
	// sandbox's CA trust after whatever the organisation staged
	// (runner.InstallSandboxTrustedCA) when it and the staged PEM fit
	// runner.MaxEnvTrustedCAPEM. Empty changes nothing.
	TrustedCAPEM string
	// TrustedCAFile, set only by wardyn-runnerd, is the host file holding
	// TrustedCAPEM. It is bind-mounted read-only at runner.TrustedCAMountPath
	// in every sandbox; it alone carries the bundle when the bundle and the
	// PEM already staged do not fit runner.MaxEnvTrustedCAPEM.
	TrustedCAFile string
	// TestProxyExtraHosts is a test-only hook: extra "name:ip" hosts entries
	// for the proxy sidecar, so a live test can pin a name into a private range.
	// No flag, env or file sets it, and New refuses it outside a go test binary
	// (testing.Testing).
	TestProxyExtraHosts []string
	// UpstreamProxyURL, set only by wardyn-runnerd, is the runner's own corporate upstream proxy
	// (--upstream-proxy), validated at startup. It becomes every proxy's upstream_proxy_url, on create
	// and on revive, as TrustedCAPEM becomes trusted_ca_pem; the organisation never sends one to a
	// runner. It may carry a credential, so it is never logged. Empty changes nothing.
	UpstreamProxyURL string
	// RunSubnetPool (WARDYN_DOCKER_RUN_SUBNET_POOL, default unset) is the IPv4 range each run's
	// network takes its own RunSubnetBits-long subnet from (WARDYN_DOCKER_RUN_SUBNET_SIZE, default
	// 28), so runs stop using up the daemon's default address pools. Unset, the daemon picks the subnet.
	RunSubnetPool netip.Prefix
	RunSubnetBits int
	// GPU (WARDYN_DOCKER_GPU) is the GPU kinds the operator turned on; nil = off.
	GPU []types.GPUKind
}

// RecordingMountTarget is where RecordingMount appears inside the agent
// container; wardyn-rec's -out-dir points here.
const RecordingMountTarget = "/wardyn/recordings"

// defaultCastDir is where wardyn-rec writes session recordings inside the
// agent container. stopTimeout is the graceful StopSandbox timeout. Nobody in
// the repo overrides either of these; re-add a Config knob if that changes.
const (
	defaultCastDir = "/var/log/wardyn"
	stopTimeout    = 10 * time.Second
)

// pollInterval is Wait's probe cadence, and waitMaxProbeErrors is how many
// CONSECUTIVE transient probe errors it tolerates before giving up (~1 min,
// matching the control plane's reconcileMaxProbeErrors budget).
//
// A transient daemon/API blip is NOT "the agent exited": Wait's error is
// terminal for its caller, stranding the run RUNNING with a live sandbox, so
// a blip must not surface as an error at all. A not-found is authoritative
// (the exec/container really is gone) and is never retried, so a
// kill/teardown still unblocks Wait immediately.
const (
	pollInterval = 200 * time.Millisecond
	// pollIntervalIdle is the agent Wait's cadence once its exec has run for waitFastFor (pollExecExit).
	pollIntervalIdle   = 2 * time.Second
	waitMaxProbeErrors = 300
)

// waitFastFor is how long the agent's Wait probes at pollInterval before it slows to pollIntervalIdle.
var waitFastFor = 5 * time.Second

func (c *Config) withDefaults() {
	if c.InternalNetwork == "" {
		c.InternalNetwork = "wardyn-internal"
	}
}

// Driver implements runner.Runner against the Docker Engine API.
type Driver struct {
	cli dockerAPI
	cfg Config

	// proxySettle is how long startProxy's exit-watch (a proxy image without the ready marker) requires
	// a proxy's Running state to have HELD before trusting it. New() sets this to proxyStartSettle for a
	// real daemon; newWithClient's zero value (0) is the deliberate default for fake-backed test drivers,
	// so the unit suite doesn't pay a real wall-clock tax on every CreateSandbox.
	proxySettle time.Duration
	// legacyProxyWarned holds the proxy images already logged as lacking the ready marker.
	legacyProxyWarned sync.Map

	// proxyReady overrides how long startProxy waits for a proxy's ready marker; zero means
	// proxyReadyWait. Tests shorten it.
	proxyReady time.Duration

	// subnetMu serialises this driver's run network creates: from RunSubnetPool (createPoolRunNetwork) and from the
	// daemon's own pools (createDaemonRunNetwork).
	subnetMu sync.Mutex

	// mu guards agentExecs, pending, mainProc, and creating — the driver's
	// only mutable state.
	mu sync.Mutex
	// agentExecs maps a sandbox ref to the exec id of the agent process Exec
	// started; Wait inspects it to observe completion + exit code. One entry
	// per ref (latest Exec wins).
	agentExecs map[string]string
	// pending holds the deferred agent-container config for EXEC-LESS runtimes
	// (krun microVMs): CreateSandbox can't pre-create a keep-alive container
	// to exec into, so it stashes the built config here and Exec creates the
	// container with the workload as its MAIN process.
	pending map[string]*pendingAgent
	// mainProc marks refs whose workload runs as the container main process
	// (exec-less path), so Wait blocks on container exit instead of an exec.
	mainProc map[string]bool
	// creating marks exec-less refs whose agent container is being created
	// RIGHT NOW by runAsMainProcess. The tombstone making the
	// pending->created transition atomic w.r.t. teardown: teardown finds no
	// container to remove in that window and deletes the mark instead, and
	// runAsMainProcess — seeing its mark gone — removes the container it just
	// made rather than leaving a killed run's agent alive.
	creating map[string]bool
	// execOutputs maps a sandbox ref to its SandboxSpec.ExecOutput (an
	// io.Writer); every agent Exec on the ref tees its output there, the BYOI
	// selftest included. Dropped at teardown.
	execOutputs sync.Map

	// engArch caches the engine's normalised architecture (guarded by mu).
	engArch string
	// archVerdicts caches, per archVerdictKey, a runnable archVerdictKind.
	archVerdicts sync.Map

	// proxyImg, once set by SetProxyImage, replaces Config.ProxyImage for every later sidecar.
	proxyImg atomic.Pointer[string]

	// peersMu guards peersFallback, the image of the last proxy start that refused allowed_peers ("" once
	// one took them), and peersWarned, the images a warning has named (notePeersOnly).
	peersMu       sync.Mutex
	peersFallback string
	peersWarned   map[string]bool

	// relayMu guards relayed, the proxy container each run's local model admission was opened for, and is held
	// across each open and close at the relay, so a close for one proxy never ends another's (closeLocalModels).
	relayMu sync.Mutex
	relayed map[uuid.UUID]string

	// reviveMu guards reviving: for each run with a revive in progress, a channel closed when it ends (lockRevive).
	reviveMu sync.Mutex
	reviving map[uuid.UUID]chan struct{}
	// strandedProxies, also under reviveMu, is each run's unstarted proxy a failed replace made and could not
	// remove: the attempt that made it (noteStrandedProxy, removeStrandedProxy).
	strandedProxies map[uuid.UUID]string

	// startedMu guards started: on a runner, the last proxy container created for each run and its producer, so a
	// stop by name that removed it settles its key (settleRemovedByName).
	startedMu sync.Mutex
	started   map[uuid.UUID]startedProxy

	// vmCfg, set by EnableVM (wardyn-runnerd only), turns Linux VM sandboxes on; vms maps a VM's
	// ref to its *vmRun; notVMs holds the refs found to be containers, until their teardown;
	// vmDial, a test hook, replaces the unix dial to a VM's sockets.
	vmCfg    atomic.Pointer[VMConfig]
	macCfg   atomic.Pointer[MacVMConfig] // EnableMacVM: macOS VM sandboxes, whose refs vms holds too
	vms      sync.Map
	notVMs   sync.Map
	execLess sync.Map // ref -> runtime name: a container whose runtime has no exec (runtimeSupportsExec); ExecStream refuses it
	macDisks sync.Map // run id -> runner.MacOSVMDisk: each macOS VM run's disk report (macvm_disk.go)
	vmDial   func(ctx context.Context, path string) (net.Conn, error)
	// heldOrphans holds the run ids whose row-less sandbox this process held cleanly (orphan_hold.go).
	heldOrphans sync.Map
	// mcpStarts holds each created MCP proxy's config, by container name, until StartMCPSandbox writes it.
	mcpStarts sync.Map
}

// pendingAgent is the fully-built agent-container config CreateSandbox defers
// for an exec-less runtime; Exec sets its Cmd to the (recorder-wrapped)
// workload and creates the container.
type pendingAgent struct {
	cfg     *container.Config
	host    *container.HostConfig
	netcfg  *network.NetworkingConfig
	managed []runner.ManagedFile // delivered by runAsMainProcess, between ITS create and start
}

// agentImageHome is the Wardyn agent-image user's home directory, set as HOME
// on the exec-less (krun) path because libkrun runs the guest as root with
// HOME=/, so ~-relative paths (~/work, ~/.claude) would otherwise resolve
// under / and fail for a non-writable root.
const agentImageHome = "/home/agent"

// ensureEnv appends key=val to env unless key is already present (an explicit
// policy-set value wins).
func ensureEnv(env *[]string, key, val string) {
	prefix := key + "="
	for _, e := range *env {
		if strings.HasPrefix(e, prefix) {
			return
		}
	}
	*env = append(*env, prefix+val)
}

// mainProcCastDir is the agent-writable (tmpfs) cast directory used on the
// exec-less path: no root exec exists to pre-create the root-owned default
// cast dir, so wardyn-rec stages here and delivers via the proxy upload route.
const mainProcCastDir = "/tmp/wardyn-rec"

// Driver is the OCI/Docker confinement substrate; the orchestrator wraps it to
// present the runner.Runner surface to the control plane.
var _ substrate.Substrate = (*Driver)(nil)
var _ runner.SandboxEnder = (*Driver)(nil)
var _ runner.ProxyStopper = (*Driver)(nil)
var _ runner.Freezer = (*Driver)(nil)
var _ runner.ActivitySampler = (*Driver)(nil)

// New constructs a Driver against the host Docker daemon. API-version
// negotiation with the server is on by default in the moby v29 client.
func New(cfg Config) (*Driver, error) {
	if len(cfg.TestProxyExtraHosts) > 0 && !testing.Testing() {
		return nil, errors.New("docker: TestProxyExtraHosts is test-only")
	}
	cli, err := client.New(
		client.FromEnv,
		client.WithHTTPRequestHook(noteSentHeaders),
	)
	if err != nil {
		return nil, fmt.Errorf("docker: new client: %w", err)
	}
	d := newWithClient(newEngineClient(cli), cfg)
	d.proxySettle = proxyStartSettle
	return d, nil
}

// newWithClient is the seam unit tests use to inject a fake dockerAPI.
func newWithClient(cli dockerAPI, cfg Config) *Driver {
	cfg.withDefaults()
	return &Driver{
		cli:        cli,
		cfg:        cfg,
		agentExecs: make(map[string]string),
		pending:    make(map[string]*pendingAgent),
		mainProc:   make(map[string]bool),
		creating:   make(map[string]bool),
	}
}

// PrewarmImages is defined in prewarm.go.

func (d *Driver) Name() string { return driverName }

// Classes probes the daemon for available runtimes and reports the Confinement
// Classes this host can actually enforce, with the per-class substrate label.
func (d *Driver) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	infoRes, err := d.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return substrate.ClassSupport{}, fmt.Errorf("docker: info: %w", err)
	}
	c := capabilitiesForWith(infoRes.Info, d.cfg.ConfinementRuntimes, d.cfg.Record)
	// A registered runner runs no MCP sandbox (CreateMCPSandbox), so it advertises none.
	var mcpKinds []types.MachineKind
	if !d.runnerMode() {
		mcpKinds = []types.MachineKind{types.MachineContainer}
	}
	return substrate.ClassSupport{
		Classes:          c.ConfinementClasses,
		Resolved:         c.Resolved,
		StructuralEgress: c.StructuralEgress,
		NetworkPolicy:    c.NetworkPolicy,
		SessionRecording: c.SessionRecording,
		RecordPerRun:     true, // each agent's labelRecord, within Config.Record (record.go)
		// This substrate binds a member's drive — driveMount resolves it and
		// ensureDriveVolume creates or adopts the named volume. True only
		// while that path exists: declaring it without the mount previews
		// green and fails at dispatch, and TestCreateSandbox_MountsAUserDrive
		// pins the two together.
		UserDrives:   true,
		ManagedFiles: true, // deliverManagedFiles, between create and start (managed_files.go)
		// What a run's disk_mib actually binds on this daemon: `filesystem`
		// when the storage driver can enforce a per-container quota, `none`
		// when it can't (warn-and-run-uncapped, or create-refused); see capabilitiesForWith.
		EphemeralDiskEnforcement: c.EphemeralDiskEnforcement,
		// Per-class Freeze/Thaw support — see capabilitiesForWith.
		Freeze:          c.Freeze,
		GPU:             d.gpuByClass(infoRes.Info),
		MCPSandboxKinds: mcpKinds, // mcp_sandbox.go
		GvisorMonitor:   hasTracedRuntime(infoRes.Info),
		// userns-remap is the daemon's setting, never Wardyn's: reported for the setup status only.
		Hardening: runner.PodHardening{DockerUserNS: runner.DockerUserNSState(infoRes.Info.SecurityOptions)},
	}, nil
}

// ensureImage pulls ref if it is not already present locally. Pull output is
// drained and discarded; failures surface as errors (fail closed — never run
// a sandbox we couldn't provision).
//
// onPulling (nil-safe) fires immediately BEFORE the pull that blocks, and
// only there: imagePresent has just said the image is absent, so this is the
// one place a first download can be ASSERTED rather than hedged.
//
// runtime is the runtime ref will run under ("" is the engine default): the image-architecture
// check may start ref, and only ever under that runtime.
func (d *Driver) ensureImage(ctx context.Context, ref, runtime string, onPulling func()) error {
	return d.ensureImageTimed(ctx, ref, runtime, onPulling, nil)
}

// ensureImageTimed is ensureImage that times its presence check (with any pull) and its architecture check on steps (nil times nothing).
func (d *Driver) ensureImageTimed(ctx context.Context, ref, runtime string, onPulling func(), steps *startSteps) error {
	checkDone := steps.step("image_check")
	present, err := d.imagePresent(ctx, ref)
	if err != nil {
		return err
	}
	if !present {
		if onPulling != nil {
			onPulling()
		}
		// imagePresent said false, so a pull failure means the image is genuinely
		// absent (not a stale tag) — see pullFailure for what that error says.
		if err := dockerutil.PullImage(ctx, d.cli, ref, "docker"); err != nil {
			return pullFailure(ref, err)
		}
	}
	checkDone()
	archDone := steps.step("arch_check")
	if err := d.checkImageArch(ctx, ref, runtime); err != nil {
		return err
	}
	archDone()
	return nil
}

// ImagePresent implements runner.ImageChecker: exported imagePresent, so a
// caller holding only a runner.Runner can verify a cached image ref before trusting it.
func (d *Driver) ImagePresent(ctx context.Context, ref string) (bool, error) {
	return d.imagePresent(ctx, ref)
}

func (d *Driver) imagePresent(ctx context.Context, ref string) (bool, error) {
	// A digest-pinned ref (repo@sha256:...) isn't a tag, so the tag-shaped
	// "reference" filter never matches it — check by inspect instead, so a
	// pre-pulled digest-pinned private image short-circuits the pull.
	if strings.Contains(ref, "@sha256:") {
		if _, err := d.cli.ImageInspect(ctx, ref); err != nil {
			if isNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("docker: image inspect %q: %w", ref, err)
		}
		return true, nil
	}
	res, err := d.cli.ImageList(ctx, client.ImageListOptions{Filters: client.Filters{}.Add("reference", ref)})
	if err != nil {
		return false, fmt.Errorf("docker: image list: %w", err)
	}
	return len(res.Items) > 0, nil
}

// ImageRemove implements runner.ImageRemover: reclaims a workspace-built
// image tag superseded by a rescan/edit/delete. A ref already absent is not
// an error — idempotent, same contract as StopSandbox — and a ref still in
// USE (e.g. a concurrently-running sandbox) fails soft rather than yanking an
// image out from under a live run: the caller logs and moves on.
func (d *Driver) ImageRemove(ctx context.Context, ref string) error {
	if _, err := d.cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{}); err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("docker: image remove %q: %w", ref, err)
	}
	return nil
}

// proxyImage is the sidecar image the next run starts: the one SetProxyImage named, else Config.ProxyImage.
func (d *Driver) proxyImage() string {
	if p := d.proxyImg.Load(); p != nil {
		return *p
	}
	return d.cfg.ProxyImage
}

// ProxyImage is the sidecar image the next run starts on (proxyImage), for a runner's caps.
func (d *Driver) ProxyImage() string { return d.proxyImage() }

// SetProxyImage makes image the sidecar image for every run started or revived from now on, as the
// organisation names it at each connect. Sidecars already running keep theirs.
func (d *Driver) SetProxyImage(image string) { d.proxyImg.Store(&image) }
