/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Site config — the operator-wide baseline every run inherits (mirrors
// internal/types.go's SiteConfig EXACTLY, incl. json tags). GET/PUT
// /api/v1/site-config (admin-gated write). Secret VALUES are never
// included on the wire — only the ref NAMES the broker/proxy resolve at
// dispatch/injection time.

import type { RecordingLevel } from "./policy";
import type { RunnerTrustClass } from "./runners";

// One outbound redirect: requests to `from` are substituted to `to` (from's
// host dropped from egress, to's host allowed), with an optional token
// injected proxy-side. `ecosystem` set (one of the six package-manager keys)
// ALSO emits that ecosystem's per-tool config file, in addition to the egress
// substitution + token injection every redirect gets; empty means
// NETWORK-ONLY — egress + token only, no config file (there's no ".npmrc
// equivalent" for an arbitrary host like a container registry or a telemetry
// endpoint).
export interface EgressRedirect {
  from: string;
  to: string;
  token_secret_ref?: string;
  // The token sourced from a stored Integration's credential instead of a
  // bare secret ref — mutually exclusive with token_secret_ref (WIRE-3;
  // internal/api/site_config.go 400s a body setting both).
  token_integration_ref?: string;
  ecosystem?: string;
  // A go row only: turn Go checksum-database verification off for runs through this mirror.
  go_checksum_db_off?: boolean;
}

export interface RunnerSettings {
  enabled: boolean;
  // A new local run is refused on a personal-trust runner. Off by default, and always on the wire
  // (false included); set only by PUT /runners/settings.
  require_managed_device: boolean;
  // The MDM device CA bundle (PEM) and the URL of its full CRL: a macOS sandbox then needs a device
  // certificate that chains to it. Both or neither; set only by PUT /runners/settings. Omitted when unset.
  mdm_device_ca_pem?: string;
  mdm_device_crl_url?: string;
  // Further CRL URLs, for a bundle with more than one issuing CA (each list is matched to its CA by its
  // signature). At most 7; omitted when none.
  mdm_device_crl_urls?: readonly string[];
  // A macOS sandbox is refused while no MDM device CA is set, instead of placed with no certificate check.
  // Needs a CA set; omitted when off.
  mdm_device_cert_required?: boolean;
  // Narrows which device certificates from the CA pass; omitted when unset.
  mdm_device_cert_match?: MDMDeviceCertMatch;
  // Machine kinds a new local run may not take on a runner of a trust class (deny-only; a macOS VM still needs a
  // managed_device runner). Always on the wire, [] when none; set only by PUT /runners/settings.
  machine_kind_denials?: readonly MachineKindDenial[];
}

/** Go: types.MDMDeviceCertMatch. A part left out checks nothing; names match exactly, case included. */
export interface MDMDeviceCertMatch {
  // The certificate must list the client-auth extended key usage itself.
  client_auth_required?: boolean;
  // One of its subject O values must be in this list (at most 16 names of 1 to 64 bytes).
  subject_o?: readonly string[];
  // One of its subject OU values must be in this list (the same bounds).
  subject_ou?: readonly string[];
}

export interface MachineKindDenial {
  trust_class: RunnerTrustClass;
  machine_kind: "container" | "linux_vm" | "macos_vm";
  // The organisation site the denial holds at, by id; left out, it holds at every site.
  site_id?: string;
}

// types.AssistantProviderMark (internal/types/assistant.go), the json tags verbatim. No models means the
// provider's own harness model.
export interface AssistantProviderMark {
  readonly provider_id: string;
  readonly compose: boolean;
  readonly review: boolean;
  readonly models: readonly string[];
}

// types.AssistantSettings (SiteConfig.assistant), the json tags verbatim. Absent is every purpose off.
export interface AssistantSettings {
  readonly compose: boolean;
  readonly review: boolean;
  readonly run_history_counts: boolean;
  readonly never_sent_kinds: readonly string[];
  readonly providers: readonly AssistantProviderMark[];
}

export interface SiteConfig {
  // Dedicated runner administration owns changes; generic PUT retains this block.
  readonly runners?: RunnerSettings;
  // types.SiteConfig.Assistant: the organisation's assistant settings. PUT /assistant/settings owns changes;
  // the generic PUT carries the block forward and refuses a changed one.
  readonly assistant?: AssistantSettings;
  upstream_proxy_secret_ref?: string;
  // The corporate upstream proxy URL written IN THE CLEAR — topology, not a
  // credential. Must not embed a userinfo (user:pass@); the server 400s that
  // and the FE should store a credentialed URL as a secret
  // (upstream_proxy_secret_ref) instead. Mutually exclusive in practice with
  // upstream_proxy_secret_ref (either may be set; the URL wins when both are).
  upstream_proxy_url?: string;
  // The upstream proxy's BYPASS list — destinations wardyn-proxy dials
  // DIRECTLY instead of CONNECTing through the upstream (the operator-hop
  // equivalent of NO_PROXY). For a private-endpoint estate whose corporate
  // forward proxy has no route to the endpoint: list only hosts wardyn-proxy can
  // itself resolve and reach. Where the corporate proxy is the route, leave the
  // host off this list and use internal_hosts alone. Does
  // NOT lift the SSRF guard or grant policy allow on its own — see
  // internal/types/site_config.go's SiteConfig.UpstreamProxyNoProxy.
  upstream_proxy_no_proxy?: string[];
  // The operator's outbound redirect list — see EgressRedirect.
  egress_redirects?: EgressRedirect[];
  scm_hosts?: string[];
  // RESPONSE-ONLY, never-PUT: the stored Integrations, echoed on every GET so
  // a caller CAN see them, but PUT /site-config hard-400s any body that
  // carries a non-empty `integrations` (internal/api/site_config.go's
  // handlePutSiteConfig) — they're written through their own /integrations
  // endpoints instead. health.putSiteConfig strips this field before every
  // write, so spreading a GET response straight into a PUT body (the natural
  // "patch one field" idiom every SiteConfig writer here uses) can't
  // resurrect the 400. Loosely typed: nothing client-side reads this array
  // today (see lib/types/setup.ts's WireIntegration for the shape a caller
  // that DOES need to read integrations should use instead).
  readonly integrations?: unknown[];
  // Operator-declared internal hostnames the proxy's unconditional private/
  // reserved-IP SSRF guard is lifted for (an in-cluster service, a corporate
  // registry) — see InternalHost. The internal model gateway needs no entry
  // here: only the proxy's own brokered LLM route resolves/dials it, with its
  // own relaxed vet (see OPERATIONS.md's Internal model gateway section). No
  // reader exists yet (the Network step's rendering ships later); the field
  // mirrors the server shape so a GET/PUT round-trip never drops it.
  internal_hosts?: InternalHost[];
  // types.SiteConfig.Egress — the operator's egress-grading policy. A GOVERNANCE
  // write: changed only through PUT /governance/egress-baseline (security tier,
  // four-eyes covered), never by PUT /site-config, which refuses a changed block.
  // Stripped from every GET-spread body (SERVER_OWNED_SITE_CONFIG_KEYS) so a save
  // that never meant to touch it cannot trip that refusal.
  egress?: SiteEgress;
  // The org's workspace-provider policy — which git hosts a run may clone from
  // and with which credential lanes, plus the storage ceilings. Absent (the
  // default) is legacy open mode. Written through its own
  // GET/PUT /workspace-providers endpoints; PUT /site-config also accepts it
  // (an absent key carries the stored value forward, `{}` clears it), but no
  // console surface writes it here — health.putSiteConfig strips it from every
  // GET-spread body via SERVER_OWNED_SITE_CONFIG_KEYS so a Network-step save
  // can never clobber the providers page.
  workspace_providers?: WorkspaceProviders;
  // The org's agent roster — which coding agents this deployment offers, the one
  // model-access lane each may use, and whose credential that is. Absent (the
  // default) is legacy open mode. Written through its own
  // GET/PUT /agent-providers endpoints on exactly the terms the sibling block
  // above is, and stripped from every GET-spread body for the same reason
  // (SERVER_OWNED_SITE_CONFIG_KEYS).
  agent_providers?: AgentProviders;
  // The org's model-provider configuration — which kinds of model credential
  // this deployment supports, where each sends requests, and which agents may
  // use it. Configuration only: every person brings their own credential.
  // Absent (the default) is today. No console surface writes it yet, and it is
  // stripped from every GET-spread body (SERVER_OWNED_SITE_CONFIG_KEYS) for the
  // sibling blocks' reason.
  model_providers?: ModelProviders;
  // #484 — the admin's own "what to do next" under the four sign-in refusals a
  // person cannot clear alone (types.SiteConfig.SignInHelpText/URL). PUBLIC:
  // the anonymous /healthz publishes both. Plain text, at most 1,000
  // characters; the URL is http(s) only. Edited on the People step.
  sign_in_help_text?: string;
  sign_in_help_url?: string;
  // types.SiteConfig.PolicyHelp — the contact a signed-in person is shown when a
  // deployment-wide rule refuses them. NOT public: /healthz never publishes it.
  // Set through the site-config document (API, CLI or MDM); no console surface
  // writes it.
  policy_help?: PolicyContact;
  // types.SiteConfig.GovernanceMaxDepth — the maximum unit depth: 0 resets to 16, null or absent
  // keeps the stored value, otherwise 1..64. A value below the deepest unit path that exists is refused.
  governance_max_depth?: number;
  // #1215 — the part of the console branding a site config carries: the logo,
  // as a file wardynd reads when this document is applied
  // (types.SiteConfig.Branding). Delivered by `wardyn site-config set` or the
  // MDM file; no console surface writes it, and it is stripped from every
  // GET-spread body (SERVER_OWNED_SITE_CONFIG_KEYS) so a Network-step save never
  // re-applies — or fails on — a file it did not mean to touch.
  branding?: SiteBranding;
  // types.SiteConfig.Components — the org's custom-component policy. Absent is
  // the owner-decided default (no autonomy cap, env-var/file delivery allowed,
  // no CC3 floor for component credentials). No console surface writes it yet.
  components?: ComponentSettings;
  // types.SiteConfig.Recording: the organisation's recording level (absent: terminal) and whether
  // it is a locked minimum no policy goes under.
  recording?: SiteRecording;
  // types.SiteConfig.MacOSVM: the organisation's macOS VM sandbox settings.
  macos_vm?: SiteMacOSVM;
  // types.SiteConfig.DesktopWatermark: whether every desktop view must show the viewer's name and the run id.
  desktop_watermark?: SiteDesktopWatermark;
  // types.SiteConfig.Images: the organisation's image rules.
  images?: SiteImages;
  // types.SiteConfig.Sessions: how open sessions behave while Wardyn cannot check access.
  sessions?: SiteSessions;
  // types.SiteConfig.FeatureSwitches: the features new in 0.11, each off until an admin turns it on. Absent reads
  // every one off.
  features?: SiteFeatureSwitches;
  // RESPONSE-ONLY, never-PUT: the git hosts this deployment actually admits —
  // scm_hosts MINUS every host a provider row claims, UNION every enabled row's
  // hosts (internal/api/workspace_providers.go's effectiveScmHosts). ONE
  // spelling of the claim rule, in Go: the console reads this instead of
  // re-deriving it, because the rule is kind-wide on the two well-known hosts
  // and a client mirror of that table would drift. Older daemons omit it — read
  // it as `effective_scm_hosts ?? scm_hosts`.
  readonly effective_scm_hosts?: string[];
  // RESPONSE-ONLY, never-PUT: each host a DISABLED provider row claims that
  // `effective_scm_hosts` therefore leaves out, with the row that withholds it
  // (internal/api/workspace_providers_withheld.go's withheldScmHosts). Absent when no
  // disabled row withholds anything, and on older daemons.
  readonly withheld_scm_hosts?: WithheldScmHost[];
  // RESPONSE-ONLY, never-PUT, exactly like `integrations` above: when the
  // operator finished (or deliberately left) the Getting Started funnel on
  // THIS INSTALL. Mirrors types.SiteConfig.OnboardingCompletedAt
  // (internal/types/types.go:340, `json:"onboarding_completed_at,omitempty"`),
  // stamped by POST /setup/onboarding/complete; PUT /site-config hard-400s any
  // body that carries it ("onboarding_completed_at is managed by the setup
  // flow, not PUT /site-config", internal/api/site_config.go). It is typed here
  // precisely so health.putSiteConfig can strip it — an untyped key rides
  // invisibly through the GET-spread idiom every writer uses.
  readonly onboarding_completed_at?: string;
  outage_allowance_minutes?: number;
}

// types.WithheldScmHost (internal/types/site_config.go), the json tags verbatim.
export interface WithheldScmHost {
  host: string;
  provider_id: string;
  provider_kind: GitProviderKind;
}

// types.SiteBranding (internal/types/site_config.go), the json tags verbatim.
export interface SiteBranding {
  // Absolute path, as wardynd sees it, to an SVG or PNG (at most 512 KB).
  logo_path?: string;
}

// types.ComponentSettings (SiteConfig.components). The server refuses any other
// autonomy_cap value.
export interface ComponentSettings {
  require_vault_for_credentials?: boolean;
  deny_resident_delivery?: boolean;
  autonomy_cap?: "" | "L1" | "L0";
  /** The organisation's Local MCP servers setting; unset reads on. */
  local_mcp_servers?: "off" | "on";
}

// policyref.Contact — who owns a policy and how a person it refuses asks for a
// change. Mirrors the Go json tags; every field is optional.
export interface PolicyContact {
  owner?: string;
  email?: string;
  request_url?: string;
  request_text?: string;
}

// The keys GET /site-config returns that PUT /site-config REFUSES: each one is
// server-owned, echoed on the read so a caller can see it, and a hard 400 on
// the write. Every SiteConfig writer in the console starts from a GET and
// spreads onto it (`mutate({ ...(siteConfig ?? {}), field })`), so any such key
// rides into the PUT body unless it is stripped centrally —
// health.putSiteConfig does that, ONCE, from this list. Another server-owned
// field is a line here and nothing else.
//
// workspace_providers is on this list for a different reason than the other two:
// the server does NOT refuse it on PUT /site-config (that door is how MDM
// delivers the policy to a laptop). It is stripped because no console surface
// that spreads a GET means to write the provider block — only the providers page
// does, through PUT /workspace-providers with an If-Match — and a stale spread
// would silently revert an admin's providers to whatever this tab last read.
export const SERVER_OWNED_SITE_CONFIG_KEYS = [
  "runners",
  "integrations",
  "onboarding_completed_at",
  "workspace_providers",
  "agent_providers",
  "model_providers",
  "branding",
  "egress",
  "effective_scm_hosts",
  "withheld_scm_hosts",
] as const satisfies readonly (keyof SiteConfig)[];

// The org's agent roster. Hand-maintained mirror of Go's types.AgentProviders
// (internal/types/agent_provider.go) — the json tags verbatim; a removed wire
// field is a runtime TypeError only e2e catches.
export interface AgentProviders {
  agents?: AgentProvider[];
}

// One agent row. `disabled` is negative-sense so the zero value is ENABLED, and
// a disabled row is rendered disabled with a reason, never hidden. Since 0.8 a
// row carries no model credential: model access is a model provider.
export interface AgentProvider {
  // A harness-catalog id ("claude-code", "codex-cli", "none") or a
  // WARDYN_AGENT_IMAGES key — the server admits both and refuses anything else.
  id: string;
  disabled?: boolean;
  // The model provider (model_providers[].id) a new run of this agent uses
  // unless the person chooses another. Must name a provider enabled for this
  // agent; that provider may be turned off, which makes this default's runs
  // refused rather than moved. Absent is today.
  default_provider?: string;
  // "Sign-ins in a desktop: Not allowed" (#2972). Negative-sense: absent is Allowed.
  desktop_sign_ins_off?: boolean;
}

// The org's model-provider configuration. Hand-maintained mirror of Go's
// types.ModelProviders (internal/types/model_provider.go) — the json tags
// verbatim; a removed wire field is a runtime TypeError only e2e catches.
export interface ModelProviders {
  providers?: ModelProvider[];
}

// GET /model-providers' body — Go's types.ModelProvidersRead
// (internal/types/model_provider.go): the stored block plus, per provider
// id, how many people hold a credential of their own for it (0 included;
// absent with no providers). Read-only: never send it back on a PUT, whose
// strict decode refuses it.
export interface ModelProvidersRead extends ModelProviders {
  connected_people?: Record<string, number>;
  entra_login_configured: boolean;
  kinds_available: ModelProviderKind[];
  // Every gateway token's iss, and the key set's path under this deployment's
  // origin with its base path: what an admin tells a gateway.
  gateway_identity_issuer?: string;
  gateway_jwks_path: string;
  // Whether a bedrock_sso provider can send run identity on this install: only
  // while it signs AWS requests at its proxy (WARDYN_AWS_SIGV4_AT_PROXY).
  gateway_identity_bedrock_sso: boolean;
  // Server facts, not stored and not in the ETag. Each provider's service grant
  // state by provider id, and the removed grants whose secret is still to be
  // deleted (Go's types.ServiceGrantStatus and types.ServiceGrantCleanup).
  service_grants?: Record<string, ServiceGrantStatus>;
  service_grant_cleanups?: ServiceGrantCleanup[];
}

export interface ServiceGrantStatus {
  client_id: string;
  client_secret_ref: string;
  // ok, failing or not_yet, read from the live replicas' rows with the live digest only.
  state: string;
  replicas: ServiceGrantReplicaStatus[];
}

// One replica's last outcome for a service grant (Go's types.ServiceGrantReplicaStatus).
export interface ServiceGrantReplicaStatus {
  host: string;
  live: boolean;
  state: string;
  attempted_at: string;
  last_ok_at?: string;
  valid_until?: string;
  reason?: string;
  oauth_error?: string;
  http_status?: number;
  egress?: string;
}

// A pending clean-up of a removed grant's secret (Go's types.ServiceGrantCleanup).
export interface ServiceGrantCleanup {
  uid: string;
  provider_id: string;
  reason: string;
  since: string;
  client_secret_ref: string;
}

// Closed set, server-validated.
export type ModelProviderKind =
  | "anthropic_subscription"
  | "bedrock_sso"
  | "anthropic_api_key"
  | "openai_api_key"
  | "bedrock_bearer"
  | "custom_endpoint"
  | "local_model"
  | "azure_foundry";

// A provider's opt-in to run identity. audience is the token's aud: what this
// provider's gateway looks for, and no other address's.
export interface ModelProviderGatewayIdentity {
  audience: string;
  // A token's life in seconds, 60 to 600; absent is 600.
  token_lifetime_seconds?: number;
  // "gateway": this gateway checks prompts itself, and Wardyn checks them only for
  // the run's own secret values. Absent: Wardyn checks them as the policy says.
  inspection?: "gateway";
}

// A custom_endpoint's sign-in (Go's types.ProviderOIDC): where each person signs in and as which
// client. PKCE and offline_access are always on and are not settings; openid is on unless require_id_token is false.
export interface ProviderOIDC {
  // Required: discovery and, unless require_id_token is false, the identity token's verification both come from it.
  issuer: string;
  // Overrides of what discovery names. The editor does not show them; a save carries them through.
  authorize_url?: string;
  token_url?: string;
  client_id: string;
  // The name of an operator secret holding the client's secret; absent is a public client.
  client_secret_ref?: string;
  // Asked for beside offline_access and, unless require_id_token is false, openid. The server keeps the list as sent, duplicates included.
  scopes: string[];
  // "console" (also absent) or "none".
  identity_binding?: "console" | "none" | (string & {});
  // Set through the API or the policy file only: false signs in against an authority that grants no openid
  // (identity_binding "none" only). Absent is true. The editor shows no control for it and keeps what is stored.
  require_id_token?: boolean;
  // Set through the API or the policy file only (Go's types.ProviderServiceGrant): the client credentials a
  // listed service identity's runs get a token with. The editor shows no control for it and keeps what is stored.
  service_grant?: ProviderServiceGrant;
}

// A provider's service grant. The client's secret is never part of it: it is written through its own route.
export interface ProviderServiceGrant {
  grant_type: "client_credentials";
  token_url: string;
  client_id: string;
  scope?: string;
  audience?: string;
  // client_secret_basic (also absent) or client_secret_post.
  client_auth?: "client_secret_basic" | "client_secret_post" | (string & {});
  // The service principals (service:<name>) that may use the grant.
  service_identities: string[];
}

// One provider. No credential lives here — each person supplies their own.
// One declared model route (Go: types.ProviderInferencePath). A {name} segment matches any one segment.
export interface InferencePath {
  path: string;
  shape: string;
}

// One gateway deployment id and the listed model it serves (Go: types.ProviderDeployment).
export interface ProviderDeployment {
  id: string;
  model: string;
}

// One of the gateway's own inference operations that names a deployment (Go: types.ProviderDeploymentRoute): an
// absolute path with one {id} segment, always a POST, and the usage shape of its answer.
export interface ProviderDeploymentRoute {
  path: string;
  shape: string;
}

export interface ModelProvider {
  // The admin's slug ("corp-gateway"), what a run names.
  id: string;
  // SERVER-OWNED: minted on first write, carried by id, never reissued. A
  // submitted value is ignored.
  readonly uid?: string;
  // What people see when they choose it.
  name?: string;
  kind: ModelProviderKind;
  // Negative-sense: absent is ENABLED. A disabled provider may still be an
  // agent's default, whose runs are then refused rather than moved elsewhere.
  disabled?: boolean;
  // custom_endpoint and local_model: required. Anthropic/OpenAI kinds: an optional
  // route-through gateway. Bedrock kinds: never (see bedrock.base_url).
  base_url?: string;
  // Absent is off. On, each model call to this gateway carries a signed token
  // naming the person, the run and the runner. custom_endpoint, or an Anthropic
  // or OpenAI key kind with a base_url.
  gateway_identity?: ModelProviderGatewayIdentity;
  // A run on a person's managed-device runner may reach this gateway (base_url) with the person's own
  // credential. Admin-set; false (the default) refuses such a run on every person's runner.
  allow_person_credential_on_laptop_runners?: boolean;
  // custom_endpoint, or local_model when its server wants a token: how each
  // person's token is sent. The server fills Authorization / "Bearer %s" when
  // absent; a local_model with no auth has no token at all.
  auth?: ProviderAuth;
  // custom_endpoint only: each person signs in at the endpoint's own authority instead of pasting a token.
  oidc?: ProviderOIDC;
  // custom_endpoint only: non-secret headers the run proxy sets on every request to the gateway, for one that
  // routes on a header (Portkey's x-portkey-provider). Absent is none. Changing them removes everyone's stored
  // credential, as changing base_url does.
  extra_headers?: ProviderHeader[];
  // custom_endpoint only: more paths on base_url's own host that get the same person's credential, for direct
  // calls through the run proxy (a gateway serving /deployments beside /inference). Absent is none; at most 8.
  // Changing them removes everyone's stored credential, as changing base_url does.
  path_prefixes?: string[];
  // custom_endpoint only: more host names of base_url's own gateway that get the same credential, over TLS, on
  // base_url's port and paths. Absent is none; at most 8. Changing them removes everyone's stored credential, as
  // changing base_url does.
  alias_hosts?: string[];
  // Any kind with a base_url (not Bedrock or Azure): more model routes on base_url's host whose answers the meter
  // reads, each with the usage shape it is in. The editor lists them for a custom endpoint and an Anthropic or
  // OpenAI key; other kinds keep what is stored. Absent is none; at most 16.
  inference_paths?: InferencePath[];
  // bedrock_sso / bedrock_bearer only.
  bedrock?: BedrockSettings;
  // azure_foundry only: the data-plane endpoint and the one route it serves.
  azure?: AzureSettings;
  // local_model only: the model allowlist and the caps on each request.
  local?: LocalModelSettings;
  // anthropic_api_key, openai_api_key, custom_endpoint and local_model only: the models a run may pick on this
  // provider. Absent is no list (the harness default is the only model). Shown and stored; never sent to the agent.
  models?: ProviderModel[];
  // custom_endpoint only, and only with models: the gateway's deployment ids, each with the listed model it serves.
  // A call that names one is held to that model. Absent is none; at most 64.
  deployments?: ProviderDeployment[];
  // custom_endpoint only, and only with deployments: the gateway's own inference operations that name a deployment,
  // each with the usage shape of its answer. Absent is none; at most 4.
  deployment_routes?: ProviderDeploymentRoute[];
  // The agents this provider may serve, with the settings for each.
  harnesses?: ProviderHarness[];
}

// One listed model: its id as the provider names it, and the context window in tokens when the admin knows it.
export interface ProviderModel {
  id: string;
  context_window?: number;
}

// Go's types.LocalModelSettings (internal/types/model_provider.go). A zero
// (absent) cap is the default below.
export interface LocalModelSettings {
  models: string[];
  max_context?: number;
  max_output?: number;
  keep_alive_seconds?: number;
  // Admin-set through the API (no console control yet): runs on a person's own
  // runner may use this server on that computer.
  allow_on_laptop_runners?: boolean;
}

// Go's types.DefaultLocal* and the API's maxLocalModels, maxLocalBound and
// maxLocalKeepAlive (internal/api/model_providers.go).
export const LOCAL_MODEL_DEFAULTS = { max_context: 32768, max_output: 32768, keep_alive_seconds: 1800 } as const;
export const LOCAL_MODEL_LIMITS = { models: 64, bound: 1048576, keep_alive_seconds: 86400 } as const;

// The server's rules for a provider's list of models (`ModelProvider.models`): entries, id length and context window.
export const MODEL_LIST_LIMITS = { models: 64, id: 256, window: 10000000 } as const;

export interface ProviderAuth {
  header?: string;
  format?: string;
}

export interface BedrockSettings {
  region?: string;
  base_url?: string;
  // bedrock_sso only, and ADMIN-OWNED: a sign-in never chooses another.
  sso_start_url?: string;
  sso_account_id?: string;
  sso_role_name?: string;
}

/** Go: types.AzureSettings (ModelProvider.azure). */
export interface AzureSettings {
  endpoint?: string;
  route?: "anthropic" | "openai_v1";
}

// Go's types.ProviderHeader (internal/types/model_provider.go).
export interface ProviderHeader {
  name: string;
  value: string;
}

export interface ProviderHarness {
  // A harness-catalog id ("claude-code", "codex-cli").
  harness: string;
  // Admin-set, no member override; required on a Bedrock kind.
  model?: string;
  // The small model Claude Code's background work asks for; azure_foundry and custom_endpoint only.
  fast_model?: string;
  // custom_endpoint only: where the endpoint serves this agent's API dialect.
  path?: string;
  auth_header?: string;
  auth_format?: string;
}

// The org's workspace-provider policy. Hand-maintained mirror of Go's
// types.WorkspaceProviders (internal/types/workspace_provider.go) — the json
// tags verbatim; a removed wire field is a runtime TypeError only e2e catches.
export interface WorkspaceProviders {
  git?: GitProvider[];
  storage?: StorageProviders;
  // git_pat_broker_enabled is READ-ONLY and SERVER-PROJECTED (#381): the
  // deployment's own WARDYN_GIT_PAT_BROKER switch, present only once at least
  // one git row is configured (absent on a never-configured install), never
  // sent on a PUT (the server clears it if one does). true/false, never a
  // bare boolean default — see scm-provider.ts's patLaneMeta.
  git_pat_broker_enabled?: boolean;
}

// One git-provider row. `disabled` is negative-sense so the zero value is
// ENABLED, and a present-but-disabled row still CLAIMS its hosts (admission
// refuses them) rather than falling back to the legacy scm_hosts list.
export interface GitProvider {
  id: string;
  // The closed kind set (internal/types/workspace_provider.go's
  // ClosedGitProviderKinds) — a write naming anything else is a 400.
  kind: GitProviderKind;
  disabled?: boolean;
  // The https addresses this row admits — no port, no credentials, no query or
  // fragment, at most two path segments. A repo is admitted when its clone URL's
  // scheme and host match one of these and its path equals that base URL's path
  // or extends it at a "/" boundary.
  base_urls: string[];
  // The closed lane set (ClosedGitLanes). EMPTY MEANS EVERY LEGACY LANE
  // (LegacyGitLane) — the field narrows, it never widens, and a lane added
  // after that list was frozen must be NAMED here to be usable.
  lanes?: GitLane[];
  // Nonsecret operator-configured metadata; run facts expose it only to operators.
  github_app_install_url?: string;
  // Whose credential this row's lanes use. Absent reads as "shared". The
  // "entra" lane REQUIRES "per_user" — the server refuses anything else,
  // because there is no such thing as a shared Entra sign-in.
  credential_source?: CredentialSource;
  // The Entra lane's configuration. Present only on a row whose lanes name
  // "entra", and required on one: the server refuses an orphaned block, and
  // refuses the lane without it.
  entra?: ADOEntraConfig;
}

// Whose credential a provider row's lanes use.
export type CredentialSource = "shared" | "per_user";

// How a run presents itself to Azure DevOps on an Entra-lane row (types.ADOTokenMode).
// Absent reads as "bearer". "minted_pat" (Wardyn creates a token for each run)
// is named but the server still refuses it: it is not yet available.
// "own_pat" is a token the person pastes in, and needs no tenant or client.
export type ADOTokenMode = "bearer" | "minted_pat" | "own_pat";

// The Entra lane's configuration (types.ADOEntraConfig). The capability
// strings are the classifier's vocabulary (internal/adoscope) — the console
// never invents one, and never re-words a capability's label.
export interface ADOEntraConfig {
  tenant_id: string;
  client_id: string;
  // The widest access a run on this row may ever hold. Non-empty.
  capability_ceiling?: string[];
  // What a run gets when it asks for nothing. Empty reads as
  // ["project_read", "code_read"] (ADO_DEFAULT_PROFILE), and it must sit
  // inside capability_ceiling.
  default_profile?: string[];
  token_mode?: ADOTokenMode;
  // The longest a minted_pat run's token lives, 1 to 168. Absent reads as 8.
  pat_max_hours?: number;
  // The furthest expiry an own_pat token may carry, 1 to 90. Absent reads as 30.
  pat_max_days?: number;
  // Whether REST calls are brokered on this lane. ABSENT MEANS TRUE, which is
  // why it is optional rather than a plain boolean the console might write as
  // false by omission.
  rest_api?: boolean;
  // Hand this connection's minted tokens to a self-hosted runner's keystore
  // (runner_resident). Absent reads as off.
  runner_resident?: boolean;
  // Also put that token into the sandbox. Requires runner_resident.
  runner_resident_sandbox?: boolean;
  // Let a runner reach this connection's minted tokens through the server, which adds the token (via_org).
  // Absent reads as off; it applies only with token_mode minted_pat.
  runner_via_org?: boolean;
}

// The closed git-provider kinds. A self-hosted forge is not a third kind: it is
// a "github" (GHES) or "azure_devops" (ADO Server) row naming its own host.
export type GitProviderKind = "github" | "azure_devops";

// The lanes an EMPTY `lanes` list admits — types.LegacyGitLanes, frozen at the
// three that existed when "empty means every lane" was written down. The Git
// tab renders exactly these; a lane outside the list is configured elsewhere
// and must survive a toggle here untouched.
export type LegacyGitLane = "app" | "pat" | "ssh";

// The closed credential lanes a run may clone with (ClosedGitLanes). "app" is
// github.com only (the broker has no Azure DevOps equivalent); "ssh" reaches
// only the two hosts publishing an SSH-over-443 endpoint; "entra" is Azure
// DevOps hosted only and authorizes each person as themselves.
export type GitLane = LegacyGitLane | "entra";

// The file-system half. Each absent sub-block is legacy behaviour for that half.
export interface StorageProviders {
  ephemeral?: EphemeralProvider;
  user_drive?: UserDriveProvider;
}

// Ephemeral scratch: the size a run gets when it asks for none, and the ceiling a
// larger request is CLAMPED to (never refused — disk_mib is authored on
// policies). 0 = unset/unlimited.
export interface EphemeralProvider {
  default_disk_mib?: number;
  max_disk_mib?: number;
}

// The org-level user-drive switch and ceiling. `disabled` is the ORG switch
// ("this install offers no drives"), a different question from a governance
// profile's per-member door. 0 = no ceiling.
export interface UserDriveProvider {
  disabled?: boolean;
  max_size_mib?: number;
  // The switch for people creating their own drives. Absent = off.
  member_create?: MemberDrivePolicy;
  // Lets an admin mark a drive a team drive: one folder shared by the groups it
  // is allocated to. Absent = off, and every drive resolves per person.
  team_drives?: boolean;
  // Stops runs taking agent config from a drive. Absent = allowed.
  no_agent_config?: boolean;
}

// types.MemberDrivePolicy. `max_per_person` is 1..20 when enabled. `size_mib` is
// the k8s claim request, required there and refused on Docker, whose volumes have
// no size limit. `storage_class` is k8s only; absent = the cluster default.
export interface MemberDrivePolicy {
  enabled?: boolean;
  max_per_person?: number;
  size_mib?: number;
  storage_class?: string;
  // Lets a run keep its work folder as its person's drive. Absent = off; no effect unless enabled.
  keep_main_drive?: boolean;
  // Lets a person make a team drive shared with their governance unit and the units below it. Absent = off; it also
  // needs storage.user_drive.team_drives and a Docker deployment.
  team_drives?: boolean;
}

// One SiteConfig.internal_hosts entry — see that field's doc.
export interface InternalHost {
  // Matches a request host by label suffix: host_suffix itself, or any host
  // ending in "."+host_suffix (never a substring/mid-label match).
  host_suffix: string;
  // Scopes the lift to these CIDRs only (each must lie inside RFC1918,
  // fc00::/7, or 100.64.0.0/10 — validated server-side). Empty means the full
  // liftable set for a matching host.
  cidrs?: string[];
  // Grades this host (and its subdomains) as baseline egress, like
  // SiteEgress.baseline_hosts. Absent is false: declaring an internal host
  // never changes a grade on its own. Changed only through
  // PUT /governance/egress-baseline; PUT /site-config refuses a changed set.
  baseline?: boolean;
}

// types.SiteEgress. baseline_hosts are exact lowercase hostnames the composer
// grades as baseline egress beside its built-in public set: grading only, never
// an allow.
export interface SiteEgress {
  baseline_hosts?: string[];
}

// The body of GET/PUT /governance/egress-baseline: the whole declaration, the
// only writer of both lists. internal_host_suffixes are the host_suffix values of
// the internal_hosts entries marked baseline; each must name a stored entry.
export interface EgressBaseline {
  baseline_hosts: string[];
  internal_host_suffixes: string[];
}

/** Go: types.SiteRecording (SiteConfig.recording). */
export interface SiteRecording {
  level?: RecordingLevel;
  locked?: boolean;
}

/** Go: types.SiteImages (SiteConfig.images). */
export interface SiteImages {
  /** Refuse a member's run whose image is not pinned by digest (image@sha256:<digest>). Absent reads off. Operators are not bound. */
  require_digest?: boolean;
  /** Signature admission for member-chosen images. Absent reads off. */
  admission?: SiteImageAdmission;
}

/** Go: types.SiteImageAdmission (SiteImages.admission). */
export interface SiteImageAdmission {
  /** Absent reads off. audit records a would-refuse and refuses nothing. */
  mode?: "off" | "audit" | "enforce";
  /** Absent reads member; all also covers the convention, harness and architecture images. */
  scope?: "member" | "all";
  /** Extra Sigstore trust roots a keyless signer may name; public-good always exists. */
  trusted_roots?: ImageTrustedRoot[];
  signers?: ImageSigner[];
}

/** Go: types.ImageTrustedRoot. */
export interface ImageTrustedRoot {
  name: string;
  /** Absolute path of a Sigstore trusted-root JSON file in /etc/wardyn/sigstore on the control plane. */
  path: string;
}

/** Go: types.ImageSigner. Exactly one of keyless and public_key is set. */
export interface ImageSigner {
  name: string;
  /** Registry prefixes (registry.example.com/team/*) and exact references this signer covers. */
  images: string[];
  keyless?: ImageKeyless;
  /** PEM public key: ECDSA P-256/P-384, Ed25519, or RSA of at least 2048 bits. */
  public_key?: string;
  /** Absent reads true. */
  transparency_log?: boolean;
  require_attestations?: string[];
  signature_predicates?: string[];
}

/** Go: types.ImageKeyless. Exactly one of identity and identity_regexp is set. */
export interface ImageKeyless {
  issuer: string;
  identity?: string;
  /** Anchored: starts with ^ and ends with $. */
  identity_regexp?: string;
  source_repository?: string;
  /** Absent reads public-good. */
  trusted_root?: string;
}

/** Go: types.SiteMacOSVM (SiteConfig.macos_vm). */
export interface SiteMacOSVM {
  /** Runs are refused on a Mac whose base was prepared more days ago than this. Absent or 0: no maximum. */
  max_base_age_days?: number;
  /** A person may watch a background macOS run's desktop, view only. Absent reads allowed; only false turns it off. */
  allow_background_watch?: boolean;
  /** A person may open a window onto their own macOS VM run from its Mac. Absent reads off; only true turns it on. */
  allow_attended_window?: boolean;
  /** A person may keep a macOS VM on their own Mac between interactive runs. Absent reads off; only true turns it on. */
  allow_kept_machines?: boolean;
  /** A kept machine nobody has used for this many days is deleted. 1 to 90; absent reads 30. */
  kept_machine_idle_days?: number;
  /** Kept machines one person may have. 1 to 4; absent reads 1. */
  max_kept_machines_per_person?: number;
}

/** Go: types.SiteSessions (SiteConfig.sessions). */
export interface SiteSessions {
  /** Seconds an open session keeps going while no check of the person's access answers. 0 to 120; absent reads 30. */
  unconfirmed_budget_s?: number;
}

/** Go: types.SiteDesktopWatermark (SiteConfig.desktop_watermark). */
export interface SiteDesktopWatermark {
  required?: boolean;
}

/** Go: types.SiteFeatureSwitches (SiteConfig.features): one key per feature new in 0.11. Absent reads every one off. */
export interface SiteFeatureSwitches {
  org_sites?: OrgSitesFeature;
  windows_vm?: WindowsVMFeature;
  run_move?: RunMoveFeature;
  machine_snapshots?: MachineSnapshotsFeature;
  local_window?: LocalWindowFeature;
  preview_urls?: PreviewURLsFeature;
  component_request_rules?: ComponentRequestRulesFeature;
  org_runner_drives?: OrgRunnerDrivesFeature;
  run_inputs?: RunInputsFeature;
  guest_kernel_sensor?: GuestKernelSensorFeature;
  run_tracing?: RunTracingFeature;
  gvisor_monitor?: GvisorMonitorFeature;
}

/** Go: types.OrgSitesFeature (features.org_sites). Sites that group runner pools and drives. */
export interface OrgSitesFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.WindowsVMFeature (features.windows_vm). Windows VM sandboxes from the organisation's own images. */
export interface WindowsVMFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.RunMoveFeature (features.run_move). Moving a paused run to another machine. */
export interface RunMoveFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
  /** A run may also move onto a person's own runner. Absent reads off. */
  to_personal_runners?: boolean;
  /** The most one move carries, in GiB. Absent or 0 reads the move's default. */
  max_carried_gib?: number;
}

/** Go: types.MachineSnapshotsFeature (features.machine_snapshots). Snapshots, forks and warm pools of Linux VM sandboxes. */
export interface MachineSnapshotsFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
  /** How many booted, unused VMs each runner keeps ready, per image. */
  warm_pool?: WarmPoolTarget[];
  /** A VM sleeps this many seconds after its last viewer leaves. Absent or 0: never. */
  sleep_after_disconnect_sec?: number;
  /** The snapshots one person may keep. Absent or 0 reads the default. */
  max_per_person?: number;
  /** A snapshot nobody used for this many days is deleted. Absent or 0 reads the default. */
  idle_days?: number;
}

/** Go: types.WarmPoolTarget (features.machine_snapshots.warm_pool). One image and its count. */
export interface WarmPoolTarget {
  image: string;
  count: number;
}

/** Go: types.LocalWindowFeature (features.local_window). A window on the person's own computer onto a Linux VM run. */
export interface LocalWindowFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.PreviewURLsFeature (features.preview_urls). Preview URLs for a run's ports. */
export interface PreviewURLsFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
  /** The widest a preview may be. Absent reads private. */
  max_visibility?: "private" | "org" | "public";
}

/** Go: types.ComponentRequestRulesFeature (features.component_request_rules). Request rules on custom components. */
export interface ComponentRequestRulesFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.OrgRunnerDrivesFeature (features.org_runner_drives). Drives kept on an organisation Kubernetes runner. */
export interface OrgRunnerDrivesFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.RunInputsFeature (features.run_inputs). Inputs to a run by reference. */
export interface RunInputsFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.GuestKernelSensorFeature (features.guest_kernel_sensor). A kernel sensor inside each Linux VM sandbox on a Docker runner. */
export interface GuestKernelSensorFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.RunTracingFeature (features.run_tracing). Each new run gets its own trace. */
export interface RunTracingFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}

/** Go: types.GvisorMonitorFeature (features.gvisor_monitor). Each CC2 container run on Docker runs under the traced gVisor runtime. */
export interface GvisorMonitorFeature {
  /** Absent reads off; only true turns it on. */
  enabled?: boolean;
}
