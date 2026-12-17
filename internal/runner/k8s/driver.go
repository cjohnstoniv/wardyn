// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

// Package k8s implements the runner/substrate.Substrate contract against the
// Kubernetes API: an L1 (packet-filter) confinement substrate alongside the
// docker package's L0 (structural, no-default-route) substrate. This
// substrate proves confinement with a NetworkPolicy default-denying the
// agent's egress except the wardyn-proxy sidecar — and since a NetworkPolicy
// object existing is not proof it's enforced, a boot-time two-phase canary
// (canary.go) confirms the deny actually takes effect before advertising any
// Confinement Class. See internal/runner/substrate's package doc for the full
// L0-vs-L1 contract.
//
// Sandbox shape: one Secret (proxy config JSON — secretKeyRef is the only
// safe place for it, since pod specs are API-readable), two NetworkPolicies
// (agent and proxy, created before any pod exists), a proxy pod, and an agent
// pod whose main container idles until Exec adds an ephemeral container to
// run the real task — ephemeral containers are add-only, so unlike docker's
// re-execable `docker exec`, Exec here is one-shot per sandbox (see exec.go).
package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// handlerRunscPrefix is the gVisor OCI-runtime-handler family name, the same
// floor guard the docker driver applies to its CC2 probe. A RuntimeClass's
// .Handler — not its arbitrary operator-chosen object Name — says which
// low-level runtime it invokes.
const handlerRunscPrefix = "runsc"

// Config configures the k8s Driver. Mirrors the docker driver's Config where
// concepts overlap; Namespaces/ImagePullSecret/AllowUnenforcedNetPol are new.
type Config struct {
	// Namespaces are the k8s namespaces sandboxes are created in, the first
	// being the default: a spec naming none is created there. A server has one,
	// resolved by register.go's resolveNamespace; a runner has one per
	// --runs-namespace (design T5 §2.7). New defaults an empty list, or one
	// empty name, to "default" defensively.
	Namespaces []string
	// ProxyImage is the wardyn-proxy sidecar image — ALSO the image the
	// boot-time egress canary launches (with -egress-canary).
	ProxyImage string
	// RunInputsProxyOK says whether the proxy image is known to serve a run's inputs
	// (SandboxSpec.ProxyConfig.RunInputs). CreateSandbox refuses a run with inputs when this is false for ProxyImage,
	// the one image every sidecar starts on, or nil on a runner (RunnerID set). Set only by wardyn-runnerd; this
	// server's own driver leaves it nil and trusts its configured image.
	RunInputsProxyOK func(image string) bool
	// ADOCLIProxyOK says whether the proxy image is known to load the Azure CLI sign-in's key
	// (ado_grant.cli_tenant_id). CreateSandbox and a proxy replace refuse a run that sets it when this is false for
	// ProxyImage, the one image every sidecar starts on, or nil on a runner (RunnerID set). Set only by
	// wardyn-runnerd; this server's own driver leaves it nil and trusts its configured image.
	ADOCLIProxyOK func(image string) bool
	// ImagePullSecret optionally names a pre-existing Secret (imagePullSecrets)
	// threaded onto every pod this substrate creates.
	ImagePullSecret string
	// Record mirrors the docker driver's Config.Record: when true, Exec wraps
	// the agent argv with wardyn-rec, delivering via the masked brokered
	// proxy upload; when false, Exec runs argv unwrapped. Images always ship
	// wardyn-rec; this only gates whether Exec invokes it.
	Record bool
	// ConfinementRuntimes maps a Confinement Class to the RuntimeClass NAME
	// that enforces it — WARDYN_CONFINEMENT_MAP's k8s form. Unlike docker's
	// stable runtime family names, a RuntimeClass object name carries no
	// platform convention Wardyn can safely guess, so CC2/CC3 are advertised
	// ONLY when explicitly pinned here. May be nil.
	ConfinementRuntimes map[types.ConfinementClass]string
	// AllowUnenforcedNetPol is WARDYN_K8S_ALLOW_UNENFORCED_NETPOL: downgrades
	// a canary-proven unenforced NetworkPolicy from a fail-closed boot refusal
	// to a loud warning. ClassSupport.NetworkPolicy/StructuralEgress still
	// stay false — an opted-out substrate must never read as confined.
	AllowUnenforcedNetPol bool
	// AckAmbientDefaultDeny is WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY: on a
	// managed cluster where a platform team already applies a baseline
	// default-deny NetworkPolicy, the canary's phase A (which applies no
	// policy of its own) fails in exactly that shape and construction
	// otherwise refuses to boot. This flag acknowledges that shape as
	// expected rather than a Wardyn misconfiguration. Never proof of
	// enforcement: ClassSupport.NetworkPolicy stays false either way (see
	// NetworkPolicyAcknowledged instead).
	AckAmbientDefaultDeny bool
	// SandboxPlacement is WARDYN_K8S_SANDBOX_PLACEMENT, the JSON form of Placement (placement.go):
	// node selector, tolerations, affinity, PriorityClass, annotations and labels for the agent,
	// proxy and canary pods. Empty places nothing. An invalid value refuses to boot.
	SandboxPlacement string
	// StartTimeout is WARDYN_SANDBOX_START_TIMEOUT: the absolute budget for a sandbox's proxy and agent
	// pods to start. Zero means runner.DefaultSandboxStartTimeout.
	StartTimeout time.Duration
	// CapacityWait is WARDYN_SANDBOX_CAPACITY_WAIT: how long a pod the scheduler has no room for waits,
	// on top of StartTimeout. Zero turns the wait off: such a pod fails at StartTimeout.
	CapacityWait time.Duration
	// ReadNodes is WARDYN_K8S_READ_NODES: list the cluster's nodes (a ClusterRole the chart grants only
	// under k8s.readNodes) so preflight and create can warn when no node a run may be placed on is large
	// enough. Off by default: nodes are cluster-scoped and a shared-cluster tenant may not be granted them.
	ReadNodes bool
	// AgentSandbox is WARDYN_K8S_AGENT_SANDBOX (off by default, server mode only): an
	// agents.x-k8s.io/v1beta1 Sandbox makes the agent pod, held by a scheduling gate until Wardyn has
	// read it back (agentsandbox.go). Off builds no dynamic client and takes none of its branches.
	AgentSandbox bool
	// AgentSandboxTemplate is WARDYN_K8S_AGENT_SANDBOX_TEMPLATE (experimental, needs AgentSandbox): the
	// SandboxTemplate in each runs namespace whose prefixed annotations the agent pod takes; placement stays Wardyn's
	// (agentsandbox_template.go). Empty takes none.
	AgentSandboxTemplate string
	// AgentSandboxKeep is WARDYN_K8S_AGENT_SANDBOX_KEEP (experimental, needs AgentSandbox): an ended interactive run whose
	// work folder is a kept drive is kept and can be revived, and such a run reaches its proxy through its own Service
	// (agentsandbox_keep.go).
	AgentSandboxKeep bool
	// RunServiceOff is WARDYN_K8S_RUN_SERVICE=off (server mode; default on): no run gets its own Service or
	// EndpointSlice, so the runs Role needs neither. The agent pod starts after its proxy pod is Ready and pins that
	// pod's IP, as a runner's does. Keep needs the Service (checkAgentSandboxKeep). The zero value keeps the Service.
	RunServiceOff bool
	// KernelEnforce is WARDYN_K8S_KERNEL_ENFORCE (off by default, server mode only): a kernel.enforce: on run's agent
	// pod gets its own Tetragon TracingPolicyNamespaced, its attach checked before start (kernel_enforce.go). Off
	// refuses every such run and builds no client for it.
	KernelEnforce bool
	// AgentSandboxBeforeUngate is a test seam: called with the pod's namespace and name after the
	// read-back passed and before the gate is removed, while the pod is still unscheduled. Nil in
	// production; an error refuses the run.
	AgentSandboxBeforeUngate func(ctx context.Context, namespace, pod string) error
	// WarmPools is WARDYN_K8S_WARM_POOLS (experimental, server mode): idle placeholder pods that hold room on a node
	// with a pool's image pulled. A run that fits a pool removes one and prefers its node (warm_pool.go).
	WarmPools []WarmPool
	// WarmPriorityClass is WARDYN_K8S_WARM_PRIORITY_CLASS: the PriorityClass placeholders take, so any run evicts
	// them. Empty keeps the deployment placement's.
	WarmPriorityClass string
	// SPIFFE is the SPIRE Workload API mount for proxy pods (config.go); zero mounts nothing.
	SPIFFE SPIFFEMount
	// UserNamespaces is WARDYN_K8S_USER_NAMESPACES (off by default): a CC1 run's agent pod and its proxy pod ask for
	// hostUsers: false, after a boot probe has shown that the cluster honours it and a probe per drive storage class
	// has shown its volume type does (userns.go). A probe that fails refuses to boot, and a run it fails is refused.
	UserNamespaces bool
	// ReadOnlyRoot is WARDYN_K8S_READONLY_ROOT (off by default): the agent container of a run on an agent image this
	// release verified, pinned by digest in any registry, gets readOnlyRootFilesystem, that image's writable mounts and
	// a home copied from the image. Any other image is unchanged (readonly_root.go).
	ReadOnlyRoot bool
	// ReadOnlyRootImages is WARDYN_K8S_READONLY_ROOT_IMAGES: the digests of agent-claude-code or agent-full images the
	// operator built from this release's recipe, each "<name>@sha256:<64 hex>". A listed digest gets that name's recipe,
	// in any registry; the writable paths always come from the recipe (readonly_root.go).
	ReadOnlyRootImages []string
	// ReadOnlyRootTestImages is a test seam, never read from the environment or the chart: exact image references (a
	// kind-loaded tag has no digest) that the conformance suite has run read-only, each with its writable paths. The
	// release's own images match by digest alone, and a tag never matches outside this seam.
	ReadOnlyRootTestImages map[string][]string
	// ReadOnlyRootTestSeed is the test seam's other half: the writable path an image of ReadOnlyRootTestImages has
	// filled from the image at pod start, as an agent image's home is. An image with no entry is not seeded.
	ReadOnlyRootTestSeed map[string]string
	// ReadNamespaceLabels is WARDYN_K8S_READ_NAMESPACE_LABELS (off by default): read each runs namespace's Pod Security
	// labels (a `get` on the namespace, which the chart grants only under k8s.readNamespaceLabels) so the setup status
	// can name the level (pod_security.go). Off or denied, the status says it did not look.
	ReadNamespaceLabels bool
	// AdoptionNamespaces is WARDYN_K8S_ADOPTION_NAMESPACES (off when empty, server mode only): namespaces dedicated to pods
	// a platform's own controller creates, which the chart's admission policies hold until Wardyn has checked each against
	// a run (adoption.go). Boot refuses it beside either NetworkPolicy override, under wardyn-runnerd, or for a name that
	// is not a namespace name, is repeated, or is also a runs namespace.
	AdoptionNamespaces []string
	// AdoptionPolicyPrefix is WARDYN_K8S_ADOPTION_POLICY_PREFIX: the prefix of the four admission policies the chart
	// renders for AdoptionNamespaces. Required while that list is not empty.
	AdoptionPolicyPrefix string

	// Runner mode (wardyn-runnerd, design K1 §3). Only runnerd sets these; with RunnerID empty every
	// one is ignored and server mode is unchanged.
	//
	// RunnerID labels every object runner.LabelRunnerID; the sweep and label teardown select by it.
	RunnerID string
	// Drives lets a runner (RunnerID set) mount a drive an administrator keeps on it: a pre-provisioned claim
	// (k8s_pvc_static) in the namespace the run is created in (refuseRunnerDrives). Off, a runner refuses every drive.
	Drives bool
	// ControlPlaneRelay returns the relay Service ClusterIP for a run's control-plane URL; the proxy
	// pod's hostAliases map the URL's host to it. It refuses a URL whose port is not the relay's.
	ControlPlaneRelay func(*url.URL) (string, error)
	// RunnerdPeer is runnerd's own pods, the proxy NetworkPolicy's explicit egress peer on the relay
	// and sink ports.
	RunnerdPeer *RunnerdPeer
	// ControlPlanePeer is wardynd's own pods, a No network run's proxy pod's only egress peer (server mode).
	ControlPlanePeer *ControlPlanePeer
	// LookupHost resolves Wardyn's internal address for a No network run's proxy pod's pin; nil is
	// net.DefaultResolver.LookupHost.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// TrustedCAPEM is runnerd's corporate CA bundle, applied to the proxy config and the sandbox
	// before pod construction (design K1 §5.2).
	TrustedCAPEM string
	// UpstreamProxyURL is runnerd's own corporate upstream proxy (--upstream-proxy), validated at boot.
	// Runner mode makes it every run's upstream_proxy_url; the organisation never sends one to a runner.
	// It may carry a credential, so it is never logged. Empty changes nothing.
	UpstreamProxyURL string
	// Arch is --arch (amd64 or arm64), merged into the node selector of every pod as
	// kubernetes.io/arch (design K1 §6.1). Required in runner mode.
	Arch string
	// MaxPodLifetime caps both pods' activeDeadlineSeconds (N6). Zero leaves the server spec as is.
	MaxPodLifetime time.Duration
	// Evidence persists each run's k8s record in its offline record (the manager's atomic write).
	// A failed save stops every sequence that depends on it.
	Evidence EvidenceStore
	// Fence applies a persisted relay fence in the relay: closes the run's connections and refuses
	// its proxy IP. Called after the fence is durable, before runnerd's first delete.
	Fence func(runID uuid.UUID, proxyIP string)
	// Unfence releases a fenced run's proxy IP once the proxy's witness is persisted: its termination
	// is known, and CNIs hand freed pod IPs to new pods.
	Unfence func(runID uuid.UUID, proxyIP string)
	// IPFenced reports a proxy IP another run's fence refuses.
	IPFenced func(ip string) bool
	// Sink is runnerd's remote decision sink (design K1 §3.2, lane K9's contract). Runner mode
	// refuses to create a sandbox while it is nil (the sink did not start).
	Sink DecisionSink
	// HardDeny is written into every proxy config as hard_deny (design K1 §5.3).
	HardDeny *HardDeny
}

// RunnerdPeer names runnerd's own pods for the proxy NetworkPolicy.
type RunnerdPeer struct {
	Namespace string
	PodLabels map[string]string
	RelayPort int32
	SinkPort  int32
}

// ControlPlanePeer names wardynd's own pods for a No network run's proxy NetworkPolicy.
type ControlPlanePeer struct {
	Namespace string
	PodLabels map[string]string
}

// DecisionSink is the part of runnerd's decision sink the driver drives: a per-run key whose hash
// is persisted in the run's record before Register, the proxy's decision_sink value, the drain
// before a delete, and the producer's settlement on completion evidence only.
type DecisionSink interface {
	NewKey() (key string, hash [32]byte, err error)
	Register(runID uuid.UUID, hash [32]byte) error
	ProxyConfig(key string) any
	// Drain drains the run's producer whose key hash is producer: a run's one key, here.
	Drain(ctx context.Context, runID uuid.UUID, producer [32]byte) error
	// ProducerGone settles the run's producer whose key hash is producer: a run's one key, here.
	ProducerGone(ctx context.Context, runID uuid.UUID, producer [32]byte) error
}

// EvidenceStore is the manager's per-run evidence persistence: Load returns the run's last saved
// record (nil when none) and Save writes it with the offline state's atomic write and fsync.
type EvidenceStore interface {
	LoadEvidence(runID uuid.UUID) ([]byte, error)
	SaveEvidence(runID uuid.UUID, b []byte) error
}

// runnerMode reports a Driver wardyn-runnerd built.
func (d *Driver) runnerMode() bool { return d.cfg.RunnerID != "" }

// runnerProxyKeys is the proxy config keys only a runner sets: self_lapse, the run's decision sink, the
// hard deny and, when runnerd has one, its own upstream proxy, as on Docker. The organisation never
// sends an upstream proxy to a runner.
func (d *Driver) runnerProxyKeys(sink any) map[string]any {
	keys := map[string]any{"self_lapse": true, "decision_sink": sink, "hard_deny": d.hardDeny}
	if d.cfg.UpstreamProxyURL != "" {
		keys["upstream_proxy_url"] = d.cfg.UpstreamProxyURL
	}
	return keys
}

func (c *Config) withDefaults() {
	if c.StartTimeout <= 0 {
		c.StartTimeout = runner.DefaultSandboxStartTimeout
	}
	if len(c.Namespaces) == 0 || len(c.Namespaces) == 1 && c.Namespaces[0] == "" {
		c.Namespaces = []string{"default"}
	}
}

// Driver implements substrate.Substrate against the Kubernetes API.
type Driver struct {
	clientset  kubernetes.Interface
	restConfig *rest.Config
	cfg        Config
	// dynamic serves only agents.x-k8s.io Sandboxes; nil unless Config.AgentSandbox.
	dynamic dynamic.Interface
	// enforceDyn serves only cilium.io TracingPolicyNamespaced; nil unless Config.KernelEnforce.
	enforceDyn dynamic.Interface
	// placement is cfg.SandboxPlacement, parsed and validated once at construction.
	placement Placement
	// untaintedPools are the pinned classes whose nodes the runner's own placement may also use (boot's
	// readUntaintedPools); Classes reports them for the setup status. Set once at boot.
	untaintedPools []types.ConfinementClass
	// userNS holds the user-namespace probes' verdicts (userns.go); empty while Config.UserNamespaces is off.
	userNS userNSVerdicts
	// pss is the cached read of the runs namespaces' Pod Security labels (pod_security.go).
	pss podSecurityCache
	// anyNodeClasses are the pinned classes whose RuntimeClass sets no scheduling, so their pods run on any
	// node with the runtime (boot's checkClassPlacement); Classes reports them for the setup status.
	anyNodeClasses []types.ConfinementClass
	// nodeCache is the last node list, shared by every fit check (fit_nodes.go).
	nodeCache nodeCache

	// apiserverHostPort is resolved once at construction from restConfig.Host
	// — the egress canary's dial target.
	apiserverHostPort string

	// netPolEnforced is the boot-time canary's verdict, fixed at construction:
	// what New decided boot on. The live verdict, which the re-check loop
	// replaces, is netPol below; Classes, creates and the image check read that one.
	// netPolOptedOut records WHY it may be false despite success
	// (AllowUnenforcedNetPol), diagnostics only.
	netPolEnforced bool
	netPolOptedOut bool
	// netPolAcked: the operator acknowledged an ambient-default-deny-shaped
	// phase-A failure (AckAmbientDefaultDeny) rather than the canary proving
	// enforcement. Deliberately SEPARATE from netPolEnforced — an acknowledged
	// risk is not proof, and ClassSupport.NetworkPolicy must never overclaim.
	// Surfaced as ClassSupport.NetworkPolicyAcknowledged instead.
	netPolAcked bool
	// netPol is the live NetworkPolicy verdict per runs namespace, seeded by
	// the boot canary and replaced whole by each re-check (canary_recheck.go).
	netPol atomic.Pointer[netPolVerdict]
	// classNetPol is each pinned class's live verdict per runs namespace, from the class canary on that
	// class's own nodes (canary_class.go); nil until the first class check finishes. classLocks keeps the
	// checks of one class from overlapping.
	classNetPol atomic.Pointer[classVerdicts]
	classLocks  classCheckLocks
	// netPolChanged is OnNetPolChange's hook, called when the NetworkPolicy verdict or the gated-start answer
	// changes; nil until one is set.
	netPolChanged atomic.Pointer[func()]
	// stopRecheck stops the re-check loop and waits for it; nil until it starts.
	stopRecheck func()
	// stopGated stops the gated-start loop and waits for it; nil until it starts.
	stopGated func()
	// adoption is the last readiness answer per governed namespace; stopAdoption stops the loop that reads it and waits
	// for it, nil until it starts (adoption.go).
	adoption     adoptionReadiness
	stopAdoption func()

	warm warmState // warm pool reconcile state (warm_reconcile.go)

	// linuxVM is set by EnableLinuxVM; unset, every non-container kind is refused.
	linuxVM atomic.Bool

	// execFactory is the test seam newExecutor (session.go) defers to when
	// set: replaces the real SPDY/WebSocket-fallback executor (which dials
	// the apiserver over HTTP and can't run against a fake clientset) with a
	// caller-supplied remotecommand.Executor. Nil in production.
	execFactory func(podName, container string, cmd []string, stdin, tty bool) (remotecommand.Executor, error)

	// metricsRead is the test seam readPodMetrics defers to when set: the real
	// read is a raw GET that a fake clientset cannot serve. Nil in production.
	metricsRead func(ctx context.Context, namespace, labelSelector string) ([]byte, error)

	// execOutputs maps a sandbox ref to its SandboxSpec.ExecOutput (an
	// io.Writer), which Exec streams the agent container's log into. In-memory
	// state, with execEnds: the buffer it feeds is in memory too, so a
	// restarted wardynd has neither.
	execOutputs sync.Map
	// execEnds maps a sandbox ref to the channel its exec log copy pauses on (execLogStream.runEnd), which Wait closes
	// when it returns, so the copy's final read starts at once. In memory like execOutputs, and only for as long as
	// the copy runs.
	execEnds sync.Map

	// olderProxyWarned says once that the proxy image is older than proxyReadyRelease.
	olderProxyWarned sync.Once

	// runNamespaces maps a run ID to the namespace its objects live in (namespaces.go).
	runNamespaces sync.Map
	// gates maps a run ID to the *heldPod of its agent pod created held (gated_start.go): its cleanup identity,
	// kept from the create until a teardown in this process completes or the held pod's start is reported.
	gates sync.Map
	// adoptions maps a run ID to the *adoptedEntry of the governed pod it bound (adoption_create.go): kept from the
	// bind until a teardown in this process completes or the pod's start is reported.
	adoptions sync.Map
	// gated is the last gatedStartRefusal (gatedStartReason), read again every gatedStartTTL by the gated-start loop.
	gated gatedStartAnswer
	// runLocks serialise each run's evidence read-modify-write (runner mode).
	runLocks sync.Map
	// redrawing holds each run replacing a fenced proxy draw (proxy_redraw.go), from its first retire until
	// the proxy step returns: the 30 s observation leaves such a run out (redrawUnderTick).
	redrawing sync.Map
	// brackets routes a creating pod's start-wait reads through its bracket (runner mode).
	brackets sync.Map
	// mcpPending holds each MCP sandbox Create made and Start has not finished, by mcpKey (mcp_sandbox.go).
	mcpPending sync.Map
	// mcpCleanupClock starts the bound of a failed MCP Create's or Start's cleanup; nil is mcpCleanupCtx. Tests set it.
	mcpCleanupClock func(context.Context) (context.Context, context.CancelFunc)
	// podWatch rings the pod waits when their pods change (podwatch.go). Nil until New sets it: every wait then polls.
	podWatch *podWatch
	// hardDeny is Config.HardDeny with the substrate's own apiserver added (runner mode).
	hardDeny *HardDeny
	// readOnlyRootListed is Config.ReadOnlyRootImages parsed once at start: digest -> recipe name (readonly_root.go).
	readOnlyRootListed map[string]string
	// now is the wall clock evidence bounds and stamps read; a test seam.
	now func() time.Time
}

var _ substrate.Substrate = (*Driver)(nil)
var _ runner.ActivitySampler = (*Driver)(nil)

// New constructs a Driver against the cluster client-go's standard config
// loading resolves (in-cluster, else kubeconfig), running the boot-time
// egress canary before returning. Fails closed: an indeterminate canary, or
// one proving NetworkPolicy unenforced without AllowUnenforcedNetPol, refuses
// construction entirely (see canary.go).
func New(cfg Config) (*Driver, error) {
	if _, err := parseReadOnlyRootImages(cfg.ReadOnlyRootImages); err != nil {
		return nil, err
	}
	restCfg, err := loadRestConfig()
	if err != nil {
		return nil, err
	}
	cs, err := newClientset(restCfg)
	if err != nil {
		return nil, err
	}
	d, err := newWithClient(context.Background(), cs, restCfg, cfg)
	if err != nil {
		return nil, err
	}
	// One pod watch per runs namespace, started now: the boot log then says whether its waits ring or poll.
	d.podWatch = newPodWatch(cs)
	for _, ns := range d.cfg.Namespaces {
		d.podWatch.start(ns)
	}
	d.startCanaryRecheck()
	d.startGatedRecheck()
	if len(d.cfg.AdoptionNamespaces) > 0 {
		for _, ns := range d.cfg.AdoptionNamespaces {
			d.podWatch.start(ns)
		}
		d.startAdoptionRecheck()
	}
	d.startWarmPools()
	return d, nil
}

// clientQPS and clientBurst replace client-go's 5/10 default. The pod waits ring on one pod watch per
// runs namespace and read on a change (podwatch.go), so a waiting pod no longer spends a request every
// 200 ms. Without `watch` on pods they poll, and this limit is what bounds them. Fixed, not
// configurable: nothing sets a knob.
const (
	clientQPS   = 50
	clientBurst = 100
)

// newClientset builds the clientset New uses, with the rate limit above.
func newClientset(restCfg *rest.Config) (*kubernetes.Clientset, error) {
	restCfg.QPS, restCfg.Burst = clientQPS, clientBurst
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("k8s: build clientset: %w", err)
	}
	return cs, nil
}

// newWithClient is the seam unit tests use to inject a fake clientset (and a
// synthetic rest.Config — only its Host field matters, for the canary's
// dial target).
func newWithClient(ctx context.Context, cs kubernetes.Interface, restCfg *rest.Config, cfg Config) (*Driver, error) {
	if cfg.AgentSandboxKeep && cfg.RunServiceOff {
		return nil, errKeepNeedsRunService
	}
	if cfg.UserNamespaces && cfg.SPIFFE.enabled() {
		return nil, errUserNSSPIFFE
	}
	cfg.withDefaults()
	if err := checkAdoptionConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.ProxyImage == "" {
		return nil, errProxyImageUnset
	}
	hostPort, err := apiserverHostPort(restCfg)
	if err != nil {
		return nil, err
	}
	placement, err := parsePlacement(cfg.SandboxPlacement)
	if err != nil {
		return nil, err
	}
	if cfg.RunnerID != "" {
		if placement, err = runnerModePlacement(cfg, placement); err != nil {
			return nil, err
		}
	}
	var dyn dynamic.Interface
	if cfg.AgentSandbox {
		if dyn, err = bootAgentSandbox(ctx, cs, restCfg, cfg); err != nil {
			return nil, err
		}
	}
	listed, err := parseReadOnlyRootImages(cfg.ReadOnlyRootImages)
	if err != nil {
		return nil, err
	}
	d := &Driver{clientset: cs, restConfig: restCfg, cfg: cfg, dynamic: dyn, placement: placement, apiserverHostPort: hostPort, now: time.Now, readOnlyRootListed: listed}
	if cfg.KernelEnforce {
		if err := bootKernelEnforce(ctx, cs, d); err != nil {
			return nil, err
		}
	}
	selectors, anyNode, err := d.checkClassPlacement(ctx)
	if err != nil {
		return nil, err
	}
	d.untaintedPools = d.readUntaintedPools(ctx, selectors)
	d.anyNodeClasses = anyNode

	if err := d.bootNetPolCanary(ctx, cfg); err != nil {
		return nil, err
	}
	if cfg.AgentSandbox && !d.netPolEnforced {
		return nil, errAgentSandboxNetPol
	}
	if len(cfg.AdoptionNamespaces) > 0 {
		if !d.netPolEnforced {
			return nil, errAdoptionNetPol
		}
		if err := bootAdoption(ctx, cs, cfg); err != nil {
			return nil, err
		}
	}
	if d.runnerMode() {
		if !d.netPolEnforced {
			return nil, errRunnerNetPolOverride
		}
		if d.hardDeny, err = cfg.HardDeny.withAPIServer(ctx, hostPort, net.DefaultResolver.LookupHost); err != nil {
			return nil, err
		}
	}
	if err := d.bootUserNS(ctx); err != nil {
		return nil, err
	}
	// The first read: logs a refusal once, at Info.
	d.refreshGatedStart(ctx)
	return d, nil
}

// bootNetPolCanary runs the egress canary in each namespace and records the NetworkPolicy verdict. It refuses to
// boot on an indeterminate or unenforced answer unless the operator opted out of enforcement.
func (d *Driver) bootNetPolCanary(ctx context.Context, cfg Config) error {
	// The canary runs in every namespace: each is where some run's NetworkPolicies must hold.
	// NetworkPolicy reads as enforced only when every namespace proved it.
	enforced := true
	live := &netPolVerdict{byNS: make(map[string]nsVerdict, len(cfg.Namespaces))}
	for _, ns := range cfg.Namespaces {
		verdict, cerr := d.runEgressCanary(ctx, ns)
		live.byNS[ns] = nsVerdict{state: stateOf(verdict), verdictAt: d.now()}
		switch verdict {
		case canaryIndeterminate:
			return fmt.Errorf("k8s: refusing to boot: %w", d.inNamespace(ns, cerr))
		case canaryUnenforced:
			if !cfg.AllowUnenforcedNetPol {
				return fmt.Errorf("k8s: refusing to boot: %w (set WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 to override on a TRUSTED cluster)", d.inNamespace(ns, errNetworkPolicyUnenforced))
			}
			logWarnUnenforcedNetPolOptOut()
			d.netPolOptedOut, enforced = true, false
		case canaryEnforced:
		case canaryAcknowledged:
			logWarnAckAmbientDefaultDeny()
			d.netPolAcked, enforced = true, false
		}
	}
	d.netPolEnforced = enforced
	d.netPol.Store(live)
	return nil
}

// runnerModePlacement refuses a runner-mode Config that lacks what a runner needs, then pins
// placement to the runner's arch.
func runnerModePlacement(cfg Config, placement Placement) (Placement, error) {
	if cfg.Evidence == nil {
		return placement, errors.New("k8s: runner mode requires an evidence store")
	}
	if cfg.HardDeny == nil {
		return placement, errors.New("k8s: runner mode requires the proxy hard deny")
	}
	// Only an enforced canary verdict boots a runner.
	if cfg.AllowUnenforcedNetPol || cfg.AckAmbientDefaultDeny {
		return placement, errRunnerNetPolOverride
	}
	if cfg.Arch == "" {
		return placement, errors.New("k8s: runner mode requires an arch")
	}
	return placement.withArch(cfg.Arch)
}

// logWarnUnenforcedNetPolOptOut is the loud, unmissable warning the
// WARDYN_K8S_ALLOW_UNENFORCED_NETPOL opt-out must emit at construction: an
// operator who set the override cannot miss that every sandbox this Driver
// creates runs with UNCONFINED egress until it is unset.
func logWarnUnenforcedNetPolOptOut() {
	msg := "wardynd: k8s NetworkPolicy is NOT enforced on this cluster (the boot-time egress canary connected despite a deny-all policy) and WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1 — proceeding anyway: " +
		"every sandbox this substrate creates has UNCONFINED egress, not the L1 confinement Wardyn normally requires. Classes stay advertised, but NetworkPolicy and StructuralEgress both report false — " +
		"this substrate will never read as confined on /healthz. Unset WARDYN_K8S_ALLOW_UNENFORCED_NETPOL and fix the cluster's CNI/NetworkPolicy support to restore real confinement."
	slog.Warn(msg)
}

// logWarnAckAmbientDefaultDeny is the loud, unmissable warning when
// WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1 let boot proceed past a phase-A
// failure shaped like an ambient default-deny NetworkPolicy: the canary never
// proved Wardyn's own policy is enforced (phase B never ran), only that the
// operator accepted that as this cluster's expected baseline. Mirrors
// logWarnUnenforcedNetPolOptOut's contract — an acknowledgment, not proof.
func logWarnAckAmbientDefaultDeny() {
	msg := "wardynd: k8s egress canary phase A failed in exactly the shape an ambient (platform-applied) default-deny NetworkPolicy " +
		"produces, and WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1 — proceeding anyway: phase B (the deny-all test that would actually prove " +
		"Wardyn's own NetworkPolicy is enforced) was SKIPPED, because behind an existing ambient deny it could only ever also refuse, " +
		"proving nothing. Classes stay advertised, but NetworkPolicy still reports false and NetworkPolicyAcknowledged reports true — " +
		"this substrate reads as acknowledged-not-proven on the setup checklist's k8s egress-containment row (runner capabilities: network_policy=false, network_policy_acknowledged=true), never as confirmed confined. To get real " +
		"proof, exempt Wardyn's own pods (wardyn.managed=true) from the platform's ambient policy and unset this env."
	slog.Warn(msg)
}

func (d *Driver) Name() string { return driverName }

// Classes reports the Confinement Classes this substrate can enforce. CC1 is
// unconditional: reaching this point already proves the canary passed or the
// operator opted out (see New); a later failed re-check refuses creates instead
// (netPolRefusal) and reads here as NetworkPolicy false. CC2/CC3 each require an explicit
// WARDYN_CONFINEMENT_MAP pin resolving to a RuntimeClass that exists, whose
// .Handler passes the class's floor guard and whose scheduling passes
// classPlacementRule, as create requires (pinnedRuntimeClass), and the class's own
// canary must not have failed to prove NetworkPolicy enforced on its nodes
// (classOffered). A tier that fails any is omitted; the others are still advertised.
func (d *Driver) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	classes := []types.ConfinementClass{types.CC1}
	resolved := map[types.ConfinementClass]string{types.CC1: "k8s/(default)"}
	var pinned []types.ConfinementClass // resolved pins, offered or not, for the per-class verdicts

	if name := d.cfg.ConfinementRuntimes[types.CC2]; name != "" {
		handler, err := d.advertisedHandler(ctx, types.CC2, name)
		switch {
		case err != nil:
			return substrate.ClassSupport{}, err
		case handler != "" && strings.HasPrefix(handler, handlerRunscPrefix):
			pinned = append(pinned, types.CC2)
			if d.classOffered(types.CC2) {
				classes = append(classes, types.CC2)
				resolved[types.CC2] = "k8s/" + handler
			}
		}
	}
	if name := d.cfg.ConfinementRuntimes[types.CC3]; name != "" {
		handler, err := d.advertisedHandler(ctx, types.CC3, name)
		switch {
		case err != nil:
			return substrate.ClassSupport{}, err
		case handler != "" && !runner.IsKnownNonVaultRuntime(handler):
			pinned = append(pinned, types.CC3)
			if d.classOffered(types.CC3) {
				classes = append(classes, types.CC3)
				resolved[types.CC3] = "k8s/" + handler
			}
		}
	}

	netPol := d.netPol.Load()
	reason := d.gatedStartReason()
	return substrate.ClassSupport{
		Classes:          classes,
		Resolved:         resolved,
		StructuralEgress: false, // this substrate proves L1, never L0 (see package doc)
		NetworkPolicy:    netPol.enforced(),
		// The operator accepted an ambient-default-deny-shaped canary failure
		// rather than the canary proving enforcement. Never true at the same
		// time as NetworkPolicy — mutually exclusive canary outcomes.
		NetworkPolicyAcknowledged: netPol.acknowledged(),
		// The live verdict for health, with the time of the check that produced it.
		NetworkPolicyCheck: d.netPolCheck(),
		// Each pinned class's verdict on its own nodes; a class it withdraws is left out of Classes above.
		ClassNetworkPolicyChecks: d.classNetPolChecks(pinned),
		// MCP servers in sandboxes of their own, only where NetworkPolicy, their one wall, is proven (mcp_sandbox.go).
		MCPSandboxKinds: d.mcpSandboxKinds(netPol),
		UntaintedPools:  d.untaintedPools,
		AnyNodeClasses:  d.anyNodeClasses,
		Hardening:       d.hardening(ctx),
		// The governed namespaces and each one's readiness, read from the cached answers: no call to the cluster.
		PodAdoption: d.podAdoptionSupport(classes),
		// Exec (exec.go's recordCmd) wraps the ephemeral-container argv with
		// wardyn-rec via the masked brokered proxy upload — the only path
		// this substrate supports, since mounts (and shared-volume delivery)
		// are impossible on k8s — but only when Config.Record is on, so a
		// Record=false substrate never advertises an upload it won't perform.
		SessionRecording: d.cfg.Record,
		RecordPerRun:     true, // the pod's labelRecord, within Config.Record (recordsPod)
		// A recording-only run's pod carries labelRecordOutput: its exec asks wardyn-rec for no copy, wardyn-rec runs with
		// -recording-only, and its log is never read (Exec, RecoverOutput). Only a recorded run can be one.
		RecordingOnly: d.cfg.Record,
		// ExecOutputUncaptured stays false under the recorder: Exec asks wardyn-rec to copy what it records to the exec's
		// stdout, its container log (types.RecorderStdoutEnv), and copyExecLog reads it. An image whose wardyn-rec makes
		// no copy leaves an incomplete capture (errRecorderNoStdout), never a complete, empty one.
		// This substrate binds a member's drive: ensureDrivePVC creates/adopts
		// the claim and applyDriveToPod attaches it. True only while that path
		// exists — TestCreateSandbox_MountsAUserDrive pins the two together,
		// since declaring it without the mount previews green and fails at dispatch.
		UserDrives: true,
		// Delivers a root-owned managed file: managedFileVolumes projects each
		// one out of the per-run Secret as a read-only kubelet tmpfs mount
		// point, in place and unreplaceable before any container starts. True
		// only while that path exists, for UserDrives' reason.
		ManagedFiles: true,
		// Runs SandboxSpec.Containers in the agent pod (extra_containers.go). True only while that path
		// exists; TestCreateSandbox_ExtraContainersShape pins the two together.
		ExtraContainers: true,
		// Runs a proxied extra in a pod of its own (extra_pods.go); TestClassesProxiedExtraContainers pins it.
		ProxiedExtraContainers: !d.runnerMode() && netPol.enforced() && !d.cfg.AgentSandbox && d.makesRunService(),
		// Holds an extra-container run's agent pod until its release (gated_start.go), from the gated-start loop's last read.
		GatedStart:        reason == "",
		GatedStartRefusal: reason,
		// A run's disk_mib becomes the agent container's
		// resources.limits[ephemeral-storage]; the kubelet enforces it by
		// EVICTING the pod (measured periodically; the write is never
		// refused). Not `filesystem` — nothing here binds a byte.
		//
		// That limit alone binds the wrong container: the agent runs in an
		// ephemeral container the kubelet doesn't meter, so the budget sits on
		// an idle main container nothing writes in. ephemeralScratchVolumes
		// NARROWS that with two emptyDirs (/tmp, workdir) carrying disk_mib as
		// sizeLimit. A narrowing, not a close: what the agent writes elsewhere
		// (rest of $HOME, toolchain caches, any authored target outside the
		// workdir) is still on the unmetered layer. `eviction` here means
		// those two paths, not every byte the agent writes.
		EphemeralDiskEnforcement: types.StorageEnforcementEviction,
	}, nil
}

// advertisedHandler is the handler of class's pinned RuntimeClass name for Classes: "" for a class that does not
// exist, or whose scheduling breaks classPlacementRule, which create would refuse; so that tier is not advertised.
// A read that fails is the error, and fails the whole call.
func (d *Driver) advertisedHandler(ctx context.Context, class types.ConfinementClass, name string) (string, error) {
	rc, err := d.clientset.NodeV1().RuntimeClasses().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("k8s: %s RuntimeClass %q: %w", class, name, err)
	}
	if _, err := d.classPlacementRule(class, name, rc); err != nil {
		return "", nil
	}
	return rc.Handler, nil
}
