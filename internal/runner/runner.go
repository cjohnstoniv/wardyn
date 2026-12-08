// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package runner defines the target-agnostic sandbox lifecycle contract. The
// control plane ONLY talks to this interface — zero Docker/Kubernetes-specific
// code. Drivers live in subpackages and are conformance-tested identically.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

// Capabilities declares what a driver (on this host/cluster) can actually
// enforce. The control plane refuses to schedule a run whose policy demands
// more than the driver declares. Never claim a control that is not
// structurally enforced.
type Capabilities struct {
	Driver                    string                            `json:"driver"`                                // e.g. "docker"
	ConfinementClasses        []types.ConfinementClass          `json:"confinement_classes"`                   // strongest last
	Resolved                  map[types.ConfinementClass]string `json:"confinement_substrates,omitempty"`      // substrate label per class, for /healthz
	StructuralEgress          bool                              `json:"structural_egress"`                     // L0: no default route, sole egress = wardyn-proxy
	NetworkPolicy             bool                              `json:"network_policy"`                        // L1 (nftables / NetworkPolicy default-deny)
	NetworkPolicyAcknowledged bool                              `json:"network_policy_acknowledged,omitempty"` // operator accepted a canary failure as expected rather than proven
	SessionRecording          bool                              `json:"session_recording"`                     // wardyn-rec sidecar support
	// UserDrives and ManagedFiles are fail-closed: false means the control plane refuses rather than admit a request the driver would reject.
	UserDrives        bool   `json:"user_drives,omitempty"`
	ManagedFiles      bool   `json:"managed_files,omitempty"`    // can deliver SandboxSpec.ManagedFiles: root-owned ceilings the agent cannot modify, and agent-owned secret files (ManagedFile.AgentOwned)
	ExtraContainers   bool   `json:"extra_containers,omitempty"` // fail-closed like UserDrives, AND-aggregated: runs SandboxSpec.Containers (extra_containers.go)
	GatedStart        bool   `json:"gated_start,omitempty"`      // the substrate can create a run's agent pod held and start it only on ReleaseGate (GateReleaser)
	GatedStartRefusal string `json:"-"`                          // why GatedStart is false here; never on the wire
	// PodAdoption is what the substrate can do for a pod a platform controller creates in a namespace the operator
	// named as governed; nil where it cannot. In-process only, like GatedStartRefusal: it names namespaces and refusal
	// reasons, so it never goes on the wire.
	PodAdoption *PodAdoptionSupport `json:"-"`
	// MCPSandboxKinds are the machine kinds whose runs can have MCP sandboxes (MCPSandboxer). Fail closed: absent means none.
	MCPSandboxKinds []types.MachineKind `json:"mcp_sandbox_kinds,omitempty"`
	// EphemeralDiskEnforcement names what binds Resources.DiskMiB:
	// `filesystem` (docker quota), `eviction` (k8s, never refuses the write),
	// or `none`/empty. Aggregated as the WEAKEST across substrates.
	EphemeralDiskEnforcement types.StorageEnforcement `json:"ephemeral_disk_enforcement,omitempty"`
	// Freeze reports, PER CLASS, pause/resume support; runsc/Kata pause is
	// UNVERIFIED and never claimed here. Callers MUST check per the run's class.
	Freeze map[types.ConfinementClass]bool `json:"freeze,omitempty"`
	// ExecOutputUncaptured: the driver cannot capture an exec's output into
	// SandboxSpec.ExecOutput, so the control plane hands it no writer and says
	// so to a reader rather than serving an empty capture. OR-aggregated.
	ExecOutputUncaptured bool                     `json:"-"`
	NetworkPolicyCheck   NetPolCheck              `json:"network_policy_check,omitzero"` // the k8s canary's live verdict and the time of the check that produced it; the worst across substrates
	UntaintedPools       []types.ConfinementClass `json:"-"`                             // k8s: pinned classes whose RuntimeClass nodes the runner's own placement may also use, read at boot
	// ClassNetworkPolicyChecks are the k8s canary verdicts on each pinned class's own nodes, from every substrate.
	ClassNetworkPolicyChecks []ClassNetPolCheck       `json:"-"`
	Hardening                PodHardening             `json:"-"` // the substrates' host-level hardening state (userns, Pod Security), for the setup status; never on the wire
	AnyNodeClasses           []types.ConfinementClass `json:"-"` // k8s: pinned classes whose RuntimeClass sets no scheduling, so their pods run on any node with the runtime, read at boot

	// RecordingOnly: every substrate keeps a recorded run's terminal output out of its container log when
	// SandboxSpec.RecordingOnly asks (substrate.ClassSupport.RecordingOnly). AND-aggregated, false fail-closed.
	RecordingOnly bool `json:"recording_only,omitempty"`
}

// PodAdoption is the terms an adopted run's pod must meet: the governed namespace it is created in, the hash of
// the ticket its annotation carries, and the containers the run declared.
type PodAdoption struct {
	Namespace    string
	TicketSHA256 [32]byte
	Containers   []AdoptedContainer
}

// AdoptedContainer is one container the run declared for its adopted pod: the digest-pinned image and the most CPU
// and memory the pod may ask for.
type AdoptedContainer struct {
	Name      string
	Image     string
	CPUMillis int64
	MemoryMiB int64
}

// PodAdoptionSupport is what a substrate offers for adopted pods: each governed namespace and whether it is ready,
// and the RuntimeClass name it resolves for each confinement class it offers.
type PodAdoptionSupport struct {
	Namespaces []PodAdoptionNamespace
	// RuntimeClassNames is the RuntimeClass name the driver resolves for each class it offers, "" for a class with
	// none. The platform's controller puts it in the pod at create, so the API shows it before dispatch.
	RuntimeClassNames map[types.ConfinementClass]string
}

// PodAdoptionNamespace is one governed namespace: Ready is true only when every readiness check holds, and Refusal
// says which one does not otherwise.
type PodAdoptionNamespace struct {
	Name    string
	Ready   bool
	Refusal string
}

// SandboxSpec is everything a driver needs to create one governed sandbox.
type SandboxSpec struct {
	RunID uuid.UUID
	// RunnerID, when set, routes the create to the substrate of that registered runner (named "runner:<id>"); empty
	// means the cluster. It is a routing carrier for the orchestrator, not something a substrate reads.
	RunnerID string
	// RunnerMaxRuns is that runner's max_runs when the create was sent: the runner refuses a create past
	// it, a backstop to the control plane's own count. 0 sets no bound.
	RunnerMaxRuns int
	// Namespace is the Kubernetes namespace a k8s runner creates the run in, from the run's pool
	// membership; empty is the runner's default (first) namespace. A runner that does not serve it
	// refuses the create (runs_namespace_not_served). Other substrates ignore it. Omitted when empty, so a
	// runner that predates it gets the bytes it always did.
	Namespace        string `json:"namespace,omitempty"`
	Image            string // resolved agent/workspace OCI image
	ConfinementClass types.ConfinementClass
	// Env is non-secret environment. Credential material NEVER passes through
	// here; it rides SecretEnv.
	Env map[string]string
	// SecretEnv is CREDENTIAL-BEARING environment, DISJOINT from Env. The k8s
	// driver MUST route these through the per-run Secret via
	// ValueFrom.SecretKeyRef (an inline EnvVar.Value is readable by anyone
	// holding pods/get); docker passes them as container env, readable only
	// through the daemon socket — the same trust boundary as the run token.
	SecretEnv map[string]string
	// ProxyConfig wires the L0 path: the sandbox's only egress is the wardyn-proxy sidecar identified here.
	ProxyConfig ProxyConfig
	Resources   Resources         // hard caps (cgroups / ResourceQuota)
	Labels      map[string]string // attached for attestation selectors and audit
	// Mounts are operator/policy-controlled host bind mounts. SECURITY:
	// POLICY-controlled, NEVER attacker-controlled. Drivers bind-mount these
	// AND enforce a deny-list defense-in-depth. Default ReadOnly.
	Mounts []Mount
	// UserMountRoots, non-nil, marks a run whose mounts were MEMBER-authored
	// and carries the roots those mounts must resolve inside, re-checked at
	// BIND time. Nil elsewhere — never narrows an operator mount.
	UserMountRoots []string
	// UserWritable, on a member run, is the writable ceiling a read-write
	// member bind is re-checked against at BIND time. Nil skips that re-check
	// (a control plane that sends none).
	UserWritable *UserWritableCeiling
	// Drives are the acting principal's drives, already resolved by the
	// control plane, each at its own server-derived Target (DriveTargetFor) —
	// empty if none was asked for. NOT Mounts: the request carried drive ids
	// rather than paths. A driver mounts every one or refuses the sandbox.
	Drives []types.DriveMount
	// ManagedFiles are operator-authored files the AGENT CANNOT MODIFY —
	// root-owned, unwritable, present BEFORE the main process runs — and,
	// marked ManagedFile.AgentOwned, secret files only the agent may read.
	// POLICY-controlled. A driver that doesn't advertise
	// Capabilities.ManagedFiles MUST refuse rather than start without them.
	ManagedFiles []ManagedFile
	Containers   []ExtraContainer `json:"containers,omitempty"` // beside the agent; omitted when empty, so an older runner gets the bytes it always did (extra_containers.go)
	// GateAgent asks for the agent pod held until ReleaseGate; CreateSandbox then returns without waiting for it.
	// Omitted when false. A substrate that cannot hold refuses (ErrGatedStartUnsupported); an older runner is never sent it.
	GateAgent bool `json:"gate_agent,omitempty"`
	// PodAdoption asks for the run's pod to be one a platform controller creates in a governed namespace, held by
	// the platform's own scheduling gate until Wardyn has checked it. Never on the wire: a runner never receives it,
	// and wardyn-runnerd refuses an adoption.
	PodAdoption *PodAdoption `json:"-"`
	// GvisorMonitor asks for the run under the traced gVisor runtime (gvisor_monitor.go). Omitted when false.
	GvisorMonitor bool `json:"gvisor_monitor,omitempty"`
	KernelEnforce bool `json:"kernel_enforce,omitempty"` // kernel.enforce: on; only the server's own Kubernetes driver honours it, and dispatch refuses the run on any other target, so no other driver is sent it.
	// OnWaiting, non-nil, reports WHY the sandbox isn't up yet, each time the
	// reason CHANGES. Called SYNCHRONOUSLY on CreateSandbox's own goroutine
	// (must not block). Call NotifyWaiting, never the field.
	OnWaiting func(detail string) `json:"-"`
	// Interactive marks a run that comes up idle for `wardyn attach`; a
	// driver prepares the workspace on the idle main process for it.
	Interactive bool
	// DesktopSignins mounts the person's sign-in store (SigninStorePath): a
	// tmpfs only the person's uid can open, gone with the container. Set only
	// with WARDYN_DESKTOP_SIGNINS=on, on a run whose policy declares a desktop.
	DesktopSignins bool `json:"desktop_signins,omitempty"`
	// InputBytes is the total size of the run's inputs (run inputs by reference), 0 for a run with none. The substrate
	// mounts a memory-backed volume of that size, plus a manifest's share, at InputsMount, for the staging before the
	// task to write into. Omitted when 0, so a runner that predates it gets the bytes it always did; the org sends a
	// nonzero value only to a runner whose caps carry StageInputs.
	InputBytes int64 `json:"input_bytes,omitempty"`
	// ExecOutput, non-nil, receives a copy of the agent exec's combined
	// stdout/stderr (GET /runs/{id}/output). Its Write must never block or
	// fail: the driver drains the exec through it. A writer that also
	// implements OutputDrainer, or io.Closer, is told when each copy into it
	// ends (BeginOutputDrain), so its owner can wait for the last bytes.
	ExecOutput io.Writer `json:"-"`
	// Record is the organisation's per-run recording choice. Nil means the organisation predates it,
	// and the substrate records by its own setting, as before; a substrate never records past its own
	// setting either way (RecordWithin).
	Record *bool `json:"record,omitempty"`
	// RecordingOnly asks that a recorded run's terminal output reach no container log: the recording keeps it alone
	// (types.RecordingOutputOnly). Dispatch sends it only to a target whose facts say RecordingOnly; a runner that
	// predates it would ignore it, so it is never sent one.
	RecordingOnly bool `json:"recording_only,omitempty"`
	// MachineKind is the sandbox's kind; empty is a container. A substrate that cannot start the kind
	// refuses the create before creating anything, never falls back to a container.
	MachineKind types.MachineKind `json:"machine_kind,omitempty"`
	// MacOSBase is the macOS base a macos_vm run is started on: a Mac's other base's name, or "" for its
	// Standard base. A Mac that has no ready base of that name refuses the create.
	MacOSBase string `json:"macos_base,omitempty"`
	// KeptMachine, when set, makes a macos_vm run the session of one person's kept machine: a new one
	// to keep, or an existing one to resume or reset. Only a macOS VM on the person's own Mac reads it.
	KeptMachine *KeptMachineSpec `json:"kept_machine,omitempty"`
	// Snapshot, when set, makes a linux_vm run a fork: its disk is a new overlay on that snapshot's layer.
	Snapshot *SnapshotSource `json:"snapshot,omitempty"`
	// ImageArches, when set, are the only architectures Image runs on: a prewrapped image's accepted
	// set (design final §3). A Kubernetes substrate places the agent pod on a node of one of them.
	ImageArches []string `json:"image_arches,omitempty"`
	// DesktopSignInsOff makes a VM's sign-in store read-only, so its desktop keeps no sign-ins: the
	// admin set "Not allowed" for the run's agent (#2972). A container ignores it.
	DesktopSignInsOff bool `json:"desktop_sign_ins_off,omitempty"`
	// DesktopViewOnly makes a macOS VM's helper force its desktop view only for this boot, whatever
	// the base allows. Only dispatch sets it, from the run's stored mode (types.AgentRun.BackgroundOnly),
	// never from a request or a run token. Every other sandbox ignores it.
	DesktopViewOnly bool `json:"desktop_view_only,omitempty"`
	// TraceProxyImage is the proxy image a traced run's sidecar starts on: the one the session it is sent on proved trace on.
	TraceProxyImage string `json:"trace_proxy_image,omitempty"` // see trace_hold.go
}

// RecordWithin is whether this run is recorded on a substrate whose own setting is ceiling.
func (s SandboxSpec) RecordWithin(ceiling bool) bool {
	return ceiling && (s.Record == nil || *s.Record)
}

// NotifyWaiting delivers one OnWaiting report, or does nothing when this spec
// carries no callback. Drivers call THIS, never the field.
func (s SandboxSpec) NotifyWaiting(detail string) {
	if s.OnWaiting != nil {
		s.OnWaiting(detail)
	}
}

// Mount is one operator/policy-controlled host bind mount into the sandbox.
// Source is a host path; Target is the in-container path. ReadOnly defaults
// to true. See SandboxSpec.Mounts for the security model.
type Mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	// MemberAuthored marks a bind whose SOURCE a MEMBER chose. ONLY these are
	// re-checked against SandboxSpec.UserMountRoots at bind time.
	MemberAuthored bool `json:"member_authored,omitempty"`
	// DriveAuthored marks a bind a driver synthesizes from an entry of
	// SandboxSpec.Drives. A LABEL, NEVER A GATE: WARDYN_USER_DRIVE_HOST_ROOTS
	// runs on EVERY host_path drive regardless of this flag.
	DriveAuthored bool `json:"drive_authored,omitempty"`
	// BoundRunner is the runner a member folder is bound to (WorkspaceSource.RunnerID). A driver binds
	// it only on that runner, and a runner binds no member folder not bound to it.
	BoundRunner string `json:"bound_runner,omitempty"`
}

type ProxyConfig struct {
	RunToken          string // authenticates the sidecars to the control plane (NOT usable outside the platform)
	ControlPlaneURL   string // where sidecars stream decisions/recordings
	ControlPlaneCAPEM string // wardynd's internal CA; empty with a loopback http URL only
	// ControlPlanePeerID is the run's SPIFFE ID the proxy presents to the control plane as its client
	// certificate; set only for this daemon's own Kubernetes proxies with WARDYN_INTERNAL_MTLS on. Unset, it
	// stays out of the bytes an older runner is sent.
	ControlPlanePeerID string `json:"control_plane_peer_id,omitempty"`
	// Policy is the run's egress policy, handed verbatim to the wardyn-proxy
	// sidecar. Drivers MUST deliver it at launch: a proxy without a policy
	// fails closed and the sandbox has no working egress at all.
	Policy    types.RunPolicySpec
	Injection []InjectionGrant // auto-mintable api_key grants the proxy resolves at startup (values live only in proxy memory)
	// MITMCACertPEM / MITMCAKeyPEM are the OPTIONAL per-run TLS-MITM CA. The
	// private key reaches ONLY the proxy, never the sandbox. Empty => opaque
	// CONNECT passthrough.
	MITMCACertPEM string
	MITMCAKeyPEM  string
	MITMHosts     []string                  // OPERATOR-CONFIGURED corp hosts the proxy may TLS-MITM; NEVER attacker-controlled
	MITMLLM       bool                      // TLS-MITM of the built-in LLM hosts intended for this run; see proxy.Config.MITMLLM
	GitGrants     map[string]uuid.UUID      // git-broker per-repo allowlist; token stays proxy-side
	PATGrants     map[string]proxy.PATGrant // git_pat broker's per-HOST allowlist; PAT minted proxy-side, never enters the sandbox
	ADOGrant      *proxy.ADOGrantConfig     // per-person Azure DevOps grant for the proxy's REST gate
	// AzureGates are the run's azure_foundry route gates. A non-empty set also sizes the sidecar's
	// memory envelope up (ProxyLimitsFor): the in-flight body budget does not fit the default.
	AzureGates []proxy.AzureGateConfig
	// GitPushWithheld is the broker hosts whose pushes the run's capabilities withhold (proxy.Config.GitPushWithheld); omitempty, so an older runner gets unchanged bytes while none is.
	GitPushWithheld map[string]string `json:"git_push_withheld,omitempty"`
	// GitReadRefs is the ref-scoped repositories among GitGrants (proxy.Config.GitReadRefs); omitempty, so an older
	// runner gets unchanged bytes while none is, and a runner that does not name the git_read_refs proxy setting is
	// refused a run that has one.
	GitReadRefs map[string][]string `json:"git_read_refs,omitempty"`
	// GitHubAPI is the run's GitHub CLI grant for the proxy's api.github.com door; nil == off.
	GitHubAPI *proxy.GitHubAPIGrant
	// AzureARM is the run's Azure CLI grant for the proxy's management.azure.com door; nil == off.
	AzureARM *proxy.AzureARMGrant
	// AWSSigV4 is the run's AWS SigV4 re-signing grant (WARDYN_AWS_SIGV4_AT_PROXY); nil == off.
	AWSSigV4 *proxy.AWSSigV4Config
	// KubeAPI is the run's kubectl grant for the proxy's door on the row's API server; nil == off.
	KubeAPI *proxy.KubeAPIGrant
	// BrokeredPATGrantIDs is every git_pat grant id of the run while the PAT broker is on; the proxy refuses a raw mint of one.
	BrokeredPATGrantIDs []uuid.UUID
	// ResidentMints are the run's runner_resident ssh_key and git_pat grants, each Token its
	// placeholder until the runner fills it; the proxy answers their mints (proxy.Config.ResidentMints).
	ResidentMints []proxy.ResidentMint
	// UpstreamProxyURL is the OPTIONAL corporate parent proxy the sidecar
	// chains egress through; control-plane calls bypass it. Empty => direct dial.
	UpstreamProxyURL string
	// TrustedCAPEM is the operator's corporate CA bundle, forwarded so the
	// sidecar's egress TLS additionally trusts it. Empty => system roots only.
	TrustedCAPEM  string
	InternalHosts []types.InternalHost // operator-declared internal hostnames eligible for the proxy's private-IP-guard lift
	// UpstreamProxyNoProxy: hosts/CIDRs whose dials skip the corporate
	// upstream proxy — still faces the private-IP guard and the run's policy.
	UpstreamProxyNoProxy []string
	LLMUpstreams         map[string]string         // public vendor host -> operator model gateway base URL
	LLMChannelHosts      map[string]string         // model host -> vendor schema it is inspected as; never an LLMUpstreams entry (proxy.Config.LLMChannelHosts)
	LLMUnavailableDetail string                    // reason for the brokered-LLM 404 when no credential backs it
	Unattended           bool                      // a run nobody is driving: a held push is refused instead
	ScrubResponses       bool                      // replace proxy-held credentials in relayed responses (proxy.Config.ScrubResponses)
	CanonicalPushRepos   bool                      // one held-push key per github.com repository spelling (proxy.Config.CanonicalPushRepos)
	PushHoldRemovals     bool                      `json:"push_hold_removals,omitempty"` // hold a push that removes a review path (proxy.Config.PushHoldRemovals)
	RunInputs            bool                      `json:"run_inputs,omitempty"`         // serve the run's inputs on the brokered route (proxy.Config.RunInputs); set when the run has any
	Attribution          *policyref.Ref            // the policy named in a policy-decided refusal; nil when none
	PushRuleSets         []types.PushRuleSet       // push content rules per SCM entry (provider+org); proxy.Config.PushRuleSets
	PushRuleBase         *types.PushRulesSpec      // the run's push rules after the ceiling, for an entry with no set; proxy.Config.PushRuleBase
	HarnessToolRules     []types.HarnessToolRules  // tool rules per included harness; proxy.Config.HarnessToolRules
	HarnessCredentials   []types.HarnessCredential // SHA-256 of each harness's approval credential; proxy.Config.HarnessCredentials (never the plaintext)
	ViaOrgRoutes         []proxy.ViaOrgRoute       // a runner's via_org destinations; set only by placement's local copy
	MCPServers           []proxy.MCPServerConfig   // the run's MCP servers on the broker route; proxy.Config.MCPServers
	MCPBindings          []proxy.MCPBinding        // SHA-256 of each harness's MCP token; proxy.Config.MCPBindings (never the token)
	// LLMHeaders is proxy.Config.LLMHeaders: gateway host -> the non-secret headers set on its requests; omitted when empty.
	LLMHeaders map[string]map[string]string `json:"llm_headers,omitempty"`
	// ProviderModels is proxy.Config.ProviderModels: a key lane's address -> the models its provider lists.
	// Omitted when empty, so a payload without any is byte for byte what an older runner was sent.
	ProviderModels map[string][]string `json:"provider_models,omitempty"`
	// InferencePaths is proxy.Config.InferencePaths: a key lane's address -> the model routes its provider
	// declares. Omitted when empty, so a payload without any is byte for byte what an older runner was sent.
	InferencePaths      map[string][]types.ProviderInferencePath `json:"inference_paths,omitempty"`
	ProviderDeployments map[string]ProviderDeployments           `json:"provider_deployments,omitempty"` // proxy.Config.ProviderDeployments: a key lane's address -> its deployments and routes; omitted when empty
	ProviderNames       map[string]string                        `json:"provider_names,omitempty"`       // proxy.Config.ProviderNames: a key lane's address -> its provider's name; omitted when empty
	AliasOrigins        map[string]string                        `json:"alias_origins,omitempty"`        // proxy.Config.AliasOrigins: each provider alias host -> its gateway's host:port; omitted without alias hosts
	// VM is proxy.Config.VM. Dispatch leaves it false: the Docker driver adds it for a desktop VM, whose proxy's only client is the wardyn-vmnet relay.
	VM bool
	// GuestSensorToken authenticates the in-guest kernel sensor to this run's proxy (guest_sensor.go); a Linux VM run only. omitempty, so a config without it is byte-for-byte today's.
	GuestSensorToken string `json:"guest_sensor_token,omitempty"`
	// GuestSensorProxyKey authenticates this run's proxy to wardynd's guest-sensor doors; set and cleared with GuestSensorToken, and never given to the guest.
	GuestSensorProxyKey string `json:"guest_sensor_proxy_key,omitempty"`
	// PortRule is a container run's port rule, "" (off), "dry_run" or "on"
	// (WARDYN_EGRESS_PORT_RULE; proxy.Config.PortRule).
	PortRule string
	// EgressCandidate is the candidate allowlist of the run's unit (proxy.Config.EgressCandidate); nil, and no key, when
	// the unit has none.
	EgressCandidate *proxy.EgressCandidateConfig `json:"egress_candidate,omitempty"`
	// DesktopSignins opens the proxy's sign-in listener (SigninListenPort) for the person's sign-in browser; see SandboxSpec.DesktopSignins.
	DesktopSignins  bool                                `json:"desktop_signins,omitempty"`
	ForgeHosts      []string                            `json:"forge_hosts,omitempty"` // code hosts the deny_all guard refuses (proxy.Config.ForgeHosts)
	LocalModels     map[string]types.LocalModelSettings // local_model upstream -> its allowlist and bounds (proxy.Config.LocalModels)
	GatewayIdentity []proxy.GatewayIdentityRoute        `json:"gateway_identity,omitempty"` // routes carrying the run's signed identity (proxy.Config.GatewayIdentity)
	ModelLimit      *ModelLimit                         `json:"model_limit,omitempty"`      // the run's governed model list and its Bedrock gateway routes (model_limit.go); nil when no limit binds the run
	// MCPApproveEach is proxy.Config.MCPApproveEach: set exactly when a dispatched tool rule is
	// approve_each, so an older proxy refuses the config and the run does not start on it.
	MCPApproveEach      *proxy.MCPApproveEachConfig `json:"mcp_approve_each,omitempty"`
	ActivityIgnoreHosts []string                    `json:"activity_ignore_hosts,omitempty"` // proxy.Config.ActivityIgnoreHosts: hosts whose allowed requests are not activity
	NoNetwork           bool                        `json:"no_network,omitempty"`            // proxy.Config.NoNetwork: a run launched with the no-network wall preset
	TLSPostQuantum      string                      `json:"tls_post_quantum,omitempty"`      // proxy.Config.TLSPostQuantum: require, or "" for report
	ReserveMustRecord   bool                        `json:"reserve_must_record,omitempty"`   // proxy.Config.ReserveMustRecord: set only on a run this server's substrate starts
	// Outage is the run's outage terms (#4082); nil for the default ones, so an older proxy never sees the key.
	Outage *proxy.OutageConfig `json:"outage,omitempty"`
	// Trace is proxy.Config.Trace: set only for a traced run, so an older proxy never sees the key.
	Trace *proxy.TraceConfig `json:"trace,omitempty"`
}

// InjectionGrant pairs an api_key grant with its proxy-side injection rule (never the secret value).
type InjectionGrant struct {
	GrantID uuid.UUID            `json:"grant_id"`
	Rule    egress.InjectionRule `json:"rule"`
}

// Resources are the hard sandbox caps the driver applies as cgroup/storage
// limits. A ZERO field means "use the driver's conservative platform default".
type Resources struct {
	CPUMillis int64
	MemoryMiB int64
	// CPURequestMillis/MemoryRequestMiB are the k8s scheduling requests; 0 means
	// "same as the limit". Never policy-authored: EffectiveRequests fills them from
	// the deployment ratio. The Docker substrate ignores them.
	CPURequestMillis int64
	MemoryRequestMiB int64
	PidsLimit        int64 // fork-bomb guard; zero => driver default
	// DiskMiB caps writable storage; WHAT BINDS IT DIFFERS BY SUBSTRATE (see
	// Capabilities.EphemeralDiskEnforcement): docker quotas only when
	// supported, else uncapped; k8s enforces via kubelet EVICTION.
	DiskMiB int64
	// DiskMiBSoft says no policy wrote DiskMiB: a runner that cannot cap disk
	// fails closed only for a size a policy wrote, and runs a soft one uncapped.
	// The JSON member keeps its old name, DiskMiBFilled, so a runner and a
	// control plane of different versions still agree on the bit.
	DiskMiBSoft bool          `json:"DiskMiBFilled"`
	GPU         types.GPUKind `json:",omitempty"` // the GPU to hand in (#2958); a driver that cannot gives none and refuses the create
	// LifetimeCap is how much longer the run may live, counted from the sandbox
	// create: the run's own lifetime cap (lifetime_cap_at) less now. Zero means the
	// run has no cap. The k8s substrate reads it as the run pods'
	// activeDeadlineSeconds and the quota scope that deadline selects; the macOS VM
	// create reads it as the longest its re-issued proxy CA lasts.
	LifetimeCap time.Duration
	// ProxyAzure says the run's proxy carries an Azure route gate, which raises the proxy's memory
	// (ProxyLimitsFor). Only FitChecker.CheckFit reads it, in-process; the sandbox create reads
	// ProxyConfig.AzureGates, so it never rides the runner wire.
	ProxyAzure bool `json:"-"`
	// ConfinementClass is the class whose RuntimeClass the agent pod runs under: the k8s fit judges the pod
	// with that class's scheduling and overhead. In-process only, like ProxyAzure; never on the runner wire.
	ConfinementClass types.ConfinementClass `json:"-"`
}

// AttachOptions configures an interactive attach; zero Cols/Rows let the driver pick a sane default (e.g. 80x24).
type AttachOptions struct {
	Cols uint16
	Rows uint16
	// Observer marks a client that only watches the shared tmux session. Its
	// tmux client is attached with the ignore-size flag (tmux >= 3.2), so it is
	// never counted when tmux sizes the shared window; on older tmux it is
	// seeded from the writer's live size instead (Cols/Rows).
	Observer bool
}

// Session is a live, bidirectional interactive PTY stream into a RUNNING sandbox, opened by Runner.Attach.
//
// SECURITY (invariant 3): runs INSIDE the existing sandbox, bounded by the
// same L0 confinement envelope as the agent; opens NO new network path.
// Attach grants a terminal, not a new egress route.
//
// Not safe for concurrent Read/Write from multiple goroutines on the same
// direction; Read and Write each in their own goroutine is supported.
type Session interface {
	Read(p []byte) (int, error)                          // io.EOF when the shell exits or closes
	Write(p []byte) (int, error)                         // sends keystrokes
	Resize(ctx context.Context, cols, rows uint16) error // new PTY window size
	// Close tears down ONLY the interactive exec stream — not the sandbox,
	// the agent process, or any sidecar.
	Close() error
}

// ErrExecStreamUnsupported is the sentinel a Runner/Substrate returns from
// ExecStream when unimplemented, so the conformance suite can skip cleanly.
var ErrExecStreamUnsupported = errors.New("runner: ExecStream not supported")

// ErrObserveUnsupported is Attach's answer for an observer when the sandbox has no shared terminal to
// watch (a Linux VM): a capability the sandbox lacks, so the console says so and does not retry.
var ErrObserveUnsupported = errors.New("runner: this sandbox does not support watching a terminal")

// ErrSandboxGone is what a Runner/Substrate wraps around an ExecStream failure
// whose cause is that the sandbox (the pod or container) no longer exists: a
// finishing run's sandbox is torn down a moment before its state flips, and an
// exec into it is not a fault of the read.
var ErrSandboxGone = errors.New("runner: the sandbox is gone")

// ErrRecordingChoiceUnknown is a recording runner's refusal to start an agent whose run's own
// recording choice it could not read back from the sandbox: guessing either way could record a run
// that chose not to be recorded, or skip a recording the run requires.
var ErrRecordingChoiceUnknown = errors.New("runner: recording_choice_unknown: the run's recording choice could not be read from its sandbox")

// ErrImageArch is a runner's refusal of an image its engine cannot run: the image is built for
// another CPU architecture and the engine does not emulate it. It crosses the wire as the
// image_arch code, so the org can tell it from a daemon fault.
var ErrImageArch = errors.New("runner: the image's architecture cannot run on this runner")

// ErrRelayIPFenced is a Kubernetes runner's refusal of a new run whose proxy pod reported an IP the
// runner still fences for a run whose termination is unknown. It crosses the wire as the
// relay_ip_fenced code, so the org ends the run with that reason rather than a daemon fault.
var ErrRelayIPFenced = errors.New("runner: relay_ip_fenced")

// ErrFolderPassBusy refuses a folder pass for a run whose last pass is still running. Retryable.
var ErrFolderPassBusy = errors.New("runner: a pass for this run is still running; try again")

// ExecSpec describes one exec launched via Runner.ExecStream: the argv to run,
// exec-scoped environment, and whether it runs under a PTY.
type ExecSpec struct {
	Argv []string
	Env  []string // additional exec-scoped environment, on top of the sandbox's own
	// TTY requests a pseudo-terminal, which MERGES stdout and stderr onto
	// ExecSession.Stdout — a binary protocol on stdout (SFTP, socat) would be
	// corrupted by interleaved stderr without one.
	TTY        bool
	Cols, Rows uint16 // initial PTY window size (TTY only); zero => implementation default
	// AgentDir, when set, says the exec reads and writes only under this folder of the agent's. Kubernetes refuses it
	// before the agent's own container exists when the folder is on no volume that container will mount
	// (ErrAgentDirNotMounted), and runs it in the pod's main container once that container has ended
	// (ErrAgentDirUnshared when the folder is on no volume the two share); other substrates ignore it.
	AgentDir string `json:",omitempty"`
	// NoStdin says the caller sends no input. Kubernetes then starts the exec with no stdin at all, so no stdin close
	// reaches the node: under Kata a stdin close ends the exec's output after the reads already waiting. ExecSession.Stdin
	// stays non-nil; its Close is harmless and a Write may fail. Ignored with TTY, and by other substrates.
	NoStdin bool `json:",omitempty"`
}

// ExecSession is a live, bidirectional stream into ONE exec started by Runner.ExecStream. A PLAIN STRUCT of
// streams/closures, deliberately NEVER an interface: a fake can construct a partial ExecSession by filling in fields
// directly. Resize, Wait, and Close take NO context: an implementation binds them to whatever context it created the
// exec with. Wait may still return the exec's own exit after that context ended, when the exec had already exited; a
// caller that must tell a cut from an exit checks its own context, not Wait's error.
type ExecSession struct {
	// Stdin writes to the exec's stdin. Close HALF-closes the write side only
	// — implementations MUST NOT tear down Stdout/Stderr when Stdin.Close is
	// called.
	Stdin io.WriteCloser
	// Stdout carries standard output; with ExecSpec.TTY=true it ALSO carries
	// stderr — see Stderr.
	Stdout io.Reader
	// Stderr carries standard error as a SEPARATE stream when TTY is false.
	// STREAMING CONTRACT: Stdout and Stderr are UNBUFFERED io.Pipes fed by one
	// demux goroutine off ONE connection — an undrained stderr byte blocks the
	// demux, Stdout, AND Wait. Callers MUST drain Stderr concurrently.
	Stderr io.Reader
	Resize func(cols, rows uint16) error // no-op returning nil with no TTY
	Wait   func() (int, error)
	Close  func() error // tears down ONLY this exec stream — never the sandbox, agent, or any sidecar
	// Abort stops this exec's input at once, with no I/O on any shared link: no byte written to Stdin
	// passes to the substrate after Abort returns, and it never waits on a blocked Stdin.Write or on
	// another stream. Nil: Close already does this.
	Abort func()
}

// Sandbox.GuestSensor values. GuestSensorUnsupported is the runner's own answer, for a runner or proxy image that
// cannot take the sensor; the others are what the guest agent reported.
const (
	GuestSensorReady       = "ready"
	GuestSensorAbsent      = "absent"
	GuestSensorFailed      = "failed"
	GuestSensorUnsupported = "unsupported"
)

// Sandbox is a handle to a created sandbox.
type Sandbox struct {
	Ref           string // container ID / pod name
	Driver        string
	EnforcedClass types.ConfinementClass // what the driver actually applied (>= requested or error)
	// Machine is the virtual hardware a VM sandbox was started with; nil for a container.
	Machine *types.VMMachine `json:",omitempty"`
	// SignIns is what a VM's guest made of its sign-in store (guestagent.SignInsMemory or
	// SignInsNone); empty for a container, or a guest or runner that predates the store.
	SignIns string `json:",omitempty"`
	// GuestSensor is what became of the in-guest kernel sensor (GuestSensorReady and its siblings); empty when
	// no token was sent. GuestSensorReason says why it is not ready. "unsupported" is the runner's own answer.
	GuestSensor       string `json:",omitempty"`
	GuestSensorReason string `json:",omitempty"`
	// KeychainTrust is what a macOS guest made of trusting this run's proxy CA in its System
	// keychain; nil when nothing was attempted (a container, a Linux guest, a run with no proxy CA,
	// or a guest or runner that predates it). Read it through Known.
	KeychainTrust *KeychainTrust `json:",omitempty"`
	// DesktopForcedViewOnly is what a macOS VM helper's running desktop filter reported in this boot
	// (macvm.RFBShim.DesktopForcedViewOnly), not an echo of SandboxSpec.DesktopViewOnly. False from
	// anything else, or a runner or helper that predates it.
	DesktopForcedViewOnly bool `json:",omitempty"`
	// KeptScrub and KeptBase are a kept create's boot scrub and cloned base; nil otherwise or from older runners.
	KeptScrub *KeptScrub `json:",omitempty"`
	KeptBase  *KeptBase  `json:",omitempty"`
	// ProxyConfigSHA256 is proxy.ConfigSHA256 of the exact bytes the driver handed this run's proxy,
	// which that proxy reports back once it loads them; empty from a driver or runner that predates it.
	ProxyConfigSHA256 string `json:",omitempty"`
	// ProxyAddr is the proxy address the agent is pinned to (its wardyn-proxy hosts entry); empty
	// from a driver or runner that predates it.
	ProxyAddr string `json:",omitempty"`
	// NoNetworkProxyOnly says, for a No network sandbox, whether it has the proxy layer only: "pod_enforced"
	// when its namespace's NetworkPolicy is proven enforced; otherwise why not ("netpol_not_enforced" and
	// "netpol_ambient_acknowledged", which only an override admits, or "netpol_not_proven").
	// Empty for any other run, and from a driver or runner that predates it.
	NoNetworkProxyOnly string        `json:",omitempty"`
	Where              *SandboxWhere `json:",omitempty"` // where it runs (sandbox_where.go); nil from other drivers and older runners
	GateUID            string        `json:",omitempty"` // the held agent pod's UID from the create; non-empty means the pod is held until ReleaseGate
	AdoptedPod         string        `json:",omitempty"` // an adopted run's pod name, which the platform's controller named; empty for any other run
	// WarmPool is what the start made of the warm pools (WarmPoolClaimed and its siblings); empty when the
	// driver keeps no pools, the run is not one a pool serves, or the driver or runner predates it.
	WarmPool string `json:",omitempty"`
}

// Sandbox.WarmPool values: a placeholder was claimed, the run fit a pool whose placeholders were none Ready or
// all taken first, or the run fit no pool.
const (
	WarmPoolClaimed = "claimed"
	WarmPoolNoReady = "no_ready"
	WarmPoolNoFit   = "no_fit"
)

// ErrRunnerOffline is the answer for a call to a registered runner whose link
// is down. It is transient: the caller retries or refuses, and never falls back
// to another substrate.
var ErrRunnerOffline = errors.New("runner: the runner is offline")

// ErrPendingOnRunner is the answer for a teardown that was queued as a pending
// action because the runner's link is down. It is not a failure: the action
// applies when the runner reconnects.
var ErrPendingOnRunner = errors.New("runner: the action is queued on the offline runner")

// ErrTeardownConfirming is the answer for a sandbox kill whose wait ran out while every remaining pod
// was already terminating. It is not a failure: nothing after the pods' wait has run (the network
// policies and the secret are still in place), and a retry of the kill completes the teardown once
// the pods are gone.
var ErrTeardownConfirming = errors.New("runner: the sandbox is stopping; its stop is not yet confirmed")

// ErrExecNeverStarted: a Runner's Wait returns this when it can prove the
// agent exec will NEVER reach a terminal state (e.g. ImagePullBackOff) —
// distinct from every other Wait error ("might still be running, retry").
var ErrExecNeverStarted = errors.New("runner: agent exec never started")

// Runner is the lifecycle contract. Implementations must be safe for
// concurrent use. Every method must be idempotent where the verb implies it
// (Stop/Kill on a gone sandbox return nil).
type Runner interface {
	Name() string
	Capabilities(ctx context.Context) (Capabilities, error)
	CreateSandbox(ctx context.Context, spec SandboxSpec) (Sandbox, error) // L0 confinement: no default route, egress only via the proxy
	// Exec starts the agent process; returns once started, not finished.
	// Persist agentExecID for restart-safe liveness via AgentStatus.
	Exec(ctx context.Context, ref string, argv []string) (agentExecID string, err error)
	Wait(ctx context.Context, ref string) (exitCode int, err error) // blocks until Exec's process exits; valid only after Exec on the same ref
	// Attach opens a NEW interactive shell, SEPARATE from the agent process.
	// Bounded by the SAME L0 egress envelope (invariant 3); callers MUST
	// record the human principal (invariant 4).
	Attach(ctx context.Context, ref string, opts AttachOptions) (Session, error)
	// ExecStream launches spec.Argv as a fresh, streamable exec. UNLIKE Exec,
	// MUST be repeatable against the SAME ref. SECURITY: opens no new network
	// path (invariant 3); callers MUST record the human principal (invariant 4).
	ExecStream(ctx context.Context, ref string, spec ExecSpec) (*ExecSession, error)
	Status(ctx context.Context, ref string) (Status, error)
	AgentStatus(ctx context.Context, ref, agentExecID string) (Status, error) // restart-safe; falls back to Status when agentExecID is ""
	StopSandbox(ctx context.Context, ref string) error                        // graceful path (lifecycle auto-stop)
	// KillSandbox is the kill-switch path: immediate teardown. The control
	// plane cascades identity + credential revocation around this call.
	KillSandbox(ctx context.Context, ref string) error
}

// SandboxEnder is an OPTIONAL Runner capability: stop a sandbox and KEEP it.
// EndSandbox stops the agent without removing it, so files survive, and stops
// the proxy sidecar so nothing the agent could restart has a network path.
// Idempotent. A substrate that cannot keep a stopped sandbox (Kubernetes:
// stopping a pod deletes it) returns ErrEndUnsupported through its router.
type SandboxEnder interface {
	EndSandbox(ctx context.Context, ref string) error
}

// KindCoverer is an OPTIONAL substrate capability: whether Status can enumerate a machine kind's
// sandboxes now. A kind it cannot (macOS VMs off in this runnerd) is unknown, never absent: the offline
// Manager reports such a run present and does not probe it (#3667). A substrate without it covers
// containers and Linux VMs only, the kinds whose Status answers from the engine's own record.
type KindCoverer interface {
	CoversKind(kind types.MachineKind) bool
}

// ErrEndUnsupported is EndSandbox's (and StopProxy's) answer from a router
// whose substrate for ref cannot keep a stopped (or lost) sandbox.
var ErrEndUnsupported = errors.New("runner: this substrate cannot keep an ended sandbox")

// DesktopDialer is an OPTIONAL Runner capability: open a byte stream to a VM sandbox's display, the
// RFB server QEMU keeps on a unix socket outside the guest, so the guest cannot tamper with it. The
// UI gateway relays it to the person's browser; nothing inside the sandbox is reached.
type DesktopDialer interface {
	DialDesktop(ctx context.Context, ref string) (io.ReadWriteCloser, error)
}

// AgentPauser is an OPTIONAL Runner capability: stop a VM sandbox's agent inside the guest and
// continue it, through the guest agent (SIGSTOP and SIGCONT of the agent's process group), while the
// guest and its desktop keep running. It is not Freezer, which would freeze the desktop too.
//
// gen is the run's pause generation (migration 0231): a guest agent that orders requests by it drops
// one out of order (guestagent.PauseFence), so a continue delivered after a later pause's stop does not
// run the agent. fenced says the request was ordered so; it is false from a runner or guest image that
// predates the generation, which signals each request as it arrives.
type AgentPauser interface {
	PauseAgent(ctx context.Context, ref string, gen int64) (fenced bool, err error)
	ResumeAgent(ctx context.Context, ref string, gen int64) (fenced bool, err error)
}

// ErrAgentPauseUnsupported is AgentPauser's answer for a sandbox whose agent it cannot pause (a
// container), or from a router or runner that cannot.
var ErrAgentPauseUnsupported = errors.New("runner: this sandbox's agent cannot be paused in place")

// ErrDesktopUnsupported is DialDesktop's answer for a sandbox with no desktop to open (a container),
// or from a router or runner that cannot open one.
var ErrDesktopUnsupported = errors.New("runner: this sandbox has no desktop to open")

// MacWindower is an OPTIONAL Runner capability: put an attended window (keyboard and pointer) on a macOS
// VM run's live screen. The window lives exactly as long as the MacWindow returned; the VM and the run
// are untouched either way. Refusals are the ErrMacWindow* of mac_window.go.
type MacWindower interface {
	OpenWindow(ctx context.Context, ref string, req MacWindowRequest) (MacWindow, error)
}

// MacWindowRequest is MacWindower's input: GrantID names the org's grant for this open, Title is the
// window's title (it names the run and the person).
type MacWindowRequest struct {
	GrantID string
	Title   string
}

// MacWindow is one open window. Ended is closed once the window is over, whoever ended it; Reason is
// then why, one of MacWindowEnd*, or "" when Close ended it. Close closes the window; it is safe to call
// more than once.
type MacWindow interface {
	Ended() <-chan struct{}
	Reason() string
	Close() error
}

// ProxyStopper is an OPTIONAL Runner capability: stop a sandbox's proxy
// sidecar and leave its agent running (a run lost to a control-plane outage).
// The stopped proxy is removed, not kept: the config lives in the run's
// stored config (#1176). Idempotent. A graceful stop that fails escalates to
// a kill; a proxy that survives both is an error, with the agent stopped too
// so no work runs while its egress is unconfirmed (#1060).
type ProxyStopper interface {
	StopProxy(ctx context.Context, ref string) error
}

// LabelRunnerID carries the id of the self-hosted runner that created a
// sandbox. The runner stamps it over any label the control plane supplied.
const LabelRunnerID = "wardyn.runner-id"

// RunnerSandboxProver is an OPTIONAL Runner capability for a self-hosted
// runner: prove that ref, which the runner holds no durable record of, names a
// sandbox Wardyn created for runnerID. A run whose local identity was lost can
// still be contained; an unrelated container on the same engine cannot be
// reached.
type RunnerSandboxProver interface {
	ProveRunnerSandbox(ctx context.Context, ref, runnerID string) error
}

// ErrNotRunnerSandbox is a RunnerSandboxProver's negative answer: ref is not a
// sandbox this runner created. Any other error means the substrate could not
// answer, so the caller retries rather than refusing for good.
var ErrNotRunnerSandbox = errors.New("runner: not a sandbox this runner created")

// Selftester is an OPTIONAL Runner capability: run a BYOI image's contract
// check (agent-run --selftest) in a runner's sandbox as an execution of its
// own, and return its exit code. It never becomes the sandbox's agent exec:
// its output and exit stay off the run, and it spends no task generation.
type Selftester interface {
	Selftest(ctx context.Context, ref string) (int, error)
}

// InputStager is an OPTIONAL Runner capability: stage a run's inputs into its sandbox before its task
// (stage_inputs.go). Only the orchestrator and the remote substrate implement it; any other substrate is staged
// by StageViaExecStream through its own ExecStream.
type InputStager interface {
	StageInputs(ctx context.Context, ref string, runID uuid.UUID, count int) (int, error)
}

// ErrSelftestUnsupported is Selftester's answer from a router whose substrate
// for ref has no selftest of its own.
var ErrSelftestUnsupported = errors.New("runner: this substrate has no BYOI selftest of its own")

// LocalAttacher is an OPTIONAL Runner capability: attach the person's CLI on the runner's own
// computer to a run, with the terminal bytes on that computer and only a copy sent to the org for
// recording. Nonce is the grant the CLI holds on the runner's local socket. A substrate that cannot
// refuses with ErrLocalAttachUnsupported before anything is sent.
type LocalAttacher interface {
	LocalAttach(ctx context.Context, ref string, req LocalAttachRequest) (LocalSession, error)
}

// LocalAttachRequest is LocalAttacher's input. Tee says the org records the run: the runner then sends
// every output chunk to the session's Read before it shows it, and the org acknowledges with AckTee.
type LocalAttachRequest struct {
	Nonce   string
	Options AttachOptions
	Tee     bool
}

// LocalSession is the org's end of a local attach: Read is the tee (the output the runner shows), and
// Close ends the session, which makes the runner end the PTY. It writes nothing to the terminal.
type LocalSession interface {
	Read(p []byte) (int, error)
	// SetObserver switches the session to observer or writer and returns once the runner has applied
	// it. A change the runner does not acknowledge before ctx ends has closed the session.
	SetObserver(ctx context.Context, observer bool, cols, rows uint16) error
	// AckTee tells the runner the org has recorded the first offset bytes Read returned. Without a tee
	// there is nothing to acknowledge and it errors.
	AckTee(ctx context.Context, offset int64) error
	Close() error
}

// ErrLocalAttachUnsupported is LocalAttacher's refusal from a substrate or runner that cannot attach
// locally (an older runner, or a router whose substrate has no local attach of its own).
var ErrLocalAttachUnsupported = errors.New("runner: this runner does not support local attach")

// SandboxStarter is an OPTIONAL Runner capability: start a kept sandbox's
// stopped agent again (revive after a reboot). Files survive; the main
// process re-runs from the start. Never starts the proxy itself: the caller
// replaces that first (ProxyReviver). Idempotent. Kubernetes (a stopped pod
// is gone) returns ErrReviveUnsupported.
type SandboxStarter interface {
	StartSandbox(ctx context.Context, ref string) error
}

// GateRelease names one held agent pod and the start whose enforced policy readback releases it.
type GateRelease struct {
	Ref              string `json:"ref"`
	PodUID           string `json:"pod_uid"`
	PolicyGeneration int    `json:"policy_generation"`
}

// GateReleaser is a substrate that can start an agent pod it created held (SandboxSpec.GateAgent).
//
// The control plane calls ReleaseGate only under the run's operation lock, after re-reading the run
// (STARTING, the same ref) and its proxy start (enforced, at PolicyGeneration) under that lock.
// ReleaseGate releases only the pod whose UID is PodUID, only while it is still held, with a patch that
// tests that identity and records PolicyGeneration in the pod in the same write. It does not wait for
// the containers. It returns nil once the release applied; that answer is about the pod, and may come
// after ctx's deadline or after the caller lost its lock, so the caller decides from its own lock and
// deadline whether the run may go on.
//
// An error wraps ErrGateNotReleased only when the release provably did not apply: this process created
// the pod, has not released it, has no earlier patch of its outstanding, and every patch it sent for
// this call was refused with a definite answer, or none was sent. Any other error means the outcome is
// unknown (no record of the pod here, a second release, an answer that did not arrive), and the caller
// treats the pod as possibly released. On any error after it finds the pod, ReleaseGate tears the
// sandbox down first, on a bound of its own (30 s) that the caller's cancellation does not cut. An
// uncertain patch can also spend up to 5 s on one follow-up read of the pod, on a bound of its own,
// before that teardown. So an error returns within its context's deadline plus up to 5 s plus 30 s.
//
// AwaitGatedStart waits for a released pod's containers to run and reports where it runs, or answers
// ErrGateGone when no pod released under rel is held here, when another pod holds its name, or when a
// teardown of it has begun in this process. In the process that created the pod, the pod's name and UID
// stay recorded until a teardown there completes or AwaitGatedStart reports the start. Until then, in
// server mode, every teardown there, overlapping ones and retries included, deletes the pod by name
// under that UID, deletes no other agent pod of the run, and keeps the run's NetworkPolicies until it,
// and every pod with the run's label, is gone. In runner mode a teardown reaches each pod by name and
// refuses one without the run's labels; it keeps the policies until both pods are proven stopped, but
// it does not promise to leave another agent pod alone.
//
// For a pod a platform created in a governed namespace (SandboxSpec.PodAdoption), the release removes only
// Wardyn's own scheduling gate, after the pod and the namespace have been checked again, and records nothing in the
// pod: the policy generation goes to the audit instead. A pod that no longer matches the run is refused with an
// *AdoptionRefusal beside ErrGateNotReleased.
type GateReleaser interface {
	ReleaseGate(ctx context.Context, rel GateRelease) error
	AwaitGatedStart(ctx context.Context, rel GateRelease, onWaiting func(detail string)) (*SandboxWhere, error)
}

// ErrGateHoldLost is carried beside ErrGateNotReleased by a release that sent no patch because the held pod
// was no longer held when it was read: its gate or hold annotation gone, or the pod bound, past Pending,
// scheduled, or with a container running or ended. The release did not apply, but the containers may have
// started before Wardyn checked it. It has no wire code: across a runner it reads as ErrGateNotReleased alone.
var ErrGateHoldLost = errors.New("the held sandbox was no longer held, so the containers may have started before Wardyn checked it")

// Freezer is an OPTIONAL Runner capability: pause and resume the AGENT
// container in place. FreezeSandbox pauses the agent process — memory, disk
// and any established TCP connection keep their state — and the daemon
// refuses a new exec until ThawSandbox resumes it. Both idempotent.
//
// The PROXY SIDECAR IS NEVER FROZEN — only the ref this is called with.
//
// A substrate with no pause primitive returns ErrFreezeUnsupported. Implementing
// this is NOT itself proof the pause is safe for every runtime the substrate
// carries: runsc/Kata pause is UNVERIFIED (Capabilities.Freeze[class] is
// false) though Docker implements Freezer. Callers MUST check that field.
type Freezer interface {
	FreezeSandbox(ctx context.Context, ref string) error
	ThawSandbox(ctx context.Context, ref string) error
}

// ErrFreezeUnsupported is Freezer's answer from a router that cannot pause ref.
var ErrFreezeUnsupported = errors.New("runner: this substrate cannot freeze a sandbox")

// SigninExecer is an OPTIONAL Runner capability desktop sign-ins need (issue
// #2972): an exec as a named uid, and a signal to the sandbox's main process
// sent from outside its pid namespace (the only way pid 1 can be stopped).
// Only the in-process Docker driver implements it. It is an interface, not an
// ExecSpec field, because an older remote runner would drop an unknown field
// and start the person's stack as the agent; a substrate without it refuses
// sign-ins with ErrSigninUnsupported.
type SigninExecer interface {
	ExecStreamAs(ctx context.Context, ref, user string, spec ExecSpec) (*ExecSession, error)
	SignalMain(ctx context.Context, ref, signal string) error
}

// SigninTargeter is a router's answer, before a create, to whether the
// substrate it would route class to implements SigninExecer. Dispatch sends
// the proxy's signin_listen key only to such a substrate: it runs this
// deployment's own proxy image, which knows the key, where an older proxy
// would refuse it and the run with it.
type SigninTargeter interface {
	SigninsFor(ctx context.Context, class types.ConfinementClass) bool
}

// ErrSigninUnsupported is SigninExecer's answer from a router whose substrate
// for ref cannot run a desktop sign-in.
var ErrSigninUnsupported = errors.New("runner: this substrate cannot run a desktop sign-in")

// Desktop sign-in constants, shared by the driver, dispatch and the API.
const (
	// SigninStorePath is the person's store inside the sandbox.
	SigninStorePath = "/run/wardyn/signin"
	// SigninStoreTmpfs is its mount: 256 MiB, the person's uid, 0700.
	SigninStoreTmpfs = "rw,nosuid,nodev,noexec,size=256m,uid=1001,gid=1001,mode=0700"
	// SigninPersonUser is the person's uid:gid in the desktop image.
	SigninPersonUser = "1001:1001"
	// SigninListenPort is the proxy's sign-in listener.
	SigninListenPort = 3129
)

// ActivitySampler is an OPTIONAL Runner capability: the CPU the agent of each
// sandbox is using, read from the substrate, never by running anything inside
// the sandbox. It is a workload-activity signal and nothing more: a ref with no
// reading is "no reading", neither idle nor gone, and it is never evidence
// that a runner is alive.
//
// SampleCPU returns each ref's agent CPU use in percent of one core. A ref
// missing from the result has no reading. ErrActivityUnavailable means the
// substrate cannot report CPU at all right now (a cluster with no metrics API,
// or one the runner's Role may not read); any other error is a failed read
// that says nothing about whether the signal exists. A nil refs asks only
// whether the signal exists, at the cost of one read.
//
// BatchSample reports that one call reads every sandbox at the cost of one
// read (Kubernetes: one PodMetrics list). When false each ref costs a read of
// its own, and the caller bounds how many it asks for.
type ActivitySampler interface {
	SampleCPU(ctx context.Context, refs []string) (map[string]float64, error)
	BatchSample() bool
}

// ErrActivityUnavailable is ActivitySampler's answer when the substrate has no
// CPU signal to give.
var ErrActivityUnavailable = errors.New("runner: this substrate cannot report sandbox CPU use")

// ErrUsageNotAnswered marks the part of a UsageSampler's answer for refs that were not read because the call was cut
// off (an interrupt or a deadline) after other refs of the same call had readings. It says nothing about whether the
// substrate can report, so it is never ErrActivityUnavailable; a caller that takes the readings that arrived drops it,
// and the refs are read next time. A call cut off with no reading at all is not this: it is an error of its own that
// wraps the context error.
var ErrUsageNotAnswered = errors.New("runner: a usage read was cut off before this ref was read")

// ImageChecker is an OPTIONAL Runner capability: a substrate whose local image
// cache can go stale (the docker driver) implements this so a stale cache can
// be detected and fallen through to a rebuild. A substrate that pulls fresh
// per launch (k8s) doesn't implement this — callers treat "doesn't implement"
// as unknown, so trust the cache (fail-open).
type ImageChecker interface {
	ImagePresent(ctx context.Context, ref string) (bool, error) // present in the substrate's local image store right now
}

// ImageDescriber is an OPTIONAL Runner capability: a substrate with a local image store (docker)
// says which image the store resolved ref to (registry digest, platform, and whether that digest
// is a multi-arch index when the store can tell). It reads the local store only, never a registry.
// An error means the store has no such image or cannot be read.
type ImageDescriber interface {
	DescribeImage(ctx context.Context, ref string) (string, error)
}

// ImageRemover is an OPTIONAL Runner capability: a substrate with a local image store (docker) implements this so a
// superseded workspace-built image can be reclaimed instead of leaking forever. Best-effort, same posture as
// ImageChecker; a substrate that pulls fresh per launch (k8s) doesn't implement this.
type ImageRemover interface {
	ImageRemove(ctx context.Context, ref string) error // a ref already absent is NOT an error
}

// Containment-pending kinds (a k8s runner, design K1 §3.1 Q2): StopProxy could not prove the proxy
// stopped, and the run's other pod is either proven stopped (agent_only) or also past its delete
// bound (pending_delete). Never plain containment: the run stays held until completion evidence.
const (
	ContainmentAgentOnly     = "agent_only"
	ContainmentPendingDelete = "pending_delete"
)

// ContainmentPendingError is StopProxy's typed answer while a k8s runner's proxy is not yet proven
// stopped and the run is held as containment pending. The manager counts the run as contained for
// READY only: it stamps no ProxyStoppedAt, writes no receipt, and keeps retrying each tick.
type ContainmentPendingError struct {
	Kind string
	// NameReused: a Node name the run used was seen on another machine; only the two-person "node
	// powered off" record releases it.
	NameReused bool
	// NoCausalAssociation: some pod of the run has no causal node UID, so an operator record needs
	// two humans whatever the org setting.
	NoCausalAssociation bool
	// Tuple is what an operator record must name to release the run.
	Tuple *NodeTuple
	Err   error
}

func (e *ContainmentPendingError) Error() string {
	return fmt.Sprintf("containment pending (%s): %v", e.Kind, e.Err)
}

func (e *ContainmentPendingError) Unwrap() error { return e.Err }

// NodeSample is one observation of the Node holding a name: its UID and the machine identity it
// published. InternalIP is carried for display and the tier-2 host check; it is never part of a
// reuse comparison.
type NodeSample struct {
	Name       string `json:"name"`
	UID        string `json:"uid"`
	MachineID  string `json:"machine_id"`
	SystemUUID string `json:"system_uuid"`
	InternalIP string `json:"internal_ip,omitempty"`
}

// NodeTuplePod is one pod's part of a NodeTuple.
type NodeTuplePod struct {
	Component string `json:"component"`
	UID       string `json:"uid"`
	NodeName  string `json:"node_name,omitempty"`
	// CausalUID is set only on a causal association; PostBind only when the after-list showed a
	// holder. An absent value is stored as absent, never filled in.
	CausalUID        string      `json:"causal_uid,omitempty"`
	PostBind         *NodeSample `json:"post_bind,omitempty"`
	BeforeHolderUID  string      `json:"before_holder_uid,omitempty"`
	ClosingHolderUID string      `json:"closing_holder_uid,omitempty"`
}

// NodeTuple binds an operator's node record to one run's recorded machine facts. The
// runner accepts a record only while its own record still equals the tuple both approvers saw.
type NodeTuple struct {
	RunID  uuid.UUID      `json:"run_id"`
	Pods   []NodeTuplePod `json:"pods"`
	Reuses []NodeSample   `json:"reuses,omitempty"`
}

// ProxyObservation is what the k8s runner's periodic pod list saw of one run's proxy pod.
type ProxyObservation string

const (
	ProxyRunning   ProxyObservation = "running"
	ProxyPending   ProxyObservation = "pending"
	ProxyFailed    ProxyObservation = "failed"
	ProxySucceeded ProxyObservation = "succeeded"
	ProxyNotFound  ProxyObservation = "not_found"
	// ProxyPendingPastStart is a proxy still Pending past the substrate's start timeout.
	ProxyPendingPastStart ProxyObservation = "pending_past_start"
)

// Exited reports an observation that is evidence the proxy will not serve again: a terminal phase or
// a missing pod (design K1 §6.2 P1). NotFound records the obligation but is never completion evidence.
func (o ProxyObservation) Exited() bool {
	return o == ProxyFailed || o == ProxySucceeded || o == ProxyNotFound
}

// ProxyObserver is an OPTIONAL capability of a substrate whose proxy self-lapses: one call lists
// every run's proxy pod (the k8s runner's 30 s pod list).
type ProxyObserver interface {
	ObserveProxies(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]ProxyObservation, error)
}
