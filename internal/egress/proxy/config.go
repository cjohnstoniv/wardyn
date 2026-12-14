// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/ipguard"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Config is the wardyn-proxy sidecar configuration, loaded from a JSON file
// via the -config flag, or from stdin on Docker. The run token authenticates the sidecar to the
// control plane's internal endpoints (verified via identity.Provider.Verify
// with audience "wardyn-internal"); it is NOT a secret usable outside the
// platform. Injected PER-RUN credential VALUES never appear here — each is
// minted at startup from the broker and held only in proxy memory
// (InjectionConfig below carries a grant_id, never a value). One exception:
// UpstreamProxyURL below can embed the OPERATOR's own corporate-proxy
// credential, a genuine third-party secret that IS part of this struct (see
// its own doc). RunToken and MITMCAKeyPEM likewise ARE part of this struct,
// so they persist wherever the sidecar's own rendered config does: the
// proxy's memory, and the run's sealed run_proxy_configs row (#1176), which a
// revive rebuilds the proxy from and which is deleted when the run goes
// terminal. No container holds it at rest.
type Config struct {
	// RunID is the governed run this sidecar serves.
	RunID uuid.UUID `json:"run_id"`
	// ControlPlaneURL is the base URL of wardynd's internal TLS listener (e.g.
	// "https://wardynd:8443"). http:// is refused unless the host is loopback
	// (hoptls.CheckURL).
	ControlPlaneURL string `json:"control_plane_url"`
	// ControlPlaneCAPEM is wardynd's internal CA (internal/hoptls), the ONLY
	// root this sidecar trusts for control-plane calls. Required with an
	// https ControlPlaneURL.
	ControlPlaneCAPEM string `json:"control_plane_ca_pem,omitempty"`
	// ControlPlanePeerID is the run's SPIFFE ID. Set, every control-plane call presents that run's
	// X.509-SVID from the SPIRE agent as its client certificate (control_mtls.go), beside the run token;
	// the internal CA pin is unchanged. Needs an https ControlPlaneURL.
	ControlPlanePeerID string `json:"control_plane_peer_id,omitempty"`
	// RunToken authenticates internal calls (Authorization: Bearer <token>).
	RunToken string `json:"run_token"`
	// ControlPlaneAudience is "" for a run's own proxy, or MCPSandboxAudience for an MCP sandbox's proxy,
	// which then carries only the fields validateMCPSandboxConfig allows (mcp_sandbox_config.go).
	ControlPlaneAudience string `json:"control_plane_audience,omitempty"`
	// Policy is the compiled egress allowlist / method rules / first-use flag.
	Policy types.RunPolicySpec `json:"policy"`
	// LiveDenies are hosts a live egress edit denied; set only by WithLiveDenies, checked before every allow.
	LiveDenies []string `json:"live_denies,omitempty"`
	// Injection rules drive proxy-side credential injection (plain HTTP only).
	// Each rule carries the grant_id the secret is minted from at startup.
	Injection []InjectionConfig `json:"injection,omitempty"`
	// Listen is the proxy listen address (default ":3128").
	Listen string `json:"listen,omitempty"`
	// SigninListen, when set, opens the person's desktop sign-in lane on this
	// address (desktop_signin_lane.go): CONNECT tunnels only, admitted by an
	// open sign-in's credential, never terminated. Empty = no lane.
	SigninListen string `json:"signin_listen,omitempty"`
	// AllowedPeers, when set, are the only source networks the proxy serves; a
	// connection from any other address is closed before a byte is read. The
	// Docker runner sets the run's own network here under
	// WARDYN_DOCKER_PROXY_SANDBOX_PEERS_ONLY. Empty serves any peer.
	AllowedPeers []netip.Prefix `json:"allowed_peers,omitempty"`
	// DecisionBufferSize caps the async decision-log buffer (default 1024).
	DecisionBufferSize int `json:"decision_buffer_size,omitempty"`
	// DecisionSpoolDir is a spool directory shared with runnerd, absent on org substrates. No runner
	// sets it since runners send decisions to DecisionSink; a runnerd from before that change still
	// does, with this proxy image when it follows the organisation's. That local spool writes no version-3
	// record: its rows carry no policy version and no TLS groups.
	DecisionSpoolDir string `json:"decision_spool_dir,omitempty"`
	// SelfLapse (k8s runners only) closes the proxy until its first renew and
	// ends it, terminally, at the last successful renew's send time plus
	// RunTokenTTL. Set only with DecisionSink.
	SelfLapse bool `json:"self_lapse,omitempty"`
	// DecisionSink (runners) streams decisions to runnerd, the only spool
	// writer, instead of a shared DecisionSpoolDir.
	DecisionSink *DecisionSinkConfig `json:"decision_sink,omitempty"`
	// ReserveMustRecord has the proxy reserve each must-record send at the control plane before it forwards it. It
	// acts only with the control-plane decision sink (no decision_sink, no decision_spool_dir). The server sets it
	// only for a proxy image proven to load it.
	ReserveMustRecord bool `json:"reserve_must_record,omitempty"`
	// HardDeny (k8s runners only) refuses in-cluster names and addresses before
	// the InternalHosts lift, for agent egress.
	HardDeny *HardDenyConfig `json:"hard_deny,omitempty"`
	// MITMCACertPEM / MITMCAKeyPEM are the OPTIONAL TLS-MITM certificate authority
	// (PEM). When both are set AND content inspection is enabled, the proxy
	// TLS-terminates opaque CONNECT tunnels to known LLM hosts (Anthropic/OpenAI)
	// to inspect the subscription-OAuth path. The CA PRIVATE KEY stays in proxy
	// memory only; the sandbox trusts only the CA's public cert (delivered to its
	// trust store by the driver). Empty => opaque passthrough (no MITM).
	MITMCACertPEM string `json:"mitm_ca_cert_pem,omitempty"`
	MITMCAKeyPEM  string `json:"mitm_ca_key_pem,omitempty"`
	// MITMHosts are OPERATOR-CONFIGURED corp artifact hosts (exact hostnames) this
	// proxy is permitted to TLS-MITM in addition to the built-in LLM hosts, so a
	// corporate registry token can be injected on the wire. See isMITMHost's trust
	// boundary: this is a tight per-host operator allowlist compiled at dispatch
	// from the site-config artifact overrides — NOT attacker-reachable (the sandbox
	// cannot set it), NEVER a wildcard, and only meaningful with a paired injection
	// rule that supplies the operator's OWN token. Empty => LLM hosts only.
	MITMHosts []string `json:"mitm_hosts,omitempty"`
	// GitGrants is the git-broker per-repo allowlist: canonical "<org>/<repo>" ->
	// the github_token grant id to mint from, backing the /wardyn/gh/ route so the
	// sandbox reaches only its granted repos (never all of github.com) and the token
	// stays proxy-side. Compiled at dispatch from the run's github grants. Empty =>
	// the git-broker route always 403s (no repo brokered).
	GitGrants map[string]uuid.UUID `json:"git_grants,omitempty"`
	// GitReadRefs is the ref-scoped repositories among GitGrants: canonical "<org>/<repo>" -> the refs a fetch
	// may start from (types.GitHubReadRefAllowed). A key present makes the repository ref-scoped, whatever its
	// list; an empty list reads nothing. Empty map: no repository is ref-scoped. An older proxy refuses the key
	// at start (strict decode), so a ref-scoped run never starts unscoped.
	GitReadRefs map[string][]string `json:"git_read_refs,omitempty"`
	// GitPushWithheld names the broker hosts whose pushes this run's effective
	// capabilities withhold (no code_write), each with the forge's name for the
	// refusal: "github.com" -> "GitHub" on the /wardyn/gh/ route, an Azure DevOps
	// git_pat host -> "Azure DevOps" on /wardyn/git/. The broker refuses a push
	// there before anything mints. Empty => no push withheld.
	GitPushWithheld map[string]string `json:"git_push_withheld,omitempty"`
	// PATGrants is the git_pat broker's per-HOST allowlist: canonical lower-case
	// host -> the git_pat grant id to mint from, backing the /wardyn/git/ route.
	//
	// It is the non-GitHub half of the same idea as GitGrants, and it exists to
	// close an asymmetry rather than to add a feature: a github_token never
	// enters the sandbox, while a git_pat for GitLab or Azure DevOps was handed
	// to the in-sandbox credential helper and was therefore resident for the
	// life of the run. The grant kind's own doc calls that "the OPPOSITE of
	// api_key", because git-over-HTTPS is an opaque CONNECT tunnel the proxy
	// cannot inject Basic-auth into.
	//
	// This route removes the tunnel: agent-run rewrites those hosts to a
	// PLAIN-HTTP broker path, so the proxy terminates the request, mints
	// server-side and injects the credential itself. The PAT never reaches the
	// sandbox.
	//
	// Keyed per HOST, with the grant's own scope beside it: a PAT carries whatever
	// scope the operator issued it with and Wardyn cannot narrow the credential,
	// but it can narrow the RUN. A narrowed grant's repos and read-only axes are
	// enforced here, before any mint (pat_scope.go). Empty => the route always 403s.
	PATGrants map[string]PATGrant `json:"pat_grants,omitempty"`
	// BrokeredPATGrantIDs is every git_pat grant id of the run while the PAT
	// broker is on. handleBrokerMint refuses a sandbox-supplied mint naming one:
	// PATGrants is keyed per host and narrowed (a shadowed, vetoed or withheld
	// grant is absent from it), but each of those is still a stored PAT this
	// run's token could mint raw through the relay. Empty with the broker off.
	// An older proxy image refuses this key at start (strict decode), so the
	// proxy image is upgraded with wardynd.
	BrokeredPATGrantIDs []uuid.UUID `json:"brokered_pat_grant_ids,omitempty"`
	// ResidentMints are the run's runner_resident ssh_key and git_pat grants,
	// set only on a runner's own proxy (design 0.9 §7.4). handleBrokerMint answers
	// a mint of one locally, after its brokered refusals and before the relay, and
	// never at or past its ExpiresAt. The org's stored copy holds each Token's
	// placeholder; the runner fills its own copy from its keystore.
	ResidentMints []ResidentMint `json:"resident_mints,omitempty"`
	// ADOGrant is the run's per-person Azure DevOps grant, which drives the
	// REST gate (ado_gate.go, ado_grants.go). Nil == the gate is off. ONE grant
	// per sidecar: the gate is keyed by host, and every organisation shares
	// dev.azure.com, so a second grant could only overwrite the first one's
	// organisation pin. LoadConfigBytes still reads the older ado_grants list,
	// and refuses one with more than one entry.
	ADOGrant *ADOGrantConfig `json:"ado_grant,omitempty"`
	// AzureGates are the run's azure_foundry route gates, one per row (azure_gate.go). Empty == off.
	// Omitempty and set only for a run with such a row: an older proxy refuses a key it does not know.
	AzureGates []AzureGateConfig `json:"azure_gates,omitempty"`
	// GitHubAPI is the run's GitHub CLI grant, which drives the api.github.com
	// door (github_api.go). Nil == off. Omitempty for the reason AzureGates is.
	GitHubAPI *GitHubAPIGrant `json:"github_api,omitempty"`
	// AzureARM is the run's Azure CLI grant, which drives the
	// management.azure.com door (azure_arm_door.go). Nil == off. Omitempty for the
	// reason AzureGates is.
	AzureARM *AzureARMGrant `json:"azure_arm,omitempty"`
	// AWSSigV4 is the run's AWS SigV4 re-signing grant (aws_sigv4.go, WARDYN_AWS_SIGV4_AT_PROXY).
	// Nil == off. Omitempty for the reason AzureGates is.
	AWSSigV4 *AWSSigV4Config `json:"aws_sigv4,omitempty"`
	// KubeAPI is the run's kubectl grant, which drives the door on its row's
	// API server (kube_api_door.go). Nil == off. Omitempty for the reason
	// AzureGates is.
	KubeAPI *KubeAPIGrant `json:"kube_api,omitempty"`
	// MITMLLM reports whether TLS-MITM of the BUILT-IN LLM hosts (Anthropic/OpenAI)
	// is actually intended for this run — i.e. subscription credential injection OR
	// intercept_tls content inspection. Dispatch also mints the per-run CA for
	// artifact token injection (MITMHosts), so "a CA exists" no longer implies "LLM
	// MITM was wanted"; without this flag an artifact-only run would TLS-terminate a
	// direct CONNECT to Anthropic/OpenAI it was never asked to. Empty/false => the
	// LLM hosts stay opaque passthrough even when a CA is present for artifact hosts.
	MITMLLM bool `json:"mitm_llm,omitempty"`
	// UpstreamProxyURL is the OPTIONAL corporate parent/upstream proxy that this
	// sidecar chains its egress through (http[s]://[user:pass@]host[:port]). In a
	// locked-down corporate network the sandbox host has NO direct internet route
	// — the org's HTTP CONNECT proxy is the only way out (and is frequently a
	// PRIVATE address). When set, forward-egress dials are issued as
	// CONNECT <real-host> to this proxy; control-plane calls to wardynd never
	// traverse it. Any embedded credential persists wherever this struct's own
	// rendered config does — proxy memory while running, and the run's sealed
	// run_proxy_configs row until the run goes terminal (#1176; like RunToken,
	// above) — and is masked from all decision-log/stdout output. Empty =>
	// direct dial (backward-compatible).
	//
	// SOURCE vs TRANSPORT: the only source is the persisted site-config
	// (upstream_proxy_secret_ref, admin-authored via PUT /api/v1/site-config).
	// It is resolved per dispatch by resolveRunUpstreamProxy
	// (internal/api/runs_dispatch.go) through resolveUpstreamProxyURL (which
	// lives in internal/api/runs_bedrock.go), audited as
	// run.upstream_proxy.resolve on resolve success/failure, and merely
	// TRANSPORTED here by the run's ProxyConfig (on the sidecar's stdin on
	// Docker, internal/runner/docker/driver_proxy_revive.go).
	UpstreamProxyURL string `json:"upstream_proxy_url,omitempty"`
	// UpstreamProxyNoProxy is the upstream's BYPASS list
	// (SiteConfig.UpstreamProxyNoProxy, forwarded verbatim): host/domain
	// suffixes and CIDRs this sidecar dials DIRECTLY instead of CONNECTing
	// through UpstreamProxyURL. It is the operator-hop equivalent of the
	// NO_PROXY the sandbox already honours internally. This sidecar vets the
	// name on the upstream branch too (egressTarget): an endpoint that resolves
	// into blocked space is denied HERE (builtin:private-ip), and one that does
	// not is handed to the corporate forward proxy, whose own routing decides
	// whether it can be reached. An entry is for a host this sidecar can itself
	// resolve and reach; either way the bypass is what moves the dial local.
	//
	// It is a ROUTING list only: a bypassed dial falls through to the same
	// unconditional private/reserved-IP guard an unproxied dial does, so it
	// never makes a private address reachable on its own (InternalHosts above
	// is the one lift, and the two compose), and it grants no policy allow.
	// Control-plane authored, same trust boundary as TrustedCAPEM/
	// InternalHosts — the sandbox cannot set it. Empty (the default) => every
	// forward dial chains through the upstream, byte-identical to today.
	UpstreamProxyNoProxy []string `json:"upstream_proxy_no_proxy,omitempty"`
	// TrustedCAPEM is the OPERATOR's corporate CA bundle (WARDYN_TRUSTED_CA_FILE,
	// wardynd's Config.TrustedCAPEM), forwarded verbatim per run so THIS
	// sidecar's forward/egress transport additionally trusts a corporate
	// TLS-inspecting middlebox on the path to the real upstream. Never the
	// control-plane transport, which trusts ControlPlaneCAPEM alone. Control-plane
	// authored, same trust boundary as MITMCACertPEM/MITMCAKeyPEM above — the
	// sandbox cannot set it. Empty (the default) => system roots only,
	// byte-identical to today.
	TrustedCAPEM string `json:"trusted_ca_pem,omitempty"`
	// InternalHosts are the operator-declared internal hostnames
	// (SiteConfig.InternalHosts, forwarded verbatim) eligible for the
	// private-IP-guard lift in Proxy.vetHost — an admin-declared exception for a
	// specific in-cluster/CGNAT service name, never attacker-reachable (the
	// sandbox cannot set this). Empty (the default) => no lift, byte-identical
	// to today.
	InternalHosts []types.InternalHost `json:"internal_hosts,omitempty"`
	// LLMUpstreams maps a public vendor host ("api.anthropic.com" /
	// "api.openai.com") to the run's model provider's base URL (a custom
	// endpoint or route-through gateway, set at dispatch) that the
	// /wardyn/llm/* brokered routes dial instead of the vendor host. Control-plane-authored, same trust boundary
	// as TrustedCAPEM/InternalHosts above — the sandbox cannot set this. Empty
	// (the default) => every brokered LLM route dials the vendor host,
	// byte-identical to today.
	LLMUpstreams map[string]string `json:"llm_upstreams,omitempty"`
	// LLMChannelHosts maps a model host to the vendor whose request schema the
	// content scanner reads on it (api.anthropic.com or api.openai.com): an
	// azure_foundry endpoint, which speaks one of the two dialects, or a Claude
	// subscription provider's route-through host, which speaks Anthropic's. It feeds
	// host classification only, never LLMUpstreams' reverse lookup (llm_channel_hosts.go).
	// Control-plane-authored; omitempty because an older proxy refuses a key it does not know.
	LLMChannelHosts map[string]string `json:"llm_channel_hosts,omitempty"`
	// LLMHeaders maps a gateway host (the host of an LLMUpstreams value) to the non-secret headers set on
	// every request to it, after the credential (extra_headers.go). Control-plane-authored, same trust
	// boundary as LLMUpstreams; omitempty because an older proxy refuses a key it does not know. Empty
	// (the default) => a gateway request carries what it always has.
	LLMHeaders map[string]map[string]string `json:"llm_headers,omitempty"`
	// LLMSecretHeaders are a gateway's extra headers whose values the proxy resolves like a credential (secret_headers.go).
	LLMSecretHeaders []InjectionConfig `json:"llm_secret_headers,omitempty"`
	// LLMLaptopGateways are the LLMUpstreams values whose provider an admin allowed on a person's managed
	// runner; the placement gate reads it and the proxy does not. omitempty because an older proxy refuses a
	// key it does not know.
	LLMLaptopGateways []string `json:"llm_laptop_gateways,omitempty"`
	// LLMUnavailableDetail is what the brokered-LLM 404 says about WHY no
	// credential is behind this run's LLM route, composed by the control plane at
	// dispatch (internal/api's llmUnavailableDetail) because only it knows the
	// deployment's model-provider posture — the sidecar knows only that no
	// injection rule matched. Control-plane-authored, same trust boundary as
	// LLMUpstreams above; the sandbox cannot set it. Empty (the default) => the
	// route's own generic detail, plus the below-policy clause either way
	// (proxyLLMRequest).
	LLMUnavailableDetail string `json:"llm_unavailable_detail,omitempty"`
	// LocalModels maps a local_model provider's base URL (always also an
	// LLMUpstreams value) to the model allowlist and request bounds the
	// brokered route holds every request to it to (local_model.go).
	// Control-plane-authored, same trust boundary as LLMUpstreams; omitempty
	// because an older proxy refuses a key it does not know. Empty (the
	// default) => no local model route, byte-identical to today.
	LocalModels map[string]types.LocalModelSettings `json:"local_models,omitempty"`
	// AllowedModels is the run's allowed_models list: when set, a request to a hosted model
	// provider (a brokered or terminated Anthropic, OpenAI or Bedrock route) names one of these
	// models exactly or is refused (allowed_models.go). It applies to the whole run, not a
	// route: the limit is one governance value for the run, and a per-route map would let a
	// provider the map missed through. Control-plane-authored; omitempty because an older proxy
	// refuses a key it does not know, and a pointer so `[]` survives the wire. Unset (the default) =>
	// off, byte-identical to today; `[]` => set and empty, every model refused.
	AllowedModels *[]string `json:"allowed_models,omitempty"`
	// ModelBudget is the run's model budget: the tokens it may spend and the model calls it may make
	// per minute (model_budget.go). Control-plane-authored; omitempty because an older proxy refuses a key
	// it does not know. Nil (the default) => no budget, byte-identical to today.
	ModelBudget *ModelBudgetConfig `json:"model_budget,omitempty"`
	// BedrockRoutes maps each Bedrock gateway a run's provider names by its own address
	// (bedrock.base_url) to the base path its Bedrock API is served under ("" at the root). AWS's
	// endpoint names (isBedrockHost) do not identify such a host, so this is what makes it a model host
	// of Bedrock shape for the allowed_models gate: a request under the base path is read as
	// /model/{id}/{op}, and any other request that is not a read is refused. Sent only with
	// AllowedModels. Control-plane-authored; omitempty because an older proxy refuses a key it does
	// not know.
	BedrockRoutes map[string]string `json:"bedrock_routes,omitempty"`
	// ProviderModels maps a model provider's address (an LLMUpstreams value, or a vendor's https://host
	// when the provider sends to it) to the models that provider lists: a model call to that host and
	// port names one of them exactly or is refused (provider_models.go), after the AllowedModels gate.
	// Control-plane-authored; omitempty because an older proxy refuses a key it does not know. Empty
	// (the default) => no provider list, byte-identical to before.
	ProviderModels map[string][]string `json:"provider_models,omitempty"`
	// InferencePaths maps a model provider's address (an LLMUpstreams value) to the model routes its provider
	// declares (inference_paths.go): a POST to that host and port whose path matches one is metered in its shape.
	// Control-plane-authored; omitempty because an older proxy refuses a key it does not know. Empty (the default)
	// => metering is byte-identical to before.
	InferencePaths map[string][]types.ProviderInferencePath `json:"inference_paths,omitempty"`
	// AliasOrigins maps each alias host of a model provider (alias_hosts) to its base_url's host:port, so the
	// alias is that provider's gateway (originHost) whether or not the provider's grant, whose rule lists the
	// same names, reaches the run: a withheld grant leaves no alias outside the model limits its base host is
	// held to. Control-plane-authored; omitempty because an older proxy refuses a key it does not know, and set
	// only for a provider with alias hosts.
	AliasOrigins map[string]string `json:"alias_origins,omitempty"`
	// ProviderDeployments maps a model provider's address (a ProviderModels key) to its gateway's deployment ids,
	// the listed model each serves, and the gateway's own deployment routes (provider_deployments.go). Control-
	// plane-authored; omitempty because an older proxy refuses a key it does not know. Empty (the default) => a
	// request that names a deployment is judged as before.
	ProviderDeployments map[string]ProviderDeploymentsConfig `json:"provider_deployments,omitempty"`
	// ProviderNames maps a model provider's address (an LLMUpstreams value) to the provider's name as people see
	// it: a refusal on that host and port names the provider, never the address (hostPortLabel), and carries it in
	// X-Wardyn-Provider. No credential. Empty (the default) => a gateway is named by the vendor it fronts.
	ProviderNames map[string]string `json:"provider_names,omitempty"`
	// GatewayIdentity lists the routes that carry the run's signed identity
	// (gateway_identity.go). Control-plane-authored, same trust boundary as
	// LLMUpstreams; it holds no token and no key. Empty (the default) => off,
	// byte-identical to before; omitempty because an older proxy refuses a key
	// it does not know.
	GatewayIdentity []GatewayIdentityRoute `json:"gateway_identity,omitempty"`
	// RunnerLocalModels names the LocalModels entries (each AllowOnLaptopRunners) whose server is
	// on the runner's own computer: the runner relays that one port from its relay address, the
	// address the control plane resolves to on a runner, and vetTrustedHost admits that address
	// for that host and port alone. Set only by a runner's Docker driver once its relay serves the
	// port (runner/docker prepareProxy), which removes it from every other config; never by the
	// control plane. Empty (the default) => byte-identical to before.
	RunnerLocalModels []string `json:"runner_local_models,omitempty"`
	// Unattended marks a run nobody is driving (a non-interactive task run).
	// A push that touches a push_rules.require_review_paths entry is then
	// refused outright rather than held for a decision nobody is waiting to
	// make (push_hold.go). Control-plane-authored at dispatch; false (the
	// default) holds.
	Unattended bool `json:"unattended,omitempty"`
	// ScrubResponses replaces every credential this proxy holds in the
	// responses it relays from a destination on an intercepted or broker route
	// (scrub.go), so an echo of a request header cannot hand the sandbox a
	// value the proxy added. WARDYN_PROXY_RESPONSE_SCRUB at dispatch; false
	// (the default) relays responses verbatim.
	ScrubResponses bool `json:"scrub_responses,omitempty"`
	// CanonicalPushRepos names a held push over a git_pat grant to github.com
	// by its repository lowercased and without ".git" (patPushTarget), the
	// App lane's form, so one decision covers every spelling of it.
	// WARDYN_PUSH_HOLD_CANONICAL_REPOS at dispatch; false (the default) names
	// the path as git spelled it.
	CanonicalPushRepos bool `json:"canonical_push_repos,omitempty"`
	// PushHoldRemovals has the review rules also hold a push that removes a
	// path they claim from a branch it updates (forgeRepo.removedFromTip), on
	// a forge the broker reads. WARDYN_PUSH_HOLD_REMOVALS at dispatch, sent
	// only for a run with review paths; false judges only what a push
	// introduces.
	PushHoldRemovals bool `json:"push_hold_removals,omitempty"`
	// RunInputs has the proxy serve the run's inputs on routeRunInputs, which the staging before the task
	// reads. Set only for a run created with inputs; unset, the route answers 404, so a run with none has no such door.
	RunInputs bool `json:"run_inputs,omitempty"`
	// VM marks a run whose only client is wardyn-vmnet, the network relay of a
	// desktop VM (vmnet_flows.go): the port rule is on whatever PortRule says,
	// and vmnet's two-stage CONNECT and refusal reports are honoured. Set only
	// by the Docker runner that relays a linux_vm run's guest through
	// wardyn-vmnet (runner/docker prepareProxy); never by the control plane,
	// and never for a container run or a Kubernetes VM pod.
	VM bool `json:"vm,omitempty"`
	// GuestSensorToken authenticates the in-guest kernel sensor of a Linux VM run to this proxy
	// (guest_sensor.go); GuestSensorProxyKey authenticates this proxy to wardynd's guest-sensor doors and
	// never reaches the guest. Set and cleared together, by the runner and proxy-image gates; omitempty, so a
	// config without them is byte-for-byte what an older proxy accepts.
	GuestSensorToken    string `json:"guest_sensor_token,omitempty"`
	GuestSensorProxyKey string `json:"guest_sensor_proxy_key,omitempty"`
	// PortRule is the container runs' port rule (port_rule.go): "" or "off"
	// (today: a bare host is open on every port), "dry_run" (nothing refused,
	// the allows the rule would refuse are marked) or "on". wardynd's
	// WARDYN_EGRESS_PORT_RULE; any other value refuses to start.
	PortRule string `json:"port_rule,omitempty"`
	// EgressCandidate is the candidate allowlist of the run's unit (candidate.go): every allow is checked against it
	// and labelled, and nothing is refused or held because of it. Unset on a run whose unit has none.
	EgressCandidate *EgressCandidateConfig `json:"egress_candidate,omitempty"`
	// Attribution names the policy that governs this run, for the refusals the
	// policy decided (refusal_attribution.go). Control-plane-authored at dispatch
	// for a run under a governance profile, or any run when the site sets
	// policy_help; nil otherwise. LoadConfigBytes re-projects it, so what the
	// proxy writes into a header is never a value policyref.Project refused. An
	// older proxy image refuses this key at start (strict decode), so the proxy
	// image is upgraded before wardynd.
	Attribution *policyref.Ref `json:"attribution,omitempty"`
	// PushRuleSets are the push content rules per SCM entry (provider host and
	// organisation): the git route applies the set of the entry that owns the
	// remote (types.PushRulesForRemote), and a remote whose entry has no set has
	// no content rules. They are the product after the ceiling, so a config that
	// carries them carries NO Policy.PushRules: the dispatch plan fans the
	// policy's block out to one set per entry it brings, and LoadConfigBytes
	// refuses both together, so a run is on one regime or the other and a reader
	// can never take the wrong block first. Control-plane authored; nothing sets
	// it until the git route reads it.
	PushRuleSets []types.PushRuleSet `json:"push_rule_sets,omitempty"`
	// PushRuleBase is the run's push rules as the ceiling left them: what an
	// entry with no set of its own is held to (a PAT or an App reaches more than
	// the entries the run brought). A set only ever adds to it. Carried beside
	// PushRuleSets and never beside Policy.PushRules.
	PushRuleBase *types.PushRulesSpec `json:"push_rule_base,omitempty"`
	// ForgeHosts are the code hosts Wardyn knows for this run: the public ones
	// (types.PublicForgeHosts), site config (SCM hosts and Git provider rows)
	// and the run's git_pat and ssh_key grants. While deny_all is in force the
	// proxy refuses a connection to one of them unless a door serves it
	// (push_deny_all_forge.go). Set, never empty, exactly when the run's push
	// rules set deny_all: an older proxy refuses the key, and a runner that does
	// not name forge_hosts is refused the run.
	ForgeHosts []string `json:"forge_hosts,omitempty"`
	// ActivityIgnoreHosts are hosts whose allowed requests are not the run working, so they do not move its
	// idle clock (egress.CountsAsActivityFor): a macOS guest's Apple boot hosts, on a run that allows them. A VM
	// guest's request on the vmnet relay lane never counts either (egress.Request.Relayed), whatever its host.
	// Control-plane-authored and omitted when empty, because an older proxy refuses a key it does not know.
	ActivityIgnoreHosts []string `json:"activity_ignore_hosts,omitempty"`
	// HarnessToolRules are the tool rules per included harness, also the product
	// after the ceiling, and likewise exclusive of Policy.ToolRules. The approval
	// route evaluates the set of the harness that raised the call
	// (types.ToolEffectForHarness) and never another's; a harness with no entry
	// is held for a human. The harness id comes from the proxy's own binding of
	// the caller, never from the request body (types.HarnessToolRules). Control-plane
	// authored; nothing sets it until the approval route reads it.
	HarnessToolRules []types.HarnessToolRules `json:"harness_tool_rules,omitempty"`
	// HarnessCredentials are the SHA-256 digests of the per-harness credentials the
	// approval route reads the caller's harness from (a Bearer token the harness's
	// wardyn-toolgate sends). Digests only: the plaintext never enters this config,
	// a log or an audit row. A call with no credential, or one that matches none, has
	// no harness and is held for a human.
	HarnessCredentials []types.HarnessCredential `json:"harness_credentials,omitempty"`
	// ViaOrgRoutes are the destinations of this run's via_org grants (design 0.9 §7.3), on a runner's
	// proxy only: a request for one is forwarded to the organisation, which injects the credential.
	// Each names its grant and destination host, never the rule or a secret name.
	ViaOrgRoutes []ViaOrgRoute `json:"via_org_routes,omitempty"`
	// MCPServers are the run's remote MCP servers. The broker route
	// (mcp_broker.go) is the only path to each: none is in the allowlist, a
	// direct request to one is refused while it is attached, and its header
	// credential is the broker's alone, never an Injection rule.
	MCPServers []MCPServerConfig `json:"mcp_servers,omitempty"`
	// MCPBindings bind each harness's MCP token, by SHA-256 digest, to the
	// servers turned on for it. Digests only: the token is in that harness's
	// configuration, never here.
	MCPBindings []MCPBinding `json:"mcp_bindings,omitempty"`
	// MCPApproveEach is set exactly when a dispatched tool rule is approve_each; see
	// MCPApproveEachConfig. An older proxy refuses the key, so the run does not start on it.
	MCPApproveEach *MCPApproveEachConfig `json:"mcp_approve_each,omitempty"`
	// ExtraRoutes are the run's extra containers in pods of their own (extra_routes.go); the control plane's alone.
	ExtraRoutes []ExtraRoute `json:"extra_routes,omitempty"`
	// MCPRelayInbound is an MCP sandbox proxy's relay listener (mcp_relay_inbound.go); required with, and
	// only with, the MCP sandbox audience.
	MCPRelayInbound *MCPRelayInboundConfig `json:"mcp_relay_inbound,omitempty"`
	// RelayScrubValues is an MCP sandbox proxy's list of its server's own secret values, scrubbed from
	// every answer its relay listener sends. It never joins the scan corpus, and the LLM scan switch
	// does not touch it. Only an MCP sandbox's proxy carries it.
	RelayScrubValues []string `json:"relay_scrub_values,omitempty"`
	// DisableModelUsage turns off the per-call model-token meter, which is on by
	// default with nothing in the config. Only an admin's opt-out sets it, so a
	// default config still loads on an older proxy, which refuses this key.
	DisableModelUsage bool `json:"disable_model_usage,omitempty"`
	// NoNetwork is a run launched with the no-network wall preset: every sandbox request is refused
	// (policy:no-network) and no egress dial is made, while the proxy's own control-plane calls go on.
	// An older proxy refuses the key, so such a run never starts on one.
	NoNetwork bool `json:"no_network,omitempty"`
	// TLSPostQuantum is the organisation's egress.tls.post_quantum when it is require (PostQuantumRequire):
	// the proxy refuses every origin it cannot see negotiate a hybrid key exchange. Absent for report. An older
	// proxy refuses the key, so such a run never starts on one.
	TLSPostQuantum string `json:"tls_post_quantum,omitempty"`
	// Outage is the run's outage terms (#4082): how long the proxy keeps serving without reaching the control plane,
	// and whether it then ends instead of pausing. Absent for the default terms: one hour, not strict.
	Outage *OutageConfig `json:"outage,omitempty"`
	// Trace is a traced run's trace context: the run's trace id, from which the proxy derives the run
	// span (tracectx.RunSpanID), and whether the run may export its own spans through the proxy. Nil, and no key, for
	// an untraced run, so an older proxy never sees it; an older proxy refuses a config that carries it.
	Trace *TraceConfig `json:"trace,omitempty"`
}

// TraceConfig is Config.Trace.
type TraceConfig struct {
	TraceID     string `json:"trace_id"`
	ExportSpans bool   `json:"export_spans,omitempty"` // serve POST /wardyn/v1/otlp/v1/traces
	// SpoolCalls: the run's runner may take call records on its spool. The proxy still emits them only while the
	// runner's accept says so (takesTrace).
	SpoolCalls bool `json:"spool_calls,omitempty"`
}

// OutageConfig is Config.Outage.
type OutageConfig struct {
	AllowanceS int64 `json:"allowance_s"`
	Strict     bool  `json:"strict,omitempty"`
}

// validateRunTerms refuses outage terms outside their range and a trace id that is not 32 lowercase hex digits.
func (c *Config) validateRunTerms() error {
	switch {
	case c.Outage != nil && (c.Outage.AllowanceS < 30*60 || c.Outage.AllowanceS > 24*60*60):
		return fmt.Errorf("outage.allowance_s %d is outside 1800 to 86400", c.Outage.AllowanceS)
	case c.Trace != nil && !tracectx.ValidTraceID(c.Trace.TraceID):
		return errors.New("trace.trace_id is not 32 lowercase hex digits")
	case c.TLSPostQuantum != "" && c.TLSPostQuantum != PostQuantumReport && c.TLSPostQuantum != PostQuantumRequire:
		return fmt.Errorf("tls_post_quantum %q is not report or require", c.TLSPostQuantum)
	}
	return nil
}

// MCPServerConfig is one MCP server on the broker route: remote (URL) or in its own sandbox (Relay).
type MCPServerConfig struct {
	// Key is the server's name in /wardyn/mcp/<token>/<key> and in its tools'
	// names, mcp__<key>__<tool>.
	Key string `json:"key"`
	// URL is the https address the broker re-originates to.
	URL string `json:"url"`
	// GrantID is the api_key grant of the server's header credential; nil when
	// the server takes none.
	GrantID *uuid.UUID `json:"grant_id,omitempty"`
	// Ordinal is the component's run_components ordinal (built-ins have no
	// row), which a revive reads its row by.
	Ordinal int `json:"ordinal"`
	// Relay is set for a server in its own sandbox, reached on the run's relay link (mcp_relay.go); URL
	// and GrantID are then empty.
	Relay *MCPRelayTarget `json:"relay,omitempty"`
	// ToolPins is the admin's pin of each tool's descriptor digest, either kind of server's.
	ToolPins map[string]string `json:"tool_pins,omitempty"`
}

// MCPBinding is one harness's MCP token, as its digest, and the servers it may
// reach.
type MCPBinding struct {
	Harness string   `json:"harness"`
	SHA256  string   `json:"sha256"`
	Servers []string `json:"servers"`
}

const (
	defaultListen     = ":3128"
	defaultBufferSize = 1024
)

// LoadConfig reads and validates a Config from path.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return LoadConfigBytes(b)
}

// configWire is the exact JSON shape LoadConfigBytes decodes: Config plus the
// legacy ado_grants list an older control plane writes in place of ado_grant
// (read here and nowhere else). Named — rather than the equivalent anonymous
// struct inline in LoadConfigBytes — so config_keys_test.go's configKeyPaths
// can walk this same type: the golden key set it pins is the sidecar's
// STRICT-decode key set (DisallowUnknownFields refuses anything outside it),
// and that set includes ado_grants, not just Config's own fields.
type configWire struct {
	Config
	LegacyADOGrants []ADOGrantConfig `json:"ado_grants"`
}

// LoadConfigBytes parses and validates a Config from raw JSON. Used by the
// sidecar's env-var config path (WARDYN_PROXY_CONFIG_JSON), which is how the
// docker driver delivers the run's policy without managing host files.
//
// The decode is STRICT (DisallowUnknownFields), matching the decodeStrict
// posture the control plane's own write paths already use.
//
// TRUST BOUNDARY (read before relaxing): the sidecar image is pinned by
// the OPERATOR, independently of wardynd (WARDYN_PROXY_IMAGE, k8s.proxyImage,
// and the shipped desktop examples pin it by DIGEST), so a config written by a
// NEWER control plane routinely meets an OLDER proxy binary. A lenient
// json.Unmarshal accepted such a config with err == nil and silently discarded
// every key the old binary did not know — and the keys this release added are
// exactly the ones a private-endpoint estate depends on
// (upstream_proxy_no_proxy, trusted_ca_pem, internal_hosts, llm_upstreams,
// pat_grants). The failure mode was therefore: the corp CA never added, the
// bypass list inert, the internal-host lift never firing — an operator's
// routing document half-honoured, with no error, no warning and no version
// handshake anywhere. A key this binary cannot honour must fail the sidecar's
// startup loudly instead of being dropped on the floor.
func LoadConfigBytes(b []byte) (*Config, error) {
	var raw configWire
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("parse config: data after the config object")
	}
	c := raw.Config
	if err := c.validateRunTerms(); err != nil {
		return nil, err
	}
	switch {
	case len(raw.LegacyADOGrants) > 1:
		return nil, fmt.Errorf("config: ado_grants carries %d grants; a sidecar holds one Azure DevOps grant", len(raw.LegacyADOGrants))
	case len(raw.LegacyADOGrants) == 1 && c.ADOGrant != nil:
		return nil, fmt.Errorf("config: ado_grants and ado_grant are both set; a sidecar holds one Azure DevOps grant")
	case len(raw.LegacyADOGrants) == 1:
		c.ADOGrant = &raw.LegacyADOGrants[0]
	}
	// Before the fields' own checks, so every configured host is named by the one rule.
	if err := errors.Join(c.refuseIPSpellingEntries(), c.refuseHostKeyCollisions()); err != nil {
		return nil, err
	}
	if err := validPATGrants(c.PATGrants); err != nil {
		return nil, err
	}
	for i, rt := range c.GatewayIdentity {
		if err := rt.validate(c.GatewayIdentity[:i]); err != nil {
			return nil, fmt.Errorf("config: gateway_identity[%d]: %w", i, err)
		}
	}
	if err := validResidentMints(c.ResidentMints); err != nil {
		return nil, err
	}
	if err := validViaOrgRoutes(c.ViaOrgRoutes); err != nil {
		return nil, err
	}
	if c.PushRuleBase != nil && (len(c.PushRuleSets) == 0 || c.Policy.PushRules != nil) {
		return nil, fmt.Errorf("config: push_rule_base is carried with push_rule_sets and never with policy.push_rules")
	}
	if len(c.PushRuleSets) > 0 && c.Policy.PushRules != nil {
		return nil, fmt.Errorf("config: push_rule_sets and policy.push_rules are both set; rules are carried one way or the other")
	}
	if len(c.HarnessToolRules) > 0 && len(c.Policy.ToolRules) > 0 {
		return nil, fmt.Errorf("config: harness_tool_rules and policy.tool_rules are both set; rules are carried one way or the other")
	}
	if err := types.ValidatePushRuleSets(c.PushRuleSets); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.validateHostRules(); err != nil {
		return nil, err
	}
	if err := types.ValidateToolArgRules(c.Policy.ToolArgRules); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.EgressCandidate.validate(); err != nil {
		return nil, err
	}
	if err := types.ValidateHarnessToolRules(c.HarnessToolRules); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := types.ValidateHarnessCredentials(c.HarnessCredentials); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := c.checkMCPApproveEach(); err != nil {
		return nil, err
	}
	if err := c.validateGuestSensor(); err != nil {
		return nil, err
	}
	if err := c.applyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	c.Attribution = reprojectAttribution(c.Attribution)
	return &c, nil
}

// validViaOrgRoutes refuses a via_org_routes entry without a grant id or a host.
func validViaOrgRoutes(routes []ViaOrgRoute) error {
	for _, r := range routes {
		if r.GrantID == uuid.Nil || r.Host == "" {
			return fmt.Errorf("config: via_org_routes entry needs a grant_id and a host")
		}
	}
	return nil
}

// ValidUpstreamProxyURL reports whether raw is an upstream/corp proxy URL this
// sidecar's own loader will ACCEPT — the write-time delegate for
// UpstreamProxyURL that ValidNoProxyEntry already is for UpstreamProxyNoProxy,
// and for the same reason: a second copy of the rule in the API package is a
// dual matcher over one operator-authored field, and this one drifted. The
// control plane checked only url.Parse + the http scheme, so a port of `0` or
// `99999` was persisted with 200 OK and then failed applyDefaultsAndValidate
// below at container start, which cmd/wardyn-proxy/main.go turns into
// os.Exit(1) — the egress sidecar of EVERY dispatched run, killed by a value
// the write path said was fine.
//
// It runs parseUpstreamProxy — the very rule applyDefaultsAndValidate runs below —
// exported so the control plane can apply THE SAME rule at write time
// (validateSiteConfig) and at dispatch (loadableUpstreamProxyURL,
// internal/api/runs_bedrock.go) instead of keeping a second, narrower copy.
//
// The error is returned rather than a bool so the caller can name the real
// cause; parseUpstreamProxy never echoes the raw URL (it may carry
// user:pass credentials), so the message is always safe to surface. The empty
// string is valid (upstream disabled), matching parseUpstreamProxy.
// Its host is then held to ValidConfigHost, as config load holds upstream_proxy_url.
func ValidUpstreamProxyURL(raw string) error {
	up, err := parseUpstreamProxy(raw)
	if err != nil || up == nil {
		return err
	}
	if err := ValidConfigHost(up.host); err != nil {
		return fmt.Errorf("upstream proxy url: %w", err)
	}
	return nil
}

// UpstreamProxyURLHostRefused reports whether ValidUpstreamProxyURL refuses raw for its host's spelling
// alone: the URL is otherwise one the proxy loads, so it names a real proxy, and config load refuses it.
func UpstreamProxyURLHostRefused(raw string) bool {
	up, err := parseUpstreamProxy(raw)
	return err == nil && up != nil && ValidConfigHost(up.host) != nil
}

// validateControlPlanePeerID: a peer ID, when set, is a SPIFFE ID and goes with an https control-plane URL,
// the only hop on which the proxy presents it.
func (c *Config) validateControlPlanePeerID() error {
	if c.ControlPlanePeerID == "" {
		return nil
	}
	if _, err := spiffeid.FromString(c.ControlPlanePeerID); err != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.ControlPlaneURL)), "https://") {
		return errors.New("config: control_plane_peer_id needs an https control-plane URL and a spiffe:// ID")
	}
	return nil
}

// validateSigninListen: the sign-in lane, when set, is a host:port of its own.
func (c *Config) validateSigninListen() error {
	if c.SigninListen == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(c.SigninListen); err != nil || c.SigninListen == c.Listen {
		return fmt.Errorf("config: signin_listen must be a host:port other than listen")
	}
	return nil
}

func (c *Config) applyDefaultsAndValidate() error {
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	if c.DecisionBufferSize <= 0 {
		c.DecisionBufferSize = defaultBufferSize
	}
	if c.RunID == uuid.Nil {
		return fmt.Errorf("config: run_id is required")
	}
	if c.ControlPlaneURL == "" {
		return fmt.Errorf("config: control_plane_url is required")
	}
	if c.RunToken == "" {
		return fmt.Errorf("config: run_token is required")
	}
	if err := errors.Join(c.validateSigninListen(), c.validateControlPlanePeerID()); err != nil {
		return err
	}
	if err := c.validateControlPlaneTLS(); err != nil {
		return err
	}
	// Validate (but do not retain) the upstream proxy URL: fail fast on a bad
	// scheme/host/port. The live proxy re-parses it in NewServer.
	if _, err := parseUpstreamProxy(c.UpstreamProxyURL); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if !ValidPortRule(c.PortRule) {
		return fmt.Errorf("config: port_rule %q is not one of off, dry_run, on", c.PortRule)
	}
	// Each ref-scoped repository's list is held to the rule the control plane applies when a grant is written, so a
	// config authored outside that path cannot widen what a fetch may read (refs/pull/*, for one).
	for repo, refs := range c.GitReadRefs {
		if err := types.ValidateGitHubReadRefs(refs); err != nil {
			return fmt.Errorf("config: git_read_refs[%q]: %w", repo, err)
		}
	}
	// Parse-check each bypass entry, same "validate at load, build for real in
	// NewServer" split as the upstream proxy URL above. compileNoProxy DROPS an
	// unparseable entry rather than widening the list, so without this a typo'd
	// suffix would silently mean "still proxied" — the failure mode this whole
	// field exists to end. The write-time validator (internal/api) rejects the
	// same shapes, so a failure here means a config authored outside that path.
	for i, e := range c.UpstreamProxyNoProxy {
		if !ValidNoProxyEntry(e) {
			return fmt.Errorf("config: upstream_proxy_no_proxy[%d]: %q is neither a CIDR nor a host/domain suffix", i, e)
		}
	}
	// Warn (never fail boot — the operator may genuinely want the portal
	// proxied) when a corp upstream is configured and this run carries an AWS
	// SSO injection host (isAWSSSOPortalHost) with no bypass entry covering
	// it: every SSO call on that host then CONNECTs through the corporate
	// upstream, which a corp forward proxy frequently cannot reach (it is a
	// PrivateLink-style host resolving into CGNAT/private space — see
	// mitm_upstream_test.go) and which times out looking exactly like a
	// network fault instead of a routing gap the operator can name. Shares
	// noProxyRulesCoverHost with the live routing decision (bypassUpstream)
	// so the two can never disagree about what counts as covered.
	if c.UpstreamProxyURL != "" {
		rules := compileNoProxy(c.UpstreamProxyNoProxy)
		for _, inj := range c.Injection {
			h := strings.ToLower(strings.TrimSpace(inj.Host))
			if h == "" || !isAWSSSOPortalHost(h) {
				continue
			}
			if !noProxyRulesCoverHost(rules, h) {
				slog.Warn("wardyn-proxy: upstream proxy is configured with an AWS SSO injection host not covered by any upstream_proxy_no_proxy entry — every SSO call on this host will CONNECT through the corporate upstream; "+
					"a bypass entry helps only if wardyn-proxy itself (not the sandbox) can resolve and reach the host; if neither hop can, the estate needs a route, not a configuration change",
					slog.String("host", inj.Host))
			}
		}
	}
	// Validate (but do not retain) the trusted CA PEM, same shape as the
	// upstream proxy URL above: fail fast on garbage. NewServer builds and
	// RETAINS the real pool (system roots + this bundle) for the live proxy.
	if c.TrustedCAPEM != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(c.TrustedCAPEM)) {
		return fmt.Errorf("config: trusted_ca_pem does not contain a valid PEM certificate")
	}
	// Parse-check (but do not retain a compiled form) each declared internal
	// host's CIDRs: the persisted site-config already enforced "inside
	// ipguard.Liftable" at write time (validateInternalHosts, internal/api), so
	// a failure here means a config file authored outside that path. Fail
	// closed rather than silently drop a malformed entry.
	if err := c.validateInternalHostCIDRs(); err != nil {
		return err
	}
	if err := c.validateTerminatedGates(); err != nil {
		return err
	}
	if err := c.validateDecisionSink(); err != nil {
		return err
	}
	if err := c.validateHardDeny(); err != nil {
		return err
	}
	if err := cmp.Or(c.validateMCP(), c.validateMCPSandboxConfig(), c.validateExtraRoutes()); err != nil {
		return err
	}
	// Parse-check (but do not retain a compiled form) each configured LLM
	// gateway base URL: api.ValidateLLMGateways already fail-fast-checked these
	// at boot without retaining a parsed form (same "validate at load, build
	// for real here" split as TrustedCAPEM/UpstreamProxyURL above); a failure
	// here means a config authored outside that path.
	for vendor, raw := range c.LLMUpstreams {
		// The parser's error quotes the URL, which may carry a private path or query value.
		if _, err := url.Parse(raw); err != nil {
			return fmt.Errorf("config: llm_upstreams[%q]: not a valid URL", vendor)
		}
	}
	if err := c.validateLocalModels(); err != nil {
		return err
	}
	return cmp.Or(c.validateAllowedModels(), c.validateModelBudget(), c.validateBedrockRoutes(), c.validateChannelHosts(), c.validateLLMHeaders(), c.validateLLMSecretHeaders(), c.validateProviderModels(), c.validateInferencePaths(), c.validateProviderDeployments(), c.validateProviderNames())
}

// validateInternalHostCIDRs parse-checks each internal host's CIDRs and that each lies inside
// ipguard.Liftable.
func (c *Config) validateInternalHostCIDRs() error {
	for i, h := range c.InternalHosts {
		for j, cidr := range h.CIDRs {
			prefix, err := netip.ParsePrefix(cidr)
			if err != nil {
				return fmt.Errorf("config: internal_hosts[%d].cidrs[%d]: %q: %w", i, j, cidr, err)
			}
			if !slices.ContainsFunc(ipguard.Liftable, func(l netip.Prefix) bool {
				return l.Bits() <= prefix.Bits() && l.Contains(prefix.Addr())
			}) {
				return fmt.Errorf("config: internal_hosts[%d].cidrs[%d]: %q must lie inside RFC1918, fc00::/7 or 100.64.0.0/10", i, j, cidr)
			}
		}
	}
	return nil
}

// validateDecisionSink checks self_lapse comes only with decision_sink (k8s runners; a Docker
// runner's proxy has the sink alone), and the sink without a spool.
func (c *Config) validateDecisionSink() error {
	if c.SelfLapse && c.DecisionSink == nil {
		return fmt.Errorf("config: self_lapse needs decision_sink (k8s runners)")
	}
	if c.DecisionSink != nil {
		if c.DecisionSpoolDir != "" {
			return fmt.Errorf("config: decision_sink and decision_spool_dir are exclusive")
		}
		if err := c.DecisionSink.validate(); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	return nil
}

// DecisionSinkConfig reaches runnerd's decision sink: URL is tls://host:port,
// SPKISHA256 the hex SHA-256 of the sink certificate's SubjectPublicKeyInfo
// (the only trust), Key the run's 32-byte key in hex.
type DecisionSinkConfig struct {
	URL        string `json:"url"`
	SPKISHA256 string `json:"spki_sha256"`
	Key        string `json:"key"`
}

// HardDenyConfig is the in-cluster deny set: DNS suffixes, exact names or IP
// literals, and CIDRs. IPs and CIDRs match the literal and every resolved address.
type HardDenyConfig struct {
	Suffixes []string `json:"suffixes,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	CIDRs    []string `json:"cidrs,omitempty"`
}

// validateTerminatedGates checks the gates that run only on a connection the proxy terminates. An
// Azure DevOps grant is enforced by the REST gate; without the MITM CA nothing terminates, and the
// covered hosts would degrade to a credential-less tunnel no gate sees — so a config carrying ado_grant
// without the CA is refused at boot. The Azure route gate has the same rule and its own checks.
func (c *Config) validateTerminatedGates() error {
	if c.ADOGrant != nil && (c.MITMCACertPEM == "" || c.MITMCAKeyPEM == "") {
		return fmt.Errorf("config: ado_grant requires mitm_ca_cert_pem and mitm_ca_key_pem — the Azure DevOps gate runs only on a terminated connection")
	}
	for host, g := range c.PATGrants {
		if g.API && (c.MITMCACertPEM == "" || c.MITMCAKeyPEM == "") {
			return fmt.Errorf("config: pat_grants[%q] sets api and requires mitm_ca_cert_pem and mitm_ca_key_pem — the forge API door runs only on a terminated connection", host)
		}
	}
	if c.GitHubAPI != nil && (c.MITMCACertPEM == "" || c.MITMCAKeyPEM == "") {
		return fmt.Errorf("config: github_api requires mitm_ca_cert_pem and mitm_ca_key_pem — the GitHub CLI door runs only on a terminated connection")
	}
	// The door serves every request on its host ahead of injection (serveAPIDoor), so a rule there
	// would never send its credential: a host carries one credential.
	for _, inj := range c.Injection {
		for _, h := range injectionHosts(inj) {
			if c.GitHubAPI != nil && patAPIHost(strings.TrimSpace(h)) == ghscope.APIHost {
				return fmt.Errorf("config: injection rule host %q is the GitHub CLI door's host; a host carries one credential", h)
			}
		}
	}
	if err := c.validateAzureARM(); err != nil {
		return err
	}
	if err := c.validateAWSSigV4(); err != nil {
		return err
	}
	if err := c.validateKubeAPI(); err != nil {
		return err
	}
	if err := c.validateInjectionPathPrefixes(); err != nil {
		return err
	}
	if err := c.validateInjectionAliasHosts(); err != nil {
		return err
	}
	return c.validateAzureGates()
}

// PATGrant is one host's git_pat brokering: which grant to mint from, and the
// git username that host expects alongside the PAT (Azure DevOps wants "pat",
// GitLab wants "oauth2", and an operator may override either).
//
// The narrowing fields carry the grant's scope for the run, not for the PAT:
// the credential keeps whatever reach its issuer gave it, and the broker refuses
// a request outside this scope before it mints. Dispatch sets them only for a
// narrowed grant, so an unnarrowed grant renders exactly as it did before and
// meets an older proxy image unchanged.
//
//	Repos   nil = every repository the PAT reaches; an empty list = none
//	Access  "read" refuses a push; "" is write
//	Forge   the path table Repos is read with; "" is generic
//	API     the forge API door (read by the API gate, not by git)
type PATGrant struct {
	GrantID  uuid.UUID `json:"grant_id"`
	Username string    `json:"username,omitempty"`
	Repos    *[]string `json:"repos,omitempty"`
	Access   string    `json:"access,omitempty"`
	Forge    string    `json:"forge,omitempty"`
	API      bool      `json:"api,omitempty"`
}

// controlPlaneEndpoint joins the control-plane base URL and an internal API
// path. ControlPlaneURL may end in '/', which boot validation accepts; the
// internal listener does not clean paths, so "//api/..." would match no route.
func controlPlaneEndpoint(base, path string) string {
	return strings.TrimRight(base, "/") + path
}
