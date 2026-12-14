// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Each person's own credential for a model provider: the reserved UID-keyed
// names it is stored under, the strict read that never falls back to the
// operator's row, the door that writes it into the caller's own namespace, and
// rule 8's purge — an address, scheme or kind change, or a deletion, removes
// every person's credential for that provider. Nothing at run create or
// dispatch reads these rows yet (MP-7 onward).
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// providerSecretPrefix starts every per-person model-provider credential name:
// wardyn-provider-<uid>-key for a typed key or token, -oauth for a Claude
// sign-in, -sso for an AWS sign-in, -entra for an Azure Entra sign-in, -oidc for a
// custom endpoint's own sign-in. Keyed by the provider's server-minted UID,
// never its admin-chosen ID, so a provider deleted and re-added under the same
// ID starts with nobody's credential.
const providerSecretPrefix = types.ModelProviderSecretPrefix

const (
	providerKeyPart   = "key"
	providerOAuthPart = "oauth"
	providerSSOPart   = "sso"
	// providerEntraPart is an azure_foundry sign-in: the person's Entra refresh token for the row's audience.
	providerEntraPart = "entra"
	// providerOIDCPart is a custom_endpoint's own sign-in: the person's refresh token at the endpoint's authority.
	providerOIDCPart = "oidc"
	// providerSSOPendingPart is an AWS sign-in wardynd is running for the person (awssso_signin_pending.go):
	// the device code and client registration until it is redeemed, and the session while they choose a role.
	providerSSOPendingPart = "ssopending"
)

// providerSecretParts are every part a person's credential for one provider
// may be stored under. A pending AWS sign-in (-ssopending) is no credential:
// it never counts as connected, and only the purge names it.
var providerSecretParts = []string{providerKeyPart, providerOAuthPart, providerSSOPart, providerEntraPart, providerOIDCPart}

func providerSecretName(uid, part string) string { return providerSecretPrefix + uid + "-" + part }

// providerSignInSecret reports whether name is a per-person sign-in capture
// (-oauth, -sso, -entra, -oidc, -ssopending). Those are reserved at every sink and API (reservedSecret): a
// sign-in blob is never a header value, so no grant may name one. A -key is
// not: the injection sink resolves it by name from the namespace a grant
// snapshots, so it is reserved only at the generic secrets API and the broker.
func providerSignInSecret(name string) bool {
	return strings.HasPrefix(name, providerSecretPrefix) &&
		(strings.HasSuffix(name, "-"+providerOAuthPart) || strings.HasSuffix(name, "-"+providerSSOPart) ||
			strings.HasSuffix(name, "-"+providerEntraPart) || strings.HasSuffix(name, "-"+providerOIDCPart) ||
			strings.HasSuffix(name, "-"+providerSSOPendingPart))
}

// cliSecretPrefix starts every person's CLI sign-in capture:
// wardyn-cli-<component id>-sso for an AWS CLI row, -entra for an Azure one.
// Keyed by the org row's server-minted id, so a row deleted and re-added
// starts with nobody's sign-in.
const cliSecretPrefix = types.CLISecretPrefix

func cliSecretName(componentID, part string) string {
	return cliSecretPrefix + componentID + "-" + part
}

// cliSignInSecret reports whether name is in the CLI sign-in namespace, any
// part. Reserved at every sink and API beside providerSignInSecret: the proxy
// injects a capture through its own grant, and no other grant may name one.
func cliSignInSecret(name string) bool { return strings.HasPrefix(name, cliSecretPrefix) }

// providerTypedKinds are the kinds whose credential each person types (a key or
// a token) — the only ones PUT /model-providers/{id}/credential accepts. The two
// sign-in kinds are captured by a sign-in instead.
var providerTypedKinds = map[types.ModelProviderKind]bool{
	types.ModelProviderAnthropicAPIKey: true, types.ModelProviderOpenAIAPIKey: true,
	types.ModelProviderBedrockBearer: true, types.ModelProviderCustomEndpoint: true,
	types.ModelProviderLocalModel: true, // when its server wants a token (auth set)
}

const (
	mpcNotFound = "No model provider %q is available to you"
	mpcSignIn   = "%q is connected by signing in, not with a key"
	mpcSignsIn  = "%q signs people in, so a token cannot be pasted for it. Use Sign in"
	// mpcServiceGrant is the sentence for a service identity on a row with a service grant.
	mpcServiceGrant = "This provider gets a token for service identities itself; there is nothing to store."
	mpcNoPerson     = "The admin token is a shared credential rather than a person, so it cannot hold a model credential of its own — sign in to the console, or use your own wdn_ API token"
	mpcBody         = `Body must be {"value":"<your key or token>"}`
	mpcTooShort     = "Your key or token must be at least %d characters"
	mpcNoStore      = "No secret store configured"
)

// keyDoorSaveUnavailable (design packet F, canon KEY_DOOR.SAVE_UNAVAILABLE) is
// the key dialog's 503: the configured store answered secretstore.ErrUnavailable
// — a transient failure (sealed, unreachable, rate-limited), never "nothing is
// configured" (mpcNoStore, above) — so the save never landed and nothing
// changed. Distinguished from a generic writeServerError 500 so the dialog can
// show it without the notice's storage lines, which claim a store that never
// actually took the write.
const keyDoorSaveUnavailable = "Wardyn couldn't reach the service that stores credentials, so this wasn't saved. Nothing changed. Try again in a moment."

// ownSecret reads name from owner's OWN namespace and never the operator's.
// Store.For(owner).Get FALLS BACK to the operator's row by contract, so the
// obvious one-liner would serve an admin's credential to a person who stored
// none; List-then-Get is what refuses that. No owner, or a read inside the
// no-credential member preview, is absent. found=false with a nil error is
// "not stored"; any other store failure is returned, never read as absent.
//
// Ceiling: a row deleted between the List and the Get reads the operator's
// row of that name. For a wardyn-provider-* name there is none to read — every
// write door refuses those names in the operator namespace.
func (s *Server) ownSecret(ctx context.Context, owner, name string) ([]byte, bool, error) {
	if s.cfg.Secrets == nil || owner == "" || previewHidesOwnCredential(ctx) {
		return nil, false, nil
	}
	st := s.cfg.Secrets.For(owner)
	own, err := st.List(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("list own secrets: %w", err)
	}
	if !slices.Contains(own, name) {
		return nil, false, nil
	}
	raw, err := st.Get(ctx, name)
	if errors.Is(err, secretstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read own secret: %w", err)
	}
	return raw, true, nil
}

// mountModelProviderCredentialRoutes registers the per-person credential door
// on the authenticated group, not operatorOnly: every person, admins included,
// writes only their own credential, and the handler decides who may.
func (s *Server) mountModelProviderCredentialRoutes(r chi.Router) {
	r.Put("/model-providers/{id}/credential", s.handlePutProviderCredential)
	r.Delete("/model-providers/{id}/credential", s.handleDeleteProviderCredential)
	r.Get(endpointOIDCSignInRoute, s.handleEndpointOIDCSignIn)     // endpoint_oidc.go
	r.Get(endpointOIDCCallbackRoute, s.handleEndpointOIDCCallback) // endpoint_oidc.go
}

// credentialOwner is the namespace the caller's own model credential lives in
// — their run-identity subject, the one dispatch will read for their runs — or
// "" with the refusal already written. Never the operator namespace: an
// operator's own credential lives under their subject like anyone's. Under
// OIDC the admin token is a mechanism, not a person, and holds none.
func (s *Server) credentialOwner(w http.ResponseWriter, r *http.Request) string {
	if s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonModelProviderCredentialNoStore, mpcNoStore)
		return ""
	}
	owner := runIdentitySubject(r.Context(), principalFromRequest(r))
	if owner == "" || (s.cfg.OIDC != nil && owner == adminTokenPrincipal) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonModelProviderCredentialNoPerson, mpcNoPerson)
		return ""
	}
	return owner
}

// providerForCredential reads the provider {id} names as this caller may see
// it. granted requires it to serve an agent the caller may launch (the
// /setup/status projection's own rule) and to be available to them
// (denyProviderAsMissing). A delete requires neither, so a person whose grant
// was withdrawn can still remove their key — but one who holds no key for it
// is answered as a PUT would be answered on availability, or DELETE would tell
// a restricted provider from an unknown id (D-6). A provider the caller cannot
// see, or one whose credential is a sign-in, is refused here. The caller holds
// the site-config lock, so the UID read here is still the provider's when the write
// lands — rule 8's purge runs under the same lock.
func (s *Server) providerForCredential(w http.ResponseWriter, r *http.Request, owner string, granted bool) (types.ModelProvider, bool) {
	id := chi.URLParam(r, "id")
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return types.ModelProvider{}, false
	}
	p, ok := modelProviderByID(sc.ModelProviders, id)
	if ok && granted {
		ok = slices.ContainsFunc(s.setupModelProviders(r.Context(), sc), func(v SetupModelProvider) bool { return v.ID == id })
	}
	if !ok {
		writeErrorReason(w, http.StatusNotFound, reasonModelProviderNotFoundEntity, fmt.Sprintf(mpcNotFound, id))
		return types.ModelProvider{}, false
	}
	// Ahead of the kind check, whose 422 would tell a provider apart from an
	// unknown id.
	holdsKey := false
	if !granted {
		var err error
		part := providerKeyPart
		if p.OIDC != nil {
			part = providerOIDCPart
		}
		if holdsKey, err = s.ownsSecretChecked(r.Context(), owner, providerSecretName(p.UID, part)); err != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonSinkStoreUnavailable, loggedMsg(r.Context(), "the secret store is unavailable; try again", err))
			return types.ModelProvider{}, false
		}
	}
	if !holdsKey && s.denyProviderAsMissing(w, r, id, "model_provider.credential") {
		return types.ModelProvider{}, false
	}
	if !providerTypedKinds[p.Kind] {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonModelProviderCredentialIsSignIn, fmt.Sprintf(mpcSignIn, id))
		return types.ModelProvider{}, false
	}
	// A row that signs people in takes no pasted token. A delete still reaches the person's own sign-in.
	if p.OIDC != nil && granted {
		msg := fmt.Sprintf(mpcSignsIn, id)
		if p.OIDC.ServiceGrant != nil && isServicePrincipal(principalFromRequest(r)) {
			msg = mpcServiceGrant
		}
		writeErrorReason(w, http.StatusConflict, reasonModelProviderCredentialSignsIn, msg)
		return types.ModelProvider{}, false
	}
	return p, true
}

// denyProviderAsMissing refuses a provider "Available to" (capModelProvider)
// does not admit the caller to, answering exactly as an unknown id does — the
// same 404, reason and sentence — because provider ids are guessable slugs
// (D-6, #1018). The authz.denied row still records the true reason. It returns
// true when it answered.
func (s *Server) denyProviderAsMissing(w http.ResponseWriter, r *http.Request, id, target string) bool {
	allowed, err := s.capSeamAllowed(r.Context(), capModelProvider, id)
	if err != nil {
		writeServerError(w, r, "resolve capability", err)
		return true
	}
	if allowed {
		return false
	}
	s.recordRefusal(r.Context(), r, authz.Deny(authz.ReasonCapabilityModelProvider, target, ""))
	writeErrorReason(w, http.StatusNotFound, reasonModelProviderNotFoundEntity, fmt.Sprintf(mpcNotFound, id))
	return true
}

// handlePutProviderCredential stores the caller's own key or token for one
// provider, in their own namespace only. Write-only: nothing returns it.
//
//	PUT /api/v1/model-providers/{id}/credential  {"value": "..."}
func (s *Server) handlePutProviderCredential(w http.ResponseWriter, r *http.Request) {
	owner := s.credentialOwner(w, r)
	if owner == "" {
		return
	}
	r, ok := s.beginRequestWrite(w, r, owner)
	if !ok {
		return
	}
	var body putSecretRequest
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxJSONBody), &body, false); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonModelProviderCredentialBodyInvalid, mpcBody)
		return
	}
	value := strings.TrimSpace(body.Value)
	if value == "" {
		writeErrorReason(w, http.StatusBadRequest, reasonModelProviderCredentialBodyInvalid, mpcBody)
		return
	}
	// The generic secrets API's reason: masking and scanning ignore anything
	// shorter, and accepting it would imply they cover it.
	if len(value) < secretmask.MinLen {
		writeErrorReason(w, http.StatusBadRequest, reasonModelProviderCredentialTooShort, fmt.Sprintf(mpcTooShort, secretmask.MinLen))
		return
	}
	r, unlock, locked := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !locked {
		return
	}
	defer unlock()
	p, ok := s.providerForCredential(w, r, owner, true)
	if !ok {
		return
	}
	if err := s.putOwned(r.Context(), owner, func(ctx context.Context) error {
		return s.cfg.Secrets.For(owner).Put(ctx, providerSecretName(p.UID, providerKeyPart), []byte(value))
	}); err != nil {
		s.auditRowNotWritten(r.Context(), err, actorTypeFromRequest(r), principalFromRequest(r), owner, providerSecretName(p.UID, providerKeyPart))
		if errors.Is(err, secretstore.ErrUnavailable) {
			// loggedMsg keeps the daemon's own record of a sealed/unreachable
			// store on save (review finding F7) — writeServerError's log line,
			// minus its generic 500, since this is its own named 503.
			writeErrorReason(w, http.StatusServiceUnavailable, reasonModelProviderCredentialStoreUnavailable, loggedMsg(r.Context(), keyDoorSaveUnavailable, err))
			return
		}
		writeServerError(w, r, "store model provider credential", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"model_provider.credential.write", p.ID, "success", mustJSON(map[string]any{"provider": p.ID, "owner": owner})))
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteProviderCredential removes the caller's own key or token for one
// provider. Idempotent: removing one never stored answers 204 too.
//
//	DELETE /api/v1/model-providers/{id}/credential
func (s *Server) handleDeleteProviderCredential(w http.ResponseWriter, r *http.Request) {
	owner := s.credentialOwner(w, r)
	if owner == "" {
		return
	}
	p, signIn, ok := s.deleteProviderCredentialLocked(w, r, owner)
	if !ok {
		return
	}
	// The authority is asked after the site-config lock is released: its answer never holds up another write.
	if signIn != nil {
		s.revokeEndpointOIDC(r.Context(), p, *signIn)
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteProviderCredentialLocked deletes the caller's credential under the site-config lock, and returns the
// sign-in it removed (nil when there was none) for the revocation that follows.
func (s *Server) deleteProviderCredentialLocked(w http.ResponseWriter, r *http.Request, owner string) (types.ModelProvider, *adoEntraBlob, bool) {
	r, unlock, locked := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !locked {
		return types.ModelProvider{}, nil, false
	}
	defer unlock()
	p, ok := s.providerForCredential(w, r, owner, false)
	if !ok {
		return p, nil, false
	}
	var signIn *adoEntraBlob
	if p.OIDC != nil {
		rctx, cancel := context.WithTimeout(secretstore.WithPurpose(r.Context(), secretstore.PurposeProviderSignIn), 5*time.Second)
		if blob, found, err := s.endpointOIDCBlob(rctx, owner, p); err == nil && found {
			signIn = &blob
		}
		cancel()
	}
	if err := s.cfg.Secrets.For(owner).Delete(r.Context(), providerCredentialName(p)); err != nil {
		writeServerError(w, r, "delete model provider credential", err)
		return p, nil, false
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"model_provider.credential.delete", p.ID, "success", mustJSON(map[string]any{"provider": p.ID, "owner": owner})))
	return p, signIn, true
}

// invalidatedProviderUIDs is rule 8's set: every stored provider whose
// credentials must not survive the write — dropped from the block (deleted, or
// re-kinded, which assignModelProviderUIDs gives a fresh UID), or kept with a
// changed address or header scheme (providerAddressChanged). Runs after UIDs
// are assigned, so a kept provider matches its stored self by UID.
func invalidatedProviderUIDs(before, after *types.ModelProviders) []string {
	if before == nil {
		return nil
	}
	kept := map[string]types.ModelProvider{}
	if after != nil {
		for _, p := range after.Providers {
			kept[p.UID] = p
		}
	}
	var out []string
	for _, old := range before.Providers {
		if p, ok := kept[old.UID]; !ok || providerAddressChanged(old, p) {
			out = append(out, old.UID)
		}
	}
	return out
}

// purgeProviderCredentials deletes, in every namespace, each person's
// credential for every provider invalidatedProviderUIDs names, and returns how
// many it removed. Both write doors call it BEFORE saving the block, under
// the site-config lock: a purge that fails refuses the write, so a credential given
// for one destination never follows the provider to a new one. A failed save
// after it leaves people to add their credential again — the closed side.
func (s *Server) purgeProviderCredentials(ctx context.Context, before, after *types.ModelProviders) (int, error) {
	uids := invalidatedProviderUIDs(before, after)
	if len(uids) == 0 || s.cfg.Secrets == nil {
		return 0, nil
	}
	names := make([]string, 0, (len(providerSecretParts)+1)*len(uids))
	for _, uid := range uids {
		for _, part := range providerSecretParts {
			names = append(names, providerSecretName(uid, part))
		}
		names = append(names, providerSecretName(uid, providerSSOPendingPart))
		// Every extra header's value names, plain or secret, so a header whose secret marking was stripped is purged too.
		for _, old := range before.Providers {
			if old.UID == uid {
				names = append(names, providerHeaderSecretNames(old)...)
			}
		}
	}
	n, err := s.deleteCredentialsEverywhere(secretstore.WithProviderInvalidations(ctx, s.providerInvalidations(before, after)), names)
	if err != nil {
		return n, fmt.Errorf("purge model provider credentials: %w", err)
	}
	return n, nil
}

// modelProviderPurgeFailedMsg is what the person who changed a provider's address reads when the purge of its
// credentials fails (#2127). The purge is all or nothing and runs before the save, so nothing was saved and saving
// the same change again retries the whole purge; the sentence says so rather than leaving a bare "purge failed".
const modelProviderPurgeFailedMsg = "The credentials stored for the changed model provider could not all be removed, so the change was not saved. " +
	"Save it again to finish removing them"

// deleteCredentialsEverywhere deletes names from every namespace and retires
// each deleted row's process-wide mask copies, keyed by the holders read
// first: a sign-in's refresh token and client secret carry no expiry, so
// nothing else would let them go before a restart.
func (s *Server) deleteCredentialsEverywhere(ctx context.Context, names []string) (int, error) {
	holders, err := s.cfg.Secrets.Holders(ctx, names)
	if err != nil {
		return 0, err
	}
	n, err := s.cfg.Secrets.DeleteEverywhere(ctx, names)
	if err != nil {
		return 0, err
	}
	for name, owners := range holders {
		for _, owner := range owners {
			if err := s.cfg.MaskRegistry.EvictGlobal(owner, name, s.cfg.Now()); err != nil {
				return n, fmt.Errorf("the masked copy of one could not be evicted: %w", err)
			}
		}
	}
	return n, nil
}

// connectedPeople is, per provider ID in block, how many distinct people hold
// a credential of their own for it — a key, a Claude sign-in or an AWS sign-in,
// one person counted once. One store call over the rows, never a value read;
// the operator namespace is no person. Every provider has an entry, 0
// included. A never-configured block, or no secret store, reads nil and all
// zeros respectively.
func (s *Server) connectedPeople(ctx context.Context, block types.ModelProviders) (map[string]int, error) {
	if len(block.Providers) == 0 {
		return nil, nil
	}
	out := map[string]int{}
	providerOf := map[string]string{}
	names := make([]string, 0, len(providerSecretParts)*len(block.Providers))
	for _, p := range block.Providers {
		out[p.ID] = 0
		for _, part := range providerSecretParts {
			name := providerSecretName(p.UID, part)
			providerOf[name] = p.ID
			names = append(names, name)
		}
	}
	if s.cfg.Secrets == nil {
		return out, nil
	}
	holders, err := s.cfg.Secrets.Holders(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("list model provider credential holders: %w", err)
	}
	people := map[string]map[string]bool{}
	for name, owners := range holders {
		id, ok := providerOf[name]
		if !ok {
			continue
		}
		for _, owner := range owners {
			if owner == "" {
				continue
			}
			if people[id] == nil {
				people[id] = map[string]bool{}
			}
			people[id][owner] = true
		}
	}
	for id, set := range people {
		out[id] = len(set)
	}
	return out, nil
}
