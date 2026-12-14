// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// llmTransport is what the chosen model provider's arm resolved for one
// dispatch (resolveProviderLane, every kind): which provider credentials the
// run and which proxy-side injections/MITM that implies. Consumed by the CA /
// grant-authoring / SandboxSpec phases of dispatchRun. The zero value is a run
// no provider credentials.
type llmTransport struct {
	// bedrock is the resolved Bedrock auth posture; ready gates all Bedrock use.
	bedrock      bedrockAuth
	bedrockReady bool
	// injectBedrockBearer: Bedrock in BEARER mode — proxy-side token injection
	// into bedrock-runtime (never-resident), the only inspectable Bedrock path.
	injectBedrockBearer bool
	// injectBedrockSSO: Bedrock on the CAPTURED-AWS-SSO lane with Phase B on —
	// the SSO access token is injected proxy-side onto this run's own
	// portal.sso host (TLS-MITM) and the sandbox's token cache holds only a
	// placeholder. Distinct from injectBedrockBearer: a different host, a
	// different header, a different credential, and the only one of the two
	// whose credential can lapse mid-run and be recovered by a person signing
	// in (see internal/api/injection_awssso.go).
	injectBedrockSSO bool
	// azure is the resolved azure_foundry lane: the endpoint host whose person-held Entra token the
	// proxy injects (authorAzureInjection). Nil on every other kind.
	azure *providerAzureLane
	// provider is the model provider this run chose and whose owner's own
	// credential its arm authors; nil when no provider serves the run. A
	// Bedrock provider's arm also fills the bedrock* fields above, so every
	// consumer of those (mounts, the ceiling, the grant authors) reads it
	// unchanged.
	provider *chosenProvider
	// secretEnvKeys are the sandboxEnv variables applyBedrockTransport filled
	// with REAL credential material — the captured AWS SSO blob with proxy-inject
	// off. Nil for every never-resident mode (bearer), for the captured-SSO lane
	// under proxy-inject (its ~/.aws holds only a placeholder, so it rides plain
	// Env) and for every non-Bedrock transport, whose env holds only
	// placeholders. Read by dispatch's splitSecretEnv, which moves them onto
	// SandboxSpec.SecretEnv so a substrate does not have to publish them in a
	// readable pod spec.
	secretEnvKeys []string
	// bedrockAudit is the run.bedrock.configure row applyBedrockTransport computed but
	// did NOT record — dispatchRun records it past every gate that can still refuse
	// the run or withhold the lane (bedrockCredGradeHolds, MITM CA provisioning,
	// grant authoring, enforceInspectableLLM, the ADO and PAT checks, the ceiling
	// re-assertion), so a run any of them refuses never gets a "success" injection
	// row for a credential it was never handed (#518). Zero value unless bedrockReady.
	bedrockAudit bedrockTransportAudit
}

// bedrockTransportAudit is the detail applyBedrockTransport computes about
// WHICH Bedrock mode (bearer / sso-inject / sso-inject-proxy) credentials a
// run, for the run.bedrock.configure audit row. Carried on llmTransport rather
// than recorded immediately, so the caller can record it only once the dispatch
// gates that follow (bedrockCredGradeHolds, grant authoring) have actually let
// the run through.
type bedrockTransportAudit struct {
	region, model, endpoint, mode, detail string
	hosts                                 []string
	// signing is the AWS sign-in lane's re-signing choice (awsSigningAudit); nil on the bearer lane.
	signing *awsSigV4Why
	// gateway is the host of the gateway a re-signed lane's calls go to, "" for none.
	gateway string
}

// providerSubscription reports whether this run chose a Claude subscription
// provider — the provider arm whose sentinel grant and built-in-host MITM
// authorProviderSubscriptionInjection authors.
func (t llmTransport) providerSubscription() bool {
	return t.provider != nil && t.provider.provider.Kind == types.ModelProviderAnthropicSubscription
}

// signsBedrock reports whether the proxy re-signs this run's Bedrock lane.
func (t llmTransport) signsBedrock() bool { return t.bedrockReady && t.bedrock.sigv4Hosts != nil }

// withdrawSigV4 drops the AWS re-signer once the ceiling's re-assertion withheld the Bedrock lane it
// signed for: the re-signer's grant is that lane's (named in dropped_broker_lanes). Its gateways'
// identity routes go with it, so no route is left for a gateway nothing signs for.
func (p *dispatchLLMPlan) withdrawSigV4(signed bool, llm llmTransport) {
	if signed && !llm.bedrockReady {
		if p.awsSigV4 != nil {
			p.gatewayRoutes = dropSignedGatewayRoutes(p.gatewayRoutes, p.awsSigV4.Gateways)
		}
		p.awsSigV4 = nil
	}
}

// isModelRun reports whether a dispatch actually invokes the model. Two run kinds
// make NO model call and so must receive NO LLM credential (least privilege): a
// scan run (execs wardyn-scan: workspaceID/sourceID set, non-interactive), and a
// task-mode=exec run, the BYOA/CI plain-command lane whose contract is "no
// agent, no LLM credentials". Without the exec term a CI exec job with a
// connected subscription plus any egress would get a live Anthropic OAuth token
// injected proxy-side for a shell command that never asked for a model. An
// INTERACTIVE workspace-linked run (Record Mode) is human-driven, so it stays a
// model run. Mirrors the WARDYN_SCAN_ONLY discriminator. Its own function so it
// is unit-testable: this gate wrong once leaks a live credential to every
// non-model run.
func isModelRun(taskMode string, workspaceID, sourceID *uuid.UUID, interactive bool) bool {
	return taskMode != "exec" && !((workspaceID != nil || sourceID != nil) && !interactive)
}

// applyBedrockTransport wires a Bedrock provider's READY posture onto the run:
// it copies the resolved Bedrock env into the sandbox env, appends the Bedrock
// egress hosts to the policy allow-list, and computes which mode (bearer /
// sso-inject / sso-inject-proxy) credentials the run, as a bedrockTransportAudit
// the caller records once dispatch's gates hold (see its doc: recording here
// would audit a "success" injection for a run the gates then refuse).
//
// The returned keys are the sandboxEnv variables holding REAL credential
// material: only the captured SSO blob with proxy-inject off, whose base64
// payload IS the access and refresh token. Under proxy-inject the blob is a
// placeholder ~/.aws, so it stays in plain Env and a person's own runner can
// take the run; the bearer mode holds a placeholder too.
func (s *Server) applyBedrockTransport(b bedrockAuth, policy *types.RunPolicySpec, sandboxEnv map[string]string) ([]string, bedrockTransportAudit) {
	for k, v := range b.env {
		sandboxEnv[k] = v
	}
	var secretEnvKeys []string
	if b.ssoInject && !b.ssoProxyInject && b.env[awsSSOConfigEnvVar] != "" {
		secretEnvKeys = append(secretEnvKeys, awsSSOConfigEnvVar)
	}
	unionAllowedDomains(policy, b.egressHosts)
	var mode, detail string
	switch {
	case b.bearer:
		detail = "bearer token injected proxy-side into bedrock-runtime (TLS-MITM); sandbox holds only a placeholder — never resident"
		mode = "bearer"
	case b.sigv4Hosts != nil:
		detail = "captured AWS SSO session redeemed proxy-side for role credentials, which re-sign every request to the run's Bedrock hosts (TLS-MITM, WARDYN_AWS_SIGV4_AT_PROXY); the sandbox holds only a placeholder key pair — neither the SSO access token nor the role credentials are resident"
		mode = "sso-sigv4-proxy"
	case b.ssoProxyInject:
		// Phase B. The synthetic ~/.aws still exists — the SDK needs the
		// profile to know WHICH account/role to ask for — but its token cache
		// holds an inert placeholder, and the session itself is set on the wire
		// by the proxy at that one host. The ROLE credentials the SDK mints from
		// it are still resident; SigV4 signs in-process and always will.
		detail = "captured AWS SSO session injected proxy-side as x-amz-sso_bearer_token on the run's own portal.sso host (TLS-MITM); the sandbox's token cache holds only a placeholder — the SSO access token is never resident. The short-lived role credentials the SDK mints from it still are (SigV4 signs client-side)"
		mode = "sso-inject-proxy"
	default:
		detail = "captured AWS SSO session materialized as a minimal synthetic ~/.aws; the sandbox SDK exchanges it for short-lived role credentials (portal.sso GetRoleCredentials). The SSO access token IS resident — Phase B (WARDYN_AWS_SSO_PROXY_INJECT) injects it proxy-side on portal.sso instead"
		mode = "sso-inject"
	}
	var signing *awsSigV4Why
	var gateway string
	if b.ssoInject {
		signing = &b.sigv4Why
	}
	if b.sigv4Gateway != nil {
		gateway = b.sigv4Gateway.Host
	}
	return secretEnvKeys, bedrockTransportAudit{
		region: b.region, model: b.model, hosts: b.egressHosts,
		// The EFFECTIVE data-plane host — the provider's own base URL
		// (PrivateLink) host, else the regional public one — so the record names
		// where the call actually went rather than leaving an auditor to infer
		// it from the region.
		endpoint: b.runtimeHost,
		mode:     mode, detail: detail, signing: signing, gateway: gateway,
	}
}

// recordBedrockTransport records, for a Bedrock run, the run.bedrock.configure row
// applyBedrockTransport computed, once every gate that can refuse the run or
// withhold its Bedrock lane has held (#518). A lane the ceiling withheld
// (llm.bedrockReady cleared) writes no row. `provider` names the model provider a provider run chose (#530).
func (s *Server) recordBedrockTransport(ctx context.Context, run types.AgentRun, llm llmTransport) {
	if !llm.bedrockReady {
		return
	}
	a := llm.bedrockAudit
	data := map[string]any{
		"region": a.region, "model": a.model, "hosts": a.hosts, "endpoint": a.endpoint,
		"mode": a.mode, "detail": a.detail,
	}
	if run.ModelProviderID != "" {
		data["provider"] = run.ModelProviderID
	}
	if a.signing != nil {
		awsSigningAudit(data, *a.signing)
	}
	if a.gateway != "" {
		data["aws_signing_gateway"] = a.gateway
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.bedrock.configure",
		run.ID.String(), "success", mustJSON(data)))
}

// provisionDispatchMITMCA provisions the per-run TLS-MITM CA when any consumer
// needs it (subscription/managed injection, intercept_tls content inspection,
// artifact-token injection, or Bedrock bearer injection). The PRIVATE key
// reaches ONLY the proxy sidecar (ProxyConfig); the sandbox trusts the PUBLIC
// cert, installed by agent-run from WARDYN_MITM_CA_PEM and pointed at via
// NODE_EXTRA_CA_CERTS (additive for Node clients like Claude Code). On failure
// it marks the run FAILED (CAS from STARTING so a concurrent kill's KILLED
// state is preserved), audits, and returns ok=false — the dispatch must stop.
// Extracted verbatim from dispatchRun.
func (s *Server) provisionDispatchMITMCA(ctx context.Context, run types.AgentRun, sandboxEnv map[string]string) (certPEM, keyPEM string, ok bool) {
	pemCert, pemKey, caErr := generateRunCA(time.Now())
	if caErr != nil {
		slog.ErrorContext(ctx, "wardynd: could not provision the per-run TLS-interception CA",
			slog.String("run_id", run.ID.String()), slog.Any("err", caErr))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "could not provision the per-run TLS-interception CA")
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStepMITMCA})))
		return "", "", false
	}
	certPEM, keyPEM = string(pemCert), string(pemKey)
	sandboxEnv["WARDYN_MITM_CA_PEM"] = certPEM
	// CA files live under /tmp/wardyn (any-uid-writable, works for images with
	// arbitrary USER/HOME — the old /home/agent/.wardyn pin dangled for
	// envbuilder/BYOI images whose HOME differs; precedent: mainProcCastDir).
	// WHICH variables, and why their values differ, is runner.SetSandboxCATrustVars'
	// business — this run's own CA is authoritative here, so nothing is spared.
	runner.SetSandboxCATrustVars(sandboxEnv, false)
	return certPEM, keyPEM, true
}

// authorBedrockBearerInjection authors the Bedrock BEARER injection: an api_key
// grant whose Authorization: Bearer header injects the run owner's own Bedrock
// API key into bedrock-runtime, and marks that host TLS-MITM-eligible for THIS
// run (the pattern of isCorpMITMHost; the CA key stays in proxy memory and the
// sandbox holds only a placeholder). Returns the updated injections and MITM
// host list; ok=false means the grant write failed, the run was marked FAILED
// (CAS from STARTING), and dispatch must stop.
// The MITM entry is "host:port" (net.JoinHostPort), as planArtifactRedirect: a
// bare entry is ANY-PORT (parseMITMHostPort returns port 0), so an agent could
// CONNECT on an unconfigured port and have the tunnel TLS-terminated and the
// Bearer injected onto whatever answered. The injection SCOPE stays a bare host
// (buildInjector) and its snapshot records WHOSE key and which provider.
func (s *Server) authorBedrockBearerInjection(ctx context.Context, run types.AgentRun, t llmTransport, injections []runner.InjectionGrant) ([]runner.InjectionGrant, []string, bool) {
	mitmHosts := []string{net.JoinHostPort(t.bedrock.runtimeHost, strconv.Itoa(t.bedrock.runtimePort))}
	c := t.provider
	beScope, _ := json.Marshal(map[string]any{
		"host":        t.bedrock.runtimeHost,
		"header":      "Authorization",
		"format":      "Bearer %s",
		"secret_name": providerSecretName(c.provider.UID, providerKeyPart),
		"snapshot":    providerGrantSnapshot{ProviderUID: c.provider.UID, OwnerSubject: c.owner, Harness: run.Agent},
	})
	beGrantID := uuid.New()
	if _, gerr := s.createDispatchGrant(ctx, run, types.CredentialGrant{
		ID: beGrantID, RunID: run.ID, CreatedAt: time.Now(),
		Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: beScope, TTLSeconds: 3600},
	}, false); gerr != nil {
		// CAS from STARTING (claimed at dispatch entry) so a concurrent kill's
		// KILLED state is preserved rather than clobbered back to FAILED.
		// The hint is member-visible: a fixed sentence, never the store's text.
		slog.ErrorContext(ctx, "wardynd: could not record the Bedrock bearer credential grant",
			slog.String("run_id", run.ID.String()), slog.Any("err", gerr))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "could not record the Bedrock bearer credential grant")
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStepBedrockInjectGrant})))
		return injections, nil, false
	}
	if rule, derr := injectionRuleFromScope(beScope); derr == nil {
		injections = append(injections, runner.InjectionGrant{GrantID: beGrantID, Rule: rule})
	}
	return injections, mitmHosts, true
}

// llmModeOn reports whether an llm_inspection.mode is set and not "off", trimmed and case-folded as
// validateLLMInspection reads it.
func llmModeOn(mode string) bool {
	mode = strings.TrimSpace(mode)
	return mode != "" && !strings.EqualFold(mode, "off")
}

// llmInspectMITMEnabled reports whether the policy's intercept_tls content
// inspection is active (mode set and not "off") — the content-inspection reason
// to provision the per-run MITM CA and TLS-terminate the built-in LLM hosts.
func llmInspectMITMEnabled(policy *types.RunPolicySpec) bool {
	li := policy.LLMInspection
	// Trimmed like the validator trims it: " off" is off, not an unknown mode that provisions the MITM.
	return li != nil && li.InterceptTLS && llmModeOn(li.Mode)
}

// inspectableLLMRefusal is require_inspectable_llm's refusal. It enumerates
// BOTH Bedrock sub-modes: the gate below fails the bearer lane closed too, and
// a sentence that named only SigV4 told an operator their bearer run was
// refused for a reason that did not apply to it. It is a run failure hint AND
// the quoted `error` value on the run.create failure row.
const inspectableLLMRefusal = "require_inspectable_llm: the resolved LLM transport is opaque (Bedrock — both " +
	"SigV4 and bearer, which Wardyn can decrypt but has no extractor for); choose an inspectable model provider"

// inspectableRouteRefusal is the same refusal for a harness whose model route has no prompt extractor.
const inspectableRouteRefusal = "require_inspectable_llm: a harness of this run calls its model over the OpenAI Responses route, " +
	"which Wardyn has no prompt extractor for; choose a harness whose model route is inspectable"

// harnessModelRouteInspectable reports whether the proxy has a prompt extractor for the route harness
// calls its model over. The codex-cli harness uses the OpenAI Responses route, which the proxy's OpenAI
// classifier (classifyOpenAILLM) marks uninspected; the other harnesses' routes are scanned. Drop the
// harness from this list when its route gets an extractor.
func harnessModelRouteInspectable(harness string) bool { return harness != codexHarness }

// modelCallHarnesses are the harnesses of pairs whose model calls Wardyn brokers in this run: none for a
// run that starts no agent (a plain command, or a workspace-linked run nobody drives).
func modelCallHarnesses(run types.AgentRun, p dispatchParams, pairs []types.RunHarness) []types.RunHarness {
	if dispatchMakesModelCalls(run, p) {
		return pairs
	}
	return nil
}

// dispatchMakesModelCalls reports whether the run's agents call a model through a credential Wardyn delivers: a
// command that carries harnesses runs them, so it counts, and the harness sign-in task and the platform's own
// adopted pod do not.
func dispatchMakesModelCalls(run types.AgentRun, p dispatchParams) bool {
	return (isModelRun(p.TaskMode, run.WorkspaceID, run.SourceID, p.Interactive) || (p.TaskMode == "exec" && len(p.Harnesses) > 0)) &&
		run.Task != harnessLoginTask && run.PodAdoption == nil
}

// enforceInspectableLLM fails CLOSED at schedule time when inspection is REQUIRED
// but the run's LLM traffic is OPAQUE: the resolved transport is BEDROCK, both
// sub-modes, or a selected harness (the started one or any other in the set)
// calls its model over a route with no prompt extractor (harnessModelRouteInspectable).
// require_inspectable_llm is a RUNTIME guarantee (policy.go), and MITM only makes
// a body READABLE; scanning needs an extractor and a prompt-bearing channel,
// and Bedrock has neither (contentscan.Extract handles anthropic.messages /
// openai.chat / generic / mcp.jsonrpc; channelForHost gives bedrock-runtime
// ChannelGeneric, not prompt-bearing), so an "inspectable" bearer run would get
// ZERO scan coverage. When an extractor and channel exist, re-exempt the bearer
// arm HERE and say so in THREAT-MODEL 5.1a. Every other provider kind on an
// inspectable route is inspectable (providerSubscriptionChannelHosts). The default
// (require_inspectable_llm=false) degrades visibly instead. Returns false when the
// run was marked FAILED (CAS from STARTING) and dispatch must stop.
func (s *Server) enforceInspectableLLM(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec, llm llmTransport, harnesses []types.RunHarness) bool {
	li := policy.LLMInspection
	if li == nil || !li.RequireInspectableLLM || !llmModeOn(li.Mode) {
		return true
	}
	refusal := ""
	switch {
	case llm.bedrockReady:
		refusal = inspectableLLMRefusal
	case slices.ContainsFunc(harnesses, func(h types.RunHarness) bool { return !harnessModelRouteInspectable(h.Harness) }):
		refusal = inspectableRouteRefusal
	default:
		return true
	}
	s.failAndRevoke(ctx, run.ID, types.RunStarting, refusal)
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(map[string]any{"error": refusal})))
	return false
}

// dispatchLLMPlan is what the LLM/credential-injection phase decides: the
// resolved transport, the injection list it authored, and the TLS-MITM material
// the proxy sidecar needs. A struct because the phase produces six values and
// threading six returns through dispatchRun is how one of them gets dropped.
type dispatchLLMPlan struct {
	llm llmTransport
	// bedrockRun is the run of the Bedrock lane's harness (laneRun), whose provider run.bedrock.configure names.
	bedrockRun types.AgentRun
	injections []runner.InjectionGrant
	// mitmCACertPEM/mitmCAKeyPEM are the per-run CA; empty unless some consumer
	// needs one. The PRIVATE key reaches ONLY the proxy sidecar.
	mitmCACertPEM string
	mitmCAKeyPEM  string
	// bedrockMITMHosts is this run's per-run MITM host list beyond the built-in
	// api.anthropic.com/api.openai.com, if any, each as "host:port" (never a
	// bare host): the Bedrock bearer's runtime host (authorBedrockBearerInjection),
	// the captured-SSO portal host (authorBedrockSSOInjection), a Claude
	// subscription provider's route-through host
	// (authorProviderSubscriptionInjection) — all three are mutually exclusive
	// per run — and an AWS CLI row's portal host (authorAWSCLI), which refuses a
	// run on the captured-SSO lane.
	bedrockMITMHosts []string
	// azure is the azure_foundry lane's share of the proxy config: its MITM entry (a fourth producer
	// beside the artifact, Bedrock and Azure DevOps ones), its route gate and its channel host.
	azure azurePlan
	// channelHosts is ProxyConfig.LLMChannelHosts: azure's channel host and each
	// Claude subscription lane's route-through host (providerSubscriptionChannelHosts).
	channelHosts map[string]string
	// azureCLI is the Azure CLI row's share of the proxy config: its door's grant.
	azureCLI azureCLIPlan
	// awsSigV4 is ProxyConfig.AWSSigV4: the re-signed AWS lane's grant and hosts
	// (runs_dispatch_aws_sigv4.go); nil while WARDYN_AWS_SIGV4_AT_PROXY is off.
	awsSigV4 *proxy.AWSSigV4Config
	// kubectlCLI is the kubectl row's share: its door's grant.
	kubectlCLI kubectlCLIPlan
	// llmUnavailableDetail is the self-explaining detail the proxy's brokered-LLM
	// 404 renders when this run reaches that route with no credential behind it
	// (mpNoProviderDetail). Empty => the route's own generic detail.
	llmUnavailableDetail string
	// llmUpstreams is ProxyConfig.LLMUpstreams: only the chosen provider's own
	// address (nil when requests go to the vendor host) — a gateway reaches
	// only the runs that chose it.
	llmUpstreams map[string]string
	// llmHeaders is ProxyConfig.LLMHeaders: the chosen custom_endpoint provider's extra gateway headers
	// by host; nil, so no key is written, unless it has some.
	llmHeaders map[string]map[string]string
	// llmSecretHeaders is ProxyConfig.LLMSecretHeaders before the withholding checks: each key lane's secret-backed
	// gateway headers, one grant each; nil unless a chosen provider declares some (authorProviderHeaderGrants).
	llmSecretHeaders []providerSecretHeaderGrant
	// llmLaptopGateways is ProxyConfig.LLMLaptopGateways: the llmUpstreams values an admin allowed on a person's
	// managed runner; nil, so no key is written, unless a chosen provider is flagged.
	llmLaptopGateways []string
	// providerModels is ProxyConfig.ProviderModels: each key lane's address -> the models its provider lists;
	// nil, so no key is written, unless a chosen provider lists models (provider_models.go).
	providerModels map[string][]string
	// inferencePaths is ProxyConfig.InferencePaths: each key lane's address -> the model routes its provider
	// declares; nil, so no key is written, unless a chosen provider declares some (model_provider_inference_paths.go).
	inferencePaths map[string][]types.ProviderInferencePath
	// providerDeployments is ProxyConfig.ProviderDeployments: each key lane's address -> its provider's deployment
	// map and routes; nil, so no key is written, unless a chosen provider maps some (model_provider_deployments.go).
	providerDeployments map[string]runner.ProviderDeployments
	// providerNames is ProxyConfig.ProviderNames: each key lane's address -> its provider's name; nil when none.
	providerNames map[string]string
	// aliasOrigins is ProxyConfig.AliasOrigins: each provider alias host -> its gateway's host:port; nil when none.
	aliasOrigins map[string]string
	// localModels is ProxyConfig.LocalModels: each local_model upstream's model
	// allowlist and request bounds, for the proxy's route gate.
	localModels map[string]types.LocalModelSettings
	// localAllowlists is those allowlists by provider id, as recorded on the run (recordModelAllowlists).
	localAllowlists map[string][]string
	// gatewayRoutes is ProxyConfig.GatewayIdentity: nil, so no key is written, unless the run chose a provider with it on.
	gatewayRoutes []proxy.GatewayIdentityRoute
	// mitmLLM is whether the BUILT-IN LLM hosts should be intercepted —
	// subscription injection, intercept_tls inspection or an allowed-models
	// list, never a CA minted purely for artifact tokens. Computed here because
	// every input to it is decided here.
	mitmLLM bool
	// modelLimit is ProxyConfig.ModelLimit: the run's governed list and its lanes' Bedrock gateway
	// routes, nil when none binds it.
	modelLimit *runner.ModelLimit
}

// resolveLLMInjections resolves the LLM transport and authors every proxy-side
// injection that follows from it, as ONE phase: the chosen model provider's kind
// decides whether this run needs a MITM CA, a subscription sentinel grant, a
// Bedrock bearer, or none, so the authoring steps are consequences of one
// decision. The corporate-CA install rides along because its placement is
// load-bearing: before resolveEnvSecretGrants, so a user env_secret named
// SSL_CERT_FILE cannot clobber the bundle it stages. Fail closed, and the ok
// return is the contract: each authoring helper has
// already marked the run FAILED before returning false, so false means "stop
// dispatching, the run is terminal". policy and sandboxEnv are MUTATED (egress
// widening for Bedrock, the auth env, the trust store); injections is returned
// because the strip and the grant authors reslice it.
func (s *Server) resolveLLMInjections(ctx context.Context, run types.AgentRun, p dispatchParams,
	policy *types.RunPolicySpec, sandboxEnv map[string]string, injections []runner.InjectionGrant,
	proxyURL string, artifactPlan artifactRedirectPlan, artifactInject bool, siteCfg types.SiteConfig, siteCfgOK bool,
	adoInject bool, bedrockGrade bedrockCredGrade,
) (dispatchLLMPlan, bool) {
	// The model provider each harness chose owns its model credential: that
	// provider, from its owner's own credential, or none (resolveProviderLane,
	// every kind). Every other injection that would credential the model is
	// stripped there, whoever authored it.
	llms, pairs, injections, prov, ok := s.resolveProviderLane(ctx, run, p, policy, sandboxEnv, injections, proxyURL, siteCfg, siteCfgOK)
	if !ok {
		return dispatchLLMPlan{}, false
	}
	// A run held to an allowed-models list never starts on a lane its proxy could not check
	// (run_allowed_models.go); the doors refused it already, this is the run that got here another way.
	limited := p.modelLimit.set() || p.modelBudget.set()
	if s.refuseUncheckedModelLane(ctx, run, p.modelLimit, llms) {
		return dispatchLLMPlan{}, false
	}
	if s.refuseUnmeteredBudgetLane(ctx, run, p.modelBudget, p.modelLimit.set(), llms) {
		return dispatchLLMPlan{}, false
	}
	// Bedrock serves claude-code alone, so a run has one Bedrock lane at most:
	// every Bedrock consumer below and after this phase reads that lane, or the
	// run's own agent's lane when it has none.
	llm, bedrockRun := llmTransport{}, run
	if i := slices.IndexFunc(llms, func(l llmTransport) bool { return l.bedrockReady }); i >= 0 {
		llm, bedrockRun = llms[i], laneRun(run, pairs[i])
	} else if len(llms) > 0 {
		llm = llms[0]
	}
	subscription := slices.ContainsFunc(llms, llmTransport.providerSubscription)
	// A Bedrock provider's session grant, and its reauth hold, record this
	// scope; zero on every other kind.
	sso := llm.providerAWSScope()
	// And none the autonomy gate graded this run without (bedrockCredGradeHolds).
	if !s.bedrockCredGradeHolds(ctx, run, bedrockGrade, llm) {
		return dispatchLLMPlan{}, false
	}
	// Optional TLS-MITM of opaque LLM CONNECT tunnels: provision a per-run CA
	// when ANY consumer needs one — intercept_tls content inspection,
	// subscription credential injection, artifact-token injection, Bedrock
	// injection, the per-person Azure DevOps credential
	// (authorADOEntraInjection, which REFUSES a run that reaches it without
	// one), or a component's header, which the proxy can set only inside a
	// connection it terminates. The PRIVATE key reaches ONLY the proxy sidecar (ProxyConfig below);
	// the sandbox trusts the PUBLIC cert. See provisionDispatchMITMCA for the
	// trust-store wiring. Once per run, whichever lanes need it. An allowed-models list needs it too:
	// the proxy reads each model request on the vendor hosts to check its model.
	mitmForInspect := llmInspectMITMEnabled(policy)
	var mitmCACertPEM, mitmCAKeyPEM string
	if subscription || mitmForInspect || limited || artifactInject || adoInject || s.laneNeedsMITMCA(run, p, policy, llm, llms, prov) {
		if mitmCACertPEM, mitmCAKeyPEM, ok = s.provisionDispatchMITMCA(ctx, run, sandboxEnv); !ok {
			return dispatchLLMPlan{}, false
		}
	}

	// Corporate CA trust (WARDYN_TRUSTED_CA_FILE): append the operator's PEM to
	// this run's sandbox CA trust exactly as provisionDispatchMITMCA does for
	// the per-run MITM cert — see runner.InstallSandboxTrustedCA. Runs unconditionally
	// (no-op when the knob is unset) so a non-MITM run gets it too. Placed
	// before resolveEnvSecretGrants below, so a user env_secret named
	// SSL_CERT_FILE can never clobber the bundle this just staged.
	runner.InstallSandboxTrustedCA(s.cfg.TrustedCAPEM, sandboxEnv)
	// The Java trust store (WARDYN_MITM_CA_P12) comes from the PEM above: this covers a run with the per-run CA and no
	// corporate one, where InstallSandboxTrustedCA returned early. The switch rides the env so a runner honours it too.
	s.stageJavaTrust(sandboxEnv)

	var bedrockMITMHosts []string
	var azure azurePlan
	var awsSigV4, cliSigV4 *proxy.AWSSigV4Config
	if injections, bedrockMITMHosts, azure, awsSigV4, ok = s.authorLaneGrants(ctx, run, llms, pairs, bedrockRun, sso,
		mitmCACertPEM, mitmCAKeyPEM, policy, injections); !ok {
		return dispatchLLMPlan{}, false
	}
	// The AWS CLI row's grant and portal entry, after the Bedrock lanes it
	// refuses to share a sandbox profile with. Same stop-on-failure contract.
	// The two never both re-sign: the row refuses a run on the captured-SSO lane.
	var cliMITMHosts []string
	var cliSigning *awsSigV4Why
	if injections, cliMITMHosts, cliSigV4, cliSigning, ok = s.authorAWSCLI(ctx, run, p.Components.AWSCLI, policy, sandboxEnv, injections); !ok {
		return dispatchLLMPlan{}, false
	}
	awsSigV4 = cmp.Or(awsSigV4, cliSigV4)
	bedrockMITMHosts = append(bedrockMITMHosts, cliMITMHosts...)
	if limited {
		// The gateways the key lanes reach, so a direct connection to one is read and checked too.
		bedrockMITMHosts = append(bedrockMITMHosts, modelGatewayMITMHosts(prov.upstreams, prov.localModels,
			slices.Concat(bedrockMITMHosts, azure.mitmHosts))...)
	}
	// The Azure CLI row's grant, door and the two hosts it opens. Same contract.
	var azureCLI azureCLIPlan
	if injections, azureCLI, ok = s.authorAzureCLI(ctx, run, p.Components.AzureCLI, mitmCACertPEM, mitmCAKeyPEM, policy, sandboxEnv, injections); !ok {
		return dispatchLLMPlan{}, false
	}
	// The kubectl row's grant, door and the server it opens. Same contract.
	var kubectlCLI kubectlCLIPlan
	if injections, kubectlCLI, ok = s.authorKubectlCLI(ctx, run, p.Components.KubectlCLI, mitmCACertPEM, mitmCAKeyPEM, policy, sandboxEnv, injections); !ok {
		return dispatchLLMPlan{}, false
	}

	// Artifact-redirect token injections (authored in planArtifactRedirect, whose
	// egress substitution already added each corp host to policy.AllowedDomains, so
	// the injector's exact-allowlist check passes). Appended AFTER the grant
	// authors above, which reslice `injections` in place.
	injections = append(injections, artifactPlan.injections...)

	// Fail CLOSED at schedule time when inspection is REQUIRED but the resolved
	// LLM transport is OPAQUE — see enforceInspectableLLM.
	// A snapshot of this run is checked against facts its dispatch records next (recordDispatchSecretFacts), only
	// once that check held; the two share one branch, so this function's complexity is unchanged.
	inspectable := s.enforceInspectableLLM(ctx, run, policy, llm, modelCallHarnesses(run, p, pairs))
	if !s.recordDispatchSecretFacts(ctx, run, p, llm, siteCfg, siteCfgOK, inspectable) {
		return dispatchLLMPlan{}, false
	}

	// The run.bedrock.configure row is not written here: the ceiling re-assertion and the refusals that follow in
	// dispatchRun can still withhold the Bedrock lane or end the run, so dispatchRun records it from
	// dispatchLLMPlan.bedrockRun once they have held (#518).
	s.recordAWSCLIConfigure(ctx, run, p.Components.AWSCLI, cliSigning)
	s.recordModelAllowlists(ctx, run.ID, prov.localAllowlists)
	s.recordAllowedModels(ctx, run.ID, p.modelLimit)

	return dispatchLLMPlan{
		llm: llm, bedrockRun: bedrockRun, injections: injections,
		mitmCACertPEM: mitmCACertPEM, mitmCAKeyPEM: mitmCAKeyPEM,
		bedrockMITMHosts:     slices.Concat(bedrockMITMHosts, hostRuleMITMHosts(policy), prov.prefixMITMHosts),
		azure:                azure,
		channelHosts:         providerSubscriptionChannelHosts(llms, azure.channelHosts),
		azureCLI:             azureCLI,
		awsSigV4:             awsSigV4,
		kubectlCLI:           kubectlCLI,
		mitmLLM:              subscription || mitmForInspect || limited,
		llmUnavailableDetail: prov.detail, llmUpstreams: prov.upstreams, llmHeaders: prov.extraHeaders, llmSecretHeaders: prov.secretHeaders, llmLaptopGateways: prov.laptopGateways, localModels: prov.localModels, localAllowlists: prov.localAllowlists,
		gatewayRoutes: prov.gatewayRoutes, modelLimit: p.modelLimit.runnerLimit(laneBedrockRoutes(llms)), providerModels: prov.providerModels, inferencePaths: prov.inferencePaths,
		providerDeployments: prov.providerDeployments, providerNames: runner.ProviderNamesFor(prov.providerNames, prov.providerDeployments),
		aliasOrigins: aliasOriginsFor(prov.aliasOrigins, prov.upstreams),
	}, true
}

// laneNeedsMITMCA reports whether a lane, a component or a placeholder needs the per-run TLS-MITM CA: a Bedrock
// credential to inject, an Azure lane, the PAT door, a component's host or API, a file_secret placeholder, or a host rule.
func (s *Server) laneNeedsMITMCA(run types.AgentRun, p dispatchParams, policy *types.RunPolicySpec, llm llmTransport, llms []llmTransport, prov providerDispatch) bool {
	return llm.injectBedrockBearer || llm.injectBedrockSSO ||
		slices.ContainsFunc(llms, llmTransport.azureInject) || p.PATAPI || len(p.Components.MITMHosts)+len(prov.prefixMITMHosts) > 0 ||
		p.Components.GitHubAPI != nil || p.Components.AWSCLI != nil || p.Components.AzureCLI != nil || p.Components.KubectlCLI != nil || s.placeholdersWanted(run, *policy) ||
		hostRulesNeedCA(policy)
}

// authorLaneGrants writes the grants of every lane whose arm authors after the
// strip, each under its own lane's run (laneRun): the subscription arm's grant,
// the Bedrock lane's bearer or captured-SSO grant (bedrockRun is that lane's;
// a run is on one Bedrock lane or the other, never both), and the azure_foundry
// lane's grant, MITM entry, route gate and channel host, which needs the per-run
// CA. The subscription, bearer and SSO arms share one per-run MITM host list.
// ok=false: the run is already FAILED.
func (s *Server) authorLaneGrants(ctx context.Context, run types.AgentRun, llms []llmTransport, pairs []types.RunHarness,
	bedrockRun types.AgentRun, sso awsSSOScope, mitmCACertPEM, mitmCAKeyPEM string,
	policy *types.RunPolicySpec, injections []runner.InjectionGrant,
) (_ []runner.InjectionGrant, mitmHosts []string, azure azurePlan, sigv4 *proxy.AWSSigV4Config, ok bool) {
	ok = true
	for i, l := range llms {
		lr := laneRun(run, pairs[i])
		var hosts []string
		switch {
		case l.providerSubscription():
			injections, hosts, ok = s.authorProviderSubscriptionInjection(ctx, lr, l, policy, injections)
		case l.injectBedrockBearer:
			injections, hosts, ok = s.authorBedrockBearerInjection(ctx, bedrockRun, l, injections)
		case l.injectBedrockSSO:
			injections, hosts, sigv4, ok = s.authorBedrockSSOInjection(ctx, bedrockRun, l, sso, injections)
		case l.azureInject():
			injections, azure, ok = s.authorAzureInjection(ctx, lr, l, mitmCACertPEM, mitmCAKeyPEM, policy, injections)
		}
		if !ok {
			return injections, nil, azurePlan{}, nil, false
		}
		mitmHosts = append(mitmHosts, hosts...)
	}
	return injections, mitmHosts, azure, sigv4, true
}

// stageJavaTrust derives the sandbox's Java trust store from its CA bundle, or, with the deployment's switch off, marks
// the env so no store is made here or on a runner (runner.JavaTrustOffEnv).
func (s *Server) stageJavaTrust(sandboxEnv map[string]string) {
	if !s.cfg.SandboxJavaTrust {
		sandboxEnv[runner.JavaTrustOffEnv] = "off"
	}
	runner.SetSandboxJavaTrust(sandboxEnv)
}
