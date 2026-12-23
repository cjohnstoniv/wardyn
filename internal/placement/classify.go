// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"reflect"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Class is the credential class of a dispatched field (design §6.3).
type Class string

const (
	ClassOwn      Class = "own"      // the launching principal's own material
	ClassOperator Class = "operator" // the operator namespace, a shared component secret, or org network configuration
	ClassBrokered Class = "brokered" // minted by the org's broker from an org-held identity
	ClassPlatform Class = "platform" // minted for this run by the platform
	ClassExempt   Class = "exempt"   // not credential-bearing
	// ClassComposite marks a field that holds a classified struct of its own.
	ClassComposite Class = "composite"
)

// Rule is what local placement does with a field.
type Rule string

const (
	RuleAllow         Rule = "allow"
	RuleDelivery      Rule = "delivery"       // OD-12: the class's configured mode, else refuse
	RuleViaOrgRefuse  Rule = "via_org_refuse" // via_org or refuse, never runner_resident
	RuleRefuse        Rule = "refuse"         // refused with Entry.Reason
	RuleBound         Rule = "bound"          // allowed only bound to this runner and inside its roots
	RuleNotSent       Rule = "not_sent"       // never dispatched; the runner's own configuration applies
	RuleStrip         Rule = "strip"          // dropped or narrowed in the laptop-bound copy
	RuleExempt        Rule = "exempt"         // sent as dispatched
	RuleOwnerOnlyOwn  Rule = "owner_only_own" // allowed, persisted OwnerOnly=true
	RuleNotConfigured Rule = "not_configured" // refused, and not a configurable class
	// RuleResidentViaOrg is a runner_resident class's placeholder fill
	// (WARDYN_RUNNER_SECRET_PLACEHOLDERS): admitted only where its class is
	// delivered runner_resident and ResidentAdmits it, then served via_org, so
	// the value stays at the organisation.
	RuleResidentViaOrg Rule = "resident_via_org"
)

// Rules and Classes are closed sets: a row naming anything else is refused by
// TestTableRowsAreWellFormed, and at runtime an unknown rule is a gated rule
// with no gate, which refuses; it is never an allow.
var (
	allRules   = []Rule{RuleAllow, RuleDelivery, RuleViaOrgRefuse, RuleRefuse, RuleBound, RuleNotSent, RuleStrip, RuleExempt, RuleOwnerOnlyOwn, RuleNotConfigured, RuleResidentViaOrg}
	allClasses = []Class{ClassOwn, ClassOperator, ClassBrokered, ClassPlatform, ClassExempt, ClassComposite}
)

func (r Rule) known() bool  { return slices.Contains(allRules, r) }
func (c Class) known() bool { return slices.Contains(allClasses, c) }

// The structs the table covers.
const (
	StructSandboxSpec = "SandboxSpec"
	StructProxyConfig = "ProxyConfig"
	// StructGrantKind names grant kinds with no SandboxSpec field, minted
	// through the proxy's local mint route.
	StructGrantKind = "GrantKind"
)

// Entry is one row of the classification table. Delivery names the OD-12 class
// key a refusal or mode applies to, when one does. ViaOrg marks a delivery row
// whose variant has the via_org shape (design §7.3): the organisation's egress
// can serve it, so the class's configured via_org mode admits it.
type Entry struct {
	Struct   string
	Field    string
	Path     string // dotted path under Field, "" for the field itself
	Variant  string // which case of the field this row covers
	Class    Class
	Rule     Rule
	Delivery string
	Reason   Reason // set when the rule refuses
	ViaOrg   bool
}

// Table is the one classification table. Create, dispatch and revive all read
// it; a field not named here fails TestDispatchPlanFieldsClassified.
var Table = []Entry{
	// runner.SandboxSpec
	{Struct: StructSandboxSpec, Field: "SecretEnv", Variant: "env_secret grant, OwnerOnly", Class: ClassOwn, Rule: RuleOwnerOnlyOwn, Delivery: ClassEnvSecret},
	{Struct: StructSandboxSpec, Field: "SecretEnv", Variant: "env_secret grant, not OwnerOnly", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassEnvSecret, Reason: ReasonPlacementCredential},
	{Struct: StructSandboxSpec, Field: "SecretEnv", Variant: "Bedrock role credentials, the person's own bedrock_sso: they sign in-process, so own is still runner_resident or refuse", Class: ClassOwn, Rule: RuleDelivery, Delivery: ClassBedrockRoleCreds, Reason: ReasonPlacementCredential},
	{Struct: StructSandboxSpec, Field: "SecretEnv", Variant: "Bedrock role credentials, otherwise", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassBedrockRoleCreds, Reason: ReasonPlacementCredential},
	{Struct: StructSandboxSpec, Field: "SecretEnv", Variant: "the Codex CLI's MCP broker URLs: a token minted per run that reaches only that run's own proxy, as Claude Code's managed MCP file does", Class: ClassPlatform, Rule: RuleAllow},
	{Struct: StructSandboxSpec, Field: "ManagedFiles", Variant: "managed settings", Class: ClassPlatform, Rule: RuleAllow},
	{Struct: StructSandboxSpec, Field: "ManagedFiles", Variant: "AgentOwned file_secret, OwnerOnly", Class: ClassOwn, Rule: RuleOwnerOnlyOwn, Delivery: ClassFileSecret},
	{Struct: StructSandboxSpec, Field: "ManagedFiles", Variant: "AgentOwned file_secret, not OwnerOnly", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassFileSecret, Reason: ReasonPlacementCredential},
	{Struct: StructSandboxSpec, Field: "Mounts", Variant: "operator-authored, including host-mode ~/.aws", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCapability},
	{Struct: StructSandboxSpec, Field: "Mounts", Variant: "MemberAuthored local_dir", Class: ClassOwn, Rule: RuleBound, Reason: ReasonPlacementLocalPath},
	{Struct: StructSandboxSpec, Field: "Drives", Variant: "host_path: allowed when its second place is bound to this runner and inside the roots its owner allowed", Class: ClassOwn, Rule: RuleBound, Reason: ReasonPlacementLocalPath},
	{Struct: StructSandboxSpec, Field: "Drives", Variant: "k8s_pvc_static kept on an organisation cluster runner: allowed only on that runner, in the runs namespace its place names", Class: ClassOperator, Rule: RuleBound, Reason: ReasonPlacementCapability},
	{Struct: StructSandboxSpec, Field: "Drives", Variant: "k8s_pvc, k8s_pvc_static kept nowhere, the org's docker_volume", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCapability},
	{Struct: StructSandboxSpec, Field: "Drives", Variant: "mac_disk: allowed on the Mac the person's disk drive is kept on", Class: ClassOwn, Rule: RuleBound, Reason: ReasonPlacementLocalPath},
	{Struct: StructSandboxSpec, Field: "Image", Variant: "any, including a workspace image in the org registry; pulled with the runner's own registry credentials, never the org's pull secrets", Class: ClassOwn, Rule: RuleAllow, Reason: ReasonPlacementCapability},
	{Struct: StructSandboxSpec, Field: "Env", Variant: "platform variables (the placeholder ~/.aws of a proxy-injected AWS SSO session among them) and the person's own or self-defined component config", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructSandboxSpec, Field: "Env", Variant: "an org component's config: operator-authored, so a value there may be a secret the org never meant to send", Class: ClassOperator, Rule: RuleStrip},
	{Struct: StructSandboxSpec, Field: "Labels", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructSandboxSpec, Field: "UserMountRoots", Class: ClassExempt, Rule: RuleExempt, Variant: "re-checked against allowed_roots"},
	{Struct: StructSandboxSpec, Field: "UserWritable", Class: ClassExempt, Rule: RuleExempt, Variant: "narrows member binds only"},
	{Struct: StructSandboxSpec, Field: "RunID", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructSandboxSpec, Field: "RunnerID", Class: ClassExempt, Rule: RuleExempt, Variant: "routing carrier"},
	{Struct: StructSandboxSpec, Field: "RunnerMaxRuns", Class: ClassExempt, Rule: RuleExempt, Variant: "runner limit carrier"},
	{Struct: StructSandboxSpec, Field: "Namespace", Class: ClassExempt, Rule: RuleExempt, Variant: "the runs namespace of the run's pool membership; a runner that does not serve it refuses the create"},
	{Struct: StructSandboxSpec, Field: "ConfinementClass", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructSandboxSpec, Field: "Resources", Class: ClassExempt, Rule: RuleExempt, Variant: "checked against the advertised capacity"},
	{Struct: StructSandboxSpec, Field: "Resources", Path: "GPU", Class: ClassExempt, Rule: RuleRefuse, Reason: ReasonPlacementCapability, Variant: "a GPU kind, no credential: a GPU is handed in only by the organisation's own executor, and no runner is bound a GPU run, so a set one is refused"},
	{Struct: StructSandboxSpec, Field: "Resources", Path: "ProxiedExtras", Class: ClassExempt, Rule: RuleExempt, Variant: "server-only fit input: json:\"-\", so it is never sent to a runner; it carries only sizes, no credential"},
	{Struct: StructSandboxSpec, Field: "KernelEnforce", Class: ClassExempt, Rule: RuleExempt, Variant: "a boolean, no credential: only the server's own Kubernetes driver honours it and dispatch refuses the run on any other target, so no runner is sent it"},
	{Struct: StructSandboxSpec, Field: "Interactive", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructSandboxSpec, Field: "DesktopSignins", Class: ClassExempt, Rule: RuleRefuse, Reason: ReasonPlacementCapability, Variant: "a boolean, no credential: it mounts the person's sign-in store, a tmpfs. Sign-ins run on the organisation's own Docker runner only (signinTarget gives a runner or pool run none), so a set one is refused"},
	{Struct: StructSandboxSpec, Field: "DesktopSignInsOff", Class: ClassExempt, Rule: RuleExempt, Variant: "a boolean, no credential: the admin's Not allowed for a VM desktop's sign-ins, which only narrows the run"},
	{Struct: StructSandboxSpec, Field: "DesktopViewOnly", Class: ClassExempt, Rule: RuleExempt, Variant: "a boolean, no credential: dispatch sets it from the run's stored mode; only a macOS VM reads it"},
	{Struct: StructSandboxSpec, Field: "TraceProxyImage", Class: ClassExempt, Rule: RuleExempt, Variant: "an image name, no credential: the remote substrate sets it from the caps of the session a traced create is sent on, and the runner starts the sidecar on it only when it proves trace"},
	{Struct: StructSandboxSpec, Field: "Record", Class: ClassExempt, Rule: RuleExempt, Variant: "organisation's per-run recording choice"},
	{Struct: StructSandboxSpec, Field: "RecordingOnly", Class: ClassExempt, Rule: RuleExempt, Variant: "a boolean, no credential: keeps a recorded run's output out of the container log, so it only narrows the run; a session whose caps do not take it is refused the create, import, exec, selftest and start"},
	{Struct: StructSandboxSpec, Field: "MachineKind", Class: ClassExempt, Rule: RuleExempt, Variant: "the sandbox kind; a runner that cannot start it refuses the create"},
	{Struct: StructSandboxSpec, Field: "MacOSBase", Class: ClassExempt, Rule: RuleExempt, Variant: "a macOS VM's base, a name; a Mac without it ready refuses the create"},
	{Struct: StructSandboxSpec, Field: "KeptMachine", Class: ClassExempt, Rule: RuleExempt, Variant: "a kept machine's id, mode, owner hash, idle days and name: no credential. Only a macOS VM on the person's own Mac reads it; a runner without MacVMCaps.KeptMachines is never sent one"},
	{Struct: StructSandboxSpec, Field: "Snapshot", Class: ClassExempt, Rule: RuleExempt, Variant: "a fork's snapshot id, image id and base stamp: no credential. Only a Linux VM reads it; a runner without Caps.Snapshots is never sent one"},
	{Struct: StructSandboxSpec, Field: "ImageArches", Class: ClassExempt, Rule: RuleExempt, Variant: "a prewrapped image's checked architectures; only narrows where the agent pod lands"},
	{Struct: StructSandboxSpec, Field: "Containers", Variant: "extra containers: names, digest-pinned images, argv, sizes and the network mode; pulled with the runner's own registry credentials; no credential field", Class: ClassOwn, Rule: RuleAllow, Reason: ReasonPlacementCapability},
	{Struct: StructSandboxSpec, Field: "InputBytes", Class: ClassExempt, Rule: RuleExempt, Variant: "the total size of the run's inputs, no credential: the org sends a nonzero value only to a runner whose caps carry StageInputs (remote CreateSandbox refuses otherwise), so an older runner never drops it"},
	{Struct: StructSandboxSpec, Field: "GateAgent", Class: ClassExempt, Rule: RuleExempt, Variant: "a flag: hold the agent pod until its release; a runner that cannot hold refuses the create"},
	{Struct: StructSandboxSpec, Field: "GvisorMonitor", Class: ClassExempt, Rule: RuleExempt, Variant: "a flag, no credential: run under the traced gVisor runtime; a runner that does not advertise it refuses the create"},
	{Struct: StructSandboxSpec, Field: "OnWaiting", Class: ClassExempt, Rule: RuleNotSent, Variant: "a callback; waiting events replace it"},
	{Struct: StructSandboxSpec, Field: "PodAdoption", Class: ClassExempt, Rule: RuleNotSent, Variant: "the adopted-pod terms, in process only (json \"-\"); wardyn-runnerd refuses adoption"},
	{Struct: StructSandboxSpec, Field: "ExecOutput", Class: ClassExempt, Rule: RuleNotSent, Variant: "a writer; the output stream replaces it"},
	{Struct: StructSandboxSpec, Field: "ProxyConfig", Class: ClassComposite, Rule: RuleStrip, Variant: "classified field by field under ProxyConfig"},

	// runner.ProxyConfig
	{Struct: StructProxyConfig, Field: "RunToken", Class: ClassPlatform, Rule: RuleAllow, Variant: "bounded by the runner_id binding"},
	{Struct: StructProxyConfig, Field: "ControlPlaneCAPEM", Class: ClassPlatform, Rule: RuleAllow, Variant: "public"},
	{Struct: StructProxyConfig, Field: "ControlPlanePeerID", Class: ClassPlatform, Rule: RuleStrip, Variant: "a run's SPIFFE ID; only this daemon's own Kubernetes proxies get it"},
	{Struct: StructProxyConfig, Field: "MITMCACertPEM", Class: ClassPlatform, Rule: RuleAllow},
	// On a Mac with macos_vm_inspection_ca on, the runner re-issues this CA under
	// the Mac's own, limited to the hosts the run's proxy terminates; see the macOS
	// VM inspection CA residual.
	{Struct: StructProxyConfig, Field: "MITMCAKeyPEM", Class: ClassPlatform, Rule: RuleAllow, Variant: "per run; gains MITM of one's own sandbox only"},
	{Struct: StructProxyConfig, Field: "GuestSensorToken", Class: ClassPlatform, Rule: RuleAllow, Variant: "per run; authenticates the in-guest sensor to its own run's proxy only"},
	{Struct: StructProxyConfig, Field: "GuestSensorProxyKey", Class: ClassPlatform, Rule: RuleAllow, Variant: "per run; held by the run's proxy alone, never the guest; authenticates that proxy to the guest-sensor doors"},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "stored api_key, own namespace", Class: ClassOwn, Rule: RuleOwnerOnlyOwn},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "operator namespace or shared component; via_org replaces it with a ViaOrgRoutes entry", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassAPIKey, Reason: ReasonPlacementCredential, ViaOrg: true},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "the placeholder fill of a runner_resident env_secret, WARDYN_RUNNER_SECRET_PLACEHOLDERS on: a ViaOrgRoutes entry replaces it", Class: ClassOperator, Rule: RuleResidentViaOrg, Delivery: ClassEnvSecret, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "the placeholder fill of a runner_resident file_secret, WARDYN_RUNNER_SECRET_PLACEHOLDERS on: a ViaOrgRoutes entry replaces it", Class: ClassOperator, Rule: RuleResidentViaOrg, Delivery: ClassFileSecret, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "the person's model-provider key or own Claude sign-in", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "captured AWS SSO, credential_source per_user", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "captured AWS SSO shared", Class: ClassBrokered, Rule: RuleDelivery, Delivery: ClassAWSSSOBearer, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "Injection", Variant: "Azure DevOps minted PAT; runner_resident: the runner's proxy fetches it, memory only; via_org: a ViaOrgRoutes entry replaces it, the org engine holds it", Class: ClassBrokered, Rule: RuleDelivery, Delivery: ClassADOMintedPAT, Reason: ReasonPlacementCredential, ViaOrg: true},
	{Struct: StructProxyConfig, Field: "GitGrants", Variant: "GitHub App installation token; via_org keeps the repo allowlist and routes /wardyn/gh/ to the organisation", Class: ClassBrokered, Rule: RuleViaOrgRefuse, Delivery: ClassGitHubToken, Reason: ReasonPlacementCredential, ViaOrg: true},
	{Struct: StructProxyConfig, Field: "PATGrants", Variant: "per_user stored PAT", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "PATGrants", Variant: "shared CredentialSource", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassGitPATBroker, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "BrokeredPATGrantIDs", Variant: "follows per_user PATGrants", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "BrokeredPATGrantIDs", Variant: "follows shared PATGrants", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassGitPATBroker, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "ResidentMints", Variant: "runner_resident ssh_key, its Token a placeholder", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassSSHKey, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "ResidentMints", Variant: "runner_resident git_pat with the PAT broker off, its Token a placeholder", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassGitPATHelper, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "ADOGrant",
		Variant: "minted PAT from a captured Entra sign-in (a bearer is refused earlier; an ADOGrant or intent origin has the switch off); runner_resident or via_org if the connection allows",
		Class:   ClassBrokered, Rule: RuleDelivery, Delivery: ClassADOMintedPAT, Reason: ReasonPlacementCredential, ViaOrg: true},
	{Struct: StructProxyConfig, Field: "ADOGrant", Variant: "via_org: the gate runs in the organisation's engine, so the laptop copy keeps none", Class: ClassOperator, Rule: RuleStrip},
	{Struct: StructProxyConfig, Field: "ADOGrant", Variant: "own_pat token mode", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "AzureGates", Variant: "Azure Foundry, the person's own Entra sign-in", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "AzureGates", Variant: "Azure Foundry, any shared capture", Class: ClassBrokered, Rule: RuleDelivery, Delivery: ClassAzureFoundryToken, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "GitHubAPI", Variant: "the organisation's GitHub App installation token, for the GitHub CLI", Class: ClassBrokered, Rule: RuleRefuse, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "AzureARM", Variant: "the Azure CLI's Resource Manager token, redeemed by the organisation from the person's Entra sign-in", Class: ClassBrokered, Rule: RuleRefuse, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "AWSSigV4", Variant: "the person's own AWS sign-in (credential_source per_user): the run's proxy redeems role credentials from it and holds them in memory; the sandbox holds a placeholder pair", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructProxyConfig, Field: "AWSSigV4", Variant: "a shared AWS sign-in", Class: ClassBrokered, Rule: RuleDelivery, Delivery: ClassAWSSSOBearer, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "KubeAPI", Variant: "the kubectl door's grant, whose cluster token the organisation mints from its registered service-account token", Class: ClassBrokered, Rule: RuleRefuse, Reason: ReasonPlacementCredential},
	{Struct: StructProxyConfig, Field: "UpstreamProxyURL", Class: ClassOperator, Rule: RuleNotSent, Variant: "the runner's own upstream-proxy config applies"},
	{Struct: StructProxyConfig, Field: "TrustedCAPEM", Class: ClassOperator, Rule: RuleNotSent, Variant: "the proxy copy only: the runner's own --trusted-ca-file bundle replaces it, destinations needing the org's roots take via_org, and the org's roots still reach the sandbox env, where the runner appends its own"},
	{Struct: StructProxyConfig, Field: "InternalHosts", Class: ClassOperator, Rule: RuleAllow, Variant: "the org's internal_hosts lift only the private-IP guard for declared suffixes; the egress allowlist still decides"},
	{Struct: StructProxyConfig, Field: "UpstreamProxyNoProxy", Class: ClassOperator, Rule: RuleNotSent, Variant: "org network"},
	{Struct: StructProxyConfig, Field: "LLMUpstreams", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "org network, never sent; a provider routed through a gateway keys its credential there, so the run is refused rather than dial the vendor host; a laptop local " +
		"model's own entry is admitted with it; a gateway whose provider an admin allowed on a person's managed runner (LLMLaptopGateways) is admitted with it"},
	{Struct: StructProxyConfig, Field: "LLMHeaders", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "org network, never sent; " +
		"they belong to a provider's gateway address, so a provider routed through a gateway has its run refused at LLMUpstreams, or by name at GatewayIdentity when the run sends the organisation's run identity; a gateway whose provider an admin allowed on a person's managed runner (LLMLaptopGateways) is admitted with its headers"},
	{Struct: StructProxyConfig, Field: "LLMSecretHeaders", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "org-held values, never sent; " +
		"a run with any secret-backed gateway header is refused on every person's runner, whatever the source of its value and whether or not an admin allowed its gateway there"},
	{Struct: StructProxyConfig, Field: "LLMLaptopGateways", Class: ClassOperator, Rule: RuleAllow, Variant: "the gateway addresses whose provider an admin allowed on a person's managed runner: the same addresses LLMUpstreams carries, which its gate admits only for these on such a runner; no credential"},
	{Struct: StructProxyConfig, Field: "GatewayIdentity", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "org network, never sent; a run with any route is refused here, naming each server or provider, and the LLMUpstreams and LLMHeaders gates defer to it, so it must stay unconditional"},
	{Struct: StructProxyConfig, Field: "MITMHosts", Class: ClassOperator, Rule: RuleStrip, Variant: "only hosts of own and runner_resident injections and every via_org destination; operator-only hosts dropped"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "EligibleGrants", Class: ClassOperator, Rule: RuleStrip, Variant: "grants not delivered own or runner_resident dropped; a via_org grant keeps only its grant_id and host"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "LLMInspection.WorkspaceSecretValues", Class: ClassOperator, Rule: RuleStrip, Variant: "resolved inspection corpus never sent to a runner"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "LLMInspection.WorkspaceSecretNames", Class: ClassOperator, Rule: RuleStrip, Variant: "resolved values stripped; the org-side via_org scan may still use them"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "AllowedDomains", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "DeniedDomains", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "AllowAllEgress", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "RefuseIPLiterals", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "FirstUseApproval", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "FirstUseHoldSeconds", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "MaxHolds", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "AllowedMethods", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "HostRules", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "MinConfinementClass", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "AutoStopAfterSec", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "WorkspaceMounts", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "WorkspaceRepos", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "UIApps", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "Resources", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "ToolRules", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "ToolArgRules", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "GitPushAnyBranch", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "PushRules", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "AzureDevOpsCapabilities", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "GitHubCapabilities", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "HarnessInnerWalls", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "Desktop", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Policy", Path: "DataOut", Class: ClassExempt, Rule: RuleExempt, Variant: "enforced by the control plane's doors, not the sidecar"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "LocalFolders", Class: ClassExempt, Rule: RuleExempt, Variant: "enforced by the control plane's doors, not the sidecar"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "Recording", Class: ClassExempt, Rule: RuleExempt, Variant: "never sent: sidecarPolicy clears it"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "Kernel", Class: ClassExempt, Rule: RuleExempt, Variant: "never sent: sidecarPolicy clears it; the control plane decides whether the run can have in-kernel enforcement"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "RecordingOutput", Class: ClassExempt, Rule: RuleExempt, Variant: "never sent: sidecarPolicy clears it; where a recorded run's output is kept is the recorder's and the control plane's"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "Outage", Class: ClassExempt, Rule: RuleExempt, Variant: "never sent: sidecarPolicy clears it, and the proxy reads the run's terms from its own outage key; no credential"},
	{Struct: StructProxyConfig, Field: "Policy", Path: "LLMInspection", Class: ClassExempt, Rule: RuleExempt, Variant: "the rest of LLMInspection; its resolved secret names are the strip row above"},
	{Struct: StructProxyConfig, Field: "ControlPlaneURL", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "MITMLLM", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "LLMChannelHosts", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "LocalModels", Class: ClassOperator, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "org network, never sent; a local_model run also carries its LLMUpstreams entry, refused the same way, unless allow_on_laptop_runners is set and the runner is a person's"},
	{Struct: StructProxyConfig, Field: "LLMUnavailableDetail", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "Unattended", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "ScrubResponses", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "NoNetwork", Class: ClassExempt, Rule: RuleExempt, Variant: "a no-network run's flag: it only refuses; no credential"},
	{Struct: StructProxyConfig, Field: "TLSPostQuantum", Class: ClassExempt, Rule: RuleExempt, Variant: "the organisation's egress.tls.post_quantum: it only refuses; no credential. A runner that does not name the tls_post_quantum proxy setting is refused the run"},
	{Struct: StructProxyConfig, Field: "ReserveMustRecord", Class: ClassExempt, Rule: RuleExempt, Variant: "set only on a run this server's substrate starts (serverProxyRun); a runner's run never carries it"},
	{Struct: StructProxyConfig, Field: "GitReadRefs", Class: ClassExempt, Rule: RuleExempt, Variant: "the refs a ref-scoped repository may be fetched from; it only narrows reads, names no credential, and rides the stored config to the organisation's engine. A runner that does not name the git_read_refs proxy setting is refused the run"},
	{Struct: StructProxyConfig, Field: "Outage", Class: ClassExempt, Rule: RuleExempt, Variant: "the run's outage terms: they only bound how long its network serves; no credential"},
	{Struct: StructProxyConfig, Field: "Trace", Class: ClassExempt, Rule: RuleExempt, Variant: "a traced run's trace id and whether it may export spans: the id is random and names no credential. A runner that does not name the trace proxy setting is refused the create"},
	{Struct: StructProxyConfig, Field: "CanonicalPushRepos", Class: ClassExempt, Rule: RuleExempt, Variant: "the operator's held-push key spelling; it names an approval, no credential"},
	{Struct: StructProxyConfig, Field: "RunInputs", Class: ClassExempt, Rule: RuleExempt, Variant: "a flag: the run's proxy serves its inputs' brokered route; the run token stays in the proxy and the bytes ride the run's relay. A runner that does not name the run_inputs proxy setting is refused the create"},
	{Struct: StructProxyConfig, Field: "PushHoldRemovals", Class: ClassExempt, Rule: RuleExempt, Variant: "the operator's switch that holds a push removing a review path; it names an approval, no credential"},
	{Struct: StructProxyConfig, Field: "GitPushWithheld", Class: ClassExempt, Rule: RuleExempt, Variant: "the hosts whose pushes the run's capabilities withhold; it names a refusal, no credential"},
	{Struct: StructProxyConfig, Field: "Attribution", Class: ClassExempt, Rule: RuleExempt},
	{Struct: StructProxyConfig, Field: "VM", Class: ClassExempt, Rule: RuleExempt, Variant: "a desktop VM run's flag: it turns the port rule on and the relay's refusal route; no credential"},
	{Struct: StructProxyConfig, Field: "DesktopSignins", Class: ClassPlatform, Rule: RuleRefuse, Reason: ReasonPlacementCredential, Variant: "opens the sign-in listener (port 3129), which admits a per-sign-in credential the organisation's control plane checks and carries the person's logins; refused, like signinTarget"},
	{Struct: StructProxyConfig, Field: "PortRule", Class: ClassExempt, Rule: RuleExempt, Variant: "the operator's egress port rule; it only narrows egress, no credential"},
	{Struct: StructProxyConfig, Field: "EgressCandidate", Class: ClassExempt, Rule: RuleExempt, Variant: "the unit's candidate allowlist; it only labels allowed requests and enforces nothing, no credential"},
	{Struct: StructProxyConfig, Field: "PushRuleBase", Class: ClassExempt, Rule: RuleExempt, Variant: "the run's push rules after the ceiling, for an entry with no set; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "ForgeHosts", Class: ClassExempt, Rule: RuleExempt, Variant: "the code hosts the deny_all guard refuses; it only narrows egress, no credential"},
	{Struct: StructProxyConfig, Field: "PushRuleSets", Class: ClassExempt, Rule: RuleExempt, Variant: "push content rules per SCM entry; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "HarnessCredentials", Class: ClassExempt, Rule: RuleExempt, Variant: "SHA-256 of each harness's approval credential; a digest, never the plaintext, which goes to that harness as an agent-owned file its own launch reads into that one process"},
	{Struct: StructProxyConfig, Field: "HarnessToolRules", Class: ClassExempt, Rule: RuleExempt, Variant: "tool rules per included harness; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "ModelLimit", Class: ClassExempt, Rule: RuleExempt, Variant: "the run's governed model list and its Bedrock gateway routes; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "ModelBudget", Class: ClassExempt, Rule: RuleExempt, Variant: "the run's model token and request-rate budget and the tokens it had spent; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "InferencePaths", Class: ClassExempt, Rule: RuleExempt, Variant: "the model routes each of the run's providers declares, by its address; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "ProviderDeployments", Class: ClassExempt, Rule: RuleExempt, Variant: "each of the run's providers' deployment ids, the listed model each serves and its deployment routes, by its address; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "AliasOrigins", Class: ClassExempt, Rule: RuleExempt, Variant: "each provider alias host's gateway host and port, so the alias meets its gateway's model limits; no credential"},
	{Struct: StructProxyConfig, Field: "ProviderNames", Class: ClassExempt, Rule: RuleExempt, Variant: "each of the run's providers' names, by its address, for a refusal's label and header; no credential"},
	{Struct: StructProxyConfig, Field: "ProviderModels", Class: ClassExempt, Rule: RuleExempt, Variant: "the models each of the run's providers lists, by its address; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "ViaOrgRoutes", Class: ClassExempt, Rule: RuleExempt, Variant: "grant id and destination host of each via_org grant; no credential, and the organisation re-checks both"},
	{Struct: StructProxyConfig, Field: "MCPServers", Class: ClassExempt, Rule: RuleExempt, Variant: "key, URL and the grant id of each remote MCP server's header credential, which the broker resolves per request; a server in its own sandbox has its relay address and relay token, which reach only its relay listener"},
	{Struct: StructProxyConfig, Field: "ActivityIgnoreHosts", Class: ClassExempt, Rule: RuleExempt, Variant: "the macOS boot hosts whose allowed requests are not idle activity; it only narrows what counts, no credential"},
	{Struct: StructProxyConfig, Field: "ExtraRoutes", Class: ClassExempt, Rule: RuleExempt, Variant: "each proxied extra container's name, in-cluster address and ports; no credential"},
	{Struct: StructProxyConfig, Field: "MCPApproveEach", Class: ClassExempt, Rule: RuleExempt, Variant: "the approve_each marker, its wait windows and its send-once switch; policy content, no credential"},
	{Struct: StructProxyConfig, Field: "MCPBindings", Class: ClassExempt, Rule: RuleExempt, Variant: "SHA-256 of each harness's MCP token and its server keys; a digest, never the token"},

	// Grant eligibility is classified even when approval has withheld its dispatch value.
	{Struct: StructGrantKind, Field: "api_key", Variant: "own namespace", Class: ClassOwn, Rule: RuleOwnerOnlyOwn},
	{Struct: StructGrantKind, Field: "api_key", Variant: "operator/shared", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassAPIKey, Reason: ReasonPlacementCredential, ViaOrg: true},
	{Struct: StructGrantKind, Field: "env_secret", Variant: "own namespace", Class: ClassOwn, Rule: RuleOwnerOnlyOwn},
	{Struct: StructGrantKind, Field: "env_secret", Variant: "operator/shared", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassEnvSecret, Reason: ReasonPlacementCredential},
	{Struct: StructGrantKind, Field: "file_secret", Variant: "own namespace", Class: ClassOwn, Rule: RuleOwnerOnlyOwn},
	{Struct: StructGrantKind, Field: "file_secret", Variant: "operator/shared", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassFileSecret, Reason: ReasonPlacementCredential},
	{Struct: StructGrantKind, Field: "github_token", Class: ClassBrokered, Rule: RuleViaOrgRefuse, Delivery: ClassGitHubToken, Reason: ReasonPlacementCredential, ViaOrg: true},

	// Grant kinds with no SandboxSpec field.
	{Struct: StructGrantKind, Field: "ssh_key", Variant: "own key", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructGrantKind, Field: "ssh_key", Variant: "operator key", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassSSHKey, Reason: ReasonPlacementCredential},
	{Struct: StructGrantKind, Field: "git_pat", Variant: "helper shape, own", Class: ClassOwn, Rule: RuleAllow},
	{Struct: StructGrantKind, Field: "git_pat", Variant: "helper shape, operator", Class: ClassOperator, Rule: RuleDelivery, Delivery: ClassGitPATHelper, Reason: ReasonPlacementCredential},
	{Struct: StructGrantKind, Field: "cloud_sts", Class: ClassBrokered, Rule: RuleNotConfigured, Delivery: ClassCloudSTS, Reason: ReasonPlacementCredential},
}

// Entries returns the rows covering one field of a struct.
func Entries(structName, field string) []Entry {
	var out []Entry
	for _, e := range Table {
		if e.Struct == structName && e.Field == field {
			out = append(out, e)
		}
	}
	return out
}

// Unclassified lists the exported fields of runner.SandboxSpec and
// runner.ProxyConfig, and the top-level fields of ProxyConfig.Policy, that the
// table does not name, as "Struct.Field" or "ProxyConfig.Policy.Field".
func Unclassified() []string {
	return slices.Concat(
		unclassifiedIn(StructSandboxSpec, reflect.TypeFor[runner.SandboxSpec]()),
		unclassifiedIn(StructProxyConfig, reflect.TypeFor[runner.ProxyConfig]()),
		unclassifiedPaths(StructProxyConfig, "Policy", reflect.TypeFor[types.RunPolicySpec]()),
		NestedUnclassified(),
	)
}

// unclassifiedPaths lists the exported fields of t, the type of struct.field,
// that no row names by Path (a row for "A.B" names A). One level: a field of a
// field is its row's to describe. Residual, by design: a child of a nested
// carrier (Policy.LLMInspection, Resources, ...) inherits that row's rule once
// it is listed in the nested manifest (nestedFields), so a manifest addition
// under Policy is a classification decision for review, not a mechanical
// edit. The closed-schema walk still refuses an unlisted child.
func unclassifiedPaths(structName, field string, t reflect.Type) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		covered := slices.ContainsFunc(Entries(structName, field), func(e Entry) bool {
			return e.Path == f.Name || strings.HasPrefix(e.Path, f.Name+".")
		})
		if !covered {
			out = append(out, structName+"."+field+"."+f.Name)
		}
	}
	return out
}

func unclassifiedIn(name string, t reflect.Type) []string {
	var out []string
	for i := range t.NumField() {
		if f := t.Field(i); f.IsExported() && len(Entries(name, f.Name)) == 0 {
			out = append(out, name+"."+f.Name)
		}
	}
	return out
}
