// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// secretNameRE constrains secret names to a safe, predictable identifier set.
var secretNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,126}[a-z0-9])?$`)

// secretsMaxPerOwner bounds how many secrets one namespace may hold — the same
// runaway-add guard apiTokenMaxPerPrincipal and sshMaxKeysPerPrincipal are, and
// answered the same way (422, "remove one first", no audit event).
//
// 100 rather than those two's 20, because this namespace is DEPLOYMENT
// INVENTORY, not one human's credentials: the operator's "" namespace holds
// every provider key, every git/SSH credential and every integration-derived
// row (the integration fold alone derives ~15), so a 20-cap would refuse a
// live install the moment it upgraded.
const secretsMaxPerOwner = 100

// reservedSecretNames are platform-internal keys that must not be overwritten
// or deleted through the API (they would brick identity/session handling), and
// that the injection sink refuses to resolve as a stored value. Managed-harness
// OAuth blobs are deliberately NOT listed: reservedSecret seals every name
// harnessCredSecretName generates by PATTERN below (reservedSecret's own doc and
// harnessCredSecretName in harnesscred.go carry that rationale), so there is no
// list to keep in sync.
var reservedSecretNames = map[string]bool{
	"wardyn-signing-key":       true,
	"wardyn-session-key":       true,
	"wardyn-ssh-host-key":      true,
	"wardyn-ui-session-key":    true,
	"wardyn-run-config-key":    true,
	"wardyn-audit-pending-key": true,
	"wardyn-internal-ca":       true,
	// The AI gateway token's signing key (cmd/wardynd's gatewayIdentity).
	"wardyn-gateway-identity-key": true,
	// The AI gateway client certificate CA (cmd/wardynd's gatewayClientCA).
	"wardyn-gateway-client-ca": true,
	// The audit checkpoint signing key (cmd/wardynd's loadOrCreateAuditReceiptKey):
	// overwriting it would orphan every checkpoint already sent off-box.
	"wardyn-audit-receipt-key": true,
	// The hybrid audit checkpoint key's ML-DSA-87 half (cmd/wardynd's attachAuditReceiptHybridKey): the same.
	"wardyn-audit-receipt-hybrid-key": true,
	// The runner peer key (cmd/wardynd's loadRunnerPeer): overwriting it puts a
	// replica that restarts after it on another key than the rest, and each side
	// then refuses the other's peer requests.
	"wardyn-runner-peer-key": true,
	// The hybrid device credential (cmd/wardynd's bootHybrid): overwriting it
	// would swap which organisation identity this laptop pushes its audit as.
	"wardyn-org-device-credential": true,
	// The value-less row writeProbeSecretName leaves for the instant between
	// its Put and Delete: a crash in between must leave nothing the API lists
	// or a sink resolves.
	writeProbeSecretName: true,
}

// writeProbeSecretName is the one name a create-time store write probe uses
// (probeSecretWrite): it proves the store accepts a write without touching
// the credential row itself. It joins every reservation map so the generic
// secrets API and the injection sink refuse it.
const writeProbeSecretName = "wardyn-write-probe"

// reservedSecret reports whether name is a platform-internal / managed-credential
// key that the generic secrets API must not touch and the injection sink must not
// resolve as a raw value. It covers the static reservedSecretNames set PLUS the
// managed-harness token-blob PATTERN (wardyn-harness-<provider>-oauth) — so a
// FUTURE provider row in agentHarnessLogin (e.g. codex) is sealed automatically,
// closing the "add a provider, forget to reserve its blob" landmine even though
// its name is generated dynamically by harnessCredSecretName. Use this at every
// reserved-name guard instead of a bare map lookup.
func reservedSecret(name string) bool {
	if reservedSecretNames[name] {
		return true
	}
	return strings.HasPrefix(name, "wardyn-harness-") && strings.HasSuffix(name, "-oauth") ||
		providerSignInSecret(name) || cliSignInSecret(name)
}

// ReservedPlatformSecret reports whether name is one of this package's
// platform-internal reserved keys — the base set both the generic-secrets-API
// guard and every credential sink build on, so a true here means refused at all
// of them.
//
// Exported for ONE caller: cmd/wardynd's TestPlatformSecretsAreReservedEverywhere,
// the only place that can see both this set and the daemon's own platform-key
// constants (a `package main` cannot be imported, so the test cannot live here).
func ReservedPlatformSecret(name string) bool { return reservedSecret(name) }

// sinkReservedSecret is the reserved-name guard at the credential SINKS — the
// api_key injection resolver (handleInternalInjection), the git_pat/ssh_key
// broker mints, and the policy write-time checks that mirror them. It is
// reservedSecret() PLUS the three RESIDENT AWS SigV4 credential names the
// retired static-key Bedrock lane read DIRECTLY from the store to sign requests
// (aws-access-key-id / aws-secret-access-key / aws-session-token). Those never
// flow through a grant on any legitimate path, so an api_key/git_pat/
// ssh_key grant naming one is only ever an attempt to exfiltrate the operator's
// long-lived AWS secret key to an allowlisted host (as a Bearer header or git
// password) — reject it at every sink. bedrock-api-key is deliberately EXCLUDED:
// the Bedrock BEARER path authors a host-pinned api_key grant that legitimately
// resolves it through the injection sink (see runs.go), so reserving it here
// would break that path.
//
// This is NOT the guard for the broker's git_pat/ssh_key mint paths
// (mintGitPAT/mintSSHKey). Those return a secret's raw VALUE into the sandbox
// (unlike api_key, whose value never leaves the broker), so they need a
// STRICTLY WIDER guard — internal/broker.reservedBrokerSecretNames — that also
// refuses github-app-key/github-app-id and bedrock-api-key. Those two
// pairs are operator-PROVIDED credentials the generic secrets API must stay able
// to Put, which is exactly why they are sealed on the broker side only. The
// broker cannot import this package, so the two lists are related but
// deliberately not identical; do not "fix" that by widening sinkReservedSecret
// itself — the api_key path is fine with the narrower set. What the two sets
// MUST agree on is the daemon-GENERATED platform keys (cmd/wardynd's
// loadOrCreateSecret names, wardyn-ssh-host-key among them): nobody authors
// those, so neither guard has a reason to let one through — see
// TestPlatformSecretsAreReservedEverywhere (cmd/wardynd).
//
// The two sentinels of the retired shared-subscription lanes
// (types.SubscriptionOAuthSecret / ManagedOAuthSecret) are here too: nothing
// resolves them any more, so a stored or recorded grant naming one is refused
// outright rather than falling through to a stored-value read.
func sinkReservedSecret(name string) bool {
	return reservedSecret(name) ||
		name == bedrockAccessKeyIDSecret ||
		name == bedrockSecretAccessKeySecret ||
		name == bedrockSessionTokenSecret ||
		name == types.SubscriptionOAuthSecret || name == types.ManagedOAuthSecret
}

// nameSinkReservedSecret is sinkReservedSecret for the two lanes that resolve
// an AUTHORED secret name to plaintext through the owner-then-operator read —
// env_secret (into the sandbox env) and llm_inspection (onto the proxy's policy
// copy) — PLUS every per-person model-provider name, whatever its suffix (a CLI
// sign-in name, whatever its part, is already in reservedSecret). A
// model credential reaches a run only through its provider's own lane, read
// strictly from its owner's namespace; either of these lanes naming one would
// hand the key (the operator's, through the fallback) to the run as a value.
// Not sinkReservedSecret itself: the api_key sink legitimately resolves the
// -key and -oauth names for the provider's own host-pinned grant.
func nameSinkReservedSecret(name string) bool {
	return sinkReservedSecret(name) || strings.HasPrefix(name, providerSecretPrefix)
}

// secretsAPIReserved is the reserved-name guard for the GENERIC secrets API
// (Put/Delete/List). It is reservedSecret() PLUS the two Anthropic OAuth
// injection SENTINELS of the retired shared-subscription lanes
// (types.SubscriptionOAuthSecret / types.ManagedOAuthSecret). Nothing resolves
// them any more; a value Put under either would only plant a row a stale
// policy's grant could read through the generic path.
//
// types.AWSSSOAccessTokenSecret is the THIRD sentinel and is here for a
// related reason: resolveAWSSSOInjection resolves it from the captured
// AWS SSO blob, so a value Put under that name would be silently shadowed. It
// is likewise NOT in sinkReservedSecret — being resolved at that sink is the
// whole point.
//
// Every per-person model-provider name (providerSecretPrefix) is here too, the
// -key included: those rows are written only by PUT /model-providers/{id}/credential,
// into the caller's own namespace, and an operator Put under one would plant a
// row the strict read never consults while every door reported it stored. Every
// CLI sign-in name is here through reservedSecret (cliSignInSecret).
func secretsAPIReserved(name string) bool {
	return reservedSecret(name) || strings.HasPrefix(name, providerSecretPrefix) || name == types.SubscriptionOAuthSecret ||
		name == types.ManagedOAuthSecret || name == types.AWSSSOAccessTokenSecret ||
		name == types.ADOEntraAccessTokenSecret
}

// retiredModelCredentialNames are the operator-lane model credentials 0.8.2
// retires (multi-provider design §2.11): the fixed-name keys, the shared and
// per-person blobs of the retired sign-in doors, and the static SigV4 keys. No
// lane reads any of them. Boot deletes them from every namespace
// (RetiredModelCredentialNames) and the secrets API refuses to store them again.
var retiredModelCredentialNames = []string{
	"anthropic-api-key", "openai-api-key", bedrockAPIKeySecret,
	harnessCredSecretName("anthropic"), harnessCredSecretName(awsSSOProvider),
	bedrockAccessKeyIDSecret, bedrockSecretAccessKeySecret, bedrockSessionTokenSecret,
}

// RetiredModelCredentialNames is the list cmd/wardynd's boot sweep deletes.
func RetiredModelCredentialNames() []string { return slices.Clone(retiredModelCredentialNames) }

// RetiredModelCredentialRefusal is the one sentence both the boot refusal of a
// retired variable and a PUT of a retired credential name end with.
const RetiredModelCredentialRefusal = "model access is configured under Settings → Model providers, and each person connects their own credential there"

// secretPutOwnerRefusal answers a PUT naming ?owner=.
const secretPutOwnerRefusal = "?owner= is not accepted when setting a secret: a credential is set only by the person it belongs to. " +
	"An admin may remove a person's credentials (DELETE with ?owner=, or DELETE /people/{principal}/credentials), never set them"

type putSecretRequest struct {
	Value string `json:"value"`
	// ValidUntil is an optional advisory date (RFC 3339) after which the credential is no longer good at its
	// issuer. Only PUT /shared-secrets/{name} takes it; it is advice shown in the list and the setup status, and
	// the secret stays usable past it. A PUT without it clears any date the row held.
	ValidUntil *string `json:"valid_until"`
}

// secretValidUntilSharedOnly and secretValidUntilFormat are the refusals of a body's valid_until.
const (
	secretValidUntilSharedOnly = "The valid_until field is accepted only on PUT /shared-secrets/{name}"
	secretValidUntilFormat     = `The valid_until field must be an RFC 3339 time, for example "2027-03-01T00:00:00Z", or absent`
)

// putValidUntil is the advisory date a PUT body names, as a context for the Put. A body with none returns ctx
// unchanged, which clears the row's date. ok is false after a 400 was written.
func putValidUntil(ctx context.Context, w http.ResponseWriter, body putSecretRequest, scope string) (context.Context, bool) {
	if body.ValidUntil == nil {
		return ctx, true
	}
	if scope != secretScopeShared {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretBodyInvalid, secretValidUntilSharedOnly)
		return ctx, false
	}
	at, err := time.Parse(time.RFC3339, *body.ValidUntil)
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretBodyInvalid, secretValidUntilFormat)
		return ctx, false
	}
	return secretstore.WithValidUntil(ctx, at.UTC()), true
}

// writableSecretName validates a secret name is well-formed and not a
// reserved platform-internal key, writing the appropriate 400/403 and
// returning ok=false on failure. Shared by Put and Delete.
func (s *Server) writableSecretName(w http.ResponseWriter, name, owner string) bool {
	if !secretNameRE.MatchString(name) {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretNameInvalid, "invalid secret name (lowercase alphanumerics, '.', '_', '-')")
		return false
	}
	if secretsAPIReserved(name) {
		writeErrorReason(w, http.StatusForbidden, reasonSecretNameReserved, "secret name is reserved for platform internals")
		return false
	}
	// The three RESIDENT AWS SigV4 names were only ever read from the operator
	// namespace, and since 0.8 no run reads them at all — a member row under
	// one of them would be a confusing dead end rather than a working BYOK
	// path. sinkReservedSecret is exactly that three-name set on
	// top of the platform keys, so this arm is it.
	//
	// bedrock-api-key is NOT among them, and that is the one widening here: a
	// member's own row under it is inert since 0.8 (a Bedrock key is the run
	// owner's own wardyn-provider-<uid>-key) and no sink serves it
	// (resolveBedrockBearerInjection refuses every grant naming it). Widening
	// this predicate any further hands a member the three SigV4 names too, which
	// compiles and passes almost everything — see the per-name tests in
	// secrets_test.go. Shared by Put and Delete so both paths carry it.
	if owner != "" && sinkReservedSecret(name) {
		writeErrorReason(w, http.StatusForbidden, reasonSecretNameReserved, "secret name is reserved for platform internals")
		return false
	}
	return true
}

// handlePutSecret stores (or overwrites) a named secret in the caller's own
// namespace (migration 0050: "" for an operator, else their own
// principal — see secretOwnerFromRequest). The value is write-only: no API
// path ever returns it. Every write is an audit event.
//
// ?owner= is refused on PUT, for everyone (credential-storage design K7-A): a
// credential is set only by its owner, so nobody else can plant one a person's
// runs would use under their name. DELETE and the name list keep it — an admin
// may still remove a person's credentials, never set them.
func (s *Server) handlePutSecret(w http.ResponseWriter, r *http.Request) {
	if s.refuseDelegated(w, r) {
		return
	}
	name := chi.URLParam(r, "name")
	if r.URL.Query().Has("owner") {
		if !s.isOperator(r.Context()) {
			s.denyMemberOwnerParam(w, r)
			return
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
			"secret.write", name, "denied", mustJSON(map[string]any{"reason": "owner_param"})))
		writeErrorReason(w, http.StatusForbidden, reasonSecretOwnerParamRefused, secretPutOwnerRefusal)
		return
	}
	s.putSecretFor(w, r, name, s.secretOwnerFromRequest(r), "")
}

// putSecretFor is the write every secret-storing route shares, into the namespace owner names
// (the route decides it: handlePutSecret from the caller's role, the explicit personal and shared
// routes from the route itself). scope is "" for the legacy route, whose audit row stays
// byte-identical, and secretScopePersonal or secretScopeShared for the explicit ones.
func (s *Server) putSecretFor(w http.ResponseWriter, r *http.Request, name, owner, scope string) {
	r, ok := s.beginRequestWrite(w, r, owner)
	if !ok {
		return
	}
	if !s.writableSecretName(w, name, owner) {
		return
	}
	if slices.Contains(retiredModelCredentialNames, name) {
		writeErrorReason(w, http.StatusForbidden, reasonSecretNameReserved, name+" is a retired model credential: "+RetiredModelCredentialRefusal)
		return
	}
	if s.refuseRetiredADOSharedName(w, r, name, owner) {
		return
	}
	var body putSecretRequest
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxJSONBody), &body, false); err != nil || body.Value == "" {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretBodyInvalid, `body must be {"value":"<non-empty secret>"}`)
		return
	}
	// Fail-CLOSED: reject a secret the masking/scanning layers would SILENTLY drop
	// (secretmask.Add/NewMasker and contentscan.filterCorpus ignore values shorter
	// than secretmask.MinLen). Accepting it would falsely imply it gets masked and
	// scanned; the operator must learn immediately instead. Reserved system keys
	// (signing/session) never reach here — they are set internally, not via this
	// user-facing Put, and are already rejected above. secretGitHubAppID is the
	// one EXEMPTION: a numeric GitHub App ID is a public identifier, not maskable
	// credential material, so masking it would be meaningless and refusing it
	// would break GitHub App setup via the wizard/CLI.
	if name != secretGitHubAppID && (len(body.Value) < secretmask.MinLen || secretmask.TrimmedTooShort([]byte(body.Value))) {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretValueTooShort,
			fmt.Sprintf("secret too short: must be at least %d bytes, not counting a trailing line break, to be masked and scanned", secretmask.MinLen))
		return
	}
	putCtx, ok := putValidUntil(secretCreateOnly(r.Context(), r), w, body, scope)
	if !ok {
		return
	}
	if !s.admitSecretCount(w, r, owner, name) {
		return
	}
	if err := s.putOwned(putCtx, owner, func(ctx context.Context) error {
		return s.cfg.Secrets.For(owner).Put(ctx, name, []byte(body.Value))
	}); err != nil {
		if refuseSecretExists(w, err) {
			return
		}
		if errors.Is(err, secretstore.ErrRowNotWritten) {
			// Rule 18: the value reached the external store but its row did not,
			// so the store may already serve it behind this failure.
			s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
				"secret.write", name, "failure", withScope(withSecretOwner(map[string]any{"reason": "row"}, owner, true), scope)))
		}
		writeServerError(w, r, "store secret", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"secret.write", name, "success", withScope(secretOwnerAuditData(owner, true), scope)))
	w.WriteHeader(http.StatusNoContent)
}

// auditRowNotWritten is rule 18's audit for Wardyn's own writes (a captured or
// refreshed sign-in, a pasted credential), as handlePutSecret does it for the
// API's: a store-mode Put whose value reached the external store but whose
// row was not written, so the store may already serve the new value.
func (s *Server) auditRowNotWritten(ctx context.Context, err error, actorType types.ActorType, actor, owner, name string) {
	if errors.Is(err, secretstore.ErrRowNotWritten) {
		s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "secret.write", name, "failure",
			withSecretOwner(map[string]any{"reason": "row"}, owner, true)))
	}
}

// admitSecretCount is the secretsMaxPerOwner check, sited immediately before
// the Put so nothing between them can change the count.
//
// An overwrite is never refused, and that is the whole reason this is a
// function rather than a `len(names) >= max` line. `Put` is both "add" and
// "rotate": an operator sitting exactly at the cap must still be able to
// replace an expiring key, and a cap that refused that would turn a soft guard
// into an outage on the one day it matters most. Only a NEW name is capped.
//
// A List failure is fail-OPEN (admit): this bounds accidental growth, and
// refusing every write because the count could not be taken would make a
// transient store hiccup look like a permission problem. The Put below reports
// a real store failure on its own.
func (s *Server) admitSecretCount(w http.ResponseWriter, r *http.Request, owner, name string) bool {
	names, err := s.cfg.Secrets.For(owner).List(r.Context())
	if err != nil || len(names) < secretsMaxPerOwner || slices.Contains(names, name) {
		return true
	}
	writeErrorReason(w, http.StatusUnprocessableEntity, reasonSecretCapReached,
		fmt.Sprintf("too many stored secrets (max %d) — delete one first", secretsMaxPerOwner))
	return false
}

// handleDeleteSecret removes a named secret from the caller's own namespace,
// or (admin-only) another principal's via ?owner=. Idempotent and scoped:
// another member's row is structurally unreachable (secretOwnerParam refuses
// ?owner= for a non-operator, and For(owner) never resolves a different
// owner's row), so deleting one 204s exactly like deleting a never-set name —
// no existence oracle. Audited.
//
// The explicit ?owner= arm is not idempotent, and the asymmetry is the point.
// The no-existence-oracle posture above is about MEMBERS: a member must not
// learn from a status code whether another member holds a name. An admin who
// has already named the namespace has no such oracle to gain, and the 204 they
// got for a namespace that never held the row would look identical to a real
// one — 204 with an outcome=success audit
// row while the secret stayed live. So this arm reports the miss instead.
func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	owner, ownerKnown, ok := s.secretOwnerParam(w, r)
	if !ok {
		return
	}
	s.deleteSecretFrom(w, r, name, owner, ownerKnown, "")
}

// deleteSecretFrom is the delete every secret-removing route shares; see putSecretFor for owner and scope.
func (s *Server) deleteSecretFrom(w http.ResponseWriter, r *http.Request, name, owner string, ownerKnown bool, scope string) {
	if !s.writableSecretName(w, name, owner) {
		return
	}
	if r.URL.Query().Get("owner") != "" && !s.crossOwnerDeleteHitsARow(w, r, owner, name) {
		return
	}
	ctx, rep := secretstore.WithDeleteReport(r.Context())
	if err := s.cfg.Secrets.For(owner).Delete(ctx, name); err != nil {
		writeServerError(w, r, "delete secret", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"secret.delete", name, "success", withScope(secretDeleteAuditData(owner, ownerKnown, *rep), scope)))
	w.WriteHeader(http.StatusNoContent)
}

// secretDeleteAuditData is secretOwnerAuditData plus, when the value lived in
// an external store, what that store kept (design §2.3a.3): whether it was
// purged, and for how many days the organisation can still recover it.
func secretDeleteAuditData(owner string, known bool, rep secretstore.DeleteReport) json.RawMessage {
	if rep.Store == "" {
		return secretOwnerAuditData(owner, known)
	}
	data := map[string]any{"store": rep.Store, "purged": rep.Purged}
	if rep.RecoverableDays > 0 {
		data["recoverable_days"] = rep.RecoverableDays
	}
	return withSecretOwner(data, owner, known)
}

// withSecretOwner adds secretOwnerAuditData's fields to data.
func withSecretOwner(data map[string]any, owner string, known bool) json.RawMessage {
	if owner != "" {
		data["secret_owner"] = owner
		if !known {
			data["owner_known"] = false
		}
	}
	return mustJSON(data)
}

// secretOwnerParam resolves the secret-store namespace PUT, DELETE and the
// LIST endpoint read/write: the caller's own (secretOwnerFromRequest) by
// default, or ?owner=<principal> when the caller is an operator asking about
// a specific member's rows. A non-operator naming ?owner= at all gets a
// CONSTANT 403 — refused before any lookup, so it never varies with whether
// the named principal exists — the same posture handleReassignWorkspace's
// admin-only gate uses for the analogous workspace-ownership query.
//
// The value is resolved, not passed through: a plain verbatim key would match
// exactly ONE identity form, so an admin naming a real
// member by their email, or by a case-variant of their subject, would get 204 and an
// outcome=success audit row while the PUT landed in a namespace nobody reads and
// the DELETE left the live secret in place. ?owner= names a HUMAN; a namespace
// is keyed by the principal that human's own writes stamp
// (secretOwnerFromRequest), and resolveSecretOwner is what maps the one onto the
// other.
func (s *Server) secretOwnerParam(w http.ResponseWriter, r *http.Request) (owner string, known, ok bool) {
	q := strings.TrimSpace(r.URL.Query().Get("owner"))
	if q == "" {
		// The caller's own namespace: known by construction — it is the key
		// their own writes already stamp.
		return s.secretOwnerFromRequest(r), true, true
	}
	if !s.isOperator(r.Context()) {
		s.denyMemberOwnerParam(w, r)
		return "", false, false
	}
	if isSubjectName(q) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonReservedPrincipal, "owner: "+subjectNameReservedMsg)
		return "", false, false
	}
	resolved, known, refusal, err := s.resolveSecretOwner(r.Context(), q)
	if err != nil {
		writeServerError(w, r, "resolve ?owner=", err)
		return "", false, false
	}
	if refusal != "" {
		if r.Method == http.MethodDelete { // the name list is a read, and unaudited
			s.auditOwnerRefusal(r, "secret.delete", chi.URLParam(r, "name"), ownerRefusalReason(refusal))
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, ownerRefusalReason(refusal), refusal)
		return "", false, false
	}
	return resolved, known, true
}

// auditOwnerRefusal records an admin's request refused before it reached any
// namespace — a blank principal, or one naming nobody or several people — as
// outcome denied with its reason. The answer's status is the caller's.
func (s *Server) auditOwnerRefusal(r *http.Request, action, target, reason string) {
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		action, target, "denied", mustJSON(map[string]any{"reason": reason})))
}

// ownerRefusalReason is the audit reason for one of resolveSecretOwner's
// refusals — also reused verbatim by resolveSSHKeyOwner (sshkeys_admin.go),
// the same two-cause shape (#656 slice 2 review round).
func ownerRefusalReason(refusal string) string {
	if refusal == secretOwnerAmbiguousMsg {
		return reasonOwnerAmbiguous
	}
	return reasonOwnerUnresolved
}

// denyMemberOwnerParam answers a non-operator naming ?owner=: a constant 403,
// audited.
//
// Audited, because this is a member reaching for ANOTHER human's credential
// namespace and the row is the only trace it happened. docs/AUDIT-ACTIONS.md's
// contract is "every member denial that isn't a plain foreign-resource 404",
// and a middleware-gated admin route already writes exactly this row for the
// same member — an in-handler gate that stays silent makes the audit trail
// depend on WHERE the refusal happens to live.
//
// SHAPE-IDENTICAL to the middleware's and to getWorkspaceAuthorized's
// in-handler twin: reason from the closed vocabulary, target the path, method
// in the data — and the member-mode marker, which is why the row comes from
// refuse (authz.Datum) rather than a hand-rolled map. It names no namespace:
// the refusal is constant and runs before any lookup, so neither the response
// nor the row can say whether the principal ?owner= asked about exists.
func (s *Server) denyMemberOwnerParam(w http.ResponseWriter, r *http.Request) {
	s.refuse(w, r, authz.Deny(authz.ReasonAdminSurface, r.URL.Path, "?owner= is admin-only"))
}

// secretOwnerUnresolvedMsg is the refusal for an ?owner= email form that pairs
// to no principal this deployment knows. CONSTANT, and it names no value back:
// the point is to tell the admin the write would have gone nowhere, not to echo
// caller-supplied bytes into a response.
const secretOwnerUnresolvedMsg = "?owner= names an email address that no principal on this deployment is known by. " +
	"A secret namespace is keyed by the OIDC subject, so storing under an email the IdP did not make the subject " +
	"would create a namespace the owner's own runs never read — name the subject instead."

// secretOwnerAmbiguousMsg is the refusal for a value that folds onto SEVERAL
// known principals. An OIDC subject is an opaque, case-SENSITIVE string, so a
// deployment may legitimately hold two that differ only by case; guessing which
// one an admin meant would write a credential into the wrong human's namespace,
// which is worse than the miss this file already tracks via owner_known:false.
const secretOwnerAmbiguousMsg = "?owner= matches more than one known principal; name the subject exactly, as the Audit log shows it"

// principalIdentity pairs a stored namespace key (the principal exactly as that
// human's own writes stamp it) with the email their IdP sent alongside it.
type principalIdentity struct{ principal, email string }

// knownPrincipals is the directory a store without PrincipalDirectoryStore
// resolves a person's name against (store.PG reads the same rows inside
// PrincipalsNamed, beside the identity directory and the people an admin created).
//
// api_tokens pairs a principal with an email, and it is already the directory
// revokeAPITokensFor matches a named principal through — using the same rows
// here is what keeps the two admin-facing "name a human" surfaces from
// disagreeing about who was named.
// workspaces.owned_by adds the principals an operator has already acted for,
// subject-form only.
//
// A service identity (service:<name>, #1508) is no person: its tokens and anything it owns never enter
// the directory, so no name resolves onto one and no email pairs with one.
//
// DELIBERATELY NOT capability-grant or governance-assignment subjects: those are
// matched at read time against a caller's sub AND email (capabilitySubjects), so
// a `user` row may hold either form with nothing to pair it to — admitting one
// would let an email become a namespace key again, which is the whole failure.
// It returns what it could read and the error of a list it could not: the
// resolver refuses to act on a partial directory, which could make an ambiguous
// name look unique.
func (s *Server) knownPrincipals(ctx context.Context) ([]principalIdentity, error) {
	if s.cfg.Store == nil {
		return nil, nil
	}
	var out []principalIdentity
	toks, tokErr := s.cfg.Store.ListAPITokens(ctx)
	for _, t := range toks {
		if t.Principal != "" && !isServicePrincipal(t.Principal) {
			out = append(out, principalIdentity{principal: t.Principal, email: t.Email})
		}
	}
	wss, wsErr := s.cfg.Store.ListWorkspaces(ctx)
	for _, ws := range wss {
		if ws.OwnedBy != "" && !isServicePrincipal(ws.OwnedBy) {
			out = append(out, principalIdentity{principal: ws.OwnedBy})
		}
	}
	if err := errors.Join(tokErr, wsErr); err != nil {
		return out, fmt.Errorf("resolve a person: list api tokens and workspaces: %w", err)
	}
	return out, nil
}

// resolveSecretOwner is the one answer to "who is this name" for every route that
// acts on a person an admin names: ?owner= on the secrets routes, the path of
// POST /people/{principal}/erasure (every scope), DELETE /people/{principal}/credentials
// and DELETE /people/{principal}/ssh-keys, and a key domain's user subject. It
// maps the name onto the principal the person's records are kept under, and
// returns an empty refusal when it resolved, or the exact sentence to answer 422
// with. err is a directory that could not be read: nothing acts on a guess.
//
// The answer is store.PrincipalsNamed's, and its order is the design:
//
//  1. An EXACT, case-sensitive principal wins outright: one a sign-in bound, a
//     person an admin created (not yet signed in included), an API token's, a
//     workspace owner's. A subject is an opaque IdP string; when the admin typed
//     one, nothing below can second-guess it, so an email claim that spells a
//     person's principal never turns the name into the claimant.
//  2. The entra:<tenant>:<object> form, from the tenant and object ids a sign-in
//     or an admin recorded, never from claim text.
//  3. Every DISTINCT principal the value case-folds onto. Exactly one ⇒ that
//     principal — this is what makes ?owner=Alice reach alice's own namespace
//     instead of minting a second one beside it. More than one ⇒ REFUSED: two
//     subjects differing only by case is legal.
//  4. For a value with an @ only, the emails a sign-in, an API token or a
//     pre-created person carries, all of them together (the dual-identity rule
//     capabilitySubjects and revokeAPITokensFor apply). One principal ⇒ that
//     principal; several ⇒ REFUSED as ambiguous, so a person whose email someone
//     else also claims is named by subject, never resolved to the claimant. An
//     email is claim text, so a value with no @ is never matched against one.
//  5. Still nothing, and it is email-shaped ⇒ REFUSED. An "@" value that pairs to no
//     principal cannot be a subject this deployment issues, so writing it could
//     only name a namespace the owner never uses. A bare value is taken
//     verbatim: a person nobody recorded can still hold a namespace an admin must
//     be able to remove credentials from.
//
// The second return says whether the value RESOLVED or was taken verbatim in
// case 5. Verbatim is a deliberate affordance, but it is indistinguishable, from
// the outside, from a typo. So the caller stamps owner_known:false and the log
// can tell the two apart afterwards. The STATUS is unchanged: refusing here would
// break the affordance.
func (s *Server) resolveSecretOwner(ctx context.Context, v string) (owner string, known bool, refusal string, err error) {
	dir, ok := s.cfg.Store.(store.PrincipalDirectoryStore)
	if !ok {
		var directory []principalIdentity
		if directory, err = s.knownPrincipals(ctx); err != nil {
			return "", false, "", err
		}
		owner, known, refusal = resolvePrincipal(directory, v)
		return owner, known, refusal, nil
	}
	found, err := dir.PrincipalsNamed(ctx, v)
	switch {
	case err != nil:
		return "", false, "", err
	case len(found) == 1:
		return found[0], true, "", nil
	case len(found) > 1:
		return "", false, secretOwnerAmbiguousMsg, nil
	case strings.Contains(v, "@"):
		return "", false, secretOwnerUnresolvedMsg, nil
	}
	return v, false, "", nil
}

// resolvePrincipal is resolveSecretOwner's order over a directory read from a
// store without PrincipalDirectoryStore.
func resolvePrincipal(directory []principalIdentity, v string) (owner string, known bool, refusal string) {
	for _, p := range directory {
		if p.principal == v {
			return v, true, ""
		}
	}
	for _, byEmail := range []bool{false, true} {
		if byEmail && !strings.Contains(v, "@") {
			break // an email is claim text: only an email-shaped value is matched against one
		}
		switch hits := foldedPrincipals(directory, v, byEmail); len(hits) {
		case 1:
			return hits[0], true, ""
		case 0:
		default:
			return "", false, secretOwnerAmbiguousMsg
		}
	}
	if strings.Contains(v, "@") {
		return "", false, secretOwnerUnresolvedMsg
	}
	return v, false, ""
}

// foldedPrincipals returns the DISTINCT stored principals whose own subject
// (byEmail=false) or paired email (byEmail=true) equals v case-insensitively.
// Distinct by the PRINCIPAL string, since one human commonly appears in the
// directory several times (one row per api token, plus each owned workspace)
// and those repeats are not an ambiguity.
func foldedPrincipals(known []principalIdentity, v string, byEmail bool) []string {
	var out []string
	for _, p := range known {
		field := p.principal
		if byEmail {
			field = p.email
		}
		if field == "" || !strings.EqualFold(field, v) {
			continue
		}
		if !slices.Contains(out, p.principal) {
			out = append(out, p.principal)
		}
	}
	return out
}

// crossOwnerDeleteHitsARow reports whether the named namespace actually holds
// name, writing the 404 and a failure audit row when it does not. Only the
// explicit ?owner= arm calls it (handleDeleteSecret's own doc says why).
//
// A List failure is fail-OPEN (proceed to the Delete): a store that cannot
// answer "does this row exist" must not turn a legitimate revoke into a 404 —
// the Delete below reports a real store failure on its own.
func (s *Server) crossOwnerDeleteHitsARow(w http.ResponseWriter, r *http.Request, owner, name string) bool {
	names, err := s.cfg.Secrets.For(owner).List(r.Context())
	if err != nil || slices.Contains(names, name) {
		return true
	}
	writeErrorReason(w, http.StatusNotFound, reasonSecretNotFound, "that owner holds no secret by that name")
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"secret.delete", name, "failure", mustJSON(map[string]any{
			"secret_owner": owner, "reason": "not_found",
		})))
	return false
}

// secretOwnerAuditData is the secret.write/secret.delete audit Data: nil for
// an operator-namespace write (byte-identical to pre-0050), or
// {"secret_owner": owner} otherwise — a member's own PUT/DELETE and an
// admin's ?owner= cross-write alike. Unlike workspace_owner.go's
// auditWorkspaceDataFor (which stamps only when the actor and the owner
// differ), this stamps on EVERY non-"" owner: which namespace a secret write
// landed in is the whole point of the marker, including a member's own
// ordinary write.
// owner_known:false is added when an admin's DELETE ?owner= namespace was
// taken VERBATIM because it matched no principal this deployment knows (a PUT
// no longer takes ?owner=, so a write never carries it). The delete still
// answers, but a typo's namespace is byte-identical to a real one nobody has
// seen yet; the marker is what lets the log tell the two apart afterwards. It
// is ABSENT (not `true`) for every resolved owner, so an auditor filters on
// the key.
func secretOwnerAuditData(owner string, known bool) json.RawMessage {
	if owner == "" {
		return nil
	}
	data := map[string]any{"secret_owner": owner}
	if !known {
		data["owner_known"] = false
	}
	return mustJSON(data)
}

// handleListSecrets returns {"names": [...], "mine": [...]} — never values.
// Reserved platform-internal keys (reservedSecretNames: wardyn-signing-key,
// wardyn-session-key) are EXCLUDED from both: they back identity/session
// handling and are not user-managed, so surfacing their names is an
// unnecessary leak (and they are already non-writable/non-deletable via the
// API).
//
// `mine` is always the queried namespace's own rows (the caller's, or one
// member's via admin ?owner=) — operator ⇒ mine == names.
//
// `names` keeps its original meaning for an admin (this endpoint's three
// existing UI callers are unchanged): the operator namespace, or one
// member's own rows with ?owner=. For a MEMBER it narrows to the
// operator-owned names an eligible grant in the operator's ceiling actually
// PAIRS with (userVisibleOperatorSecretNames), closing a name-enumeration
// gap the flat namespace had — capSeamAllowed(capSecret, n) alone
// passed everything through whenever that capability was unenforced (the
// default), so a member could list every operator secret's name regardless
// of any grant. Narrowed HERE and not in listUserSecretNames, which also
// feeds the setup checklist and presentSecretNames: those compute whether the
// DEPLOYMENT is provisioned, and a member's own grants must not make an
// operator's secret read as missing.
func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	// The list is a READ: an unresolved namespace simply has no rows, and the
	// marker belongs on the writes that create one.
	owner, _, ok := s.secretOwnerParam(w, r)
	if !ok {
		return
	}
	mine, err := reservedFilteredSecretNames(ctx, s.cfg.Secrets.For(owner))
	if err != nil {
		writeServerError(w, r, "list secrets", err)
		return
	}
	names := mine
	if !s.isOperator(ctx) {
		names, err = s.userVisibleOperatorSecretNames(ctx)
		if err != nil {
			// writeCeilingErrorPrefixed, not a hand-pasted prefix: the
			// stale-snapshot arm has to reach the member with the REMEDY
			// (groupsSnapshotStaleMsg), and "list secrets: " + err.Error()
			// published the bare `groups_snapshot_stale` sentinel instead — an
			// internal identifier for a condition a member cannot clear without
			// being told how. Same 403 as before; a plain store failure still
			// 500s under this seam's own prefix.
			writeCeilingErrorPrefixed(w, r, "list secrets: ", err)
			return
		}
	}
	// The one unaudited verb on an audited surface. `?owner=` is admin-only
	// (secretOwnerParam) and every WRITE through it stamps secret_owner —
	// secret.write and secret.delete both do. The read did not, so an admin
	// could enumerate another human's secret namespace and leave nothing an
	// investigator could find afterwards, on the same query parameter whose
	// writes are attributable. The asymmetry is the finding: not that a read is
	// unlogged in general, but that this read is the only verb on this surface
	// that was.
	//
	// Names, not values, and the row says so. reservedFilteredSecretNames
	// returns store.List — identifiers only; no value is read, decrypted or
	// returned here (value resolution is secret.read, at injection time, which
	// is a different action carrying grant_id/jti). So this records an
	// ENUMERATION of a namespace, which is what an investigator asking "who
	// looked at Bob's secrets" needs, without overclaiming disclosure.
	//
	// Only the EXPLICIT ?owner= surface is audited. A member listing their own
	// namespace is the ordinary console poll on every page load; auditing that
	// would bury the cross-user reads this row exists for. Count only, never
	// the names — a secret name is operator-authored but still an identifier
	// the trail has no reason to index (the same count/shape-only rule
	// auditWorkspaceData follows).
	if r.URL.Query().Get("owner") != "" {
		s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
			"secret.list", owner, "success", mustJSON(map[string]any{
				"secret_owner": owner,
				// The FULL count, not the page window below: this row records
				// enumeration size for an investigator, not response size.
				"names": len(mine),
			})))
	}
	// Paginated by ?limit=&offset= (see parseListPage), same uniform contract as
	// every other list route (#657). names and mine are two independent lists
	// (an admin's names == mine; a member's names is the grant-paired operator
	// view) windowed by the SAME page — secretsMaxPerOwner (100) already bounds
	// either one, so truncation is expected to be rare, not the common case.
	namesPage, namesTruncated := pageWindow(names, page.Offset, page.Limit)
	minePage, mineTruncated := pageWindow(mine, page.Offset, page.Limit)
	if namesTruncated || mineTruncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, map[string]any{"names": namesPage, "mine": minePage})
}

// userVisibleOperatorSecretNames is handleListSecrets' member-facing
// `names`: the reserved-filtered OPERATOR secret names an eligible grant in
// THIS CALLER'S ceiling actually pairs
// with a host — storedSecretGrantPairing is the same extraction
// filterUserGrants uses to decide whether a MEMBER's own inline grant is
// eligible-listed — narrowed further by the existing capSeamAllowed(capSecret,
// …) gate once an operator enforces it. Ceiling-pairing is unconditional
// (closes the name-enumeration gap regardless of enforcement); the capability
// gate on top only ever narrows more.
//
// The caller's ceiling, not Config.DefaultPolicy's (effectiveCeiling): this
// list is precisely "which operator secrets may I ask for", and a governance
// profile that narrows a member's eligible grants has to narrow the menu with
// it — otherwise the console offers names their own run would then drop, which
// reads as a bug and teaches members to ignore the list. It uses the SAME
// grant list filterUserGrants enforces, so what is shown and what is
// accepted cannot drift.
func (s *Server) userVisibleOperatorSecretNames(ctx context.Context) ([]string, error) {
	ceiling, cerr := s.effectiveCeiling(ctx)
	if cerr != nil {
		return nil, cerr
	}
	all, err := reservedFilteredSecretNames(ctx, s.cfg.Secrets.For(""))
	if err != nil {
		return nil, err
	}
	paired := map[string]bool{}
	for _, g := range ceiling.Spec.EligibleGrants {
		_, secretRef, knownHostsRef, covered, derr := storedSecretGrantPairing(g)
		if !covered || derr != nil {
			continue
		}
		if secretRef != "" {
			paired[secretRef] = true
		}
		if knownHostsRef != "" {
			paired[knownHostsRef] = true
		}
	}
	// The same batch narrowUserInlinePolicy uses. N here is OPERATOR-controlled
	// (the deployment's stored secret names, intersected with the ceiling's
	// paired grants) rather than caller-controlled, so this was hygiene and not
	// the availability defect capBatch was written for — but it is the identical
	// "2N round trips over a list" shape, and leaving one copy standing is how
	// the next reader concludes the pattern is fine.
	cap := s.newCapBatch(ctx)
	kept := all[:0:0]
	for _, n := range all {
		if !paired[n] {
			continue
		}
		ok, cerr := cap.allowed(ctx, capSecret, n)
		if cerr != nil {
			return nil, cerr
		}
		if ok {
			kept = append(kept, n)
		}
	}
	return kept, nil
}

// listUserSecretNames returns the OPERATOR namespace's present secret NAMES
// (never values) with the reserved platform-internal keys (wardyn-signing-key,
// wardyn-session-key) excluded. Shared by handleSetupStatus and
// presentSecretNames — both compute whether the DEPLOYMENT is provisioned, an
// operator-wide question, so this deliberately stays on For("") rather than
// taking a caller's own namespace (handleListSecrets' `mine` is that read).
func (s *Server) listUserSecretNames(ctx context.Context) ([]string, error) {
	return reservedFilteredSecretNames(ctx, s.cfg.Secrets.For(""))
}

// reservedFilteredSecretNames lists store's names with the platform-reserved
// keys excluded — the one loop listUserSecretNames (operator namespace) and
// handleListSecrets' `mine` (any namespace) both need.
func reservedFilteredSecretNames(ctx context.Context, store secretstore.Store) ([]string, error) {
	all, err := store.List(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(all))
	for _, n := range all {
		if secretsAPIReserved(n) {
			continue
		}
		names = append(names, n)
	}
	return names, nil
}

// presentSecretNames is listUserSecretNames as a name→present lookup: the ONE
// map every secret-aware verdict is computed from (compose, preflight, the
// record lane's api-key fallback), so the checklist's present/missing verdicts
// can never disagree with the launch-time secret gate. Best-effort by design —
// no secret store or a list error yields an empty (never nil) map, i.e. "no
// secrets present", which fails those verdicts CLOSED. Operator namespace
// only, via listUserSecretNames — these are deployment-provisioning verdicts,
// not a per-caller view.
func (s *Server) presentSecretNames(ctx context.Context) map[string]bool {
	present := map[string]bool{}
	if s.cfg.Secrets == nil {
		return present
	}
	names, err := s.listUserSecretNames(ctx)
	if err != nil {
		return present
	}
	for _, n := range names {
		present[n] = true
	}
	return present
}

// presentSecretNamesFor widens presentSecretNames to a caller's own namespace:
// the operator names UNION owner's own reserved-filtered names (For(owner).List
// — own rows only, never another member's). owner == "" collapses to exactly
// presentSecretNames (the byte-identical-for-operators case). A stored model
// key is no model-access path since 0.8.2 (retiredModelCredentialNames above).
func (s *Server) presentSecretNamesFor(ctx context.Context, owner string) map[string]bool {
	present := s.presentSecretNames(ctx)
	if owner == "" || s.cfg.Secrets == nil {
		return present
	}
	names, err := reservedFilteredSecretNames(ctx, s.cfg.Secrets.For(owner))
	if err != nil {
		return present
	}
	for _, n := range names {
		present[n] = true
	}
	return present
}

// ownsSecret reports whether owner holds their OWN secret named name — a
// names-only For(owner).List (own rows only, never the operator fallback Get
// would give), so a member's ownership claim is provable, never merely
// unrefuted. owner == "" (an operator) never "owns" anything by this path —
// operator material is governed by the ceiling, not ownership.
//
// A store fault answers errSecretStoreUnavailable (the cause is logged), never
// "not owned": the person holds the secret as far as anyone knows, and the
// caller refuses with the fixed retryable 503 rather than "unknown secret".
//
// ponytail: one List call per invocation, no per-request cache — a member's
// inline policy carries a handful of grants at most, so this never runs in a
// loop large enough to matter; add a cache if a caller ever iterates hundreds.
func (s *Server) ownsSecret(ctx context.Context, owner, name string) (bool, error) {
	if owner == "" || name == "" || s.cfg.Secrets == nil {
		return false, nil
	}
	names, err := s.cfg.Secrets.For(owner).List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "api: list a person's own secrets for an ownership check", slog.Any("err", err))
		return false, errSecretStoreUnavailable
	}
	return slices.Contains(names, name), nil
}

// formatInjectionValue applies an injection rule's Format ("%s"-style) to the
// secret. An empty format means the raw secret value.
func formatInjectionValue(format string, secret []byte) string {
	if format == "" {
		return string(secret)
	}
	return fmt.Sprintf(format, string(secret))
}
