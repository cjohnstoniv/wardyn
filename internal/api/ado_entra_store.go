// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// ado_entra_store.go owns the STORED half of a per-user Azure DevOps sign-in: the blob, its per-principal namespace discipline, and the
// control-plane-owned redemption that turns its refresh token into a narrowed access token.
//
// WHY THE CONTROL PLANE REDEEMS. Entra ROTATES the refresh token on every redemption: the response carries a new one and the presented one
// stops working. Anything that redeems and then dies (a sandbox with an ephemeral home directory, a per-request helper) loses the rotated
// token while the stored one is already spent, leaving a permanently dead credential that setup status keeps calling renewable. Wardyn is the
// only party that can PERSIST the rotation, so it is the only party that may redeem: one refresher per credential, single-flight per owner,
// the same single-owner rule the captured AWS SSO lane states for itself.
//
// WHY THE READ LISTS FIRST. Store.For(owner).Get FALLS BACK to the operator's row by contract, so a plain For(owner).Get would serve an
// ADMIN's captured Azure DevOps session to a member who has captured nothing, the substitution a per-person credential exists to refuse. Every
// read here lists the owner's own namespace first and returns absent unless the name is in it, as the AWS SSO read does.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/clientassertion"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoEntraProviderPrefix is the reserved-name segment identifying this lane's
// blobs. The full name is adoEntraSecretName's, and it lands inside the
// `wardyn-harness-*-oauth` PATTERN reservedSecret already seals — so the
// generic secrets API cannot read, overwrite or delete one, and no credential
// sink will resolve it as a raw value, without a new entry anywhere.
const adoEntraProviderPrefix = "ado"

// adoEntraRowIDPattern is the grammar a provider row id must satisfy before it
// is concatenated into a secret name. A row id is operator-supplied data, and a
// name is a key in a shared namespace: an unchecked one could collide with
// a different reserved name (a trailing "-oauth", an embedded
// "wardyn-harness-") or carry whitespace a store key must not hold. Checked at
// every door rather than trusted from the row.
var adoEntraRowIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// adoEntraRedeemTimeout bounds ONE token request. A caller is waiting on it, so
// an unresponsive authority must fail the lane rather than hang the caller.
const adoEntraRedeemTimeout = 10 * time.Second

// adoEntraMaxScopes is how many scopes one request may name. It is a bound on a
// caller-supplied slice that is joined into a request, not a policy: the
// ceiling itself is the provider row's, and this only stops an unbounded list
// from being composed into a URL.
const adoEntraMaxScopes = 32

// The Entra error identifiers this lane classifies on. The OAuth `error` code
// alone is not enough: a consent refusal arrives as `invalid_grant` on some
// paths and `consent_required` on others, and only the AADSTS number in the
// description tells them apart. Treating a consent refusal as a dead credential
// would sign a whole estate out over an admin toggling one app permission.
const (
	// entraConsentRequiredCode is "the user or administrator has not consented
	// to use the application" — the scope was never granted, or the grant was
	// revoked. The remedy is a new interactive sign-in, not a retry.
	entraConsentRequiredCode = "AADSTS65001"
	// entraOAuthConsentRequired / entraOAuthInteractionRequired are the two
	// OAuth codes with the same meanings.
	entraOAuthConsentRequired     = "consent_required"
	entraOAuthInteractionRequired = "interaction_required"
	// entraOAuthLoginRequired is OpenID Connect's "the person has to sign in again", the same remedy.
	entraOAuthLoginRequired = "login_required"
)

// The failure classes a caller answers differently, as sentinels so a
// caller can switch on them with errors.Is and a log line still names the code
// the authority sent.
//
// They are DISTINCT because the answers are: a dead credential must be
// re-captured, a consent refusal needs an admin or a fresh consent prompt, an
// interaction refusal needs the human at a keyboard on a compliant device, and
// an unavailable authority needs nothing but a retry, and a store that refuses
// the stored sign-in must stop its use at once. Collapsing any pair of
// them turns a transient outage into a fleet-wide re-sign-in.
var (
	// ErrADOEntraNotCaptured: this principal has no stored Azure DevOps
	// sign-in. Distinct from a dead one — nothing was ever there.
	ErrADOEntraNotCaptured = errors.New("no Azure DevOps sign-in has been captured for this principal")
	// ErrADOEntraDeadCredential: the refresh token is gone (revoked, expired,
	// or already rotated away). Nothing Wardyn can do renews it.
	ErrADOEntraDeadCredential = errors.New("the captured Azure DevOps sign-in can no longer be renewed")
	// ErrADOEntraConsentRequired: the app is not consented for what was asked.
	ErrADOEntraConsentRequired = errors.New("access to Azure DevOps requires consent that has not been granted")
	// ErrADOEntraInteractionRequired: a Conditional Access policy wants the
	// human present. A control-plane renewal structurally cannot satisfy it.
	ErrADOEntraInteractionRequired = errors.New("access to Azure DevOps requires interactive sign-in")
	// ErrADOEntraUnavailable: the request did not complete, or completed
	// unusably. The credential is untouched and the next attempt redeems it
	// normally.
	ErrADOEntraUnavailable = errors.New("renewing the captured Azure DevOps sign-in did not complete")
	// ErrADOEntraStoreRefused: the secret store answered and refused the
	// stored sign-in (moved, changed at the store, or Wardyn's access to it
	// revoked). Definitive, unlike ErrADOEntraUnavailable: a store that refuses
	// must stop the run's use of the credential at once (credential-storage
	// design K8, rule 21).
	ErrADOEntraStoreRefused = errors.New("the secret store refused the captured Azure DevOps sign-in")
)

// ADOEntraFailure is the same classes as a machine-readable label, for a
// caller that puts the class in a refusal body or an audit row rather than
// branching on it. "" means no failure.
type ADOEntraFailure string

const (
	ADOEntraFailureNone                ADOEntraFailure = ""
	ADOEntraFailureNotCaptured         ADOEntraFailure = "not_captured"
	ADOEntraFailureDeadCredential      ADOEntraFailure = "dead_credential"
	ADOEntraFailureConsentRequired     ADOEntraFailure = "consent_required"
	ADOEntraFailureInteractionRequired ADOEntraFailure = "interaction_required"
	ADOEntraFailureUnavailable         ADOEntraFailure = "unavailable"
	ADOEntraFailureStoreRefused        ADOEntraFailure = "store_refused"
)

// ADOEntraClassify maps an error from this lane onto its class. An error from
// somewhere else classifies as unavailable — the one class that means "nothing
// about the credential is known to be wrong", which is the safe reading of an
// error this function does not recognise.
func ADOEntraClassify(err error) ADOEntraFailure {
	switch {
	case err == nil:
		return ADOEntraFailureNone
	case errors.Is(err, ErrADOEntraNotCaptured):
		return ADOEntraFailureNotCaptured
	case errors.Is(err, ErrADOEntraDeadCredential):
		return ADOEntraFailureDeadCredential
	case errors.Is(err, ErrADOEntraConsentRequired):
		return ADOEntraFailureConsentRequired
	case errors.Is(err, ErrADOEntraInteractionRequired):
		return ADOEntraFailureInteractionRequired
	case errors.Is(err, ErrADOEntraStoreRefused):
		return ADOEntraFailureStoreRefused
	default:
		return ADOEntraFailureUnavailable
	}
}

// adoEntraBlob is the stored credential. It holds NO access token: access
// tokens are minted per use, for the narrowest scope subset the caller needs,
// and storing one would only add a second thing to leak and to keep fresh.
//
// Scopes is the CONSENTED ceiling this sign-in was captured with, not the last
// subset redeemed against it: narrowing one redemption never narrows the
// consent behind it, so the set has to survive.
type adoEntraBlob struct {
	RefreshToken string `json:"refresh_token"`
	// Scopes is the granted scope set the capture's own token response
	// reported — what the authority SAID it gave, never what was requested.
	Scopes []string `json:"scopes"`
	// ExpiresAt is the expiry of the access token the last successful exchange
	// returned. It is a FRESHNESS signal, not the refresh token's own lifetime
	// (Entra publishes none): a credential whose ExpiresAt is long past has
	// simply not been used lately, which is not the same as dead.
	ExpiresAt time.Time `json:"expires_at"`
	TenantID  string    `json:"tenant_id"`
	ClientID  string    `json:"client_id"`
	// Subject is the id_token subject the capture bound this credential to —
	// the session subject it matched. Stored so a later read can prove the
	// binding still holds without another sign-in.
	Subject    string    `json:"subject"`
	CapturedAt time.Time `json:"captured_at"`
	// CapturedDBAt is CapturedAt on the database's clock, read by the server that captured the sign-in
	// (databaseStamp), so any server can compare it with a database stamp such as requested_at. Absent on a
	// capture stored before it existed, when that clock could not be read, or after a server without the field
	// rewrote the blob: signedInAfter then never counts it.
	CapturedDBAt time.Time `json:"captured_db_at,omitzero"`
	// Source names HOW this credential arrived, so a review can tell a
	// browser sign-in from one captured at console login: adoEntraSourceSignIn
	// or adoEntraSourceLogin (ado_entra_login.go).
	Source string `json:"source"`
	// RenewedAt is when the stored refresh token was last rotated. Absent on a
	// credential that has never been redeemed.
	RenewedAt time.Time `json:"renewed_at,omitempty"`
	// DeadAt is when a renewal last met a refusal no renewal gets past while
	// the refresh token lives: a Conditional Access policy wants the person
	// present. (A dead refresh token is deleted instead, noteEntraSignInEnded;
	// a blob stored before 0.8 may still carry dead_credential.) It lives on the blob, not in a table, so /me/scm-access and the
	// launch gate can say expired_signin before the next run fails at its
	// sidecar's boot. A fresh capture writes a blob without it; a renewal that
	// succeeds later clears it.
	DeadAt time.Time `json:"dead_at,omitzero"`
	// DeadReason is the class that set DeadAt (dead_credential or
	// interaction_required).
	DeadReason ADOEntraFailure `json:"dead_reason,omitempty"`
	// MintBlockedAt is when Azure DevOps last refused to create a token for
	// this person on policy grounds (mintADOPAT); the next token created
	// clears it.
	MintBlockedAt time.Time `json:"mint_blocked_at,omitzero"`
	// Issuer and IDPSubject are an endpoint sign-in's authority and the subject it knows the person by,
	// kept so a review can say which platform account a person connected. Entra blobs carry neither, and an
	// endpoint sign-in captured under require_id_token false holds neither (IDTokenNotRequired).
	Issuer     string `json:"issuer,omitempty"`
	IDPSubject string `json:"idp_sub,omitempty"`
	// CaptureDigest is the provider address and token URL an endpoint sign-in was captured for
	// (endpointOIDCCaptureDigest). A redemption posts the refresh token only while it matches; an endpoint
	// sign-in without one reads as no sign-in. Entra blobs carry none.
	CaptureDigest string `json:"capture_digest,omitempty"`
	// IDTokenNotRequired marks an endpoint sign-in captured under require_id_token false: it holds no issuer
	// (no identity token was read), and valid() accepts it in that issuer's place.
	IDTokenNotRequired bool `json:"id_token_not_required,omitempty"`
}

// signInEnded reports whether the last renewal found this sign-in unusable
// until the person signs in again.
func (b adoEntraBlob) signInEnded() bool { return !b.DeadAt.IsZero() }

// signedInAfter reports whether b was captured after at, a database stamp (an approval's requested_at), by the
// capture's own database stamp, whichever server reads it. A capture with no stamp never counts: its time is one
// server's clock, which this one cannot place against the database's, so the request stays pending until a stamped
// sign-in arrives.
func (b adoEntraBlob) signedInAfter(at time.Time) bool {
	return !b.CapturedDBAt.IsZero() && b.CapturedDBAt.After(at)
}

// adoEntraSourceSignIn marks the interactive browser sign-in this package
// serves; adoEntraSourceLogin (ado_entra_login.go) marks one captured at
// console login.
const adoEntraSourceSignIn = "signin"

// valid is the SHAPE check every read applies: a blob missing any of these can
// never redeem, so serving it as "connected" would report access this
// deployment does not have. Not authentication — the authority is the only
// oracle for that.
func (b adoEntraBlob) valid() bool {
	return b.RefreshToken != "" && len(b.Scopes) > 0 && (b.TenantID != "" || b.Issuer != "" || b.IDTokenNotRequired) && b.ClientID != "" && b.Subject != ""
}

// adoEntraSecretName is the reserved store name holding one provider row's
// captured sign-in. The row id is in the name because a deployment may offer
// more than one Azure DevOps organisation, each its own app registration and
// its own consent — one name per row, so two rows can never overwrite each
// other's credential.
//
// Callers must have validated rowID (adoEntraValidRowID) first; an invalid one
// panics rather than composing a name, because every door checks and a
// composed name is a key in a namespace shared with every other reserved
// secret.
func adoEntraSecretName(rowID string) string {
	if !adoEntraValidRowID(rowID) {
		panic("api: adoEntraSecretName called with an unvalidated provider row id")
	}
	return "wardyn-harness-" + adoEntraProviderPrefix + "-" + rowID + "-oauth"
}

// adoEntraRowIDFromSecretName is adoEntraSecretName's inverse: the row id a stored
// name belongs to, or ok=false for a name that is not an Azure DevOps sign-in.
func adoEntraRowIDFromSecretName(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, "wardyn-harness-"+adoEntraProviderPrefix+"-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, "-oauth")
	if !ok || !adoEntraValidRowID(id) {
		return "", false
	}
	return id, true
}

// adoEntraValidRowID reports whether rowID may be composed into a secret name.
func adoEntraValidRowID(rowID string) bool {
	if !adoEntraRowIDPattern.MatchString(rowID) {
		return false
	}
	// A row id that itself ends in the reserved suffix, or carries the reserved
	// prefix, could be spelled so that two different rows produce one name.
	return !strings.HasSuffix(rowID, "-oauth") && !strings.Contains(rowID, "wardyn-harness-")
}

// readADOEntraBlob loads owner's captured sign-in for one provider row.
//
// The LIST comes first and is the whole reason this is not a one-liner: the
// owner view's Get falls back to the operator's row by contract, so without the
// list an operator's captured session would be served to any member who has
// captured nothing. The Get then runs under secretstore.GrantRead(ctx, true), so
// a row deleted after the List reads as absent too. For("").List() is never consulted, so the owner's own rows
// are all this can see. An empty owner is refused outright rather than read as
// the operator namespace: this credential is per-person by construction, and
// there is no principal to read it for.
func (s *Server) readADOEntraBlob(ctx context.Context, owner, rowID string) (adoEntraBlob, bool, error) {
	if s.cfg.Secrets == nil || owner == "" {
		return adoEntraBlob{}, false, nil
	}
	if !adoEntraValidRowID(rowID) {
		return adoEntraBlob{}, false, fmt.Errorf("azure devops provider row id %q is not a usable store name", rowID)
	}
	return s.readEntraBlob(ctx, owner, adoCapture(ADOEntraConfig{RowID: rowID}))
}

// entraRevision is the revision of owner's own stored sign-in row, for the
// compare-and-set of the Put that follows a redemption. guarded is false when
// the store keeps none (a test double) or there is no owner to read for.
func (s *Server) entraRevision(ctx context.Context, owner string, ec entraCapture) (rev string, guarded bool, err error) {
	if s.cfg.Secrets == nil || owner == "" {
		return "", false, nil
	}
	rev, guarded, err = secretstore.RevisionOf(ctx, s.cfg.Secrets.For(owner), ec.secretName)
	if err != nil {
		return "", false, fmt.Errorf("read %s sign-in revision: %w", ec.label(), err)
	}
	return rev, guarded, nil
}

// readEntraBlob is readADOEntraBlob's body for any kind's capture: the same
// own-namespace list-then-get, keyed by the capture's sealed name.
func (s *Server) readEntraBlob(ctx context.Context, owner string, ec entraCapture) (adoEntraBlob, bool, error) {
	if s.cfg.Secrets == nil || owner == "" {
		return adoEntraBlob{}, false, nil
	}
	name := ec.secretName
	label := ec.label()
	st := s.cfg.Secrets.For(owner)
	own, err := st.List(ctx)
	if err != nil {
		return adoEntraBlob{}, false, fmt.Errorf("list own %s sign-in: %w", label, err)
	}
	if !slices.Contains(own, name) {
		return adoEntraBlob{}, false, nil
	}
	readCtx, _ := secretstore.GrantRead(ctx, true) // own row only, even when it is deleted after the List
	raw, err := st.Get(readCtx, name)
	if errors.Is(err, secretstore.ErrNotFound) {
		return adoEntraBlob{}, false, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: read the captured sign-in from the secret store failed",
			slog.String("kind", string(ec.kind)), slog.String("row", ec.logRow()), slog.Any("err", err))
		return adoEntraBlob{}, false, fmt.Errorf("read %s sign-in: %w", label, err)
	}
	var blob adoEntraBlob
	if err := json.Unmarshal(raw, &blob); err != nil {
		return adoEntraBlob{}, false, fmt.Errorf("parse %s sign-in blob: %w", label, err)
	}
	if !blob.valid() {
		return adoEntraBlob{}, false, nil
	}
	return blob, true, nil
}

// storeADOEntraBlob persists owner's captured sign-in. Put never falls back (it
// is scoped to the view's own row by contract), so no list dance is needed
// here — but it DOES need a non-empty owner, or the write would land in the
// operator namespace and hand every member one person's credential.
func (s *Server) storeADOEntraBlob(ctx context.Context, owner, rowID string, blob adoEntraBlob) error {
	if s.cfg.Secrets == nil {
		return fmt.Errorf("no secret store configured")
	}
	if owner == "" {
		return fmt.Errorf("a captured azure devops sign-in has no owner to store it under")
	}
	if !adoEntraValidRowID(rowID) {
		return fmt.Errorf("azure devops provider row id %q is not a usable store name", rowID)
	}
	return s.storeEntraBlob(ctx, owner, adoCapture(ADOEntraConfig{RowID: rowID}), blob)
}

// storeEntraBlob is storeADOEntraBlob's body for any kind's capture.
func (s *Server) storeEntraBlob(ctx context.Context, owner string, ec entraCapture, blob adoEntraBlob) error {
	if s.cfg.Secrets == nil {
		return fmt.Errorf("no secret store configured")
	}
	if owner == "" {
		return fmt.Errorf("a captured %s sign-in has no owner to store it under", ec.label())
	}
	raw, err := json.Marshal(blob)
	if err != nil {
		return fmt.Errorf("marshal %s sign-in blob: %w", ec.label(), err)
	}
	err = s.putOwned(ctx, owner, func(ctx context.Context) error { return s.cfg.Secrets.For(owner).Put(ctx, ec.secretName, raw) })
	s.auditRowNotWritten(ctx, err, types.ActorSystem, "wardynd", owner, ec.secretName)
	return err
}

// ── redemption ──────────────────────────────────────────────────────────────

// ADOEntraAccess is one minted access token and what it may do.
//
// Scopes is THE GRANTED SET THE AUTHORITY REPORTED, and a caller must read it
// rather than assume it got what it asked for: measured against a real tenant,
// Entra ignores a narrowing request for the Azure DevOps resource and issues a
// token carrying every scope the person consented to. The token is therefore
// the person's own identity with all of their consent, not a per-run
// capability — what bounds a run is Wardyn's own check in front of the
// resource. This field is the only honest evidence of what a token can do, and
// it is what a caller should record.
type ADOEntraAccess struct {
	AccessToken string
	Scopes      []string
	ExpiresAt   time.Time
}

// lockADOSignIn is the per-owner single-flight lock, across replicas. Keyed by
// owner AND row, so two people redeeming at once never serialise behind each
// other while two redemptions for the SAME person and row always do — which is
// what keeps one rotating refresh token from being spent twice. It returns the
// context the guarded work must use (cancelled if the lock is lost) and the
// release. A lock that cannot be taken is an error, never a pass-through; a
// redemption turns it into ErrADOEntraUnavailable (lockADOSignInRedeem).
func (s *Server) lockADOSignIn(ctx context.Context, owner, rowID string) (context.Context, func(), error) {
	return s.lock(ctx, db.ADOSignInLockClass, owner, rowID)
}

// lockADOSignInRedeem is lockADOSignIn for a redemption: a lock it cannot take
// is the transient ErrADOEntraUnavailable, the same answer an authority that
// did not respond gets, so the credential is not graded dead and the caller
// retries.
func (s *Server) lockADOSignInRedeem(ctx context.Context, owner, rowID string) (context.Context, func(), error) {
	lctx, unlock, err := s.lockADOSignIn(ctx, owner, rowID)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: could not take the sign-in renewal lock: %w", ErrADOEntraUnavailable, err)
	}
	return lctx, unlock, nil
}

// RedeemADOEntraAccess mints an Azure DevOps access token for owner, REQUESTING only the scopes named.
//
// IT DOES NOT PROMISE A NARROW TOKEN, and no caller may act as though it does. Measured against a real tenant, Entra ignores the requested
// subset for the Azure DevOps resource: the token comes back carrying every scope the person consented to. The subset is still sent because
// that is what a correct client sends and it would narrow if this ever changes, but a caller must build on the returned ADOEntraAccess.Scopes,
// and the layer that bounds a run is Wardyn's own capability check in front of the resource, not the token. `.default` is refused regardless:
// it asks for every permission the application holds rather than naming anything.
//
// SINGLE-FLIGHT, and the read happens INSIDE the lock: a second caller that had already read the pre-rotation blob would otherwise redeem the
// spent token, take an invalid_grant, and classify a good credential as dead. A Put that fails AFTER a successful redeem does NOT fail the
// caller: the rotated token is already live at Entra and the presented one is already spent, so refusing would throw away a credential we
// hold. The caller is served from memory and the persist failure is logged; the next caller finds the stored token dead and says so honestly.
func (s *Server) RedeemADOEntraAccess(ctx context.Context, cfg ADOEntraConfig, owner string, scopes []string) (ADOEntraAccess, error) {
	if err := adoEntraRedeemable(cfg, owner, scopes); err != nil {
		return ADOEntraAccess{}, err
	}
	lctx, unlock, err := s.lockADOSignInRedeem(ctx, owner, cfg.RowID)
	if err != nil {
		return ADOEntraAccess{}, err
	}
	defer unlock()
	return s.redeemADOEntraAccessLocked(lctx, cfg, owner, scopes)
}

// adoEntraRedeemable is what a redemption checks before it takes the lock.
func adoEntraRedeemable(cfg ADOEntraConfig, owner string, scopes []string) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	if owner == "" {
		return fmt.Errorf("%w: no principal to redeem it for", ErrADOEntraNotCaptured)
	}
	return adoEntraCheckRequestedScopes(scopes)
}

// redeemADOEntraAccessLocked is RedeemADOEntraAccess's body. The caller holds
// the sign-in lock for (owner, cfg.RowID) and has checked adoEntraRedeemable.
func (s *Server) redeemADOEntraAccessLocked(ctx context.Context, cfg ADOEntraConfig, owner string, scopes []string) (ADOEntraAccess, error) {
	return s.redeemEntraAccessLocked(ctx, cfg, adoCapture(cfg), owner, scopes)
}

// redeemEntraAccessLocked is the redemption for any kind's capture: the caller
// holds the sign-in lock for (owner, <row key>) and has checked the requested scopes
// against ec's policy. The kind decides only what counts as consented, what is
// sent as `scope`, and what is stored back; the rotation, masking and
// persistence discipline is one implementation.
func (s *Server) redeemEntraAccessLocked(ctx context.Context, cfg ADOEntraConfig, ec entraCapture, owner string, scopes []string) (ADOEntraAccess, error) {
	generation, gerr := s.cfg.MaskRegistry.GlobalGeneration(ctx)
	if gerr != nil {
		return ADOEntraAccess{}, fmt.Errorf("%w: snapshot masking generation: %v", ErrADOEntraUnavailable, gerr)
	}
	// The row's revision comes BEFORE the read, so a write landing between the
	// two can only make the rotation's Put refuse, never overwrite.
	ctx, rerr := s.beginCredentialWrite(ctx, owner)
	var rev string
	var guarded bool
	if rerr == nil {
		rev, guarded, rerr = s.entraRevision(ctx, owner, ec)
	}
	var blob adoEntraBlob
	var found bool
	err := rerr
	if err == nil {
		blob, found, err = s.readEntraBlob(secretstore.WithPurpose(ctx, secretstore.PurposeADORefresh), owner, ec)
	}
	switch {
	case errors.Is(err, secretstore.ErrUnavailable):
		return ADOEntraAccess{}, fmt.Errorf("%w: %w", ErrADOEntraUnavailable, err)
	case err != nil:
		return ADOEntraAccess{}, fmt.Errorf("%w: %w", ErrADOEntraStoreRefused, err)
	}
	if !found {
		return ADOEntraAccess{}, ErrADOEntraNotCaptured
	}
	// Before anything is posted: an endpoint sign-in is presented only where it was captured. A mismatch
	// answers like no sign-in and touches nothing, so a refusal below can only end a sign-in that matched.
	if err := s.endpointOIDCStillBound(ctx, ec, blob); err != nil {
		return ADOEntraAccess{}, err
	}
	// The requested subset must be inside the CONSENTED set the capture
	// recorded. Refusing here saves a round trip and, more importantly, names
	// the cause: a scope the consent never covered is a consent question, and
	// the authority would answer it with the same AADSTS number this returns.
	if want, ok := ec.consentCovers(blob.Scopes, scopes); !ok {
		return ADOEntraAccess{}, fmt.Errorf("%w: %q is outside the scopes this sign-in was captured with", ErrADOEntraConsentRequired, want)
	}

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {blob.RefreshToken},
	}
	// An endpoint sign-in sends no scope on a refresh: the authority renews what the person granted.
	if ec.sendsScopeOnRefresh() {
		form.Set("scope", strings.Join(scopes, " "))
	}
	resp, err := s.postEntraToken(ctx, cfg, ec, form)
	if err != nil {
		// Guarded by the revision read above, like the rotation's Put: a holder
		// that lost the lock must not delete or mark dead a newer row.
		nctx := ctx
		if guarded {
			nctx = secretstore.WithIfRevision(ctx, rev)
		}
		s.noteEntraSignInEnded(nctx, owner, ec, blob, ADOEntraClassify(err))
		return ADOEntraAccess{}, err
	}

	// Mask BEFORE anything can log or persist the new values, and globally for
	// the same reason the AWS capture masks globally: one credential is reused
	// across every run that selects this lane. Register the refresh token the
	// blob will hold: one the response left out is still in use, and leaving it
	// out of this call would retire it (and sweep it an hour later) while live.
	// The access token is let go one grace after its expiry (#151).
	keep := blob.RefreshToken
	if resp.RefreshToken != "" {
		keep = resp.RefreshToken
	}
	now := s.cfg.Now()
	accessExpiry := now.Add(time.Duration(resp.ExpiresIn) * time.Second).UTC()
	if err := retryMaskWrite(func() error {
		return s.cfg.MaskRegistry.AddGlobalUntil(generation, owner, ec.secretName, now, accessExpiry, []byte(resp.AccessToken), []byte(keep))
	}); err != nil {
		return ADOEntraAccess{}, fmt.Errorf("%w: the new tokens could not be recorded for masking: %v", ErrADOEntraUnavailable, err)
	}

	// Persist the ROTATION, before the granted scope is judged: the presented
	// refresh token is spent once redeemed, so a response refused below must
	// still leave the rotated one stored. An absent refresh token in the
	// response means keep the one we hold — never blank it. A recorded end the
	// authority has just contradicted is cleared the same way.
	if (resp.RefreshToken != "" && resp.RefreshToken != blob.RefreshToken) || blob.signInEnded() {
		next := blob
		if resp.RefreshToken != "" {
			next.RefreshToken = resp.RefreshToken
		}
		next.ExpiresAt = accessExpiry
		next.RenewedAt = s.cfg.Now().UTC()
		next.DeadAt, next.DeadReason = time.Time{}, ""
		// Detached from the lock's context, which is cancelled when the lock is
		// lost: the token is already redeemed, so the store is attempted either
		// way, and the compare-and-set is what keeps a holder that lost its lock
		// from overwriting a newer pair. Bounded by heldStoreCallBound, so a
		// stalled secret store cannot hold the sign-in lock, or a run's lock
		// held around it, for as long as it stalls. A store cut by that bound
		// is a failed store: the caller is served from memory.
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heldStoreCallBound)
		defer cancel()
		if guarded {
			pctx = secretstore.WithIfRevision(pctx, rev)
		}
		if perr := s.storeEntraBlob(pctx, owner, ec, next); secretstore.Superseded(perr) {
			slog.WarnContext(ctx, "wardynd: the stored azure sign-in changed or was erased while it was being renewed; keeping the newer row, serving this caller from memory",
				slog.String("row", ec.logRow()))
		} else if perr != nil {
			slog.ErrorContext(ctx, "wardynd: persisting the rotated azure devops refresh token failed; serving this caller from memory",
				slog.String("row", ec.logRow()), slog.Any("err", perr))
		}
	}

	granted := strings.Fields(resp.Scope)
	if len(granted) == 0 && ec.omittedScopeIsGranted() {
		// RFC 6749 section 5.1: a response with no scope granted what was asked for, which on a refresh
		// with no scope is what the sign-in was captured with.
		granted = slices.Clone(blob.Scopes)
	}
	if len(granted) == 0 {
		// An authority that reports no granted scope has told us nothing about
		// what this token may do, and since the granted set is routinely WIDER
		// than the requested one, a caller falling back to what it asked for
		// would be recording a narrower token than it holds. Unusable rather
		// than dead — the credential is kept, its rotation stored above.
		return ADOEntraAccess{}, fmt.Errorf("%w: the token response named no granted scope", ErrADOEntraUnavailable)
	}
	access := ADOEntraAccess{
		AccessToken: resp.AccessToken,
		Scopes:      granted,
		ExpiresAt:   accessExpiry,
	}
	return access, nil
}

// retryMaskWrite runs write up to three times, a short pause apart. The authority has already spent the refresh
// token a redemption presented, so giving up on one failed write would cost the person a new sign-in. An erased
// owner is final.
func retryMaskWrite(write func() error) error {
	err := write()
	for pause := 100 * time.Millisecond; err != nil && pause <= 200*time.Millisecond && !errors.Is(err, secretmask.ErrErased); pause *= 2 {
		time.Sleep(pause)
		err = write()
	}
	return err
}

// noteEntraSignInEnded answers a renewal refusal only a new sign-in can
// answer, for any kind's capture. A dead refresh token is deleted
// (deleteDeadCredential): nothing can renew it. An interaction refusal leaves
// the token live, so it is recorded on the stored blob instead. Best-effort: the
// caller's own answer does not depend on it, and a failed write only means the
// next launch learns it at boot. Called under the redemption lock, on the blob
// read inside it, so it cannot delete or overwrite a rotation.
func (s *Server) noteEntraSignInEnded(ctx context.Context, owner string, ec entraCapture, blob adoEntraBlob, class ADOEntraFailure) {
	switch class {
	case ADOEntraFailureDeadCredential:
		s.deleteDeadCredential(ctx, s.cfg.Secrets.For(owner), owner, ec.secretName, ec.auditProvider(), false)
		return
	case ADOEntraFailureInteractionRequired:
	default:
		return
	}
	blob.DeadAt, blob.DeadReason = s.cfg.Now().UTC(), class
	if err := s.storeEntraBlob(ctx, owner, ec, blob); err != nil {
		slog.WarnContext(ctx, "wardynd: could not record that an azure devops sign-in has ended",
			slog.String("row", ec.logRow()), slog.Any("err", err))
	}
}

// adoEntraCheckRequestedScopes holds a caller's subset to the two rules that
// are not the provider row's to decide: it must name something, and it must
// never name `.default`.
//
// `.default` is refused rather than filtered because it is not a scope — it is
// a request for EVERYTHING the app registration holds, across every resource,
// and it names nothing a reviewer could check a request against. A caller that
// wants the ceiling names the ceiling.
func adoEntraCheckRequestedScopes(scopes []string) error {
	if len(scopes) == 0 {
		return fmt.Errorf("a redemption must name the scopes it needs")
	}
	if len(scopes) > adoEntraMaxScopes {
		return fmt.Errorf("a redemption may name at most %d scopes", adoEntraMaxScopes)
	}
	for _, sc := range scopes {
		if sc == "" || strings.ContainsAny(sc, " \t\r\n") {
			return fmt.Errorf("scope %q is not a single scope value", sc)
		}
		if sc == ".default" || strings.HasSuffix(sc, "/.default") {
			return fmt.Errorf("refusing to request %q: it asks for every permission the app registration holds, which is the opposite of a narrowed token", sc)
		}
	}
	return nil
}

// adoEntraTokenResponse is the subset of Entra's token response this lane
// consumes, plus the error shape a refusal answers with.
type adoEntraTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	IDToken          string `json:"id_token"`
	ExpiresIn        int    `json:"expires_in"`
	Scope            string `json:"scope"`
	TokenType        string `json:"token_type"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// tokenAuthority is where, and as whom, one token request is made. An Entra
// application derives one (ADOEntraConfig.tokenAuthority); an endpoint's own
// authority (endpoint_oidc.go) builds its own. postToken posts only the authorization_code and refresh_token
// grants; the one client_credentials request is a provider service grant's mint (provider_service_grant_mint.go).
type tokenAuthority struct {
	tokenURL     string
	clientID     string
	clientSecret string
	// basicAuth sends the client's credentials as an HTTP Basic header
	// (RFC 6749 section 2.3.1) instead of in the form.
	basicAuth bool
	// clientAssertion is a signed client assertion (private_key_jwt) sent in the form in place of a secret; only a
	// service grant's key mint sets it, with basicAuth false and no clientSecret.
	clientAssertion string
}

// tokenAuthority is this application's token endpoint and client: the form
// every Entra request carries is client_id and, when held, client_secret.
func (c ADOEntraConfig) tokenAuthority() (tokenAuthority, error) {
	tokenURL, err := c.tokenURL()
	if err != nil {
		return tokenAuthority{}, err
	}
	return tokenAuthority{tokenURL: tokenURL, clientID: c.ClientID, clientSecret: c.ClientSecret}, nil
}

// postADOEntraToken performs one Entra token request: postToken against the
// application's own authority.
func (s *Server) postADOEntraToken(ctx context.Context, cfg ADOEntraConfig, form url.Values) (adoEntraTokenResponse, error) {
	ta, err := cfg.tokenAuthority()
	if err != nil {
		return adoEntraTokenResponse{}, fmt.Errorf("%w: %w", ErrADOEntraUnavailable, err)
	}
	return s.postToken(ctx, ta, form)
}

// postEntraToken is postADOEntraToken for any kind's capture: an endpoint
// sign-in carries its own authority, every Entra kind uses cfg's.
func (s *Server) postEntraToken(ctx context.Context, cfg ADOEntraConfig, ec entraCapture, form url.Values) (adoEntraTokenResponse, error) {
	if ec.authority != nil {
		return s.postToken(ctx, *ec.authority, form)
	}
	return s.postADOEntraToken(ctx, cfg, form)
}

// postToken performs one token request and classifies its answer.
//
// Hand-rolled over net/http rather than through an oauth2.TokenSource for one
// reason that matters: this lane chooses the requested SCOPE per redemption and
// must persist the ROTATED refresh token itself, and a TokenSource owns both
// decisions. http.DefaultTransport is the transport, so the call follows
// WARDYN_DAEMON_PROXY_URL when set, exactly like every other wardynd-side
// egress in this package.
func (s *Server) postToken(ctx context.Context, ta tokenAuthority, form url.Values) (adoEntraTokenResponse, error) {
	status, out, err := doTokenRequest(ctx, http.DefaultTransport, ta, form)
	if err != nil {
		return out, err
	}
	if out.Error != "" {
		if out.Error == "invalid_client" || out.Error == "unauthorized_client" {
			// The console's own application is refused; the stored sign-ins are kept,
			// so the operator has to learn it from the log.
			slog.WarnContext(ctx, "wardynd: the authority refused the console's own application; stored Entra sign-ins are kept until it is fixed",
				slog.String("oauth_error", out.Error), slog.String("aadsts", aadstsPattern.FindString(out.ErrorDescription)))
		}
		return out, classifyADOEntraError(out.Error, out.ErrorDescription)
	}
	if status < 200 || status > 299 || out.AccessToken == "" || out.ExpiresIn <= 0 {
		return out, fmt.Errorf("%w: unusable token response (status %d)", ErrADOEntraUnavailable, status)
	}
	return out, nil
}

// doTokenRequest posts one token request through rt and decodes the answer: the HTTP status, the whole
// response and today's transport, read and parse errors, none of it classified. postToken classifies it for
// the sign-in lanes; the service grant's mint projects it itself and drops what it must not keep.
func doTokenRequest(ctx context.Context, rt http.RoundTripper, ta tokenAuthority, form url.Values) (int, adoEntraTokenResponse, error) {
	var out adoEntraTokenResponse
	if !ta.basicAuth {
		form.Set("client_id", ta.clientID)
		if ta.clientSecret != "" {
			form.Set("client_secret", ta.clientSecret)
		}
		if ta.clientAssertion != "" {
			form.Set("client_assertion_type", clientassertion.Type)
			form.Set("client_assertion", ta.clientAssertion)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ta.tokenURL, bytes.NewReader([]byte(form.Encode())))
	if err != nil {
		return 0, out, fmt.Errorf("%w: build token request: %w", ErrADOEntraUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if ta.basicAuth {
		// RFC 6749 section 2.3.1: the id and the secret are form-encoded before they are joined.
		req.SetBasicAuth(url.QueryEscape(ta.clientID), url.QueryEscape(ta.clientSecret))
	}
	// CheckRedirect refuses to FOLLOW anything: this body carries the client
	// secret and the refresh token, and net/http replays a POST body on a
	// 307/308. The endpoint does not redirect, so a 3xx is answered as the
	// unusable response it is.
	client := &http.Client{
		Transport:     rt,
		Timeout:       adoEntraRedeemTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, out, fmt.Errorf("%w: %w", ErrADOEntraUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Bounded read: the body is a handful of fields, and an unbounded read from
	// a host this process dials directly is an easy way to eat the daemon's
	// memory.
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<18))
	if rerr != nil {
		return resp.StatusCode, out, fmt.Errorf("%w: read token response: %w", ErrADOEntraUnavailable, rerr)
	}
	// An unparseable body is UNAVAILABLE, never a dead credential: only an
	// error the authority actually named may retire one.
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		return resp.StatusCode, out, fmt.Errorf("%w: parse token response (status %d): %w", ErrADOEntraUnavailable, resp.StatusCode, uerr)
	}
	return resp.StatusCode, out, nil
}

// classifyADOEntraError maps an authority refusal onto one of this lane's four
// classes.
//
// CONSENT IS CHECKED FIRST, and the order is the whole point: Entra answers a
// revoked consent with `invalid_grant` on the refresh path and puts AADSTS65001
// in the description, so a classifier that read the OAuth code first would call
// it a dead credential and tell everyone in the estate to sign in again over an
// admin un-ticking one permission.
func classifyADOEntraError(code, desc string) error {
	switch {
	case code == entraOAuthConsentRequired || strings.Contains(desc, entraConsentRequiredCode):
		return fmt.Errorf("%w: %s (%s)", ErrADOEntraConsentRequired, oauthCodeForLog(code), entraConsentRequiredCode)
	case code == entraOAuthInteractionRequired || code == entraOAuthLoginRequired:
		return fmt.Errorf("%w: %s%s", ErrADOEntraInteractionRequired, code, aadstsSuffix(desc))
	case code == "invalid_grant":
		return fmt.Errorf("%w: %s", ErrADOEntraDeadCredential, code)
	// invalid_client and unauthorized_client name the console's own application
	// (an expired or mistyped secret, a disabled app), not this person's token,
	// which is still valid once the administrator fixes it: unavailable, so the
	// stored sign-in survives, as Entra's invalid_client does elsewhere in
	// this tree (the Key Vault client).
	default:
		return fmt.Errorf("%w: the authority refused with %s", ErrADOEntraUnavailable, oauthCodeForLog(code))
	}
}

// oauthCodePattern is an OAuth error code's shape (RFC 6749 names them in lowercase and underscores).
var oauthCodePattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

// oauthCodeForLog is code as the error, and so the log, carries it: an authority's own text in that field is
// replaced, so nothing but a code-shaped word from the authority reaches a log line.
func oauthCodeForLog(code string) string {
	if oauthCodePattern.MatchString(code) {
		return code
	}
	return "an unrecognised error code"
}

// aadstsPattern is the AADSTS number Entra puts in an error description. The OAuth code alone says
// "interaction_required"; the number says which policy asked, which the azure_foundry hold names.
var aadstsPattern = regexp.MustCompile(`AADSTS\d{5,6}`)

func aadstsSuffix(desc string) string {
	if m := aadstsPattern.FindString(desc); m != "" {
		return " (" + m + ")"
	}
	return ""
}

// adoCaptureScopes is what a capture stores from a token response's granted
// scope string: the row's ceiling intersected with what was granted, in the
// ceiling's order and spelling, however the authority qualified them. Both capture doors (the console login and the dedicated
// sign-in) record the same fact through this one helper.
func adoCaptureScopes(granted string, ceiling []string) []string {
	names := map[string]bool{}
	for _, g := range strings.Fields(granted) {
		names[adoscope.Unqualified(g)] = true
	}
	var out []string
	for _, c := range ceiling {
		if names[adoscope.Unqualified(c)] {
			out = append(out, c)
		}
	}
	return out
}

// auditADOCapture emits the one audit action the sign-in owns. outcome is
// "success" or "failure"; data names the row, the tenant, the scopes granted
// and — on a refusal — the class. It never carries a token.
func (s *Server) auditADOCapture(ctx context.Context, actor, rowID, outcome string, data map[string]any) {
	data["provider"] = adoEntraProviderPrefix
	target := "wardyn-harness-" + adoEntraProviderPrefix + "-oauth"
	if adoEntraValidRowID(rowID) {
		target = adoEntraSecretName(rowID)
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorHuman, actor,
		adoSignInCapturedAction, target, outcome, mustJSON(data)))
}
