// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Handshake payloads.
type (
	Hello struct {
		Versions     []int     `json:"versions"`
		Nonce        []byte    `json:"nonce"`
		ServerTime   time.Time `json:"server_time"`
		OrgURLSHA256 string    `json:"org_url_sha256"`
	}
	Auth struct {
		RunnerID string  `json:"runner_id"`
		Version  int     `json:"version"`
		Sig      []byte  `json:"sig"`
		Resume   *Resume `json:"resume,omitempty"`
		// StreamWindow is the per-stream window the runner offers to receive (StreamWindowLarge). Absent (an
		// older runner): the organisation keeps StreamWindow; an older organisation ignores the field.
		StreamWindow uint32 `json:"stream_window,omitempty"`
	}
	Resume struct {
		SessionID string `json:"session_id"`
		LastSeq   uint64 `json:"last_seq"`
	}
	AuthOK struct {
		SessionID    string        `json:"session_id"`
		Resumed      bool          `json:"resumed"`
		PingInterval time.Duration `json:"ping_interval"`
		// LastSeq is the org's received cursor; the runner replays after it.
		LastSeq uint64 `json:"last_seq"`
		// ProxyImage is the egress-proxy image the organisation runs for this runner's architecture, so
		// an upgraded organisation's image reaches the runner without a reinstall. Empty when the
		// organisation names none; an older runner ignores the field.
		ProxyImage string `json:"proxy_image,omitempty"`
		// LocalAttach says the organisation allows a person's CLI on the runner's own computer to attach
		// to a run over the runner's local socket. Absent (an older organisation) or false: the runner
		// opens no socket; an older runner ignores the field.
		LocalAttach bool `json:"local_attach,omitempty"`
		// LocalWindow says the organisation allows a window onto a Linux VM run over the local socket;
		// true only while its site switch is on. An older runner ignores it.
		LocalWindow bool `json:"local_window,omitempty"`
		// PerRunCPUMillis and PerRunMemoryMiB are the most CPU (milli-CPU) and memory (MiB) one run may
		// take on this runner, from the limits its owner or administrator declared (wardyn runner set), so
		// a runner can size what it builds for one run (a macOS VM). Re-sent on every connect; 0 or absent
		// (no limits declared, or an older organisation) means the runner sizes as it did before; an older
		// runner ignores them.
		PerRunCPUMillis int64 `json:"per_run_cpu_millis,omitempty"`
		PerRunMemoryMiB int64 `json:"per_run_memory_mib,omitempty"`
		// StreamWindow is the per-stream window both sides use on this connection: the runner's offer, at most
		// StreamWindowLarge. 0 or absent (an older organisation, or a runner that offered none) means
		// StreamWindow and ConnWindow; an older runner ignores the field.
		StreamWindow uint32 `json:"stream_window,omitempty"`
		// DeviceCert says the organisation has an MDM device CA set, so a Mac runner presents its MDM device
		// identities (EventDeviceCert). Re-sent on every connect; absent or false (no CA, or an older
		// organisation) means the runner reads no keychain; an older runner ignores it.
		DeviceCert bool `json:"device_cert,omitempty"`
		// SpoolVersion is the newest runner spool record version the organisation stores (runnerspool.RecordVersion).
		// Absent (an older organisation) reads as 1: the runner then sends it no record above version 1, holds
		// those it has, and grants no proxy call spans. Re-sent on every connect; an older runner ignores it.
		SpoolVersion int `json:"spool_version,omitempty"`
		// ExitReason says the organisation reads AgentExit.Reason. An organisation from before it refuses an
		// agent_exit event with a field it does not know, so a runner sends the reason only on a connection whose
		// AUTH_OK says this, and drops it from a stored receipt it replays to any other. Absent (an older
		// organisation) or false: no reason is sent. Re-sent on every connect; an older runner ignores it.
		ExitReason bool `json:"exit_reason,omitempty"`
	}
	// Reason is the payload of REVOKED and GOAWAY.
	Reason struct {
		Reason string `json:"reason"`
	}
)

// Call and Reply are the CALL and REPLY payloads. The frame's stream is the call's own id.
type Call struct {
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args,omitempty"`
}

type Reply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Event kinds, runner to org.
const (
	EventCaps          = "caps"
	EventPosture       = "posture"
	EventWaiting       = "waiting"
	EventAgentExit     = "agent_exit"
	EventActionResult  = "action_result"
	EventSpool         = "spool"
	EventResidentErase = "resident_erase"
	// EventWorkload carries a WorkloadReport: a WardynWorkload custom resource the runner saw
	// change, or the names a namespace still holds. Only a runner that lists workload namespaces
	// sends it.
	EventWorkload = "workload"
	// EventMacWindowUnexpected carries a MacWindowUnexpected: a window opened on a macOS VM run through
	// its helper's control socket, not through a mac_window call. Event.RunID is the run.
	EventMacWindowUnexpected = "mac_window_unexpected"
	// EventDeviceCert carries a DeviceCertReport: the MDM device certificates a Mac presents, each with a
	// signature by its key over a message that names this runner's key. Only a Mac runner sends it.
	EventDeviceCert = "device_cert"
)

// EventKinds is the closed list.
var EventKinds = []string{EventCaps, EventPosture, EventWaiting, EventAgentExit, EventActionResult, EventSpool, EventResidentErase, EventWorkload, EventMacWindowUnexpected, EventDeviceCert}

// Event is the EVENT payload. Call, when non-zero, names the in-flight CALL the
// event belongs to (a waiting report), so the org can deliver it on that
// caller's goroutine before the REPLY.
type Event struct {
	Kind  string          `json:"kind"`
	Call  uint32          `json:"call,omitempty"`
	RunID *uuid.UUID      `json:"run_id,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// Validate refuses a kind outside the closed list.
func (e Event) Validate() error {
	for _, k := range EventKinds {
		if k == e.Kind {
			return nil
		}
	}
	return fmt.Errorf("%w: unknown event kind %q", ErrBadFrame, e.Kind)
}

// Caps is the `caps` event: the runner's Docker ClassSupport plus its capacity.
// All of it is runner_asserted.
type Caps struct {
	Support substrate.ClassSupport `json:"support"`
	placement.Capacity
	AllowedRoots []string `json:"allowed_roots,omitempty"`
	// LocalModelPorts are the laptop local model ports the person allows on this runner
	// (--local-model-port): a run whose model server is on another port is refused before it is sent.
	LocalModelPorts []uint16 `json:"local_model_ports,omitempty"`
	Version         string   `json:"version"`
	// MachineName is the host's own name (os.Hostname), stored as the runner's machine_name.
	MachineName string `json:"machine_name,omitempty"`
	// Arch is the Docker engine's CPU architecture ("amd64" or "arm64"), stored as the runner's arch;
	// omitted when the engine could not be asked.
	Arch string `json:"arch,omitempty"`
	// BYOISelftest says the runner serves MethodSelftest; absent (an older
	// runner) refuses a BYOI task run rather than skip its check.
	BYOISelftest bool `json:"byoi_selftest,omitempty"`
	// StageInputs says the runner serves MethodStageInputs and mounts SandboxSpec.InputBytes as a memory volume
	// (0.11 on). Absent (an older runner), the org places no run with inputs on it and refuses one named for it.
	StageInputs bool `json:"stage_inputs,omitempty"`
	// Retire says the runner settles a retire_run receipt that carries
	// no_output (0.9.3 on). The org queues retire_run only to a runner that
	// says so; an older runner keeps every run's output, as before.
	Retire bool `json:"retire,omitempty"`
	// Resident says the runner holds runner_resident credentials: it serves
	// deliver_resident and fills a ResidentMints placeholder (0.9.3 on). The org
	// reads and sends a resident value only for a runner that says so; an older
	// runner's run with one is refused before any value is read.
	Resident bool `json:"resident,omitempty"`
	// ViaOrgADO says the runner's proxy forwards Azure DevOps git (/wardyn/git/) to the organisation for a via_org
	// grant (0.10.1 on). The organisation dispatches a via_org Azure DevOps token only to a runner that says so.
	ViaOrgADO bool `json:"via_org_ado,omitempty"`
	// EndsUnkept says the runner's substrate cannot keep an ended sandbox
	// (it is no runner.SandboxEnder: Kubernetes deletes a stopped pod). Absent
	// (a runner older than 0.9.4) reads as keeps, as before.
	EndsUnkept bool `json:"ends_unkept,omitempty"`
	// Folders says the runner serves list_folders and sync_folder: a folder-only
	// runner (0.10 on). Absent (an older runner) reads as none, so a person sees
	// "no runner on your computer" rather than a refused call.
	Folders bool `json:"folders,omitempty"`
	// FolderPassOnce says the runner runs at most one folder pass per run at a time and refuses a second
	// with folder_pass_busy (0.10 on). Absent (an older runner), the org starts a pass only once the last
	// one it started is settled.
	FolderPassOnce bool `json:"folder_pass_once,omitempty"`
	// ProxyFence says the runner serves fence_proxy (it cuts the agent off its networks) and honours a policy
	// generation on replace_proxy, stop_proxy and end (0.10 on). Absent (an older runner), the org sends it
	// no proxy replace and no generation.
	ProxyFence bool `json:"proxy_fence,omitempty"`
	// ProxyNarrow says the runner serves narrow_proxy: its substrate narrows a sandbox's proxy in place
	// (runner.ProxyNarrower; a Kubernetes runner, 0.10.1 on). Absent, a live egress edit takes the revive path.
	ProxyNarrow bool `json:"proxy_narrow,omitempty"`
	// MoveState says the runner serves move_export, move_import and move_unbound. Absent (an older runner),
	// the org moves no run from it or to it.
	MoveState bool `json:"move_state,omitempty"`
	// MoveImportPresent says the runner's substrate reads an imported, unstarted sandbox as present
	// (runner.MoveImportPresenter), so a run moved to it is never read as gone before it starts. Absent, the
	// org moves no run to it.
	MoveImportPresent bool `json:"move_import_present,omitempty"`
	// LocalAttach says the runner serves MethodLocalAttach, MethodLocalAttachMode and
	// MethodLocalAttachTeeAck. The org sends them only to a runner that says so; an older runner
	// reads as absent and the org refuses a local attach before any call.
	LocalAttach bool `json:"local_attach,omitempty"`
	// LocalWindow says the runner serves MethodLocalWindow: it shows a Linux VM run's display to a CLI
	// on its local socket. The org sends it only to a runner that says so.
	LocalWindow bool `json:"local_window,omitempty"`
	// BoundFolders says the runner binds a member's workspace folder bound to it (runner.Mount.BoundRunner):
	// it binds such a folder only when it is bound to this runner, holds it to its owner's --drive-root,
	// and binds a writable one only under a writable ceiling. The org places a run with such a folder only
	// on a runner that says so; an older runner reads as absent and the org refuses.
	BoundFolders bool `json:"bound_folders,omitempty"`
	// LinuxVM says the runner starts Linux VM sandboxes (create_vm) and names the virtual machine it
	// gives them. Present only when its operator turned VMs on and its start-up probe passed; an older
	// runner never sends it, and the org asks no runner without it for a VM.
	LinuxVM *VMCaps `json:"linux_vm,omitempty"`
	// WindowsVM says the runner starts Windows VM sandboxes (create_vm with machine_kind windows_vm), and
	// opens their display when Desktop is set. Present only when its operator turned them on beside
	// Linux VMs and its start-up probe passed; an older runner never sends it, and the org asks no
	// runner without it for a Windows VM. An older org ignores it.
	WindowsVM *VMCaps `json:"windows_vm,omitempty"`
	// MacOSVM says the runner starts macOS VM sandboxes (create_vm with machine_kind macos_vm) and what
	// its Mac can serve now. Present only when its operator turned them on and the Mac passed its probe;
	// it is resent when it changes, as Relay is. An older runner never sends it and the org never sends
	// such a runner a macOS VM; an older org ignores it.
	MacOSVM *MacVMCaps `json:"macos_vm,omitempty"`
	// OfflineSummary is why the runner could not connect (or start) since its last session, sent once
	// on the first connect after; Relay is a Docker runner's latest run relay check, sent again when it
	// changes. Both 0.10 on; an older organisation ignores them, and an older runner sends neither.
	OfflineSummary *types.RunnerOfflineSummary `json:"offline_summary,omitempty"`
	Relay          *types.RunnerRelayStatus    `json:"relay,omitempty"`
	// ProxySettings names the run proxy settings (ProxySetting*) the runner carries through to its
	// proxy (0.10 on). An older runner rebuilds the proxy config without them, so the org refuses a
	// create that sets one the runner does not name; absent reads as none.
	ProxySettings []string `json:"proxy_settings,omitempty"`
	// TraceProxyImage is the proxy image the runner proved trace on, sent with trace in ProxySettings (0.11.0-rc.12 on);
	// a traced create names it back (runner.SandboxSpec.TraceProxyImage). Without it a runner carries no trace (Carries).
	TraceProxyImage string `json:"trace_proxy_image,omitempty"`
	// RunsNamespaces are the Kubernetes namespaces a k8s runner places run pods in, the first being
	// its default. The org sends a create naming a namespace only to a runner that lists it, and a
	// pool member pinned to a namespace is eligible only on such a runner. Absent (an older runner,
	// or a runner on another substrate) says nothing: the runner serves its one namespace as before.
	RunsNamespaces []string `json:"runs_namespaces,omitempty"`
	// Drives says a Kubernetes runner mounts a drive an administrator keeps on it: a pre-provisioned claim in one of
	// its runs namespaces (0.11 on, its operator's drives.enabled). Absent (an older runner, or drives off), the org
	// sends it no such drive.
	Drives bool `json:"drives,omitempty"`
	// Snapshots says the runner snapshots and forks its Linux VM sandboxes (the snapshot calls, and a
	// create_vm whose spec names a snapshot). An older runner never sends it, and the org sends such a
	// runner neither: it would drop the spec's snapshot and boot a plain VM.
	Snapshots bool `json:"snapshots,omitempty"`
	// SpoolVersion is the newest spool record version this runner writes and replays. Absent (an older runner) reads
	// as 1: the organisation then never asks its proxies for call records (trace.spool_calls).
	SpoolVersion int `json:"spool_version,omitempty"`
}

// The run proxy settings a runner names in Caps.ProxySettings, each its proxy.Config key.
const (
	ProxySettingAWSSigV4        = "aws_sigv4"
	ProxySettingScrubResponses  = "scrub_responses"
	ProxySettingVM              = "vm"
	ProxySettingPortRule        = "port_rule"
	ProxySettingLocalModels     = "local_models"
	ProxySettingKubeAPI         = "kube_api"
	ProxySettingCanonicalRepos  = "canonical_push_repos"
	ProxySettingGatewayIdentity = "gateway_identity"
	ProxySettingGitPushWithheld = "git_push_withheld"
	ProxySettingForgeHosts      = "forge_hosts"
	ProxySettingAllowedModels   = "allowed_models"
	// ProxySettingLLMHeaders is llm_headers: the headers a provider's gateway is given. Dropped, the gateway
	// gets the request without them and may route it where its admin did not choose.
	ProxySettingLLMHeaders = "llm_headers"
	// ProxySettingLLMSecretHeaders is llm_secret_headers: a gateway's secret-backed headers. Dropped, the gateway
	// gets the call without the second credential it requires.
	ProxySettingLLMSecretHeaders = "llm_secret_headers"
	// ProxySettingAWSSigV4Gateways is aws_sigv4.gateways, a field inside aws_sigv4: a runner that
	// predates it decodes the grant without it, and its proxy then sends the gateway calls unsigned
	// for AWS, so such a runner is refused a run that carries one.
	ProxySettingAWSSigV4Gateways = "aws_sigv4_gateways"
	ProxySettingMCPApproveEach   = "mcp_approve_each"
	// ProxySettingMCPSendOnce is mcp_approve_each.send_once, a field inside mcp_approve_each: a runner
	// that predates it decodes the marker without it, and its proxy then gives no call a key made from
	// the call, so a retry in a new run of the same correlation ID is asked about and sent again. Such
	// a runner is refused a run that sets it.
	ProxySettingMCPSendOnce = "mcp_send_once"
	// ProxySettingNoNetwork is no_network. Dropped, the run's proxy would serve the doors its allowlist
	// does not key, so such a runner is refused the run.
	ProxySettingNoNetwork = "no_network"
	// ProxySettingRefuseIPLiterals is policy.refuse_ip_literals, a field inside policy: a runner that
	// predates it decodes the policy without it, and its proxy then allows a literal under allow-all,
	// so such a runner is refused a run that sets it under allow_all_egress, the only place it acts.
	ProxySettingRefuseIPLiterals = "refuse_ip_literals"
	// ProxySettingHostRules is policy.host_rules, a field inside policy: a runner that predates it
	// decodes the policy without it, and its proxy then forwards what the rules deny with no row, so
	// such a runner is refused a run that has rules.
	ProxySettingHostRules = "host_rules"
	// ProxySettingToolArgRules is policy.tool_arg_rules, a field inside policy: a runner that predates it
	// decodes the policy without it, and its proxy then sends an MCP call the rules refuse, so such a runner
	// is refused a run that has rules.
	ProxySettingToolArgRules = "tool_arg_rules"
	// ProxySettingPushHoldRemovals is push_hold_removals. Dropped, the run's proxy would forward a push
	// that removes a review path, so such a runner is refused a run that sets it.
	ProxySettingPushHoldRemovals = "push_hold_removals"
	// ProxySettingOutage is outage, the run's outage terms (#4082). Dropped, the run's proxy keeps the default
	// terms, a longer allowance than the policy set or not strict, so such a runner is refused a run whose allowance
	// is not the default one or whose terms are strict. Any other run writes no key and is not refused, one that
	// only ends unattended runs included: that choice is the control plane's alone.
	ProxySettingOutage = "outage"
	// ProxySettingEgressCandidate is egress_candidate, the unit's candidate allowlist. Dropped, the run's proxy
	// labels no allowed request, and the unit's Walls counts miss the run unseen, so such a runner is refused a run
	// whose unit has one.
	ProxySettingEgressCandidate = "egress_candidate"
	// ProxySettingProviderModels is provider_models, the models each of the run's providers lists. Dropped, the
	// run's proxy would forward a model call naming any model, so such a runner is refused a run that has one.
	ProxySettingProviderModels = "provider_models"
	// ProxySettingInjectionPathPrefixes is injection[].path_prefixes, a field inside injection: a runner that
	// predates it decodes the rule without it, and its proxy then adds the credential on every path of a host
	// it terminates TLS for, so such a runner is refused a run whose rule narrows its credential to paths.
	ProxySettingInjectionPathPrefixes = "injection_path_prefixes"
	// ProxySettingInferencePaths is inference_paths, the model routes each of the run's providers declares.
	// Dropped, the run's proxy would not meter the declared routes, so such a runner is refused a run that has one.
	ProxySettingInferencePaths = "inference_paths"
	// ProxySettingProviderDeployments is provider_deployments, each provider's deployment map and routes. Dropped,
	// the run's proxy reads a deployment id as a model name on a known route, and the run's allowed_models never
	// sees the model the deployment serves, so such a runner is refused a run that has one.
	ProxySettingProviderDeployments = "provider_deployments"
	// ProxySettingInjectionAliasHosts is injection[].alias_hosts, a field inside injection: a runner that predates
	// it decodes the rule without it, and its proxy then refuses the rule's port without path prefixes, or, with
	// prefixes, gives the provider's other host names no credential and no gateway header strip, so such a runner
	// is refused a run whose rule lists alias hosts.
	ProxySettingInjectionAliasHosts = "injection_alias_hosts"
	// ProxySettingAliasOrigins is alias_origins, each provider alias host's gateway. Dropped, a provider's alias is
	// an ordinary host once its grant is withheld, outside the model limits its gateway is held to, so such a
	// runner is refused a run that has one.
	ProxySettingAliasOrigins = "alias_origins"
	// ProxySettingRunInputs is run_inputs: the run's proxy serves its inputs' brokered route. Dropped, an older
	// runner's proxy has no such route and the run would start without its inputs, so such a runner is refused
	// a run that has inputs.
	ProxySettingRunInputs = "run_inputs"
	// ProxySettingTrace is trace, a traced run's trace context. Dropped by an older runner, the run's proxy stamps no
	// trace context and writes no span id, and the run's trace silently misses the run's calls. A runner names it only
	// when its run proxies' image knows the key: a proxy image older than the key refuses the whole config.
	ProxySettingTrace = "trace"
	// ProxySettingADOCLITenant is ado_grant.cli_tenant_id, a field inside ado_grant: a runner that predates it
	// decodes the grant without it, and its proxy has no Entra door for the Azure CLI's cached sign-in. A runner
	// names it only when its run proxies' image knows the key, by trace's rule, and its driver re-checks the image
	// it starts; the org signs the CLI in only on a runner that names it, and refuses a create that sets it on one
	// that does not.
	ProxySettingADOCLITenant = "ado_cli_tenant"
	// ProxySettingTLSPostQuantum is tls_post_quantum, the organisation's egress.tls.post_quantum: require. Dropped by
	// an older runner, the run's proxy would forward to classical and unobservable origins, so such a runner is
	// refused the run. A runner names it only when its run proxies' image knows the key, by trace's rule.
	ProxySettingTLSPostQuantum = "tls_post_quantum"
	// ProxySettingGitReadRefs is git_read_refs, the ref-scoped repositories of the run's GitHub git route. Dropped, a
	// ref-scoped repository would be fetched unscoped, so such a runner is refused the run. An older proxy image
	// refuses the config at start.
	ProxySettingGitReadRefs = "git_read_refs"
	// ProxySettingMCPToolPins is mcp_servers[].tool_pins, a field inside a top-level one: a run whose MCP servers
	// carry tool pins. Dropped by an older runner, its proxy pins nothing, so such a runner is refused the run.
	ProxySettingMCPToolPins = "mcp_tool_pins"
	// ProxySettingModelBudget is model_budget, the run's model token and request-rate budget. Dropped, an older
	// proxy sends model calls past the run's budget, so such a runner is refused the run.
	ProxySettingModelBudget = "model_budget"
)

// ProxySettingLocalModelRelay is no proxy.Config field: a Docker runner names it when it relays a
// laptop local model (LocalModelSettings.AllowOnLaptopRunners) from its own computer to its run's proxy.
// The org refuses such a create on a runner that does not name it (LocalModelRelayNeeded); it is not in
// ProxySettings, which every runner substrate carries.
const ProxySettingLocalModelRelay = "local_model_relay"

// LocalModelRelayNeeded reports whether pc has a laptop local model, which only a runner naming
// ProxySettingLocalModelRelay serves.
func LocalModelRelayNeeded(pc runner.ProxyConfig) bool {
	for _, s := range pc.LocalModels {
		if s.AllowOnLaptopRunners {
			return true
		}
	}
	return false
}

// VMCaps is the machine a runner's Linux VM sandboxes get: the versioned machine type, the named CPU
// model and the QEMU version its probe measured. Virtiofs says its probe found virtiofsd, so a VM
// can share a run's folder mounts; a runner without it (or older than the flag) takes no VM run that
// carries one.
type VMCaps struct {
	MachineType string `json:"machine_type"`
	CPUModel    string `json:"cpu_model"`
	QEMUVersion string `json:"qemu_version"`
	Virtiofs    bool   `json:"virtiofs,omitempty"`
	// Desktop says the runner opens a VM's display (dial_desktop). A runner without it is never asked.
	Desktop bool `json:"desktop,omitempty"`
	// SignIns says the runner hands each VM its sign-in store and pauses its agent (pause_agent,
	// resume_agent) (#2972). A runner without it is never asked.
	SignIns bool `json:"sign_ins,omitempty"`
	// Drives says the runner shares a drive bound to it into a VM, by virtiofs (#3846). A runner
	// without it (older, or a Kubernetes one) takes no VM run that carries a drive.
	Drives bool `json:"drives,omitempty"`
	// GuestSensor says the runner checks its proxy image, hands each Linux VM its guest-sensor token and reports what the guest made of it.
	GuestSensor bool `json:"guest_sensor,omitempty"`
}

// MacVMCaps is what a Mac runner's macOS VM sandboxes can be given right now. The org reads it through
// one function (macOSVMOffer), so no surface keeps a readiness story of its own.
type MacVMCaps struct {
	// Max is this runner's allowance: its own live macOS VM runs plus the host's free headroom, the
	// smallest of the licence cap (2) left, the VMs at the per-run limit that fit the memory budget and
	// those that fit the disk reservation. Other logins' VMs, prepare and a leaked slot are already
	// out of the headroom. The org compares it with the runner's own live count (placement refuses at
	// live >= Max); the host ledger, not Max, is the authority at admission.
	Max int `json:"max"`
	// MinCPUs and MinMemoryMiB are the base image's minimum guest size; 0 when it has not said.
	MinCPUs      int `json:"min_cpus,omitempty"`
	MinMemoryMiB int `json:"min_memory_mib,omitempty"`
	// Harnesses are the harness ids the base can serve now.
	Harnesses []string `json:"harnesses,omitempty"`
	// Desktop is MacVMDesktop*: whether the guest's screen can be controlled, only watched, or neither.
	Desktop string `json:"desktop,omitempty"`
	// SignIns says the runner keeps a macOS desktop's sign-ins and pauses its agent (pause_agent,
	// resume_agent). A runner without it is never asked.
	SignIns bool `json:"sign_ins,omitempty"`
	// Folders says the runner shares a run's folders into its macOS VM. A runner without it is never
	// sent a macOS VM run with a mount.
	Folders bool `json:"folders,omitempty"`
	// Drives says the runner carries a run's admin and team drives (a host folder as a second place)
	// into its macOS VM as shared folders. A runner without it is never sent a macOS VM run with a drive.
	Drives bool      `json:"drives,omitempty"`
	Base   MacVMBase `json:"base"`
	// DiskDrives says the runner keeps a person's disk drives and kept work folders as disk images on
	// this Mac, attaches them to its macOS VM, and deletes them (reclaim_drive). A runner without it is
	// never sent a macOS VM run with one.
	DiskDrives bool `json:"disk_drives,omitempty"`
	// PriorSessions is how many sessions this runner process had completed with an organisation (AUTH_OK received)
	// before the one these caps are sent on, counted from the process's start. 0 on a fresh session says the process
	// is new: no earlier process's delete can still be running on this Mac. Absent from a runner that does not
	// count, and never taken as evidence.
	PriorSessions *int `json:"prior_sessions,omitempty"`
	// Window says the runner serves mac_window: it opens an attended window onto a macOS VM run it holds.
	// A runner without it (older) is never sent the call.
	Window bool `json:"window,omitempty"`
	// KeptMachines says the runner keeps a person's kept machines (SandboxSpec.KeptMachine) and deletes
	// them (kept_machine). A runner without it is never sent a macOS VM run with one.
	KeptMachines bool `json:"kept_machines,omitempty"`
	// KeptConditionalDelete says the runner executes kept_machine's delete_expired op, which rechecks the
	// machine's own deadline under its lock. The organisation starts no expiry-driven delete on a runner
	// that does not say so; such a Mac still removes its own expired machines in its sweep.
	KeptConditionalDelete bool `json:"kept_conditional_delete,omitempty"`
	// Kept is the Mac's kept machines and the disk they may take; nil when the runner keeps none or has
	// not counted yet.
	Kept *MacVMKept `json:"kept,omitempty"`
	// Bases are the Mac's other bases, each derived from Base (Standard, MAC-B04) with its operator's own
	// install list, in name order; absent when it has none. A run names one in its create's macos_base.
	Bases []MacVMDerivedBase `json:"bases,omitempty"`
	// Refusal is, in words, why the runner offers no macOS VM; empty when it offers them.
	Refusal string `json:"refusal,omitempty"`
	// Reason is why the runner offers no macOS VM, or can't start or prepare one now: MacVMReason*, the
	// first that holds in the const order. Refusal keeps its words for placement.
	Reason string `json:"reason,omitempty"`
	// NoSession: the runner is not in a GUI login session, where Apple's framework runs. A boolean,
	// nothing else.
	NoSession bool `json:"no_session,omitempty"`
	// HostOSVersion is this Mac's macOS, e.g. "26.4"; with Reason host_os_too_old only.
	HostOSVersion string `json:"host_os_version,omitempty"`
	// HostReason is MacVMHost*; with Reason host_unsupported only.
	HostReason string `json:"host_reason,omitempty"`
	// FreeGB and NeedGB are whole GiB: free disk (disk_short), or free and needed memory (low_memory).
	// Absent is 0.
	FreeGB int `json:"free_gb,omitempty"`
	NeedGB int `json:"need_gb,omitempty"`
}

// MacVMKept is a Mac's kept machines. LimitBytes is the operator's limit for them all, WorstBytes what
// they could grow to, AllocatedBytes what they take now.
type MacVMKept struct {
	LimitBytes     int64              `json:"limit_bytes"`
	WorstBytes     int64              `json:"worst_bytes"`
	AllocatedBytes int64              `json:"allocated_bytes"`
	Machines       []MacVMKeptMachine `json:"machines,omitempty"`
}

// MacVMKeptMachine is one kept machine on the Mac, by the id the org gave it.
type MacVMKeptMachine struct {
	ID        string    `json:"id"`
	Bytes     int64     `json:"bytes"`
	InUse     bool      `json:"in_use,omitempty"`
	Scrubbed  bool      `json:"scrubbed,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// RunID is the run booted from the machine now, the one whose helper holds its lock; empty when it is
	// not in use. The org releases a machine only from the run it names, so an older snapshot cannot
	// release a newer run's hold.
	RunID string `json:"run_id,omitempty"`
	// StopRunID is the run whose stop wrote this machine's current deadline and scrub state, from the
	// Mac's own record. Absent from a runner that does not record it: such a report is unversioned, and
	// never settles a newer use.
	StopRunID string `json:"stop_run_id,omitempty"`
}

// ObservesStopOf reports whether this idle report was produced by the stop of run: only then does it say
// what that run left behind. A report of an older stop, or an unversioned one, is a view of a use that
// may since have been replaced, and settles nothing.
func (k MacVMKeptMachine) ObservesStopOf(run string) bool {
	return !k.InUse && run != "" && k.StopRunID == run
}

// MacVMCaps.Reason values, in priority order. An unknown value is a newer runner's, and decodes as itself.
const (
	MacVMReasonLedgerDamaged      = "ledger_damaged"
	MacVMReasonNoHelper           = "no_helper"
	MacVMReasonHostOSTooOld       = "host_os_too_old"
	MacVMReasonHostUnsupported    = "host_unsupported"
	MacVMReasonMemoryBelowMinimum = "memory_below_minimum"
	MacVMReasonCPUBelowMinimum    = "cpu_below_minimum"
	MacVMReasonDiskShort          = "disk_short"
	MacVMReasonSlotLeaked         = "slot_leaked"
	MacVMReasonLowMemory          = "low_memory"
	MacVMReasonTooHot             = "too_hot"
)

// MacVMCaps.HostReason values.
const (
	MacVMHostNoVirtualization = "no_virtualization"
	MacVMHostNoProvisioning   = "no_provisioning"
	MacVMHostHelperBuild      = "helper_build"
)

// MacVMCaps.Desktop values.
const (
	MacVMDesktopControl = "control"
	MacVMDesktopObserve = "observe"
	MacVMDesktopNone    = "none"
)

// MacVMBase is the Mac's one base image: State is MacVMBase*, GuestOS the build it holds, Progress the
// percent done while it prepares, Error the last failure. Error is the one free text: this login's home
// is in it as "~", and with a Failure it holds the cause only.
type MacVMBase struct {
	State    string `json:"state"`
	GuestOS  string `json:"guest_os,omitempty"`
	Progress int    `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
	// Step is MacVMStep*; state preparing or failed only.
	Step string `json:"step,omitempty"`
	// StepPercent is 0-100 within Step; download and install only. Absent is 0.
	StepPercent int `json:"step_percent,omitempty"`
	// Wait is MacVMWait*; state preparing only.
	Wait string `json:"wait,omitempty"`
	// Failure is MacVMFailure*: download, install or no_desktop with state failed, tools with state ready,
	// format with state update_needed.
	Failure string `json:"failure,omitempty"`
	// DownloadBytes is the restore image's size, once this prepare knows it.
	DownloadBytes int64 `json:"download_bytes,omitempty"`
	// ImageVersion is its macOS, e.g. "27.0.1": digits and dots only (^\d+(\.\d+){0,2}$), or absent.
	ImageVersion string `json:"image_version,omitempty"`
	// BytesPerSec is the download rate; Step download with no Wait only.
	BytesPerSec int64 `json:"bytes_per_sec,omitempty"`
	// Customisation is the operator's install list as the base holds it (macos_vm_base_file), in list
	// order; state ready only.
	Customisation []MacVMItem `json:"customisation,omitempty"`
	// Guest is the guest's posture as it was read from the base when it was last prepared, updated or
	// edited: not live, and never the Mac's own (RunnerPosture). State ready only.
	Guest *MacVMGuest `json:"guest,omitempty"`
	// EditedAt is when `macos-vm edit-base` last swapped in an edited base, which passed its recheck; absent:
	// never edited. EditRecheck is the last edit's recheck: MacVMEditRecheck*, absent before one.
	EditedAt    *time.Time `json:"edited_at,omitempty"`
	EditRecheck string     `json:"edit_recheck,omitempty"`
	// CreatedAt is when the base was prepared, RFC 3339 in UTC; absent from a runner that predates it, or
	// when there is no base.
	CreatedAt string `json:"created_at,omitempty"`
	// BuildVersion is the base's macOS build, e.g. "25G83", or absent.
	BuildVersion string `json:"build_version,omitempty"`
}

// MacVMDerivedBase is one of a Mac's other bases: Name is the operator's, State MacVMDerived*, Items how
// many items its own install list adds to Standard's, and Progress the percent done while it is rebuilt.
// Reason is, for a failed base, why: its list cannot be read, or the guest refused an item for good (the item,
// then its words); scrubbed and bounded as the base's error is; absent otherwise.
// GuestOS, Harnesses, CreatedAt and BuildVersion are its own manifest's, read as Standard's are for the
// caps; state ready only. CreatedAt is Standard's prepare, which a derived base's clone keeps.
type MacVMDerivedBase struct {
	Name         string   `json:"name"`
	State        string   `json:"state"`
	Items        int      `json:"items"`
	Progress     int      `json:"progress,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	GuestOS      string   `json:"guest_os,omitempty"`
	Harnesses    []string `json:"harnesses,omitempty"`
	CreatedAt    string   `json:"created_at,omitempty"`
	BuildVersion string   `json:"build_version,omitempty"`
}

// MacVMDerivedBase.State values: ready to run on; rebuilding, from Standard, one at a time (stale since
// Standard changed, or not built yet: queued or under way); failed, its last derivation from this
// Standard. An unknown value is a newer runner's, and decodes as itself.
const (
	MacVMDerivedReady      = "ready"
	MacVMDerivedRebuilding = "rebuilding"
	MacVMDerivedFailed     = "failed"
)

// MacVMGuest is a macOS base's guest posture. Each field is absent when its read did not say; an unknown
// value is a newer runner's, and decodes as itself.
type MacVMGuest struct {
	// OSVersion and OSBuild are the guest's macOS, e.g. "26.6.2" and "25G83".
	OSVersion string `json:"os_version,omitempty"`
	OSBuild   string `json:"os_build,omitempty"`
	// SIP (System Integrity Protection) and Gatekeeper are MacVMGuestOn or MacVMGuestOff.
	SIP        string `json:"sip,omitempty"`
	Gatekeeper string `json:"gatekeeper,omitempty"`
	// Profiles is how many configuration profiles are installed (0 is none); absent when unread.
	Profiles *int `json:"profiles,omitempty"`
	// MDM is MacVMGuestEnrolled or MacVMGuestNotEnrolled.
	MDM string `json:"mdm,omitempty"`
	// OrgCA is MacVMItemTrusted or MacVMItemNotTrusted for the install list's CA; absent without one.
	OrgCA string `json:"org_ca,omitempty"`
}

// MacVMGuest values.
const (
	MacVMGuestOn          = "on"
	MacVMGuestOff         = "off"
	MacVMGuestEnrolled    = "enrolled"
	MacVMGuestNotEnrolled = "not_enrolled"
)

// MacVMItem is one install list item: Kind is MacVMItemKind*, Name the operator's, State MacVMItem*. An
// unknown kind or state is a newer runner's, and decodes as itself.
type MacVMItem struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	State string `json:"state"`
}

// MacVMItem kinds and states.
const (
	MacVMItemKindPkg     = "pkg"
	MacVMItemKindApp     = "app"
	MacVMItemKindFile    = "file"
	MacVMItemKindProfile = "profile"
	MacVMItemKindCA      = "ca"

	MacVMItemInstalled = "installed"
	// MacVMItemStaged is a profile waiting for the person's approval in macos-vm edit-base.
	MacVMItemStaged = "staged"
	// MacVMItemTrusted and MacVMItemNotTrusted are a CA's read-back trust; not_trusted is trusted by hand in
	// macos-vm edit-base.
	MacVMItemTrusted    = "trusted"
	MacVMItemNotTrusted = "not_trusted"
)

// MacVMBase.Step, Wait and Failure values. An unknown value is a newer runner's, and decodes as itself.
const (
	MacVMStepCheck    = "check"
	MacVMStepDownload = "download"
	MacVMStepInstall  = "install"
	MacVMStepSetup    = "setup"
	MacVMStepTools    = "tools"

	MacVMWaitACPower       = "ac_power"
	MacVMWaitBattery       = "battery"
	MacVMWaitDownloadRetry = "download_retry"
	MacVMWaitSetupByHand   = "setup_by_hand"
	MacVMWaitDocker        = "docker"

	MacVMFailureDownload = "download"
	MacVMFailureInstall  = "install"
	MacVMFailureTools    = "tools"
	// MacVMFailureNoDesktop is a setup by hand the helper refused because it cannot reach the Mac's desktop.
	MacVMFailureNoDesktop = "no_desktop"
	// MacVMFailureFormat is a base whose format differs from this runner's (state update_needed): only
	// preparing it again makes it usable. update_needed with no failure is a tools update still to run.
	MacVMFailureFormat = "format"
)

// MacVMBase.EditRecheck values: the last edit passed, or why its copy was discarded (the base stayed as it
// was). They are the helper's (macvm.EditRecheck*). The recheck is a tripwire, not prevention: the Mac's
// person is root on the host.
const (
	MacVMEditRecheckPassed       = "passed"
	MacVMEditRecheckDesktopOff   = "desktop_control_off"
	MacVMEditRecheckExtraAccount = "extra_account"
	MacVMEditRecheckRemoteLogin  = "remote_login"
	MacVMEditRecheckSelftest     = "selftest_failed"
)

// MacVMBase.State values. Only ready serves a run; update_needed is a base whose guest agent no longer
// speaks the runner's session protocol.
const (
	MacVMBaseNone         = "none"
	MacVMBasePreparing    = "preparing"
	MacVMBaseReady        = "ready"
	MacVMBaseUpdateNeeded = "update_needed"
	MacVMBaseFailed       = "failed"
)

// Waiting is the `waiting` event's data.
type Waiting struct {
	Detail string `json:"detail"`
}

// AgentExit is the durable `agent_exit` event's data.
type AgentExit struct {
	Generation uuid.UUID `json:"generation"`
	ExecID     string    `json:"exec_id"`
	Ref        string    `json:"ref"`
	Code       int       `json:"code"`
	ObservedAt time.Time `json:"observed_at"`
	// Reason is how the runner's driver read a failed exit, as a closed word the server words itself
	// (types.AgentExitReason.Hint); absent from a runner that does not send one, and for an exit 0.
	Reason types.AgentExitReason `json:"reason,omitempty"`
}

// ReceiptHash names the receipt both ends compare: the organisation's stored payload_hash and the runner's check of a
// retirement against it. It is the SHA-256 of the receipt's JSON without Reason, which a runner sends only to an
// organisation that says it reads one, so one exit has one hash whichever way it was delivered, and a hash an older
// organisation stored for the receipt it was sent is the same.
func (e AgentExit) ReceiptHash() string {
	e.Reason = ""
	b, _ := json.Marshal(e)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Lease is the LEASE payload, sent after each renew or extend.
// Zero EndsAt means authenticated no-end policy; token lapse is always finite.
type Lease struct {
	ExecutionGeneration uuid.UUID `json:"execution_generation"`
	RunID               uuid.UUID `json:"run_id"`
	TokenRenewedAt      time.Time `json:"token_renewed_at"`
	EndsAt              time.Time `json:"ends_at"`
	// OutageAllowanceS and OutageStrict are the run's outage terms (#4082); zero for the default ones, which an
	// older runner reads as today's deadline.
	OutageAllowanceS int64 `json:"outage_allowance_s,omitempty"`
	OutageStrict     bool  `json:"outage_strict,omitempty"`
	// ProxyPauses is whether the run's proxy pauses at its allowance and recovers by itself (#4082), so the runner
	// keeps it past today's deadline; false for an older proxy or server, which keep today's deadline.
	ProxyPauses bool `json:"proxy_pauses,omitempty"`
}

// PendingAction is one entry of the PENDING payload, oldest first.
type PendingAction struct {
	Retirement *types.RunnerRetirement      `json:"retirement,omitempty"`
	Quarantine *types.RunnerQuarantine      `json:"quarantine,omitempty"`
	Recovery   *types.RunnerMutationFailure `json:"recovery,omitempty"`
	ID         uuid.UUID                    `json:"id"`
	Kind       types.RunnerActionKind       `json:"kind"`
	RunID      uuid.UUID                    `json:"run_id"`
	Ref        string                       `json:"ref"`
	// NodeRecord, on a stop_proxy action, is a security operator's "node powered off" or "no prior
	// holder" record for a k8s runner's held run (design K1 §3.1 (b)). The runner checks it against
	// its own record and its acceptance list, and refuses it with the reason otherwise.
	NodeRecord *runner.NodeRecord `json:"node_record,omitempty"`
}

// MaxActionResultBytes bounds one encoded action_result body; the org refuses
// a larger one. MaxRefusalReason bounds a refused result's reason.
const (
	MaxActionResultBytes = 1024
	MaxRefusalReason     = 512
)

// ActionResult is the `action_result` event's data.
type ActionResult struct {
	ID         uuid.UUID `json:"id"`
	Outcome    string    `json:"outcome"`
	ObservedAt time.Time `json:"observed_at"`
	Reason     string    `json:"reason,omitempty"` // why a refused action was refused
}

// RunState is one run's entry in the STATE payload; all runner_asserted.
type RunState struct {
	SpoolReceipt    *types.RunnerSpoolReceipt    `json:"spool_receipt,omitempty"`
	Retirement      *types.RunnerRetirement      `json:"retirement,omitempty"`
	Containment     *types.RunnerMutationFailure `json:"containment,omitempty"`
	ContainmentOnly bool                         `json:"containment_only,omitempty"`
	MutationFailure *types.RunnerMutationFailure `json:"mutation_failure,omitempty"`
	Execution       *ExecutionResult             `json:"execution,omitempty"`
	RunID           uuid.UUID                    `json:"run_id"`
	// Ref and Generation are the runner's own identity for the run, asserted
	// evidence only. The org uses them solely to contain a run it has no row
	// for; they never bind or authorize anything for a known run.
	Ref            string     `json:"ref,omitempty"`
	Generation     uuid.UUID  `json:"generation"`
	SandboxPresent bool       `json:"sandbox_present"`
	AgentState     string     `json:"agent_state,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	ProxyStoppedAt *time.Time `json:"proxy_stopped_at,omitempty"`
	SpoolDepth     int        `json:"spool_depth"`
	SpoolDrops     int        `json:"spool_drops"`
	ResidentGrants []string   `json:"resident_grants,omitempty"`
	// ContainmentPending is set while a k8s runner holds the run without completion evidence for its
	// proxy (design K1 §3.1 Q2). It is never plain containment: ProxyStoppedAt stays unset.
	ContainmentPending *ContainmentPending `json:"containment_pending,omitempty"`
	// TeardownHold is set once the runner refused a kill or end of the run because it could not see it
	// finish (runner.TeardownUnconfirmedError): open while it holds the run, with ClearedAt once that kill
	// or end finished. A runner that predates it sends none; an organisation that predates it ignores it.
	TeardownHold *TeardownHold `json:"teardown_hold,omitempty"`
	// LocalContain is set once a local operator contained the run on its runner host (wardyn-runnerd contain).
	// Runner-asserted; an older organisation ignores it.
	LocalContain *LocalContain `json:"local_contain,omitempty"`
}

// LocalContain is a local operator's containment of a run on its runner host: when it was asked for (the host's UTC
// clock), whether for the run alone ("run") or every run on the runner ("all"), and the operator's uid.
type LocalContain struct {
	At    time.Time `json:"at"`
	Scope string    `json:"scope"`
	UID   int       `json:"uid"`
}

// TeardownHold is RunState's teardown-hold report: the kill or end the runner holds the run for, and
// since when. ClearedAt is when that kill or end finished; the runner holds nothing for it after that.
type TeardownHold struct {
	Kind      types.RunnerActionKind `json:"kind"`
	Since     time.Time              `json:"since"`
	ClearedAt *time.Time             `json:"cleared_at,omitempty"`
}

// ContainmentPending is RunState's containment-pending report.
type ContainmentPending struct {
	Kind  string    `json:"kind"` // runner.ContainmentAgentOnly | runner.ContainmentPendingDelete
	Since time.Time `json:"since"`
	// NameReused: run detail shows "node name reused" and only a two-person "node powered off"
	// record releases the run.
	NameReused bool `json:"name_reused,omitempty"`
	// NoCausalAssociation: run detail shows "no causal association"; a record needs two humans.
	NoCausalAssociation bool `json:"no_causal_association,omitempty"`
	// Tuple is what both approvers of a node record are shown and what the record must name.
	Tuple *runner.NodeTuple `json:"tuple,omitempty"`
}

// Byte-stream kinds carried by OPEN.
const (
	KindPTY        = "pty"
	KindExec       = "exec"
	KindExecStderr = "exec_stderr"
	KindRelay      = "relay"
	KindOutput     = "output"
	KindDesktop    = "desktop"
	// KindFolder is the sftp stream of one sync_folder pass.
	KindFolder = "folder"
	// KindPTYTee carries a local attach session's output from the runner to the org's recorder. It is
	// opened only by the runner, only as the reply stream of a local_attach call, and carries bytes
	// in that one direction: the org's writes are reset. The org ends the session by resetting it.
	KindPTYTee = "pty_tee"
	// KindMacWindow is the stream of one attended window onto a macOS VM run. It is opened only by the
	// runner, only as the reply stream of a mac_window call. It carries no input: when the window ends
	// first the runner writes one MacWindowEnd line and half-closes it; the org ends the window by
	// resetting or closing it.
	KindMacWindow = "mac_window"
	// KindLocalWindow is the stream of one local window onto a Linux VM run. It is opened only by the
	// runner, only as the reply stream of a local_window call, and lives as long as the window. It
	// carries no display bytes: when the window ends first the runner writes one LocalWindowEnd line and
	// half-closes it; the org ends the window by resetting or closing it.
	KindLocalWindow = "local_window"
	// KindMoveExport carries a paused run's files, a movepack stream, from the runner to the org. It is opened
	// only by the runner, only as the reply stream of a move_export call.
	KindMoveExport = "move_export"
	// KindMoveImport is the reply stream of a move_import call: the org writes the carried files and
	// half-closes, then the runner writes one MoveImportEnd line and half-closes.
	KindMoveImport = "move_import"
)

// MacWindowUnexpected is the mac_window_unexpected event's data: Grant is the grant id the helper's window
// event carried, as seen (empty when it carried none, and never a grant the runner issued), and At is when
// the runner saw the window open.
type MacWindowUnexpected struct {
	Grant string    `json:"grant"`
	At    time.Time `json:"at"`
}

// MacWindowEnd is the one line a mac_window stream carries, written by the runner when the window ends
// before the org ended it. Reason is runner.MacWindowEnd*.
type MacWindowEnd struct {
	Reason string `json:"reason"`
}

// LocalWindowEnd is the one line a local_window stream carries, written by the runner when the window
// ends before the org ended it. Reason is LocalWindowEnd*. RefusalKind is what the display filter
// refused, in its fixed words, or LocalWindowNotRFB; it never quotes the stream. CutTextDropped counts
// the cut-text messages the filter dropped.
type LocalWindowEnd struct {
	Reason         string `json:"reason"`
	RefusalKind    string `json:"refusal_kind,omitempty"`
	CutTextDropped int    `json:"cut_text_dropped,omitempty"`
}

// The reasons a LocalWindowEnd carries. An organisation reads any other reason as the link lost.
const (
	LocalWindowEndPerson       = "person"        // the person closed the window
	LocalWindowEndRunEnded     = "run_ended"     // the VM's display closed
	LocalWindowEndRefused      = "refused"       // the display filter refused the stream (RefusalKind)
	LocalWindowEndHelperFailed = "helper_failed" // the viewer broke the local socket's protocol
)

// LocalWindowNotRFB is the RefusalKind of a display that never spoke RFB.
const LocalWindowNotRFB = "not_rfb"

// MacWindowOpenSentence is the refusal for a second window on a run that has one open: the helper, the
// runner and the organisation use these words (macvm.WindowAlreadyOpenSentence), so a person reads the
// same sentence from any of them.
const MacWindowOpenSentence = "This run's window is already open."

// The runner's other window refusals, whole. A refusal the helper words itself carries its own sentence.
const (
	MacWindowNotMacSentence    = "This run is not a macOS VM, so it has no window to open."
	MacWindowHelperOldSentence = "This run's macOS VM helper is too old to open a window. End the run and start it again on this runner."
)

// The helper's two refusals (window_not_at_mac) of a screen that is locked or not the person's, and of one
// that could not be read, and its refusal (window_lock_unknown) of a screen whose lock it can't tell. The
// runner's reply carries the sentence and not the code, so the organisation tells them by these words
// (macvm.WindowNotAtMacSentence, macvm.WindowUnreadableSentence, macvm.WindowLockUnknownSentence).
const (
	MacWindowNotAtMacSentence    = "The window didn't open: you aren't signed in at this Mac's screen, or it is locked. Unlock it and open the window again."
	MacWindowUnreadableSentence  = "The window didn't open: Wardyn couldn't tell whether you are at this Mac's screen. Unlock it and open the window again."
	MacWindowLockUnknownSentence = "Wardyn can't tell whether this Mac's screen is locked, so the window stays closed."
)

// Open is the OPEN payload.
type Open struct {
	Kind   string `json:"kind"`
	Target string `json:"target,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	// Call, when non-zero, names the in-flight CALL this stream was opened for;
	// the REPLY names the stream and the caller claims it with Peer.TakeStream.
	Call uint32 `json:"call,omitempty"`
}

// Validate refuses a kind outside the closed list.
func (o Open) Validate() error {
	switch o.Kind {
	case KindPTY, KindExec, KindExecStderr, KindRelay, KindOutput, KindFolder, KindDesktop, KindPTYTee, KindMacWindow, KindLocalWindow,
		KindMoveExport, KindMoveImport:
		return nil
	}
	return fmt.Errorf("%w: unknown stream kind %q", ErrBadFrame, o.Kind)
}

// Reset codes carried by RESET.
const (
	ResetCancelled  uint32 = 1
	ResetReconnect  uint32 = 2
	ResetRefused    uint32 = 3
	ResetInternal   uint32 = 4
	ResetNoSuchPeer uint32 = 5
	ResetCapacity   uint32 = 6
)

// Fixed-width payloads: WINDOW (u32 increment), RESET (u32 code), ACK (u64
// cumulative seq) and PING/PONG (i64 unix nanoseconds).

func EncodeWindow(n uint32) []byte          { return binary.BigEndian.AppendUint32(nil, n) }
func EncodeReset(code uint32) []byte        { return binary.BigEndian.AppendUint32(nil, code) }
func EncodeAck(seq uint64) []byte           { return binary.BigEndian.AppendUint64(nil, seq) }
func EncodePing(t time.Time) []byte         { return binary.BigEndian.AppendUint64(nil, uint64(t.UnixNano())) }
func DecodeWindow(p []byte) (uint32, error) { return fixed32(p) }
func DecodeReset(p []byte) (uint32, error)  { return fixed32(p) }

func DecodeAck(p []byte) (uint64, error) {
	if len(p) != 8 {
		return 0, fmt.Errorf("%w: ack payload %d bytes", ErrBadFrame, len(p))
	}
	return binary.BigEndian.Uint64(p), nil
}

func DecodePing(p []byte) (time.Time, error) {
	v, err := DecodeAck(p)
	return time.Unix(0, int64(v)), err
}

func fixed32(p []byte) (uint32, error) {
	if len(p) != 4 {
		return 0, fmt.Errorf("%w: payload %d bytes, want 4", ErrBadFrame, len(p))
	}
	return binary.BigEndian.Uint32(p), nil
}

// Marshal and Unmarshal wrap the JSON control payloads.
func Marshal(v any) ([]byte, error) { return json.Marshal(v) }

func Unmarshal(p []byte, v any) error {
	if err := json.Unmarshal(p, v); err != nil {
		return fmt.Errorf("%w: %v", ErrBadFrame, err)
	}
	return nil
}
