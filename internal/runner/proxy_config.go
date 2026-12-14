// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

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
	// LLMSecretHeaders is proxy.Config.LLMSecretHeaders: a gateway's extra headers whose values the proxy resolves
	// from their grants, like Injection; omitted when empty.
	LLMSecretHeaders []proxy.InjectionConfig `json:"llm_secret_headers,omitempty"`
	// LLMLaptopGateways is proxy.Config.LLMLaptopGateways: the LLMUpstreams values an admin allowed on a person's managed runner.
	LLMLaptopGateways []string `json:"llm_laptop_gateways,omitempty"`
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
	ModelBudget     *proxy.ModelBudgetConfig            `json:"model_budget,omitempty"`     // proxy.Config.ModelBudget: the run's model budget; nil when no budget binds the run
	// MCPApproveEach is proxy.Config.MCPApproveEach: set exactly when a dispatched tool rule is
	// approve_each, so an older proxy refuses the config and the run does not start on it.
	MCPApproveEach      *proxy.MCPApproveEachConfig `json:"mcp_approve_each,omitempty"`
	ActivityIgnoreHosts []string                    `json:"activity_ignore_hosts,omitempty"` // proxy.Config.ActivityIgnoreHosts: hosts whose allowed requests are not activity
	NoNetwork           bool                        `json:"no_network,omitempty"`            // proxy.Config.NoNetwork: a run launched with the no-network wall preset
	TLSPostQuantum      string                      `json:"tls_post_quantum,omitempty"`      // proxy.Config.TLSPostQuantum: require, or "" for report
	ReserveMustRecord   bool                        `json:"reserve_must_record,omitempty"`   // proxy.Config.ReserveMustRecord: set only on a run this server's substrate starts
	ExtraRoutes         []proxy.ExtraRoute          `json:"extra_routes,omitempty"`          // proxy.Config.ExtraRoutes: set only by the control plane at dispatch (ExtraRouteReserver)
	// Outage is the run's outage terms (#4082); nil for the default ones, so an older proxy never sees the key.
	Outage *proxy.OutageConfig `json:"outage,omitempty"`
	// Trace is proxy.Config.Trace: set only for a traced run, so an older proxy never sees the key.
	Trace *proxy.TraceConfig `json:"trace,omitempty"`
}
