// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The model-provider endpoints: GET/PUT /model-providers (admin) and the
// member-safe projection every person reads on GET /setup/status. The write
// boundary itself — normalization, validation, UIDs — is model_providers.go's.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	mp412Stale        = "Model providers changed since you loaded them — reload and retry"
	mp400StillDefault = "model_providers: %q is the default for %q — choose another default first"
)

// mountModelProviderRoutes registers the two model-provider endpoints,
// operatorOnly for both, the sibling blocks' reasoning: the records name the
// org's gateways, its AWS access portal and account pins. The member-safe
// projection is a different, narrower document — SetupStatus.ModelProviders.
// There is no DELETE: removing a provider is a PUT without it. Each person's
// own credential and sign-in doors mount on the authenticated group r beside
// them.
func (s *Server) mountModelProviderRoutes(r, operatorOnly chi.Router) {
	operatorOnly.Get("/model-providers", s.handleGetModelProviders)
	operatorOnly.Put("/model-providers", s.handlePutModelProviders)
	s.mountServiceGrantRoutes(operatorOnly)         // provider_service_grant_routes.go
	s.mountProviderHeaderSecretRoutes(operatorOnly) // provider_header_secrets.go
	s.mountModelProviderCredentialRoutes(r)
	s.mountProviderSignInRoutes(r)
}

// mountProviderRoutes mounts the three operatorOnly provider documents —
// workspace, agent and model, plus each person's own model-provider credential
// door on r — as one line in routes(), which sits at its funlen ratchet.
func (s *Server) mountProviderRoutes(r, operatorOnly chi.Router) {
	s.mountWorkspaceProviderRoutes(operatorOnly)
	s.mountADOOrgCheckRoute(operatorOnly)   // ado_pat_orgcheck.go
	s.mountADOPATRefusalRoute(operatorOnly) // ado_pat_refusal.go
	s.mountAgentProviderRoutes(operatorOnly)
	s.mountModelProviderRoutes(r, operatorOnly)
}

// storedModelProviders is the stored block as a VALUE — what GET returns and
// what both verbs' ETag is computed over.
func storedModelProviders(sc types.SiteConfig) types.ModelProviders {
	if sc.ModelProviders == nil {
		return types.ModelProviders{}
	}
	return *sc.ModelProviders
}

// handleGetModelProviders returns the stored records with an ETag and each
// one's connected-people count; a never-configured install gets {} with 200.
//
//	GET /api/v1/model-providers
func (s *Server) handleGetModelProviders(w http.ResponseWriter, r *http.Request) {
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	block := storedModelProviders(sc)
	connected, err := s.connectedPeople(r.Context(), block)
	if err != nil {
		writeServerError(w, r, "count connected people", err)
		return
	}
	grants, cleanups, err := s.serviceGrantReadFields(r.Context(), sc.ModelProviders)
	if err != nil {
		writeServerError(w, r, "read service grants", err)
		return
	}
	headerSecrets, err := s.headerSecretReadFields(r.Context(), sc.ModelProviders)
	if err != nil {
		writeServerError(w, r, "read the stored header values", err)
		return
	}
	w.Header().Set("ETag", computeETag(block))
	writeJSON(w, http.StatusOK, types.ModelProvidersRead{
		ModelProviders: block, ConnectedPeople: connected, ServiceGrants: grants, ServiceGrantCleanups: cleanups, HeaderSecrets: headerSecrets,
		EntraLoginConfigured: s.providerWriteEnv(nil).EntraLoginConfigured, KindsAvailable: kindsAvailable(),
		GatewayIdentityIssuer: s.gatewayIdentityIssuer(), GatewayJWKSPath: s.cfg.BasePath + gatewayJWKSRoute,
		GatewayIdentityBedrockSSO: s.gatewayBedrockSSOAvailable(),
	})
}

// handlePutModelProviders replaces the WHOLE block; {} is the clear form.
// If-Match is optional optimistic concurrency, as on the sibling blocks.
// Removing a provider, or unticking the harness it is the default for, is
// refused while the agent roster names it — the admin chooses another default
// first. Turning one off is not: that is the incident switch. Adding a Claude
// subscription is refused until its sign-in image resolves (E4); keeping or
// turning off one already stored never is. With ?restricted=true every provider the save adds is restricted before the
// block is written (restrictBeforeCreate); a save that adds none is refused.
//
//	PUT /api/v1/model-providers
func (s *Server) handlePutModelProviders(w http.ResponseWriter, r *http.Request) {
	restricted, ok := createRestricted(w, r, reasonSiteConfigInvalid)
	if !ok {
		return
	}
	var body types.ModelProviders
	if !decodeStrict(w, r, &body) {
		return
	}
	if refuseReceivedHeaderNames(w, &body, "invalid model providers: ") {
		return
	}
	block := normalizeModelProviders(&body)
	ctx := r.Context()
	// The private-endpoint advisory reads the stored InternalHosts, which this door's body does not carry.
	var internalHosts []types.InternalHost
	if hasAzureFoundry(block) {
		stored, err := s.cfg.Store.GetSiteConfig(ctx)
		if err != nil {
			writeServerError(w, r, "get site config", err)
			return
		}
		internalHosts = stored.InternalHosts
	}
	env := s.providerWriteEnv(internalHosts)
	env.SkipHeaders = true // the extra-header rule runs under the write lock, below
	warnings, err := validateModelProviders(block, env)
	if err != nil {
		writeErrorReasonField(w, http.StatusBadRequest, providerRefusalReason(err, reasonSiteConfigInvalid), "invalid model providers: "+err.Error(), refusalField(err))
		return
	}
	imageOK := s.claudeSignInImageOK(ctx, block)
	// SEAM-1, handlePutAgentProviders's reason: the same singleton document.
	r, unlock, ok := s.lockProviderDocument(w, r, block)
	if !ok {
		return
	}
	defer unlock()
	ctx = r.Context()
	existing, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	// A provider whose extra headers this save leaves as stored keeps the rule they passed when saved; decided
	// on the read this save persists against, since another save may have changed them since the body was checked.
	if err := validateModelProviderHeaders(block, existing.ModelProviders); err != nil {
		writeErrorReasonField(w, http.StatusBadRequest, providerRefusalReason(err, reasonSiteConfigInvalid), "invalid model providers: "+err.Error(), refusalField(err))
		return
	}
	if s.refuseUncoveredSecretHeaders(w, r, block, existing.ModelProviders, "invalid model providers: ") {
		return
	}
	if !ifMatchSatisfied(r, computeETag(storedModelProviders(existing))) {
		writeErrorReason(w, http.StatusPreconditionFailed, reasonSiteConfigStale, mp412Stale)
		return
	}
	if msg := stillDefaultRefusal(existing.AgentProviders, block); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonSiteConfigInvalid, "invalid model providers: "+msg)
		return
	}
	if err := validateModelProviderImagePrereqs(block, existing.ModelProviders, imageOK); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonSiteConfigInvalid, "invalid model providers: "+err.Error())
		return
	}
	if s.refuseGatewayIdentityWrite(w, r, block, existing.ModelProviders, "invalid model providers: ") {
		return
	}
	assignModelProviderUIDs(block, existing.ModelProviders)
	plan, ok := s.planServiceGrantDoor(w, r, existing.ModelProviders, block, true)
	if !ok {
		return
	}
	// ?restricted=true restricts every provider this save adds before the document that holds it is written
	// (restrictBeforeCreate). A save that adds none has nothing to restrict and is refused.
	var added []string
	if block != nil {
		for _, p := range block.Providers {
			if _, held := modelProviderByID(existing.ModelProviders, p.ID); !held {
				added = append(added, p.ID)
			}
		}
	}
	undo := func() {}
	if restricted {
		if len(added) == 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonSiteConfigInvalid, "invalid model providers: restricted=true needs a provider this save adds")
			return
		}
		if undo, err = s.restrictBeforeCreate(r, capModelProvider, added); err != nil {
			writeServerError(w, r, "restrict the new model provider", err)
			return
		}
	}
	invalidated, err := s.purgeProviderCredentials(ctx, existing.ModelProviders, block)
	if err != nil {
		undo()
		writeServerError(w, r, modelProviderPurgeFailedMsg, err)
		return
	}
	candidate := existing
	candidate.ModelProviders = block
	candidate.EffectiveScmHosts = nil
	candidate.WithheldScmHosts = nil
	saved, err := s.putSiteConfigGrants(ctx, candidate, plan.change)
	if err != nil && restricted {
		// As in handleCreatePolicy: lift only when the stored block is known to hold none of the added providers.
		now, gerr := s.cfg.Store.GetSiteConfig(context.WithoutCancel(ctx))
		if gerr == nil && !slices.ContainsFunc(added, func(id string) bool { _, held := modelProviderByID(now.ModelProviders, id); return held }) {
			undo()
		}
	}
	if writeSiteConfigSaveError(w, r, err) {
		return
	}
	warnings, cleanup := s.finishServiceGrantWrite(ctx, plan, warnings)
	s.endUnanswerableSignIns(ctx, existing.ModelProviders, saved.ModelProviders)
	savedBlock := storedModelProviders(saved)
	datum := modelProviderAuditData(storedModelProviders(existing), savedBlock)
	datum["per_user_credentials_invalidated"] = invalidated
	auditServiceGrantCleanup(datum, cleanup)
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"model_provider.write", "model_providers", "success", mustJSON(datum)))
	if restricted {
		s.auditCreatedRestricted(r, capModelProvider, added)
	}
	w.Header().Set("ETag", computeETag(savedBlock))
	writeJSON(w, http.StatusOK, modelProvidersWritten{ModelProviders: savedBlock, ModelProviderWarnings: warnings})
}

// modelProvidersWritten is PUT's body: the stored block, and the write's advisories (see
// siteConfigPutResponse.ModelProviderWarnings). GET returns the bare block.
type modelProvidersWritten struct {
	types.ModelProviders
	ModelProviderWarnings []string `json:"model_provider_warnings,omitempty"`
}

// stillDefaultRefusal is this door's spelling of validateDefaultProviders: the
// roster is not what the caller is editing, so the sentence names the provider
// being removed rather than the roster row.
func stillDefaultRefusal(roster *types.AgentProviders, block *types.ModelProviders) string {
	if roster == nil {
		return ""
	}
	for _, row := range roster.Agents {
		if row.DefaultProvider == "" {
			continue
		}
		if mp, ok := modelProviderByID(block, row.DefaultProvider); !ok || !mp.Serves(row.ID) {
			return fmt.Sprintf(mp400StillDefault, row.DefaultProvider, row.ID)
		}
	}
	return ""
}

// modelProviderAuditData is model_provider.write's datum: which providers, of
// which kinds, serving which harnesses, which are off, which AWS identity each
// Bedrock SSO provider pins, and which had their address or header scheme
// changed (the change that, once people hold credentials for a provider,
// invalidates every one of them), and which changed kind — and so got a fresh
// UID (assignModelProviderUIDs), leaving every credential given for the old
// kind to no provider, and how many models each provider lists and whose list
// changed. Never a base URL or a start URL: the audit log is read by
// more people than the providers page is.
func modelProviderAuditData(before, after types.ModelProviders) map[string]any {
	ids, kinds, pairs, disabled, pins, changed := []string{}, []string{}, []string{}, []string{}, []string{}, []string{}
	rekinded, identity, unbound, grants, modelsChanged := []string{}, []string{}, []string{}, []string{}, []string{}
	keyGrants := []string{}
	models := map[string]int{}
	prior, priorByID := map[string]types.ModelProvider{}, map[string]types.ModelProvider{}
	for _, p := range before.Providers {
		prior[p.UID], priorByID[p.ID] = p, p
	}
	for _, p := range after.Providers {
		ids = append(ids, p.ID)
		if !slices.Contains(kinds, string(p.Kind)) {
			kinds = append(kinds, string(p.Kind))
		}
		for _, h := range p.Harnesses {
			pairs = append(pairs, h.Harness+":"+p.ID)
		}
		if p.Disabled {
			disabled = append(disabled, p.ID)
		}
		if p.GatewayIdentity != nil {
			identity = append(identity, p.ID)
		}
		if p.Bedrock != nil && p.Bedrock.SSOAccountID != "" {
			pins = append(pins, p.ID+":"+p.Bedrock.SSOAccountID+"/"+p.Bedrock.SSORoleName)
		}
		if old, ok := prior[p.UID]; ok && providerAddressChanged(old, p) {
			changed = append(changed, p.ID)
		}
		if p.OIDC.Unbound() { // named on every write that carries it, so setting it is on the record
			unbound = append(unbound, p.ID)
		}
		if p.OIDC != nil && p.OIDC.ServiceGrant != nil { // the providers that carry a service grant
			grants = append(grants, p.ID)
			if p.OIDC.ServiceGrant.ClientAuth == types.ServiceGrantClientAuthPrivateKeyJWT {
				keyGrants = append(keyGrants, p.ID)
			}
		}
		if old, ok := priorByID[p.ID]; ok && old.Kind != p.Kind {
			rekinded = append(rekinded, p.ID)
		}
		if len(p.Models) > 0 {
			models[p.ID] = len(p.Models)
		}
		if old, ok := prior[p.UID]; ok && !slices.Equal(old.Models, p.Models) {
			modelsChanged = append(modelsChanged, p.ID)
		}
	}
	for _, l := range [][]string{ids, kinds, pairs, disabled, pins, changed, rekinded, identity, unbound, grants, keyGrants, modelsChanged} {
		slices.Sort(l)
	}
	data := map[string]any{
		"provider_count": len(after.Providers), "ids": ids, "kinds": kinds, "harnesses": pairs,
		"disabled": disabled, "pins": pins, "base_url_changed": changed, "kind_changed": rekinded,
	}
	if len(identity) > 0 { // absent with identity off, so this row reads as it always has
		data["gateway_identity"] = identity
	}
	if names := extraHeaderAuditNames(after); names != nil { // header names only, never a value; absent with none set
		data["extra_headers"] = names
	}
	if sh := secretHeaderAuditData(after); sh != nil { // name and source only, never a value; absent with none
		data["secret_headers"] = sh
	}
	if len(unbound) > 0 { // absent unless a row signs people in without tying it to their console sign-in
		data["oidc_unbound"] = unbound
	}
	if len(grants) > 0 { // absent unless a provider carries a service grant
		data["service_grant"] = grants
	}
	if len(keyGrants) > 0 { // absent unless a service grant authenticates with a key (private_key_jwt)
		data["service_grant_key"] = keyGrants
	}
	if len(models) > 0 { // how many models each listing provider lists; absent when none lists any
		data["models"] = models
	}
	if len(modelsChanged) > 0 { // the providers whose list this write changed; absent when none did
		data["models_changed"] = modelsChanged
	}
	if counts := aliasHostsAuditCounts(after); counts != nil { // how many alias hosts each lists, never a name; absent when none has any
		data["alias_hosts"] = counts
	}
	deploymentsAuditData(data, before, after)
	return data
}

// providerAddressChanged is rule 8's predicate: where requests go, or how each
// person's credential is sent, differs between two versions of one provider.
func providerAddressChanged(a, b types.ModelProvider) bool {
	if a.BaseURL != b.BaseURL || bedrockAddress(a) != bedrockAddress(b) || authHeader(a.Auth) != authHeader(b.Auth) ||
		azureAddress(a) != azureAddress(b) || oidcAddress(a) != oidcAddress(b) || extraHeadersAddress(a) != extraHeadersAddress(b) ||
		pathPrefixesAddress(a) != pathPrefixesAddress(b) || aliasHostsAddress(a) != aliasHostsAddress(b) {
		return true
	}
	for _, ha := range a.Harnesses {
		for _, hb := range b.Harnesses {
			if ha.Harness == hb.Harness && (ha.Path != hb.Path || ha.AuthHeader != hb.AuthHeader) {
				return true
			}
		}
	}
	return false
}

// providerAddressDigest digests every input providerAddressChanged reads, for
// a sign-in to stamp at launch and compare at capture: a capture for an old
// address must not land after rule 8's purge. A digest, so no base URL reaches
// the audit log. Coarser than the predicate on one point only: it also moves
// when a harness is added or removed, and that capture is refused (sign in
// again) rather than stored.
func providerAddressDigest(p types.ModelProvider) string {
	harnesses := map[string][2]string{}
	for _, h := range p.Harnesses {
		harnesses[h.Harness] = [2]string{h.Path, h.AuthHeader}
	}
	parts := []any{p.BaseURL, bedrockAddress(p), authHeader(p.Auth), harnesses}
	if p.Azure != nil { // appended only for the kind that has it, so no other row's digest moves
		parts = append(parts, azureAddress(p))
	}
	if p.OIDC != nil { // likewise: an OIDC row alone appends, so no other row's digest moves
		parts = append(parts, oidcAddress(p))
	}
	if len(p.ExtraHeaders) > 0 { // likewise: only a row with headers appends
		parts = append(parts, extraHeadersAddress(p))
	}
	if len(p.PathPrefixes) > 0 { // likewise: only a row with path prefixes appends
		parts = append(parts, pathPrefixesAddress(p))
	}
	if len(p.AliasHosts) > 0 { // likewise: only a row with alias hosts appends
		parts = append(parts, aliasHostsAddress(p))
	}
	sum := sha256.Sum256(mustJSON(parts))
	return hex.EncodeToString(sum[:])
}

func bedrockAddress(p types.ModelProvider) string {
	if p.Bedrock == nil {
		return ""
	}
	return p.Bedrock.Region + " " + p.Bedrock.BaseURL
}

// azureAddress is an azure_foundry row's endpoint and route: where each person's Entra token goes, and
// which audience it was captured for. A Model or FastModel change is not an address change.
func azureAddress(p types.ModelProvider) string {
	if p.Azure == nil {
		return ""
	}
	return p.Azure.Endpoint + " " + p.Azure.Route
}

func authHeader(a *types.ProviderAuth) string {
	if a == nil {
		return ""
	}
	return a.Header
}

// SetupModelProvider is one model provider as a person sees it on
// /setup/status: enough to choose it, and — D7 — the host their own credential
// would be sent to (the host only, never a path). No start URL, account pin,
// header scheme or UID. Built the same for admins and members, so there is
// nothing for the member redaction to strip.
type SetupModelProvider struct {
	ID string `json:"id"`
	// UID is the row's own id: the one in a sign-in URL and in a held run's approval scope, so a person's console can
	// open a provider's sign-in and name the provider such a request is for. It names a row, not a secret, and a
	// console that has not yet read a change from plain to sign-in still holds it.
	UID  string `json:"uid,omitempty"`
	Name string `json:"name,omitempty"`
	Kind string `json:"kind"`
	// Disabled is published, never hidden: a turned-off default is why this
	// person's runs are refused, and they need to see it.
	Disabled bool `json:"disabled,omitempty"`
	// Harnesses are the ones this provider serves that this person may launch.
	Harnesses []string `json:"harnesses"`
	// DefaultFor are the harnesses whose roster default this provider is.
	DefaultFor []string `json:"default_for,omitempty"`
	Host       string   `json:"host"`
	// SignIn is "oidc" for a custom endpoint that signs people in at its own authority, so the console offers
	// a sign-in door where it would offer a paste-a-token one; absent otherwise. IdentityBinding rides with
	// it ("console" or "none"; "none" is the "not bound to your sign-in" line). Whether THIS person has a live
	// sign-in is their access state (SetupProviderAccess), not a property of the row.
	SignIn          string `json:"sign_in,omitempty"`
	IdentityBinding string `json:"identity_binding,omitempty"`

	// Models are the models the provider lists, which a run may pick from; DefaultModels each harness's
	// default model on it, the one a run that picks none uses. Both absent when the provider lists none.
	Models        []types.ProviderModel `json:"models,omitempty"`
	DefaultModels map[string]string     `json:"default_models,omitempty"`
}

// setupModelProviders is SetupStatus.ModelProviders: nil (absent) with no block,
// else one row per provider serving at least one harness this caller may launch
// — enabled on the roster and allowed by their agent capability. A capability
// read that fails drops the harness: the list only ever narrows.
func (s *Server) setupModelProviders(ctx context.Context, sc types.SiteConfig) []SetupModelProvider {
	if sc.ModelProviders == nil {
		return nil
	}
	caps := s.newCapBatch(ctx)
	launchable := func(harness string) bool {
		ok, err := caps.allowed(ctx, capAgent, harness)
		return err == nil && ok && agentEnabled(sc, harness)
	}
	out := []SetupModelProvider{}
	for _, p := range sc.ModelProviders.Providers {
		row := SetupModelProvider{ID: p.ID, UID: p.UID, Name: p.Name, Kind: string(p.Kind), Disabled: p.Disabled,
			Harnesses: []string{}, Host: providerHost(p)}
		if p.OIDC != nil && p.Kind == types.ModelProviderCustomEndpoint {
			row.SignIn, row.IdentityBinding = "oidc", p.OIDC.Binding()
		}
		for _, h := range p.Harnesses {
			if !launchable(h.Harness) {
				continue
			}
			row.Harnesses = append(row.Harnesses, h.Harness)
			if agent, ok := agentProviderFor(sc, h.Harness); ok && agent.DefaultProvider == p.ID {
				row.DefaultFor = append(row.DefaultFor, h.Harness)
			}
		}
		row.Models, row.DefaultModels = setupProviderModels(p, row.Harnesses)
		if len(row.Harnesses) > 0 {
			out = append(out, row)
		}
	}
	return out
}

// providerHost is the one host a provider sends requests to: its own address
// when it has one, else the vendor's.
func providerHost(p types.ModelProvider) string {
	base := p.BaseURL
	if p.Azure != nil {
		base = p.Azure.Endpoint
	}
	if p.Bedrock != nil {
		base = p.Bedrock.BaseURL
		if base == "" {
			return bedrockRuntimeHost(p.Bedrock.Region)
		}
	}
	if base == "" {
		if hosts := providerPublicHosts(p.Kind); len(hosts) > 0 {
			return hosts[0]
		}
		return ""
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
