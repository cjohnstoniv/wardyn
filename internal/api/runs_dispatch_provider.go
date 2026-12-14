// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Dispatch of a run's model credential (multi-provider design §2.5, §2.8): the
// one gate, the one strip, and the per-kind arms. A model run is credentialed
// by the provider it chose, from its owner's own credential, or by nothing. The
// key and endpoint kinds' arm lives here; the subscription arm in
// provider_subscription.go and the Bedrock arms in provider_bedrock.go.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// Cause-neutral on purpose (#1489): a credential that is not there looks the
	// same whether it was never stored, was deleted when an admin changed the
	// provider's address, or could not be read, so these say only that none is
	// available.
	mpRunNoKey          = "no key is available for it"
	mpRunNoToken        = "no token is available for it"
	mpRunCredUnreadable = "Wardyn couldn't read your credential for model provider %s just now, so nothing was started. Try again in a moment."
	mpRunUnreadable     = "Wardyn couldn't read its model providers just now, so nothing was started. Try again in a moment."
	// mpRunRemedyService replaces the console remedy for a service identity on
	// a sign-in kind: it has no console, and nothing it can do signs it in.
	mpRunRemedyService = "a service identity cannot sign in, so choose a model provider whose credential it stores as a key or token."
	mpRunNoIntegration = "integration_id no longer chooses a model credential: a run's model provider does — use model_provider instead."
	// mpNoProviderDetail is the brokered-LLM 404's detail for a model run no
	// provider serves: under a provider block nothing else credentials it.
	mpNoProviderDetail = "No model provider serves this agent on this deployment — an admin adds one under Settings → Model providers"
	// mpNoProviderHarnessDetail is mpNoProviderDetail for a run whose other
	// harnesses each reach their own provider: it names the one that has none.
	mpNoProviderHarnessDetail = "No model provider serves %s on this deployment, though this run's other harnesses have their own — an admin adds one under Settings → Model providers"
)

// providerDenial is a model-provider refusal: the sentence, and whether the
// person's own sign-in or stored key is what repairs it — the one class that
// carries reason model_credential (#532) on the create/Review 422 and on
// dispatch's run.create failure row, since the console answers that reason
// with a sign-in and a relaunch. Every other refusal (a provider that is off,
// not available, unset, of no person, or a renewal AWS did not answer) is
// repaired by something a sign-in cannot do, so it carries no reason.
type providerDenial struct {
	msg        string
	credential bool
	// state is the state clause of a credential refusal, kept so providerLiveness
	// can rebuild the sentence with another remedy. Empty for every other denial.
	state string
	// serviceGrant marks the refusal of a service identity's grant, whose sentence no sign-in remedy replaces;
	// notListed is the one that answers 403 service_grant_not_listed.
	serviceGrant bool
	notListed    bool
	// modelNotListed marks the refusal of a stored model pick the provider no longer lists (model_not_listed).
	modelNotListed bool
}

// connectDenial is the one constructor of a credential refusal: its remedy is
// always the connect door, which is what makes it one.
func connectDenial(id, state string) providerDenial {
	return providerDenial{msg: fmt.Sprintf(mpRunRefusal, id, state, mpRunRemedySignIn), credential: true, state: state}
}

// stateDenial is a refusal a sign-in does not repair.
func stateDenial(id, state, remedy string) providerDenial {
	return providerDenial{msg: fmt.Sprintf(mpRunRefusal, id, state, remedy)}
}

// providerKeyKind reports whether k is served by the key and endpoint arm.
func providerKeyKind(k types.ModelProviderKind) bool {
	return k == types.ModelProviderAnthropicAPIKey || k == types.ModelProviderOpenAIAPIKey || k == types.ModelProviderCustomEndpoint ||
		k == types.ModelProviderLocalModel
}

// providerTakesNoCredential reports whether p serves a run with no credential
// at all: a local model server the admin set no auth for. Nothing is read,
// checked or injected for it.
func providerTakesNoCredential(p types.ModelProvider) bool {
	return p.Kind == types.ModelProviderLocalModel && p.Auth == nil
}

// providerLiveness is the one liveness check every door makes for a chosen
// provider p — create, Review, a record session and dispatch — dispatched by
// kind: the zero denial when owner's OWN credential for p can serve agent.
// refresh is dispatch's alone: a dry check never spends a Bedrock SSO
// session's one-use refresh token, and the renewed session dispatch reads is
// returned for its arm. An error is a credential that could not be read, never
// "not connected"; callers answer it with providerReadFailed, which is no door.
//
// A service identity cannot sign in, so on a sign-in kind its credential
// refusal swaps the console remedy for mpRunRemedyService; the reason stays
// model_credential. A human owner's sentence is untouched.
func (s *Server) providerLiveness(ctx context.Context, p types.ModelProvider, agent, owner string, refresh bool) (awsSSOBlob, providerDenial, error) {
	blob, d, err := s.providerLivenessByKind(ctx, p, agent, owner, refresh)
	if err == nil && d.msg == "" {
		// The organisation's value of a gateway header comes after the person's own credential: a status read.
		d, err = s.providerHeaderValueRefusal(ctx, p)
	}
	if d.credential && !d.serviceGrant && isServicePrincipal(owner) && (!providerTypedKinds[p.Kind] || p.OIDC != nil) {
		d.msg = fmt.Sprintf(mpRunRefusal, p.ID, d.state, mpRunRemedyService)
	}
	return blob, d, err
}

// providerLivenessByKind dispatches providerLiveness by the provider's kind.
func (s *Server) providerLivenessByKind(ctx context.Context, p types.ModelProvider, agent, owner string, refresh bool) (awsSSOBlob, providerDenial, error) {
	switch {
	case providerKeyKind(p.Kind) && serviceGrantAppliesTo(p, owner):
		d, err := s.providerServiceGrantRefusal(ctx, p, owner, refresh)
		return awsSSOBlob{}, d, err
	case providerKeyKind(p.Kind):
		d, err := s.providerCredentialRefusal(ctx, owner, p)
		return awsSSOBlob{}, d, err
	case p.Kind == types.ModelProviderAnthropicSubscription:
		purpose := secretstore.PurposeStatus
		if refresh {
			purpose = secretstore.PurposeDispatch
		}
		d, err := s.providerSubscriptionRefusal(secretstore.WithPurpose(ctx, purpose), p, owner)
		return awsSSOBlob{}, d, err
	case p.Kind == types.ModelProviderAzureFoundry:
		purpose := secretstore.PurposeStatus
		if refresh {
			purpose = secretstore.PurposeDispatch
		}
		d, err := s.providerAzureRefusal(secretstore.WithPurpose(ctx, purpose), p, agent, owner)
		return awsSSOBlob{}, d, err
	case p.Kind.IsBedrock():
		// A status read, unless this pass may renew.
		purpose := secretstore.PurposeStatus
		if refresh {
			purpose = secretstore.PurposeSSORefresh
		}
		return s.providerBedrockRefusal(secretstore.WithPurpose(ctx, purpose), p, agent, owner, refresh)
	}
	// The kind set is closed and validated on write; a kind with no arm is
	// refused, never handed to another arm.
	return awsSSOBlob{}, stateDenial(p.ID, fmt.Sprintf(mpRunStateNotServing, agent), mpRunRemedy), nil
}

// providerReadFailed is the sentence for a credential liveness could not read:
// the sentence alone at every door (a transient store failure is no door,
// multi-provider §5.8).
func providerReadFailed(p types.ModelProvider) string {
	switch {
	case p.Kind == types.ModelProviderAnthropicSubscription:
		return fmt.Sprintf(mpSubReadFailed, p.ID)
	case p.Kind.IsBedrock():
		return fmt.Sprintf(mpBRReadFailed, p.ID)
	case p.Kind == types.ModelProviderAzureFoundry:
		return fmt.Sprintf(mpAZReadFailed, p.ID)
	}
	return fmt.Sprintf(mpRunCredUnreadable, p.ID)
}

// providerKeyLane is what the key and endpoint arm sends for one run: the
// brokered route's dialect (vendorHost), the host each request actually goes
// to, how the person's key rides, and where it is read from.
type providerKeyLane struct {
	provider   types.ModelProvider
	vendorHost string // the harness's dialect host: api.anthropic.com or api.openai.com
	host       string // vendorHost, or the host of BaseURL(+Path)
	header     string
	format     string
	upstream   string // BaseURL(+Path) when requests do not go to vendorHost
	model      string
	fast       string // custom_endpoint only: the claude-code small-model alias; "" leaves the haiku alias unset
	owner      string // whose namespace the key is read from: the run owner's, always
}

// providerKeyLaneFor derives the lane p serves agent on. ok=false when p does
// not serve agent, or cannot drive it (a kind the harness refuses).
//
// A key kind speaks the vendor's own header convention and may route through
// BaseURL; a custom endpoint always goes to BaseURL+Path and sends the person's
// token the way its Auth (or the harness entry's override) says.
func providerKeyLaneFor(p types.ModelProvider, agent string) (providerKeyLane, bool) {
	conv, ok := agentLLMProvider(agent)
	i := slices.IndexFunc(p.Harnesses, func(h types.ProviderHarness) bool { return h.Harness == agent })
	if !ok || i < 0 || !providerKeyKind(p.Kind) || harnessProviderReason(agent, string(p.Kind)) != "" {
		return providerKeyLane{}, false
	}
	h := p.Harnesses[i]
	l := providerKeyLane{
		provider: p, vendorHost: conv.host, host: conv.host,
		header: conv.header, format: conv.format, model: h.Model,
	}
	base := p.BaseURL
	if p.Kind == types.ModelProviderCustomEndpoint || p.Kind == types.ModelProviderLocalModel {
		base += h.Path // always "" on a local model (validateProviderHarness)
		if p.Kind == types.ModelProviderCustomEndpoint {
			l.fast = h.FastModel
		}
		var auth types.ProviderAuth
		if p.Auth != nil {
			auth = *p.Auth
		}
		l.header = cmp.Or(h.AuthHeader, auth.Header, defaultEndpointAuthHeader)
		l.format = cmp.Or(h.AuthFormat, auth.Format, defaultEndpointAuthFormat)
	}
	if base != "" {
		l.upstream, l.host = base, gatewayHost(base)
	}
	return l, l.host != ""
}

// credentialPerson reports whether subject can hold a model credential of its
// own. Under OIDC the admin token is a mechanism, not a person.
func (s *Server) credentialPerson(subject string) bool {
	return subject != "" && (s.cfg.OIDC == nil || subject != adminTokenPrincipal)
}

// providerCredentialRefusal is the key and endpoint kinds' liveness: the zero
// denial when owner's OWN key or token for p is stored. Read strictly
// (ownSecret): the operator's row never stands in for a person's. The read
// only grades the key, so it is recorded as a status read. The admin token's
// refusal (mpcNoPerson) is not a credential one: no credential it could store
// would serve the run.
func (s *Server) providerCredentialRefusal(ctx context.Context, owner string, p types.ModelProvider) (providerDenial, error) {
	if providerTakesNoCredential(p) {
		return providerDenial{}, nil
	}
	if !s.credentialPerson(owner) {
		return providerDenial{msg: mpcNoPerson}, nil
	}
	if p.OIDC != nil {
		return s.providerEndpointOIDCRefusal(ctx, owner, p)
	}
	_, found, err := s.ownSecret(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), owner, providerSecretName(p.UID, providerKeyPart))
	if err != nil || found {
		return providerDenial{}, err
	}
	if p.Kind == types.ModelProviderCustomEndpoint || p.Kind == types.ModelProviderLocalModel {
		return connectDenial(p.ID, mpRunNoToken), nil
	}
	return connectDenial(p.ID, mpRunNoKey), nil
}

// providerDispatch is what the provider path hands the rest of dispatch.
type providerDispatch struct {
	upstreams map[string]string // ProxyConfig.LLMUpstreams: {vendor host → BaseURL+Path}, nil for the vendor itself
	// localModels is ProxyConfig.LocalModels: {local_model BaseURL → its allowlist and bounds}.
	localModels map[string]types.LocalModelSettings
	// localAllowlists is localModels' allowlists by provider id, for the run's own record (recordModelAllowlists).
	localAllowlists map[string][]string
	detail          string // the brokered-LLM 404's detail
	// gatewayRoutes is ProxyConfig.GatewayIdentity: the routes that carry the run's signed identity.
	gatewayRoutes []proxy.GatewayIdentityRoute
	// extraHeaders is ProxyConfig.LLMHeaders: {gateway host → the non-secret headers its provider sets}.
	extraHeaders map[string]map[string]string
	// secretHeaders is ProxyConfig.LLMSecretHeaders: one grant per secret-backed gateway header, beside its key grant.
	secretHeaders []providerSecretHeaderGrant
	// laptopGateways is ProxyConfig.LLMLaptopGateways: the upstreams whose provider an admin allowed on a person's managed runner.
	laptopGateways []string
	// providerModels is ProxyConfig.ProviderModels: {lane address → the models its provider lists} (provider_models.go).
	providerModels map[string][]string
	// inferencePaths is ProxyConfig.InferencePaths: {lane address → the model routes its provider declares}.
	inferencePaths map[string][]types.ProviderInferencePath
	// providerDeployments is ProxyConfig.ProviderDeployments: {lane address → its provider's deployment map and routes}.
	providerDeployments map[string]runner.ProviderDeployments
	// providerNames is ProxyConfig.ProviderNames: {lane address → the provider's name} for a refusal's label.
	providerNames map[string]string
	// prefixMITMHosts is the "host:port" of each gateway whose provider lists path_prefixes, for
	// ProxyConfig.MITMHosts (addPathPrefixMITM).
	prefixMITMHosts []string
	// aliasOrigins is ProxyConfig.AliasOrigins: {alias host → its gateway's host:port} (addAliasHosts).
	aliasOrigins map[string]string
}

// addLocalModel records a local_model lane's upstream, allowlist and bounds for
// the proxy's route gate; any other lane adds nothing.
func (d *providerDispatch) addLocalModel(l providerKeyLane) {
	if l.provider.Kind != types.ModelProviderLocalModel || l.provider.Local == nil {
		return
	}
	if d.localModels == nil {
		d.localModels = map[string]types.LocalModelSettings{}
	}
	d.localModels[l.upstream] = l.provider.Local.LocalModelBounds()
	if d.localAllowlists == nil {
		d.localAllowlists = map[string][]string{}
	}
	d.localAllowlists[l.provider.ID] = slices.Clone(l.provider.Local.Models)
}

// addLaptopGateway records a lane's upstream as a gateway an admin allowed on a person's managed runner
// (ModelProvider.AllowPersonCredentialOnLaptopRunners). Only a gateway that serves the person's own credential
// counts: not a local model, not a provider that sends the run identity, and not a lane the person's own
// credential does not serve (a service grant).
func (d *providerDispatch) addLaptopGateway(l providerKeyLane) {
	p := l.provider
	if !p.AllowPersonCredentialOnLaptopRunners || l.upstream == "" || !providerKeyKind(p.Kind) || p.Kind == types.ModelProviderLocalModel ||
		p.GatewayIdentity != nil || providerTakesNoCredential(p) || serviceGrantAppliesTo(p, l.owner) {
		return
	}
	if !slices.Contains(d.laptopGateways, l.upstream) {
		d.laptopGateways = append(d.laptopGateways, l.upstream)
	}
}

// providerLane is what the chosen provider's arm resolved for one run before
// anything is stripped or authored: the provider and whose credential serves
// it, and what its kind's arm needs. The zero lane is "no provider serves this
// run": nothing credentials it.
type providerLane struct {
	chosen *chosenProvider
	key    providerKeyLane   // the key and endpoint kinds'
	blob   awsSSOBlob        // bedrock_sso's: the owner's live, renewed session
	azure  providerAzureLane // azure_foundry's
}

// hosts is every host the lane's arm credentials or reaches its model on: the
// strip drops any other injection bound for one of them, so no second
// credential rides beside the arm's own (two injections for one host also
// fail the sidecar at startup).
func (l providerLane) hosts(s *Server) []string {
	if l.chosen == nil {
		return nil
	}
	p := l.chosen.provider
	switch {
	case p.Kind == types.ModelProviderAnthropicSubscription:
		return []string{gatewayHost(providerSubscriptionBase(p))}
	case p.Kind.IsBedrock():
		b := providerBedrockSettings(p)
		hosts := []string{providerBedrockRuntimeHost(p), bedrockControlHost(b.Region)}
		if p.Kind == types.ModelProviderBedrockSSO {
			hosts = append(hosts, ssoPortalHost(l.blob.Region, s.cfg.AWSSSOEndpointOverride))
		}
		return hosts
	case p.Kind == types.ModelProviderAzureFoundry:
		return []string{l.azure.host}
	}
	return append([]string{l.key.host}, l.key.provider.AliasHosts...) // a custom_endpoint's alias hosts share its credential
}

// resolveProviderLane is the LLM phase of every dispatch, for every kind. In order: a model run whose site config could
// not be read is refused; the operator's ~/.claude mounts go; each provider the run chose (its own agent's, and each other
// harness's of its set, providerLanePairs) is re-read and its owner's credential checked live, refused naming it on any
// miss; then ONE STRIP over every lane's hosts (dropLegacyModelInjections), and only after it each lane's arm: its env and
// the key arm's one grant. The subscription and Bedrock arms author their grants later in resolveLLMInjections, also after
// the strip, so nothing an arm authors is stripped. A run no provider serves, or one that makes no model call, is stripped
// and credentialed by nothing; a login box also gets the public vendor host its sign-in dials.
//
// llms holds one transport per lane, pairs[i] naming lane i's harness and provider; the run's own agent's lane is first,
// also when it chose none. ok=false means the run was refused and is already marked FAILED.
func (s *Server) resolveProviderLane(ctx context.Context, run types.AgentRun, p dispatchParams, policy *types.RunPolicySpec,
	sandboxEnv map[string]string, injections []runner.InjectionGrant, proxyURL string,
	siteCfg types.SiteConfig, siteCfgOK bool,
) (llms []llmTransport, pairs []types.RunHarness, _ []runner.InjectionGrant, _ providerDispatch, ok bool) {
	// A command that carries harnesses runs them, so it is a model run too.
	modelRun := dispatchMakesModelCalls(run, p)
	pairs = providerLanePairs(run, p.Harnesses)
	needsModel := slices.ContainsFunc(pairs, func(h types.RunHarness) bool { _, ok := agentLLMProvider(h.Harness); return ok })
	chose := slices.ContainsFunc(pairs, func(h types.RunHarness) bool { return h.ModelProviderID != "" })
	// Nothing records that a run was created under a block serving no provider
	// for it, so a model run of an agent Wardyn credentials cannot tell "no
	// provider" from "a provider I could not read" — it is refused, as the
	// create door refuses the same read. A run that makes no model call is
	// stripped with what could be read.
	if !siteCfgOK && (chose || (modelRun && needsModel)) {
		s.refuseProviderDispatch(ctx, run, "", providerDenial{msg: mpRunUnreadable}, nil)
		return nil, nil, injections, providerDispatch{}, false
	}
	// The create door's env_secret refusal again, for a policy that reached
	// dispatch another way (a record session, a stored policy edited since):
	// resolveEnvSecretGrants must never place a model credential beside the
	// provider's, so the run is refused before anything is authored.
	if name, secretName, found := modelEnvSecretGrant(*policy); found && modelRun && needsModel {
		p, _ := modelProviderByID(siteCfg.ModelProviders, run.ModelProviderID)
		s.refuseProviderDispatch(ctx, run, p.Kind, providerDenial{msg: fmt.Sprintf(mpRunModelEnvSecret, secretName, name)},
			map[string]any{"variable": name, "grant": secretName})
		return nil, nil, injections, providerDispatch{}, false
	}
	// The host-mount subscription path: a policy blessed with the operator's
	// resident ~/.claude must not hand it to any run.
	policy.WorkspaceMounts = slices.DeleteFunc(slices.Clone(policy.WorkspaceMounts), func(wm types.WorkspaceMount) bool {
		return wm.Target == claudeCredTarget || wm.Target == claudeCredJSONTarget
	})
	lanes, laneHosts, ok := s.harnessLanes(ctx, run, pairs, siteCfg, modelRun)
	if !ok {
		return nil, nil, injections, providerDispatch{}, false
	}
	injections = s.dropLegacyModelInjections(ctx, run, injections, laneHosts, s.modelServingHosts(siteCfg))
	if run.Task == harnessLoginTask {
		// A Claude sign-in (`claude setup-token`) mints its OAuth token against
		// the public host and must never be redirected to the brokered route.
		sandboxEnv[envAnthropicBaseURL] = "https://api.anthropic.com"
	}
	if !modelRun {
		return nil, nil, injections, providerDispatch{}, true
	}
	var prov providerDispatch
	var lanePairs []types.RunHarness
	var llmBase llmBaseChoice
	if lanes[0].chosen == nil {
		prov.detail = mpNoProviderDetail
		if slices.ContainsFunc(lanes, func(l providerLane) bool { return l.chosen != nil }) {
			prov.detail = fmt.Sprintf(mpNoProviderHarnessDetail, harnessName(run.Agent))
		}
	}
	for i, lane := range lanes {
		if i > 0 && lane.chosen == nil {
			continue
		}
		lr := laneRun(run, pairs[i])
		llm := s.applyProviderEnv(ctx, lr, lane, policy, sandboxEnv, proxyURL)
		llmBase.note(lane, lr.Agent, proxyURL)
		if s.refuseBedrockLane(ctx, run, lr, lane, llm) {
			return nil, nil, injections, providerDispatch{}, false
		}
		llms, lanePairs = append(llms, llm), append(lanePairs, pairs[i])
		if lane.chosen != nil && !s.takeProviderGatewayRoute(ctx, lr, &prov, lane.chosen.provider, llm) {
			return nil, nil, injections, providerDispatch{}, false
		}
		prov.addSubscriptionLaneInferencePaths(lane)
		if lane.chosen == nil || !providerKeyKind(lane.chosen.provider.Kind) {
			continue
		}
		if injections, ok = s.authorKeyLane(ctx, lr, lane, pairs, lanes, i, policy, injections, &prov); !ok {
			return nil, nil, injections, providerDispatch{}, false
		}
	}
	llmBase.apply(sandboxEnv)
	return llms, lanePairs, injections, prov, true
}

// authorKeyLane authors a key lane's one grant, unless an earlier lane's already stands for it, and records what the
// lane's provider adds to the run's proxy config in prov. False when the grant could not be authored, which has failed the run.
func (s *Server) authorKeyLane(ctx context.Context, lr types.AgentRun, lane providerLane, pairs []types.RunHarness, lanes []providerLane, i int,
	policy *types.RunPolicySpec, injections []runner.InjectionGrant, prov *providerDispatch) ([]runner.InjectionGrant, bool) {
	// Two harnesses sharing one key provider share its one grant. A local
	// model with no auth has none, so its host is not allowlisted either;
	// the proxy refuses it on every lane but the brokered route regardless.
	if !sharesKeyGrant(pairs, lanes, i) && !providerTakesNoCredential(lane.chosen.provider) {
		grant, ok := s.authorProviderKeyInjection(ctx, lr, lane.key)
		if !ok {
			return injections, false
		}
		injections = append(injections, grant)
		// Its secret-backed gateway headers go with the key grant, so two harnesses on one provider share one set.
		headers, ok := s.authorProviderHeaderGrants(ctx, lr, lane.key)
		if !ok {
			return injections, false
		}
		prov.secretHeaders = append(prov.secretHeaders, headers...)
		// An alias host is allowlisted exactly as base_url's host is: the grant's rule carries it.
		unionAllowedDomains(policy, append([]string{lane.key.host}, lane.key.provider.AliasHosts...))
	}
	prov.addLocalModel(lane.key)
	prov.addProviderModels(lane.key)
	prov.addInferencePaths(lane.key)
	prov.addProviderDeployments(lane.key)
	prov.addProviderName(lane.key)
	if lane.key.upstream != "" {
		if prov.upstreams == nil {
			prov.upstreams = map[string]string{}
		}
		prov.upstreams[lane.key.vendorHost] = lane.key.upstream
	}
	prov.addExtraHeaders(lane.key)
	prov.addLaptopGateway(lane.key)
	prov.addPathPrefixMITM(lane.key)
	prov.addAliasHosts(lane.key)
	return injections, true
}

// harnessLanes is resolveProviderLane's lane per pair: each provider re-read
// and its owner's credential checked live, an AWS sign-in on any harness but
// the primary refused first (harnessProviderNeedsPrimary), then the set held
// to create's one-lane test (laneConflict). hosts is every lane's hosts, for
// the one strip. ok=false means the run was refused and is already FAILED.
func (s *Server) harnessLanes(ctx context.Context, run types.AgentRun, pairs []types.RunHarness, siteCfg types.SiteConfig, modelRun bool,
) (lanes []providerLane, hosts []string, ok bool) {
	lanes = make([]providerLane, len(pairs))
	for i, h := range pairs {
		if h.ModelProviderID == "" || !modelRun {
			continue
		}
		lr := laneRun(run, h)
		if p, found := modelProviderByID(siteCfg.ModelProviders, h.ModelProviderID); i > 0 && found && harnessProviderNeedsPrimary(p) {
			s.refuseProviderDispatch(ctx, lr, p.Kind, providerDenial{msg: fmt.Sprintf(mpRunSignInNotPrimary, p.ID, harnessName(h.Harness))}, nil)
			return nil, nil, false
		}
		lane, kind, d := s.providerLaneForRun(ctx, lr, siteCfg)
		if d.msg != "" {
			s.refuseProviderDispatch(ctx, lr, kind, d, nil)
			return nil, nil, false
		}
		lanes[i] = lane
		hosts = append(hosts, lane.hosts(s)...)
	}
	if i, host := laneConflict(pairs, lanes); i > 0 {
		c := lanes[i].chosen.provider
		s.refuseProviderDispatch(ctx, laneRun(run, pairs[i]), c.Kind, providerDenial{msg: fmt.Sprintf(mpRunLaneConflict, c.ID, host)}, nil)
		return nil, nil, false
	}
	return lanes, hosts, true
}

// mpRunGatewayAddress is the refusal of a provider sending gateway identity whose stored address no route can hold.
// mpRunGatewayClash refuses a run whose two providers sign for one gateway path: the
// proxy could not tell which token a call there carries.
const mpRunGatewayClash = "Model providers %s and %s both send a signed identity to one gateway address and path, so nothing was started. " +
	"Give each its own path on the gateway, or turn identity off for one."

const mpRunGatewayAddress = "Model provider %s sends a signed identity to its gateway, but its address can't carry one, so nothing was started. " +
	"Ask an admin to correct the provider's base URL."

// mpRunSignInNotPrimary is create's harnessSignInNotPrimaryMsg at dispatch, for
// a provider that became an AWS sign-in after the run was created.
const mpRunSignInNotPrimary = "Model provider %s uses an AWS sign-in, which only the harness a run starts, or else lists first, can use, " +
	"so nothing was started. Launch the run again with %s first, or with another provider for it."

const mpRunLaneConflict = "Model provider %s would put a second credential on %s, which another harness of this run " +
	"already uses, so nothing was started. An admin gives each harness's provider its own address."

// laneConflict is the first lane, by index into pairs and lanes, whose
// provider cannot be credentialed beside an earlier lane's in one sandbox, and
// the host they would share; 0 when there is none. The test is the create
// door's own (harnessProviderPairsConflict), so dispatch refuses exactly the
// pairs create refuses: a run admitted before a provider changed is caught
// here, before anything is authored.
func laneConflict(pairs []types.RunHarness, lanes []providerLane) (int, string) {
	for j := 1; j < len(lanes); j++ {
		b := lanes[j]
		if b.chosen == nil {
			continue
		}
		for i, a := range lanes[:j] {
			if a.chosen == nil || !harnessProviderPairsConflict(pairs[i].Harness, a.chosen.provider, pairs[j].Harness, b.chosen.provider) {
				continue
			}
			host := b.azure.host
			for _, h := range providerInjectionHosts(b.chosen.provider, pairs[j].Harness) {
				if slices.ContainsFunc(providerInjectionHosts(a.chosen.provider, pairs[i].Harness), func(x string) bool { return hostEqual(x, h) }) {
					host = h
					break
				}
			}
			return j, host
		}
	}
	return 0, ""
}

// sharesKeyGrant is whether key lane i shares an earlier key lane's grant: the
// same host, which laneConflict has already let through only when the two
// would author the same grant (harnessProviderPairsConflict).
func sharesKeyGrant(pairs []types.RunHarness, lanes []providerLane, i int) bool {
	b := lanes[i]
	for k, a := range lanes[:i] {
		if a.chosen != nil && providerKeyKind(a.chosen.provider.Kind) && hostEqual(a.key.host, b.key.host) &&
			!harnessProviderPairsConflict(pairs[k].Harness, a.chosen.provider, pairs[i].Harness, b.chosen.provider) {
			return true
		}
	}
	return false
}

// providerLanePairs is the (harness, model provider) pairs dispatch gives a
// lane: the run's own agent and provider first, exactly as a run launched
// without the harness set, then each other harness of the set that was granted
// a provider.
func providerLanePairs(run types.AgentRun, harnesses []types.RunHarness) []types.RunHarness {
	pairs := []types.RunHarness{{Harness: run.Agent, ModelProviderID: run.ModelProviderID}}
	for _, h := range harnesses {
		if h.Harness != run.Agent && h.ModelProviderID != "" {
			pairs = append(pairs, h)
		}
	}
	return pairs
}

// refuseBedrockLane refuses the dispatch, and reports true, when a lane's AWS SSO credential could not be recorded
// for masking or when WARDYN_AWS_SIGV4_REQUIRED requires the re-signing the lane falls back from.
func (s *Server) refuseBedrockLane(ctx context.Context, run, lr types.AgentRun, lane providerLane, llm llmTransport) bool {
	if err := llm.bedrock.maskErr; err != nil {
		slog.WarnContext(ctx, "wardynd: the AWS SSO credential could not be recorded for masking", slog.String("run", run.ID.String()), slog.Any("err", err))
		s.refuseProviderDispatch(ctx, lr, lane.chosen.provider.Kind, providerDenial{msg: fmt.Sprintf(mpBRMaskFailed, lane.chosen.provider.ID)}, nil)
		return true
	}
	if msg := s.awsSigV4RequiredRefusal(lr, llm.bedrock.sigv4Why); msg != "" {
		s.refuseProviderDispatch(ctx, lr, lane.chosen.provider.Kind, providerDenial{msg: msg}, awsSigV4RequiredAudit(llm.bedrock.sigv4Why))
		return true
	}
	return false
}

// laneRun is run as the lane of harness h sees it: h's harness as its agent and
// h's provider as its choice. Every per-provider check, env arm, grant and audit
// row of that lane reads it, so each names its own harness and provider.
func laneRun(run types.AgentRun, h types.RunHarness) types.AgentRun {
	if h.Harness != run.Agent || h.ModelProviderID != run.ModelProviderID {
		run.Model = "" // the run's model pick is its own agent's alone
	}
	run.Agent, run.ModelProviderID = h.Harness, h.ModelProviderID
	return run
}

// providerLaneForRun re-reads the provider the run chose at create and checks
// its owner's credential live (§2.4 step 5), refusing, naming it, when it is
// gone, off, no longer serves the agent, or the owner's credential is not
// there (providerLiveness). kind is the provider's, for the refusal's
// run.create row (#532) — "" when id names no real provider
// (mpRunStateMissing), the only case with none to name. Nothing is authored.
func (s *Server) providerLaneForRun(ctx context.Context, run types.AgentRun, siteCfg types.SiteConfig) (providerLane, types.ModelProviderKind, providerDenial) {
	id := run.ModelProviderID
	p, found := modelProviderByID(siteCfg.ModelProviders, id)
	notServing := stateDenial(id, fmt.Sprintf(mpRunStateNotServing, run.Agent), mpRunRemedy)
	switch {
	case !found:
		return providerLane{}, "", stateDenial(id, mpRunStateMissing, mpRunRemedy)
	case p.Disabled:
		return providerLane{}, p.Kind, stateDenial(id, mpRunStateOff, mpRunRemedy)
	case !p.Serves(run.Agent):
		return providerLane{}, p.Kind, notServing
	}
	// The pick was checked at create against the provider then; this is the provider the env and the proxy's
	// list are built from, which may list other models now.
	if msg := modelPickRefusal(run.Model, p, true); msg != "" {
		return providerLane{}, p.Kind, providerDenial{msg: msg, modelNotListed: true}
	}
	p = p.WithModelPick(run.Agent, run.Model) // the run's pick is its agent's model, in every arm's env (provider_models.go)
	lane := providerLane{chosen: &chosenProvider{provider: p, owner: runIdentitySubject(ctx, run.CreatedBy)}}
	if providerKeyKind(p.Kind) {
		var ok bool
		if lane.key, ok = providerKeyLaneFor(p, run.Agent); !ok {
			return providerLane{}, p.Kind, notServing
		}
		lane.key.owner = lane.chosen.owner
	}
	if p.Kind == types.ModelProviderAzureFoundry {
		var ok bool
		if lane.azure, ok = providerAzureLaneFor(p, run.Agent); !ok {
			return providerLane{}, p.Kind, notServing
		}
		lane.azure.owner = lane.chosen.owner
	}
	blob, d, err := s.providerLiveness(ctx, p, run.Agent, lane.chosen.owner, true)
	if err != nil {
		return providerLane{}, p.Kind, providerDenial{msg: providerReadFailed(p)}
	}
	lane.blob = blob
	return lane, p.Kind, d
}

// refuseProviderDispatch fails the run closed (CAS from STARTING, so a
// concurrent kill's KILLED stands) before any credential is authored, and
// writes its run.create failure row (#532): `provider` is the id the run chose
// ("" when it chose none); `kind` is omitted when it is not known (an
// unreadable block, or a provider id that does not exist); a credential refusal adds `reason:
// model_credential`, the class the console's audit reader (runEndingFromAudit)
// grades a credential ending by. extra adds what else the refusal names (an
// env_secret refusal's `variable` and `grant`).
func (s *Server) refuseProviderDispatch(ctx context.Context, run types.AgentRun, kind types.ModelProviderKind, d providerDenial, extra map[string]any) {
	s.failAndRevoke(ctx, run.ID, types.RunStarting, d.msg)
	data := map[string]any{"error": d.msg, "provider": run.ModelProviderID}
	maps.Copy(data, extra)
	if kind != "" {
		data["kind"] = kind
	}
	if d.credential {
		data["reason"] = llmRefusalAuditReason
	}
	if d.modelNotListed {
		data["reason"] = reasonModelNotListed
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(data)))
}

// dropLegacyModelInjections is the provider path's one strip: it removes, auditing each, every injection that would
// credential this run's model other than the ones its arm authors after it: a provider key or sign-in name (only an arm
// names one), the subscription, managed and AWS SSO sentinels, bedrock-api-key, and any grant on a model vendor's host
// (every harness's, not only this run's: an OpenAI key on a claude-code run is still a model credential), on the boot
// gateway that re-points one, on a host the chosen provider's arm credentials (laneHosts), or on any other host that
// serves a model here (every provider row's, chosen or not; modelServingHosts). Such a grant comes from a stored or
// default policy, a recorded profile, a workspace requirement or a legacy fold, and it reads the operator's credential or,
// on the arm's own host, would be a second injection for one host, which fails the sidecar at startup. It must run before
// every arm authors: it deletes the very names the arms write.
func (s *Server) dropLegacyModelInjections(ctx context.Context, run types.AgentRun, injections []runner.InjectionGrant, laneHosts []string, serving func(string) bool) []runner.InjectionGrant {
	model := s.modelCredentialInjection(laneHosts, serving)
	return slices.DeleteFunc(injections, func(ig runner.InjectionGrant) bool {
		if model(ig.Rule) {
			s.auditDroppedInjection(ctx, run, ig, "model_credential_not_provider_authored")
			return true
		}
		return false
	})
}

// modelCredentialInjection is the strip's test: whether an injection rule
// would credential a model, by the secret it names (a provider's, a retired
// operator-lane name or sentinel) or the host it is bound for
// (dropLegacyModelInjections' list). A revive applies it to a stored
// config (stripRevivedModelInjections).
func (s *Server) modelCredentialInjection(laneHosts []string, serving func(string) bool) func(egress.InjectionRule) bool {
	hosts := slices.Clone(laneHosts)
	for _, h := range harnessCatalog {
		if h.Gateway != nil {
			hosts = append(hosts, h.Gateway.host)
		}
	}
	return func(r egress.InjectionRule) bool {
		name := r.SecretName
		return strings.HasPrefix(name, providerSecretPrefix) || slices.Contains(retiredModelCredentialNames, name) ||
			name == types.SubscriptionOAuthSecret || name == types.ManagedOAuthSecret ||
			name == types.AWSSSOAccessTokenSecret || name == bedrockAPIKeySecret ||
			slices.ContainsFunc(hosts, func(h string) bool { return h != "" && hostEqual(h, r.Host) }) ||
			serving(r.Host)
	}
}

func (s *Server) auditDroppedInjection(ctx context.Context, run types.AgentRun, ig runner.InjectionGrant, reason string) {
	data := map[string]any{"grant_id": ig.GrantID, "secret_name": ig.Rule.SecretName, "host": ig.Rule.Host, "reason": reason}
	if run.ModelProviderID != "" {
		data["provider"] = run.ModelProviderID
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.injection.drop",
		ig.GrantID.String(), "denied", mustJSON(data)))
}

// applyProviderEnv wires the sandbox for the lane's kind, and only after the
// strip. The subscription and Bedrock arms set their own env (the managed
// sentinel and route; the Bedrock switch, region, model and, for bearer, its
// placeholder) and carry no API-key placeholder. The key and endpoint arm, and
// a run no provider serves, point the harness at the proxy's brokered route
// with a placeholder the proxy strips — the only credential the sandbox ever
// holds — so with no provider the route's 404 explains itself; the key arm
// also pins the model the admin set for this provider on this harness.
func (s *Server) applyProviderEnv(ctx context.Context, run types.AgentRun, lane providerLane,
	policy *types.RunPolicySpec, sandboxEnv map[string]string, proxyURL string,
) llmTransport {
	if c := lane.chosen; c != nil {
		switch {
		case c.provider.Kind == types.ModelProviderAnthropicSubscription:
			return s.providerSubscriptionTransport(run, sandboxEnv, *c)
		case c.provider.Kind.IsBedrock():
			return s.providerBedrockTransport(ctx, run, policy, sandboxEnv, *c, lane.blob)
		case c.provider.Kind == types.ModelProviderAzureFoundry:
			return s.providerAzureTransport(sandboxEnv, *c, lane.azure)
		}
	}
	switch run.Agent {
	case "claude-code":
		sandboxEnv[envAnthropicAPIKey] = "wardyn-proxy-injected"
		if model := lane.key.model; model != "" {
			sandboxEnv[envAnthropicModel] = model
			// Claude Code names a model per tier; on a local model, or a provider that
			// lists its models, every one is the run's model, so no background call
			// asks for a model the proxy would refuse (fast_model, below, is the
			// haiku tier's when set: it is on the list by validation).
			if lane.chosen != nil && (lane.chosen.provider.Kind == types.ModelProviderLocalModel || len(lane.chosen.provider.Models) > 0) {
				for _, k := range []string{envDefaultOpusModel, envDefaultSonnetModel, envDefaultHaikuModel} {
					sandboxEnv[k] = model
				}
			}
		}
		if lane.key.fast != "" {
			sandboxEnv[envDefaultHaikuModel] = lane.key.fast
		}
	case "codex-cli":
		// codex 0.149.1 reads neither OPENAI_* variable: its base URL comes
		// from config.toml and its key from CODEX_API_KEY (task mode) or
		// auth.json (interactive), both of which the image's prep writes
		// from these two. The OPENAI_* pair is unused by codex and deprecated: only the
		// pinned codex is supported.
		sandboxEnv[envCodexBaseURL] = codexBaseURL(proxyURL, lane.key.upstream)
		sandboxEnv[envCodexAPIKey] = "wardyn-proxy-injected"
		sandboxEnv[envOpenAIBaseURL] = brokeredRoute(proxyURL, "openai")
		sandboxEnv[envOpenAIAPIKey] = "wardyn-proxy-injected"
		if lane.chosen != nil {
			switch lane.chosen.provider.Kind {
			case types.ModelProviderLocalModel:
				sandboxEnv[envCodexModel] = lane.key.model
			case types.ModelProviderCustomEndpoint, types.ModelProviderOpenAIAPIKey:
				// The Model the admin stored on the harness entry; unset leaves codex on its own default.
				if lane.key.model != "" {
					sandboxEnv[envCodexModel] = lane.key.model
				}
			}
		}
	}
	return llmTransport{provider: lane.chosen}
}

// codexBaseURL is the base URL codex is configured with: the brokered openai
// route plus the path its final upstream needs. codex appends `responses`, the
// proxy strips /wardyn/llm/openai and prepends a configured gateway's own path
// prefix, so the vendor host (no gateway) and a gateway whose base URL has an
// empty path both need the `/v1` here, and a gateway that carries a prefix
// must not get a second one.
func codexBaseURL(proxyURL, gateway string) string {
	base := brokeredRoute(proxyURL, "openai")
	if u, err := url.Parse(gateway); gateway != "" && err == nil && strings.TrimSuffix(u.Path, "/") != "" {
		return base
	}
	return base + "/v1"
}

// authorProviderKeyInjection writes the key arm's one model-credential grant:
// an api_key grant for the lane's host naming the owner's own
// wardyn-provider-<uid>-key (-oidc for an endpoint that signs people in), with
// the record the sink requires (providerGrantSnapshot). ok=false means the
// write failed and the run is already FAILED.
func (s *Server) authorProviderKeyInjection(ctx context.Context, run types.AgentRun, lane providerKeyLane) (runner.InjectionGrant, bool) {
	scope, _ := json.Marshal(providerKeyGrantScope(run, lane))
	grantID := uuid.New()
	if _, err := s.createDispatchGrant(ctx, run, types.CredentialGrant{
		ID: grantID, RunID: run.ID, CreatedAt: time.Now(),
		Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: scope, TTLSeconds: 3600},
	}, false); err != nil {
		s.refuseProviderDispatch(ctx, run, lane.provider.Kind, providerDenial{msg: loggedMsg(ctx, "could not author the model provider credential injection", err)}, nil)
		return runner.InjectionGrant{}, false
	}
	rule, err := injectionRuleFromScope(scope)
	if err != nil {
		s.refuseProviderDispatch(ctx, run, lane.provider.Kind, providerDenial{msg: loggedMsg(ctx, "could not compile the model provider credential injection", err)}, nil)
		return runner.InjectionGrant{}, false
	}
	return runner.InjectionGrant{GrantID: grantID, Rule: rule}, true
}

// providerSecretHeaderGrant is one secret-backed gateway header a run sends: its proxy rule and grant, the grant's
// spec for the withholding checks, and what a refusal names (the provider, the header and its source). The hosts the
// boundary's provider_secret_headers is read for are the rule's (cfg.Hosts: base_url's and each alias host).
type providerSecretHeaderGrant struct {
	cfg      proxy.InjectionConfig
	spec     types.GrantSpec
	provider string
	header   string
	source   string
}

// mpRunHeaderOnLaptop refuses a run on a person's own runner whose provider sends a header from the secret store.
const mpRunHeaderOnLaptop = "Model provider %s sends its gateway a header from the organisation's secret store, which a run on a " +
	"person's own runner is never given, so nothing was started. Run it on an organisation runner."

// authorProviderHeaderGrants writes one api_key grant per secret-backed extra header of the lane's provider whose
// value the organisation stores: the key grant's scope (host, port, path prefixes, alias hosts and its snapshot,
// scope digest included), under the header's own name and store name, with format %s and TLS required, and the
// header and its source added to the snapshot the sink checks. Each is operator held, so a run on a person's own
// runner is refused (createDispatchGrant). ok=false means the run is already FAILED.
func (s *Server) authorProviderHeaderGrants(ctx context.Context, run types.AgentRun, lane providerKeyLane) ([]providerSecretHeaderGrant, bool) {
	p := lane.provider
	if p.Kind != types.ModelProviderCustomEndpoint {
		return nil, true
	}
	var out []providerSecretHeaderGrant
	for _, h := range p.ExtraHeaders {
		if h.Secret == "" {
			continue
		}
		if h.Secret != types.ProviderHeaderSecretShared || !serviceGrantUIDPattern.MatchString(p.UID) {
			// A source this build does not serve (a row another version wrote): the run is refused, never sent without it.
			s.refuseProviderDispatch(ctx, run, p.Kind, stateDenial(p.ID, fmt.Sprintf(mpRunHeaderSourceUnserved, h.Name), mpRunRemedy),
				map[string]any{"reason": reasonProviderHeaderWithheld, "header": h.Name})
			return nil, false
		}
		scope := providerKeyGrantScope(run, lane)
		snap, _ := scope["snapshot"].(providerGrantSnapshot)
		snap.Header, snap.HeaderSource = h.Name, h.Secret
		scope["snapshot"], scope["header"], scope["format"], scope["require_tls"] = snap, h.Name, "%s", true
		scope["secret_name"] = providerHeaderSecretName(p.UID, providerHeaderPartOrg, h.Name)
		raw, _ := json.Marshal(scope)
		spec := types.GrantSpec{Kind: types.GrantAPIKey, Scope: raw, TTLSeconds: 3600}
		grantID := uuid.New()
		if _, err := s.createDispatchGrant(ctx, run, types.CredentialGrant{ID: grantID, RunID: run.ID, CreatedAt: time.Now(), Spec: spec}, true); err != nil {
			var refusal *placement.Refusal
			if errors.As(err, &refusal) {
				s.refuseProviderDispatch(ctx, run, p.Kind, providerDenial{msg: fmt.Sprintf(mpRunHeaderOnLaptop, p.ID)},
					map[string]any{"reason": string(refusal.Reason), "header": h.Name})
				return nil, false
			}
			s.refuseProviderDispatch(ctx, run, p.Kind, providerDenial{msg: loggedMsg(ctx, "could not author the model gateway header injection", err)}, nil)
			return nil, false
		}
		rule, err := injectionRuleFromScope(raw)
		if err != nil {
			s.refuseProviderDispatch(ctx, run, p.Kind, providerDenial{msg: loggedMsg(ctx, "could not compile the model gateway header injection", err)}, nil)
			return nil, false
		}
		out = append(out, providerSecretHeaderGrant{cfg: proxy.InjectionConfig{InjectionRule: rule, GrantID: grantID}, spec: spec,
			provider: p.ID, header: h.Name, source: h.Secret})
	}
	return out, true
}
