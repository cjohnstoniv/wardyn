// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Dispatch for a run that chose a model provider, and the per-person Claude
// subscription arm (MP-8). A chosen provider's arm is the only credential
// author for its run: none of the legacy lanes (the host ~/.claude mount, the
// operator's managed token, Bedrock, the operator's api key) credentials it.
//
// The subscription arm serves the run owner's OWN Claude sign-in, stored under
// wardyn-provider-<uid>-oauth in their own namespace, and nobody else's. The
// shared-subscription posture (SubscriptionPostureOK) does not apply to it: that
// posture stops one person's subscription serving others, which this lane
// cannot do. perPersonSubscriptionPosture replaces it for this lane.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/subscription"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The states and remedies of the run refusal
// (mpRunRefusal) for a chosen Claude subscription, plus the sink's refusals.
const (
	mpSubNotSignedIn  = "you are not signed in to Claude for it"
	mpSubNoStore      = "this install has no secret store to hold your Claude sign-in"
	mpSubNotPerson    = "the admin token is a shared credential rather than a person, so it has no Claude sign-in of its own"
	mpSubNoImage      = "the Claude sign-in image it needs is not built on this install"
	mpRunRemedySignIn = "connect it in the console's User view, under Settings, in Your model connections."
	mpRunRemedyPerson = "sign in to the console, or use your own wdn_ API token."
	mpSubReadFailed   = "Wardyn couldn't read your Claude sign-in for model provider %s just now — nothing was started. Try again in a moment."

	mpSubSinkNotRecorded = "A per-person Claude sign-in is injected only through the grant Wardyn authors when a run " +
		"launches on its model provider, which records whose sign-in it is; this grant carries no such record"
	mpSubSinkChanged = "This run's model provider was removed, turned off or changed after the run started, " +
		"so its Claude sign-in is no longer injected"
	mpSubSinkHost = "A Claude sign-in may only be injected to its model provider's own host"
)

// chosenProvider is the provider a run chose and whose credential serves it:
// always the run owner's own (runIdentitySubject of the run's creator).
type chosenProvider struct {
	provider types.ModelProvider
	owner    string
}

// perPersonSubscriptionPosture is the per-person posture predicate: "" when
// this install can serve owner a Claude subscription of their own, else the
// state sentence that says why not. Unlike SubscriptionPostureOK it holds on
// Kubernetes and with OIDC, because no credential here serves anyone but its
// owner. Its clauses:
//   - a capture lands in its capturer's own namespace, and the sink resolves the
//     sentinel only from the run owner's: that needs a secret store, and a person
//     to own the namespace (the admin token under OIDC is a mechanism, not a
//     person). The reads themselves are ownSecret's strict List-then-Get, keyed
//     on the owner — never the operator row;
//   - the login image resolves (MP-14), since a sign-in needs it.
func (s *Server) perPersonSubscriptionPosture(ctx context.Context, owner string) string {
	switch {
	case s.cfg.Secrets == nil:
		return mpSubNoStore
	case owner == "" || (s.cfg.OIDC != nil && owner == adminTokenPrincipal):
		return mpSubNotPerson
	case !claudeSignInImageResolves(ctx, s.cfg.AgentImages, s.cfg.Runner):
		return mpSubNoImage
	}
	return ""
}

// providerSubscriptionRefusal is the liveness check for a chosen Claude
// subscription (providerLiveness's arm, so every door's): the zero denial when
// owner may run on p. Only "not signed in" is a credential refusal; an install
// that cannot hold or build a sign-in, and the admin token, are repaired by no
// sign-in. A store failure is returned, never read as "not signed in".
func (s *Server) providerSubscriptionRefusal(ctx context.Context, p types.ModelProvider, owner string) (providerDenial, error) {
	if state := s.perPersonSubscriptionPosture(ctx, owner); state != "" {
		remedy := mpRunRemedy
		if state == mpSubNotPerson {
			remedy = mpRunRemedyPerson
		}
		return stateDenial(p.ID, state, remedy), nil
	}
	_, found, err := s.ownSecret(ctx, owner, providerSecretName(p.UID, providerOAuthPart))
	if err != nil {
		return providerDenial{}, err
	}
	if !found {
		return connectDenial(p.ID, mpSubNotSignedIn), nil
	}
	return providerDenial{}, nil
}

// ownerSubscriptionToken is the per-person managed-token provider: the managed
// token provider over the strict read of owner's own wardyn-provider-<uid>-oauth
// blob (a managedCredBlob), in place of the one built at boot over the
// operator's row. Built per resolve, so nothing outlives the request.
func (s *Server) ownerSubscriptionToken(owner, uid string) subscription.Provider {
	return &managedCredProvider{provider: "claude", srv: s, owner: owner, name: providerSecretName(uid, providerOAuthPart)}
}

// providerSubscriptionBase is where a subscription provider's runs send
// requests: its route-through gateway, else the vendor host.
func providerSubscriptionBase(p types.ModelProvider) string {
	return cmp.Or(p.BaseURL, "https://"+subscriptionInjectionHost)
}

// providerSubscriptionTransport wires the sandbox for the run owner's own
// Claude subscription: the managed lane's wire posture (direct to the vendor or
// the provider's route-through, over the tunnel, with a writable config dir and
// inert sentinel creds delivered via env), with the owner's live token injected
// proxy-side.
func (s *Server) providerSubscriptionTransport(run types.AgentRun,
	sandboxEnv map[string]string, c chosenProvider,
) llmTransport {
	sandboxEnv[envAnthropicBaseURL] = providerSubscriptionBase(c.provider)
	sandboxEnv[envClaudeConfigDir] = "/home/agent/.claude-run"
	sandboxEnv[envClaudeManagedCreds] = managedSentinelCredsB64()
	for _, h := range c.provider.Harnesses {
		if h.Harness == run.Agent && h.Model != "" {
			sandboxEnv[envAnthropicModel] = h.Model
		}
	}
	return llmTransport{provider: &c}
}

// providerGrantSnapshot is what dispatch records on a provider grant it
// authors (a Claude sign-in sentinel, a Bedrock key): which provider's
// credential it is, whose, and for which harness of the run. It grants
// nothing: the sink still requires the owner to be the run token's own subject
// and the provider to be the one the run was launched with for that harness,
// live (sinkHarnessProvider).
type providerGrantSnapshot struct {
	ProviderUID  string `json:"provider_uid"`
	OwnerSubject string `json:"owner_subject"`
	// Harness is the harness the grant serves; "" on a grant authored before
	// the harness set, which served the run's own agent.
	Harness string `json:"harness,omitempty"`
	// AddressDigest is providerAddressDigest of a row that signs people in, as it stood at dispatch: the
	// resolve refuses when the live row's digest differs, so an edit of the endpoint or its authority
	// never carries a run's sign-in to the new address. Empty on every other grant.
	AddressDigest string `json:"address_digest,omitempty"`
	// ScopeDigest is providerKeyScopeDigest of a custom_endpoint row, as it stood at dispatch: the key arm refuses
	// the grant when the live row's differs (providerKeyScopeHolds). Empty on another kind's grant, and on one
	// dispatched before the field existed.
	ScopeDigest string `json:"scope_digest,omitempty"`
	// ServiceGrantDigest is serviceGrantDigest of a row whose service grant lists the run's owner, a service
	// identity, as it stood at dispatch. The resolve refuses when the live grant's digest differs. Empty on every
	// other grant, so a person's run takes their own sign-in.
	ServiceGrantDigest string `json:"service_grant_digest,omitempty"`
	// Header and HeaderSource are the extra header, and its value's source, of a grant authored for a secret-backed
	// header (authorProviderHeaderGrants). Empty on every other grant.
	Header       string `json:"header,omitempty"`
	HeaderSource string `json:"header_source,omitempty"`
}

// authorProviderSubscriptionInjection authors the per-person subscription
// grant: the sentinel wardyn-provider-<uid>-oauth, host-pinned to the
// provider's host, recording the owner. It replaces every other injection for
// the vendor host and the provider's host, so no other credential rides
// beside the run's own. Returns the per-run MITM host for a route-through
// gateway (the vendor host is a built-in one). ok=false: the run is FAILED.
func (s *Server) authorProviderSubscriptionInjection(ctx context.Context, run types.AgentRun, t llmTransport,
	policy *types.RunPolicySpec, injections []runner.InjectionGrant,
) ([]runner.InjectionGrant, []string, bool) {
	c := t.provider
	base := providerSubscriptionBase(c.provider)
	var mitmHosts []string
	if c.provider.BaseURL != "" {
		mitmHosts = []string{gatewayHostPort(base)}
	}
	injections, ok := s.authorOAuthSentinelGrant(ctx, run, policy, injections, oauthSentinelGrant{
		host:     gatewayHost(base),
		dropHost: subscriptionInjectionHost,
		sentinel: providerSecretName(c.provider.UID, providerOAuthPart),
		source:   "provider",
		detail:   "the run owner's own Claude sign-in injected proxy-side; sandbox holds only an inert sentinel delivered via env",
		provider: c.provider.ID,
		snapshot: providerGrantSnapshot{ProviderUID: c.provider.UID, OwnerSubject: c.owner, Harness: run.Agent},
	})
	return injections, mitmHosts, ok
}

// providerSubscriptionChannelHosts is channels (the azure_foundry lane's entries, never mutated) plus every Claude
// subscription lane's route-through host, each under the Anthropic request schema: ProxyConfig.LLMChannelHosts. The
// gateway relays the Messages API the vendor host serves, and the MITM entry authorProviderSubscriptionInjection
// returns only terminates the host for the credential; without the entry here the proxy reads its bodies as no schema
// at all and content inspection scans none of them. A lane that dials the vendor host adds nothing, since the proxy
// knows that host already. No entry can collide with another lane's: two providers that share a host are refused
// before anything is authored (laneConflict).
//
// The key is the base URL's own host as written, brackets off: the text the MITM entry beside it carries
// (gatewayHostPort) and the text the proxy looks a request's host up by, so an IPv6 literal is keyed by its bare
// address. A literal with a zone is left out: the proxy refuses that key (validateChannelHosts), and the entry would
// fail the whole run.
func providerSubscriptionChannelHosts(llms []llmTransport, channels map[string]string) map[string]string {
	for _, l := range llms {
		if !l.providerSubscription() || l.provider.provider.BaseURL == "" {
			continue
		}
		host := gatewayHost(providerSubscriptionBase(l.provider.provider))
		if addr, err := netip.ParseAddr(host); host == "" || (strings.Contains(host, ":") && (err != nil || addr.Zone() != "")) {
			continue
		}
		channels = maps.Clone(channels)
		if channels == nil {
			channels = map[string]string{}
		}
		channels[host] = subscriptionInjectionHost
	}
	return channels
}

// providerOAuthUID returns the provider UID a wardyn-provider-<uid>-oauth
// sentinel names.
func providerOAuthUID(name string) (string, bool) {
	uid, ok := strings.CutPrefix(name, providerSecretPrefix)
	if !ok {
		return "", false
	}
	uid, ok = strings.CutSuffix(uid, "-"+providerOAuthPart)
	return uid, ok && uid != ""
}

// resolveProviderSubscriptionInjection is the per-person Claude subscription
// arm of handleInternalInjection. handled=false means the grant names another
// secret. It takes nothing from the grant but the name: the provider is
// re-read by UID and must still be the run's own, on and serving its agent;
// the host is the provider's; the owner is the run token's subject, whose own
// namespace alone is read. The shared-subscription posture 403 does not apply:
// keyed by sentinel name, it stays on the two legacy sentinels only.
func (s *Server) resolveProviderSubscriptionInjection(w http.ResponseWriter, r *http.Request,
	claims *identity.Claims, minted broker.Minted, grantID uuid.UUID,
) bool {
	name := minted.Injection.SecretName
	uid, ok := providerOAuthUID(name)
	if !ok {
		return false
	}
	ctx := r.Context()
	fail := func(status int, reason, body string) bool {
		s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
			"secret.read", name, "failure",
			mustJSON(map[string]any{"reason": reason, "grant_id": grantID, "source": "provider"})))
		// reason reaches the wire now (#656 slice 3), matching
		// injection_bedrock_bearer.go's identical fix.
		writeErrorReason(w, status, reason, body)
		return true
	}
	var rec providerGrantSnapshot
	found, gerr := s.grantSnapshot(ctx, claims.RunID, grantID, &rec)
	if gerr != nil {
		return fail(http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable)
	}
	if !found || rec.ProviderUID != uid || rec.OwnerSubject == "" {
		return fail(http.StatusForbidden, "missing_scope_snapshot", mpSubSinkNotRecorded)
	}
	// The run token, not the grant, is authority for whose run this is.
	if rec.OwnerSubject != claims.Sub {
		return fail(http.StatusForbidden, "owner_mismatch", mpSubSinkNotRecorded)
	}
	run, err := s.cfg.Store.GetRun(ctx, claims.RunID)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "run_unreadable", credentialReauthRunUnreadableBody)
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "providers_unreadable", mpRunUnreadable)
	}
	harness, providerID, launched, err := s.sinkHarnessProvider(ctx, run, rec.Harness)
	if err != nil {
		return fail(http.StatusServiceUnavailable, "run_unreadable", credentialReauthRunUnreadableBody)
	}
	p, found := modelProviderByID(sc.ModelProviders, providerID)
	if !launched || !found || p.UID != uid || p.Kind != types.ModelProviderAnthropicSubscription || p.Disabled || !p.Serves(harness) {
		return fail(http.StatusForbidden, "provider_changed", mpSubSinkChanged)
	}
	if !hostEqual(minted.Injection.Host, gatewayHost(providerSubscriptionBase(p))) {
		return fail(http.StatusForbidden, "oauth_host_not_provider", mpSubSinkHost)
	}
	tok, err := s.ownerSubscriptionToken(claims.Sub, uid).Current(ctx)
	switch {
	case errors.Is(err, secretstore.ErrUnavailable):
		return fail(http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable)
	case err != nil:
		return fail(http.StatusFailedDependency, reasonSinkResolveFailed, fmt.Sprintf(mpRunRefusal, p.ID, mpSubNotSignedIn, mpRunRemedySignIn))
	}
	// One correct wire shape, whatever the grant says (see the legacy arm).
	formatted := formatInjectionValue("Bearer %s", []byte(tok.Value))
	if s.refuseUnmasked(w, r, claims, "injection.resolve", []byte(tok.Value), []byte(formatted)) {
		return true
	}
	s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"secret.read", name, "success",
		mustJSON(map[string]any{
			"purpose": "proxy-injection-subscription", "grant_id": grantID, "jti": minted.JTI,
			"source": "provider", "provider": p.ID, "owner": claims.Sub,
		})))
	s.stampCredentialUse(ctx, claims.Sub, name)
	writeJSON(w, http.StatusOK, injectionResponse{
		Host: minted.Injection.Host, Header: "Authorization", Value: formatted, JTI: minted.JTI,
		ExpiresAt:           s.subscriptionLease(minted, tok),
		CredentialExpiresAt: credentialExpiry(tok.ExpiresAt),
	})
	return true
}

// oauthSentinelGrant is one OAuth sentinel grant for authorOAuthSentinelGrant.
type oauthSentinelGrant struct {
	host     string // where the token goes; also joins the allowlist
	dropHost string // a second host whose injections it replaces ("" = none)
	sentinel string
	source   string
	detail   string
	provider string // the chosen provider's id, audited; "" on the legacy lanes
	snapshot any    // recorded under the scope's "snapshot" key; nil on the legacy lanes
}

// authorOAuthSentinelGrant writes one OAuth sentinel grant for run and
// appends its injection, replacing any other injection for the same hosts —
// two injections for one host crash the sidecar when the second's secret is
// absent. ok=false: the grant write failed and the run is FAILED.
func (s *Server) authorOAuthSentinelGrant(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec,
	injections []runner.InjectionGrant, g oauthSentinelGrant,
) ([]runner.InjectionGrant, bool) {
	injections = slices.DeleteFunc(injections, func(ig runner.InjectionGrant) bool {
		return hostEqual(ig.Rule.Host, g.host) || (g.dropHost != "" && hostEqual(ig.Rule.Host, g.dropHost))
	})
	scope := map[string]any{"host": g.host, "header": "Authorization", "format": "Bearer %s", "secret_name": g.sentinel}
	if g.snapshot != nil {
		scope["snapshot"] = g.snapshot
	}
	raw, _ := json.Marshal(scope)
	grantID := uuid.New()
	if _, err := s.createDispatchGrant(ctx, run, types.CredentialGrant{
		ID: grantID, RunID: run.ID, CreatedAt: time.Now(),
		Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: raw, TTLSeconds: 3600},
	}, false); err != nil {
		// CAS from STARTING (claimed at dispatch entry) so a concurrent kill's
		// KILLED state is preserved rather than clobbered back to FAILED.
		// The hint is member-visible: a fixed sentence, never the store's text.
		slog.ErrorContext(ctx, "wardynd: could not record the "+g.source+" credential grant",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "could not record the "+g.source+" credential grant")
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": "Record " + g.source + " inject grant"})))
		return injections, false
	}
	if rule, err := injectionRuleFromScope(raw); err == nil {
		injections = append(injections, runner.InjectionGrant{GrantID: grantID, Rule: rule})
	}
	unionAllowedDomains(policy, []string{g.host})
	data := map[string]any{"host": g.host, "tls_mitm": true, "source": g.source, "detail": g.detail}
	if g.provider != "" {
		data["provider"] = g.provider
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.subscription.inject",
		run.ID.String(), "success", mustJSON(data)))
	return injections, true
}
