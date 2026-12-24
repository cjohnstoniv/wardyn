// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// localAWSCLIRefusal refuses the AWS CLI on a local placement at every door:
// dispatch authors its sign-in as a credential local placement does not carry,
// so the run would otherwise be accepted and then fail as it starts.
const localAWSCLIRefusal = "This run uses the AWS CLI, which a run on your own runner cannot carry yet. " +
	"Remove the AWS CLI from the run, or run it on the organisation's runners."

// localCredentialIntents reads admitted configuration through the same provider,
// ADO and redirect predicates dispatch reads. It never renews/mints or reads a
// secret value: owner namespace proof is the own List, not fallback Get.
// upstreams is the LLMUpstreams table dispatch would author for every harness's
// provider lane (providerKeyLaneFor), so create judges it as dispatch does, and localModels is its
// LocalModels table for a local_model lane (addLocalModel), and the run identity routes of those
// providers (addGatewayRoute), both on lanes.
func (s *Server) localCredentialIntents(r *http.Request, req createRunRequest, spec types.RunPolicySpec,
	comps runComponents, workspaces []types.Workspace, sc types.SiteConfig,
) (_ []placement.CredentialIntent, upstreams map[string]string, lanes providerDispatch, _ *runRefusal) {
	if comps.awsCLI() != nil {
		return nil, nil, providerDispatch{}, runError(placement.ReasonPlacementCredential.Status(), string(placement.ReasonPlacementCredential), localAWSCLIRefusal)
	}
	_, actor := actorFromRequest(r)
	owner := runIdentitySubject(r.Context(), actor)
	var out []placement.CredentialIntent
	providerLane := func(choice runProviderChoice, agent string) *runRefusal {
		intents, ok, err := s.localProviderIntent(r, owner, choice.provider)
		if err != nil {
			return ownershipUnreadable()
		}
		if !ok {
			return runError(placement.ReasonPlacementCredential.Status(), string(placement.ReasonPlacementCredential), "model_provider: unclassified credential kind")
		}
		out = append(out, intents...)
		if l, ok := providerKeyLaneFor(choice.provider, agent); ok && l.upstream != "" {
			if upstreams == nil {
				upstreams = map[string]string{}
			}
			upstreams[l.vendorHost] = l.upstream
			lanes.addLocalModel(l)
			l.owner = owner
			lanes.addLaptopGateway(l)
		}
		lanes.addGatewayRoute(choice.provider) // a route no address can hold is dispatch's refusal
		return nil
	}
	choice, ref := s.authorizeRunModelProvider(r, req, workspaces, true)
	if ref != nil {
		return nil, nil, providerDispatch{}, ref
	}
	if choice.chosen {
		if ref := providerLane(choice, req.Agent); ref != nil {
			return nil, nil, providerDispatch{}, ref
		}
	}
	// Every other harness's provider, picked as judgeHarnessProviders picks it. A
	// refusal of that pick, or a sign-in that must be the primary's, is left to
	// stepModelProvider, which owns those answers.
	for _, h := range harnessSet(req) {
		if h.Harness == req.Agent {
			continue
		}
		hreq := req
		hreq.Agent, hreq.ModelProvider = h.Harness, h.ModelProviderID
		hc, ref := s.authorizeRunModelProvider(r, hreq, nil, true)
		if ref != nil || !hc.chosen || harnessProviderNeedsPrimary(hc.provider) {
			continue
		}
		if ref := providerLane(hc, h.Harness); ref != nil {
			return nil, nil, providerDispatch{}, ref
		}
	}
	// The one lane dispatch would author, from the same inputs: one intent, and
	// the exact hosts dispatch hands planArtifactRedirect. None when it is off.
	lane, on := resolveADOEntraRun(sc, spec.WorkspaceRepos, req.Repo, adoLaneOwnerOf(r))
	if on {
		origin, err := s.localADOOrigin(r.Context(), lane.owner, lane)
		if err != nil {
			return nil, nil, providerDispatch{}, ownershipUnreadable()
		}
		out = append(out, placement.CredentialIntent{Field: "ProxyConfig.ADOGrant[" + lane.rowID + "]", Origin: origin})
	}
	redirects, ref := s.localRedirectIntents(r, spec, sc, resolvedLaneHosts(lane, on))
	if ref != nil {
		return nil, nil, providerDispatch{}, ref
	}
	return append(out, redirects...), upstreams, lanes, nil
}

// localProviderIntent is every credential the chosen provider's dispatch arm
// places in a spec: its proxy-side credential, and for bedrock_sso with
// proxy-inject off the real token cache applyBedrockTransport puts in
// SecretEnv, so create refuses what dispatch would refuse after Launch. Its
// error is a store fault during the ownership proof (errSecretStoreUnavailable).
func (s *Server) localProviderIntent(r *http.Request, owner string, p types.ModelProvider) ([]placement.CredentialIntent, bool, error) {
	part, field := providerKeyPart, "ProxyConfig.Injection[model_provider:"+p.ID+"]"
	if providerTakesNoCredential(p) {
		return nil, true, nil // places no credential; its LLMUpstreams entry is what a local runner refuses
	}
	switch p.Kind {
	case types.ModelProviderAnthropicAPIKey, types.ModelProviderOpenAIAPIKey, types.ModelProviderCustomEndpoint, types.ModelProviderBedrockBearer,
		types.ModelProviderLocalModel:
	case types.ModelProviderAnthropicSubscription:
		part = providerOAuthPart
	case types.ModelProviderBedrockSSO:
		part = providerSSOPart
	case types.ModelProviderAzureFoundry:
		part = providerEntraPart
		field = "ProxyConfig.AzureGates[model_provider:" + p.ID + "]"
	default:
		return nil, false, nil
	}
	if p.OIDC != nil { // a custom endpoint that signs people in holds no key: its credential is the sign-in
		part = providerOIDCPart
	}
	own := false
	if p.UID != "" {
		var err error
		if own, err = s.ownsSecretChecked(r.Context(), owner, providerSecretName(p.UID, part)); err != nil {
			return nil, true, err
		}
	}
	out := []placement.CredentialIntent{{Field: field, Origin: placement.CredentialOrigin{Class: placement.ClassOwn, Stored: true, OwnNamespace: own, OwnerOnly: own}}}
	if p.Kind == types.ModelProviderBedrockSSO && !s.cfg.AWSSSOProxyInject {
		out = append(out, placement.CredentialIntent{Field: bedrockSSOSecretEnvField, Origin: bedrockSSOSecretEnvOrigin(own)})
	}
	return out, true, nil
}

// bedrockSSOSecretEnvField is the spec path of a captured AWS SSO token cache
// that dispatch placed in SecretEnv (the retired proxy-inject off mode).
const bedrockSSOSecretEnvField = "SandboxSpec.SecretEnv[" + awsSSOConfigEnvVar + "]"

// bedrockSSOSecretEnvOrigin is that token cache's origin, at create and at
// dispatch: the person's own session, delivered as resident role credentials.
func bedrockSSOSecretEnvOrigin(own bool) placement.CredentialOrigin {
	return placement.CredentialOrigin{Class: placement.ClassOwn, Delivery: placement.ClassBedrockRoleCreds, Stored: true, OwnNamespace: own, OwnerOnly: own}
}

// tokenedRedirect is one redirect row of the site config whose credential dispatch injects for a run: its index in
// the row list and the host it injects for.
type tokenedRedirect struct {
	index int
	host  string
}

// tokenedRedirects is the rows whose token dispatch's planArtifactRedirect injects for a run whose policy is spec:
// each in scope for the run, used (not refused), not on a model-serving or lane-credentialed host, and with a token
// that resolves, one per host. Placement reads it as intents (localRedirectIntents) and an adopted run's create reads
// it to refuse, so neither can answer apart from dispatch. The secret inventory is read only once a row names a
// token to resolve, and its failure is errSecretStoreUnavailable: a run cannot be told to carry no organisation
// credential from a listing that did not happen.
func (s *Server) tokenedRedirects(ctx context.Context, spec types.RunPolicySpec, sc types.SiteConfig, laneHosts []string) ([]tokenedRedirect, error) {
	var present map[string]bool
	have := artifactRunHostSet(spec.AllowedDomains)
	seen := map[string]bool{}
	decisions := decideRedirects(sc, have) // the verdicts dispatch takes: a row it refuses carries no credential here
	var out []tokenedRedirect
	for i, row := range sc.EgressRedirects {
		host := strings.ToLower(hostrules.HostOf(row.To))
		if decisions[i].verdict != redirectUsed || host == "" || seen[host] || !artifactRedirectApplies(row, have) || s.modelServingHosts(sc)(host) || laneCarriesHost(laneHosts, host) {
			continue
		}
		if row.TokenSecretRef == "" && row.TokenIntegrationRef == "" {
			continue // names no token, so its presence needs no listing
		}
		if present == nil {
			var err error
			if present, err = s.secretNamePresence(ctx); err != nil {
				return nil, err
			}
		}
		token, why := s.resolveRedirectToken(ctx, row, present)
		if why != "" || token.secretName == "" {
			continue
		}
		seen[host] = true
		out = append(out, tokenedRedirect{index: i, host: host})
	}
	return out, nil
}

// secretNamePresence is the set of secret names the store holds; a store with none configured holds none.
func (s *Server) secretNamePresence(ctx context.Context) (map[string]bool, error) {
	present := map[string]bool{}
	if s.cfg.Secrets == nil {
		return present, nil
	}
	names, err := s.cfg.Secrets.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: list secrets to classify an egress redirect's credential", slog.Any("err", err))
		return nil, errSecretStoreUnavailable
	}
	for _, name := range names {
		present[name] = true
	}
	return present, nil
}

// localRedirectIntents is the redirects' credential intents; a secret store that cannot be listed is
// ownershipUnreadable.
func (s *Server) localRedirectIntents(r *http.Request, spec types.RunPolicySpec, sc types.SiteConfig, laneHosts []string) ([]placement.CredentialIntent, *runRefusal) {
	tokened, err := s.tokenedRedirects(r.Context(), spec, sc, laneHosts)
	if err != nil {
		return nil, ownershipUnreadable()
	}
	var out []placement.CredentialIntent
	for _, t := range tokened {
		out = append(out, placement.CredentialIntent{Field: "ProxyConfig.Injection[egress_redirect:" + strconv.Itoa(t.index) + "]", Origin: placement.CredentialOrigin{Class: placement.ClassOperator, Stored: true, Delivery: placement.ClassAPIKey}})
	}
	return out, nil
}

// localADOOrigin is the one origin of an Azure DevOps lane, at admission and at
// dispatch: own only for the owner's own PAT proven in their namespace; every
// other token mode is minted by the organisation. Only a minted_pat connection's
// opt-in counts toward runner_resident, and only its switch toward via_org: a bearer token keeps refusing. Its error
// is a store fault during the own-PAT proof (errSecretStoreUnavailable).
func (s *Server) localADOOrigin(ctx context.Context, owner string, a adoEntraRun) (placement.CredentialOrigin, error) {
	if a.tokenMode != types.ADOTokenModeOwnPAT || owner == "" || a.owner != owner || !adoEntraValidRowID(a.rowID) {
		minted := a.tokenMode == types.ADOTokenModeMintedPAT
		return placement.CredentialOrigin{Class: placement.ClassBrokered, Delivery: placement.ClassADOMintedPAT, ResidentOptIn: a.residentOptIn && minted, ViaOrgOptIn: a.viaOrgOptIn && minted}, nil
	}
	own, err := s.ownsSecretChecked(ctx, owner, adoOwnPATSecretName(a.rowID))
	if err != nil {
		return placement.CredentialOrigin{}, err
	}
	return placement.CredentialOrigin{Class: placement.ClassOwn, Stored: true, OwnNamespace: own, OwnerOnly: own}, nil
}
