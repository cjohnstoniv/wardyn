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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/subscription"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The captured-AWS-SSO injection resolve: the control-plane half of the lane authorBedrockSSOInjection authors at dispatch.
// It is a SEPARATE FILE from handleInternalInjection deliberately: that handler is near the funlen cap, and this arm is
// not a variation on the subscription sentinel. It re-derives an identity, compares it against a snapshot, can RAISE a
// human-visible request and can answer 423, none of which the generic sink does.
// The one rule this file enforces: a recovery event may refresh credential MATERIAL; it must never re-authorize the
// operation against a different principal, credential source, mechanism, account, role, region or host.

const (
	// credentialReauthRaisedSentence is what the person is told when a run's
	// captured AWS SSO session has lapsed mid-run and the request is being held.
	// It names the mechanism, says what is happening to the run, and closes the
	// substitution question before it is asked.
	credentialReauthRaisedSentence = "This run's model access is configured as Amazon Bedrock " +
		"(captured AWS SSO session), and that session can no longer be renewed — the run is HELD while " +
		"you sign in again. It resumes by itself when the sign-in lands. Wardyn does not substitute a " +
		"different model provider."
	// credentialReauthHostPinRefusal is the host pin (I4), the exact shape of
	// the subscription sentinel's own pin one file over: a grant could name any
	// egress-allowlisted host, and this sink hands back a LIVE session token.
	credentialReauthHostPinRefusal = "The AWS SSO access token may only be injected to this " +
		"credential's own sso portal host"
	// credentialReauthScopeChangedRefusal is the I3 drift refusal. It names the
	// kinds of thing that drift, never WHICH field or its value: the caller is a
	// sidecar, the reader is an audit row, and the field names are identity.
	credentialReauthScopeChangedRefusal = "This run's AWS sign-in is no longer the one it was dispatched with — " +
		"its model provider or AWS CLI component, its principal or its region changed while the run was working, " +
		"and Wardyn will not resolve a different AWS sign-in for a run already in flight. Relaunch the run."
	// credentialReauthTooManyRefusal bounds the raise path. A run that has
	// already asked its owner to sign in eight times is not going to be fixed by
	// a ninth row.
	credentialReauthTooManyRefusal = "This run has already asked for an AWS sign-in too many times; " +
		"nothing was substituted and no further sign-in will be requested for it"
	// credentialReauthClosedBody is the 403 a resolve gets when this run's
	// sign-in request is no longer open. %s is the row's terminal state, which
	// is a closed Wardyn enum and never caller input.
	credentialReauthClosedBody = "This run's AWS sign-in request is closed: %s"
	// credentialReauthRunUnreadableBody / credentialReauthStoreErrorBody /
	// credentialReauthApprovalsUnreadableBody are the three fail-closed 503s.
	// Machine-facing (the caller is a sidecar), but named rather than inlined so
	// every sentence this lane puts on a wire has one definition and a canon row.
	credentialReauthRunUnreadableBody       = "Could not read this run"
	credentialReauthStoreErrorBody          = "Could not read this run's AWS SSO credential"
	credentialReauthApprovalsUnreadableBody = "Could not read this run's approvals"
	// Fixed: the raise error wraps the approval store's own error (driver text,
	// possibly), and the reader is the run's own sandbox — so the cause is
	// logged, never answered (#173, #505).
	credentialReauthRaiseFailedBody = "Could not raise the AWS sign-in request"
	// credentialReauthNotDecidableBody is the 409 Server.decide answers for this
	// kind, on every tier.
	credentialReauthNotDecidableBody = "An AWS sign-in request is resolved by signing in, not by a " +
		"decision: approving or denying it would change nothing, because the next credential resolve " +
		"raises the request again"
)

// maxReauthHolds bounds how many re-auth WORKFLOWS one run may open — the
// control-plane half of the sidecar's own counter of the same name. Workflows,
// not requests: N concurrent GetRoleCredentials for one run share ONE row (the
// injector's per-host single flight plus RequestApproval's dedup), so this
// counts LIFECYCLES — lapse, ask, sign in, lapse again.
//
// It exists because the internal raise route's maxApprovalsPerRun guards
// handleInternalRequestApproval and nothing else; this path raises server-side
// and would otherwise be bounded by nothing but the run's own lifetime.
const maxReauthHolds = 8

// credentialReauthClosedRefusal composes the closed-request refusal for a
// terminal row.
func credentialReauthClosedRefusal(state types.ApprovalState) string {
	return fmt.Sprintf(credentialReauthClosedBody, state)
}

// reauthPendingResponse is the 423 body. state is spelled for a machine; the
// sidecar reads approval_id and polls THAT row (never this URL again — each
// resolve re-mints and writes a credential.mint audit row, so a poll here would
// be 300 rows per ten-minute hold on a hash-chained log).
type reauthPendingResponse struct {
	State      string    `json:"state"`
	ApprovalID uuid.UUID `json:"approval_id"`
}

const reauthPendingState = "reauth_pending"

// runApprovalLister is the optional DB-paged by-run read the raise path prefers,
// the approvalPageLister seam one file over: a test double that embeds the
// interface keeps compiling, and a real deployment does not scan every
// approval in the fleet to count one run's rows.
type runApprovalLister interface {
	ListApprovalsPageByRun(ctx context.Context, runID uuid.UUID, stateFilter types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error)
}

// runApprovalsPage is how many rows one round trip of the keyset read returns.
const runApprovalsPage = 200

// runApprovalKinds are the kinds every caller of runApprovals reads: an Azure DevOps escalation is a
// tool_call, and a sign-in or consent request is a credential_reauth. The run's egress rows, the
// bulk of a long run's approvals, are never read, so the paged read does not fetch them.
var runApprovalKinds = []types.ApprovalKind{types.ApprovalToolCall, types.ApprovalCredentialReauth}

// runApprovals reads one run's tool_call and credential_reauth approvals in a state (empty = all).
// Preferred is the keyset-paged by-run read, which holds runApprovalsPage rows per round trip;
// then the OFFSET-less ByRun page, then the fleet-wide list the dedup scan in internal/approval
// already uses.
func (s *Server) runApprovals(ctx context.Context, runID uuid.UUID, state types.ApprovalState) ([]types.ApprovalRequest, error) {
	return s.runApprovalsOfKinds(ctx, runID, state, runApprovalKinds)
}

// runApprovalsOfKinds is runApprovals for the given kinds. Only the keyset read narrows to them, so a caller tests the kind.
func (s *Server) runApprovalsOfKinds(ctx context.Context, runID uuid.UUID, state types.ApprovalState, kinds []types.ApprovalKind) ([]types.ApprovalRequest, error) {
	if pager, ok := s.cfg.Store.(store.ApprovalsKeysetByRunPager); ok {
		var out []types.ApprovalRequest
		var afterAt time.Time
		var afterID uuid.UUID
		for {
			page, err := pager.ListApprovalsKeysetByRun(ctx, runID, state, kinds, afterAt, afterID, runApprovalsPage)
			if err != nil {
				return nil, err
			}
			out = append(out, page...)
			if len(page) < runApprovalsPage {
				return out, nil
			}
			last := page[len(page)-1]
			afterAt, afterID = last.RequestedAt, last.ID
		}
	}
	if pager, ok := s.cfg.Store.(runApprovalLister); ok {
		return pager.ListApprovalsPageByRun(ctx, runID, state, store.Page{})
	}
	all, err := s.cfg.Approvals.List(ctx, state)
	if err != nil {
		return nil, err
	}
	out := make([]types.ApprovalRequest, 0, len(all))
	for _, a := range all {
		if a.RunID == runID {
			out = append(out, a)
		}
	}
	return out, nil
}

// pendingReauthPage is how many PENDING credential_reauth rows a capture-time resolver holds at once.
const pendingReauthPage = 100

// eachPendingReauth calls fn with each PENDING credential_reauth approval whose requested_scope holds match (each
// non-empty value a top-level string field), a page at a time, so a capture under its sign-in lock reads only the
// requests its credential can answer and never more than a page of them. fn's own checks still decide each row.
// A store without the paged read lists the pending approvals and keeps the credential_reauth rows.
func (s *Server) eachPendingReauth(ctx context.Context, match map[string]string, fn func(types.ApprovalRequest)) error {
	pager, ok := s.cfg.Store.(store.PendingReauthPager)
	if !ok {
		rows, err := s.cfg.Approvals.List(ctx, types.ApprovalPending)
		if err != nil {
			return err
		}
		for _, ap := range rows {
			if ap.Kind == types.ApprovalCredentialReauth {
				fn(ap)
			}
		}
		return nil
	}
	for after := uuid.Nil; ; {
		page, err := pager.ListPendingReauthsPage(ctx, match, after, pendingReauthPage)
		if err != nil {
			return err
		}
		for _, ap := range page {
			fn(ap)
		}
		if len(page) < pendingReauthPage {
			return nil
		}
		after = page[len(page)-1].ID
	}
}

// servedSessionDrift names how the session served, the one read after any renewal, no longer matches the grant's
// snapshot, or "" when it matches.
func servedSessionDrift(scope awsSSOScope, blob awsSSOBlob, snapshot awsSSOScopeSnapshot) string {
	switch {
	// One signed in again for another region answers at another portal than the host this run's grant pins.
	case blob.Region != snapshot.Region:
		return "region"
	// A renewal can swap in a newer stored session than the one the early check saw, so the CLI row's whole
	// pin is asked again of the session served.
	case scope.cli != "" && !blob.bindsSnapshot(snapshot):
		return "sso_pin"
	// Nor may it be one from another access portal than the grant's (a provider's, kept equal to the live
	// provider's by providerSSOScopeAt): launch refuses that session, and so does this.
	case scope.cli == "" && !sameStartURL(blob.StartURL, snapshot.SSOStartURL):
		return "sso_start_url"
	}
	return ""
}

// resolveAWSSSOInjection is the captured-AWS-SSO arm of handleInternalInjection (handled=false: not our grant, the
// generic path must run; true: a response was written). The checks MUST run in this order; each is a refusal somebody
// could otherwise walk through:
//  1. the grant's own dispatch-time SNAPSHOT is read from the grant, not the minted rule (mintAPIKey drops it);
//  2. the scope is RE-DERIVED from the live roster and required equal;
//  3. on the per_user lane the snapshot's owner must be the run token's own subject, so a policy-authored grant cannot
//     name another owner;
//  4. the blob is read through that scope (never the operator's row for a per-user principal), renewed through the same
//     single-flight dispatch uses;
//  5. the host is pinned to the credential's OWN portal host;
//  6. live -> 200 + per-run mask + secret.read success; dead -> a visible request and 423, or a terminal 403 if one was
//     already refused, cancelled or aged out.
func (s *Server) resolveAWSSSOInjection(w http.ResponseWriter, r *http.Request,
	claims *identity.Claims, minted broker.Minted, grantID uuid.UUID,
) bool {
	if minted.Injection == nil || minted.Injection.SecretName != types.AWSSSOAccessTokenSecret {
		return false
	}
	// The stored session is read (and renewed) here to derive the value this
	// resolve injects; that read is recorded as one, and the injection below
	// as the sentinel's own secret.read.
	ctx := secretstore.WithPurpose(r.Context(), secretstore.PurposeSSORefresh)
	fail := func(status int, reason, body string, extra map[string]any) bool {
		data := map[string]any{"reason": reason, "grant_id": grantID}
		for k, v := range extra {
			data[k] = v
		}
		s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
			"secret.read", types.AWSSSOAccessTokenSecret, "failure", mustJSON(data)))
		// reason reaches the wire now (#656, following #204's ADO-lane
		// precedent): the same machine class already recorded on the audit
		// row, so the proxy can branch on it instead of string-matching the
		// human sentence in body.
		writeErrorReason(w, status, reason, body)
		return true
	}

	snapshot, ok, gerr := s.awsSSOGrantSnapshot(ctx, claims.RunID, grantID)
	if gerr != nil {
		// A grant list that did not answer is the store's, not the grant's: the
		// proxy rides a 503 on its last-good header.
		return fail(http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable, nil)
	}
	if !ok {
		// The grant exists (the broker just minted it) but its scope carries no
		// snapshot: a 0.7.5-authored grant re-resolved by a 0.7.6 daemon, or a
		// hand-authored one. Fail closed — the snapshot IS the authorization.
		return fail(http.StatusForbidden, reasonMissingScopeSnapshot, credentialReauthScopeChangedRefusal, nil)
	}

	// (2) + (3): re-derive from the LIVE provider record and require equality.
	run, rerr := s.cfg.Store.GetRun(ctx, claims.RunID)
	if rerr != nil {
		return fail(http.StatusServiceUnavailable, reasonRunUnreadable, credentialReauthRunUnreadableBody, nil)
	}
	siteCfg, scErr := s.cfg.Store.GetSiteConfig(ctx)
	if scErr != nil {
		// NEVER resolve a scope from a read that failed.
		return fail(http.StatusServiceUnavailable, reasonRosterUnreadable, credentialReauthScopeChangedRefusal, nil)
	}
	scope, drift := s.awsSSOScopeAt(ctx, siteCfg, run, snapshot, claims.Sub)
	if drift != "" {
		return fail(http.StatusForbidden, reasonScopeChanged, credentialReauthScopeChangedRefusal,
			map[string]any{"drift": drift, "owner": snapshot.OwnerSubject})
	}
	if scope.provider != "" && snapshot.SSOStartURL == "" {
		// A provider grant authored by 0.11.2 or 0.11.3 records no access portal: the session served
		// must then be the live provider's portal's, as launch requires (sessionNotForProvider).
		p, _ := modelProviderByID(siteCfg.ModelProviders, run.ModelProviderID)
		snapshot.SSOStartURL = providerBedrockSettings(p).SSOStartURL
	}

	// (4) read + renew through that scope — the SAME single-flight, skew, spent
	// map and harness.credential.refresh audit dispatch uses.
	blob, found, berr := s.readAWSSSOBlob(ctx, scope)
	switch {
	case errors.Is(berr, secretstore.ErrUnavailable):
		// Transient: the proxy may ride it out on its last-good header.
		return fail(http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable, nil)
	case berr != nil:
		// Definitive (storeReadRefusal): the store refused the session.
		return fail(http.StatusForbidden, reasonStoreError, credentialReauthStoreErrorBody, nil)
	}
	reason := awsSSOReauthReasonNotFound
	if found && scope.cli != "" && !blob.bindsSnapshot(snapshot) {
		// A CLI session is stored for the row it was captured for, and the
		// row's pin is what the sandbox's profile names.
		return fail(http.StatusForbidden, reasonScopeChanged, credentialReauthScopeChangedRefusal,
			map[string]any{"drift": "sso_pin", "owner": snapshot.OwnerSubject})
	}
	if found {
		var refreshFailure string
		blob, refreshFailure = s.refreshAWSSSOBlob(ctx, scope, blob)
		switch {
		case refreshFailure == awsSSORefreshSpentSentence:
			reason = awsSSOReauthReasonSpent
		case strings.HasPrefix(refreshFailure, awsSSORefreshRefusedSentence):
			reason = awsSSOReauthReasonRefused
		case refreshFailure != "":
			reason = awsSSOReauthReasonUnavailable
		case blob.expired(s.cfg.Now()):
			reason = awsSSOReauthReasonUnavailable
		default:
			reason = ""
		}
	}
	if found {
		if served := servedSessionDrift(scope, blob, snapshot); served != "" {
			return fail(http.StatusForbidden, reasonScopeChanged, credentialReauthScopeChangedRefusal,
				map[string]any{"drift": served, "owner": snapshot.OwnerSubject})
		}
	}

	// (5) the host pin, checked for the LIVE and the DEAD path alike: a grant
	// pointing somewhere else must be refused, never held.
	if !hostEqual(minted.Injection.Host, ssoPortalHost(snapshot.Region, s.cfg.AWSSSOEndpointOverride)) {
		return fail(http.StatusForbidden, reasonSSOHostNotPortal, credentialReauthHostPinRefusal,
			map[string]any{"host": minted.Injection.Host})
	}

	if reason != "" {
		// A provider run is held like any other: its owner's sign-in through
		// that provider's own door (provider_signin.go) answers the hold.
		modelProvider := run.ModelProviderID
		if snapshot.ComponentID != "" {
			modelProvider = "" // a CLI row's hold names the row, never the run's model provider
		}
		return s.holdOrRefuseCredentialReauth(w, r, claims, snapshot, modelProvider, reason, fail)
	}

	// (6) LIVE. Per-run masking is ADDITIVE to the global registration
	// refreshAWSSSOBlob already makes on every successful rotation: the global
	// set is what masks this one shared credential from every OTHER run's
	// streams, and the per-run set is what the terminal-run sweeper can evict.
	// Neither replaces the other.
	// One wire shape whatever the grant authored, as the other per-person arms
	// answer: the sink's own header and the bare token, which is all dispatch writes.
	value := blob.AccessToken
	if s.refuseUnmasked(w, r, claims, "injection.resolve", []byte(blob.AccessToken), []byte(value)) {
		return true
	}
	s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"secret.read", types.AWSSSOAccessTokenSecret, "success",
		mustJSON(map[string]any{
			"purpose": "proxy-injection-sso", "grant_id": grantID, "jti": minted.JTI,
			"owner": snapshot.OwnerSubject, "credential_source": snapshot.CredentialSource,
		})))
	if scope.namespaced() {
		s.stampCredentialUse(ctx, scope.owner, scope.ssoSecret())
	}
	// ExpiresAt is the session's own expiry or the stored-key lease, whichever
	// is sooner: a deleted sign-in stops being injected within storedKeyTTL (§2.8).
	writeJSON(w, http.StatusOK, injectionResponse{
		Host:                minted.Injection.Host,
		Header:              awsSSOInjectHeader,
		Value:               value,
		JTI:                 minted.JTI,
		ExpiresAt:           s.subscriptionLease(minted, subscription.Token{ExpiresAt: blob.ExpiresAt}),
		CredentialExpiresAt: credentialExpiry(blob.ExpiresAt),
	})
	return true
}

// awsSSOScopeAt re-derives, from the live roster, the scope a grant's snapshot
// resolves its credential through for subject, the run token's own subject:
// drift names the first thing that moved ("" = equal). Only a run that chose a
// model provider, on a grant naming it, resolves — from that provider's record
// and its owner's own session (providerSSOScopeAt). A grant naming no provider
// was authored before the model-provider conversion, and no session serves it
// any more. The resolve and the background renewer both ask it.
func (s *Server) awsSSOScopeAt(ctx context.Context, siteCfg types.SiteConfig, run types.AgentRun, snapshot awsSSOScopeSnapshot, subject string) (awsSSOScope, string) {
	switch {
	case snapshot.ComponentID != "":
		return s.cliSSOScopeAt(ctx, run, snapshot, subject)
	case run.ModelProviderID != "" && snapshot.ProviderUID != "":
		return providerSSOScopeAt(siteCfg, run, snapshot, subject)
	}
	return awsSSOScope{}, "model_provider"
}

// The reasons a re-auth is raised for. A closed vocabulary because it rides an
// audit row and a metric label, and because it is deliberately NOT part of the
// approval's requested_scope: the scope is the DEDUP key, so a spent->unavailable
// flip between two resolves would otherwise raise a second row for one lapse.
const (
	awsSSOReauthReasonSpent       = "spent"
	awsSSOReauthReasonUnavailable = "unavailable"
	awsSSOReauthReasonRefused     = "refused"
	awsSSOReauthReasonNotFound    = "not_found"
)

// awsSSOReauthScopeBody is the requested_scope of an AWS SSO re-auth request
// (kind credential_reauth), the same shape adoSignInScopeBody
// (injection_ado_signin.go) is for its own lane: the dedup key, so it carries
// identity only — the reason lives on the audit row, not here (see the
// comment above). No `lane` key, so approval.TallyKey and reauthResolvableBy
// can always tell an AWS SSO row apart from an Azure DevOps sign-in or
// consent one. Provider and ProviderUID are omitted (not empty-stringed) for
// a roster run, matching the map literal this replaced byte-for-byte.
type awsSSOReauthScopeBody struct {
	Mechanism        string `json:"mechanism"`
	CredentialSource string `json:"credential_source"`
	Owner            string `json:"owner"`
	Provider         string `json:"provider,omitempty"`
	ProviderUID      string `json:"provider_uid,omitempty"`
	ComponentID      string `json:"component_id,omitempty"`
}

// raisedAs reports whether ap is the request raised with scope b: an AWS
// sign-in body (no lane key) naming the same session. Provider is only the name
// shown, so it is not compared.
func (b awsSSOReauthScopeBody) raisedAs(ap types.ApprovalRequest) bool {
	var sc struct {
		awsSSOReauthScopeBody
		Lane string `json:"lane"`
	}
	if json.Unmarshal(ap.RequestedScope, &sc) != nil || sc.Lane != "" {
		return false
	}
	sc.Provider = b.Provider
	return sc.awsSSOReauthScopeBody == b
}

// holdOrRefuseCredentialReauth answers the DEAD-credential path: 423 while a
// request is open, 403 once one has been refused, cancelled or aged out.
//
// The row state gates the answer, and that is what stops the sidecar holding on
// a dead request: a CANCELLED row (the run ended) or an EXPIRED one (the 24 h
// sweeper) answers TERMINAL at once, so the hold ends within one poll instead of
// running its whole budget against a question nobody can answer.
func (s *Server) holdOrRefuseCredentialReauth(w http.ResponseWriter, r *http.Request,
	claims *identity.Claims, snapshot awsSSOScopeSnapshot, modelProvider, reason string, fail adoFail,
) bool {
	ctx := r.Context()
	rows, lerr := s.runApprovals(ctx, claims.RunID, "")
	if lerr != nil {
		// Fail closed: an unbounded raise path is the thing being bounded, so
		// "we could not tell how many this run has" must not read as "raise
		// another one".
		return fail(http.StatusServiceUnavailable, reasonApprovalsUnreadable, credentialReauthApprovalsUnreadableBody, nil)
	}
	// The scope is the DEDUP KEY, so it carries identity and nothing else: the
	// reason lives on the audit row, not here. A provider run's hold also names
	// its provider — the id to show, the UID to match (reauthResolvableBy) — so
	// only a sign-in for that provider answers it; a roster run's scope stays
	// byte-for-byte what it was.
	scope := awsSSOReauthScopeBody{
		Mechanism:        snapshot.Mechanism,
		CredentialSource: snapshot.CredentialSource,
		Owner:            snapshot.OwnerSubject,
	}
	if snapshot.ProviderUID != "" {
		scope.Provider, scope.ProviderUID = modelProvider, snapshot.ProviderUID
	}
	scope.ComponentID = snapshot.ComponentID
	workflows := 0
	var terminal *types.ApprovalRequest
	for i := range rows {
		if rows[i].Kind != types.ApprovalCredentialReauth {
			continue
		}
		// An Azure DevOps consent row is credential_reauth too, but it has its
		// own cap (maxADOCapabilityHoldsPerRun) and never spends this budget.
		if _, consent := adoConsentScope(rows[i]); consent {
			continue
		}
		workflows++
		// Every other sign-in row spends the shared budget, but only this
		// session's own request holds or closes it.
		if !scope.raisedAs(rows[i]) {
			continue
		}
		switch rows[i].State {
		case types.ApprovalPending:
			// Already open: the sidecar is (or will be) holding on this id.
			writeJSON(w, http.StatusLocked, reauthPendingResponse{State: reauthPendingState, ApprovalID: rows[i].ID})
			return true
		case types.ApprovalCancelled, types.ApprovalExpired, types.ApprovalDenied:
			terminal = &rows[i]
		case types.ApprovalApproved:
			// A sign-in landed and the credential has lapsed AGAIN. That is a new
			// lapse, not the old one: it may raise a fresh row (below), bounded by
			// the workflow cap.
		}
	}
	if terminal != nil {
		// No metric here. This is a RESOLVE meeting a row that
		// was already terminal, not the transition that made it terminal: with
		// the measured ~30 s SDK cadence one cancelled row would score dozens of
		// "outcomes". expired and cancelled are counted where the state changes
		// — the sweeper and cancelRunApprovals.
		return fail(http.StatusForbidden, reasonSigninClosed, credentialReauthClosedRefusal(terminal.State),
			map[string]any{"approval_id": terminal.ID, "owner": snapshot.OwnerSubject})
	}
	if workflows >= maxReauthHolds {
		return fail(http.StatusForbidden, reasonSigninHoldsExhausted, credentialReauthTooManyRefusal,
			map[string]any{"owner": snapshot.OwnerSubject})
	}

	reqScope, _ := json.Marshal(scope)
	// The id is minted HERE so this caller can tell whether it RAISED the request
	// or merely found one. RequestApproval's dedup — the pre-insert
	// scan and the partial unique index's loser alike — answers with the WINNER'S
	// row, and it answers silently by design; a caller that cannot tell the two
	// apart audits `credential.reauth.request` and counts outcome=requested for
	// a request somebody else raised. With N concurrent resolvers for one lapse
	// that is one row per resolver against a hash-chained log, all naming the same
	// approval id, and a `requested` count that no longer means "requests raised".
	//
	// RequestApproval honours a supplied ID and only mints one when it is nil.
	raisedID := uuid.New()
	created, aerr := s.cfg.Approvals.Request(ctx, types.ApprovalRequest{
		ID: raisedID, RunID: claims.RunID, Kind: types.ApprovalCredentialReauth, RequestedScope: reqScope,
	})
	if aerr != nil {
		return fail(http.StatusServiceUnavailable, reasonRaiseFailed, loggedMsg(ctx, credentialReauthRaiseFailedBody, aerr),
			map[string]any{"owner": snapshot.OwnerSubject})
	}
	if created.ID != raisedID {
		// We lost the race. The row is real, PENDING and ours to wait on — the
		// 423 below is unchanged, and the hold joins the same workflow by id —
		// but the trail and the counter belong to whoever raised it.
		writeJSON(w, http.StatusLocked, reauthPendingResponse{State: reauthPendingState, ApprovalID: created.ID})
		return true
	}
	// Audited at the raise, with the reason the scope deliberately omits.
	// RequestApproval itself emits nothing (its dedup is silent by design), so
	// without this row "whose credential, held how long, resolved by whom" is
	// unanswerable from the trail.
	data := withModelProvider(map[string]any{
		"approval_id": created.ID, "owner": snapshot.OwnerSubject,
		"credential_source": snapshot.CredentialSource, "provider": awsSSOProvider,
		"reason": reason, "detail": credentialReauthRaisedSentence,
	}, modelProvider)
	if snapshot.ComponentID != "" {
		data["component_id"], data["detail"] = snapshot.ComponentID, cliAWSReauthRaisedSentence
	}
	s.recordAudit(ctx, s.auditEvent(&claims.RunID, types.ActorSystem, "wardynd",
		"credential.reauth.request", created.ID.String(), "success", mustJSON(data)))
	s.metrics.credentialReauthRecorded(credentialReauthOutcomeRequested)
	// A provider write that landed since this resolve read the provider could not end a request
	// that did not exist yet: re-read the provider now it is raised, end the request no sign-in
	// can answer, and refuse as the run's next resolve would.
	if why := s.raisedSignInEndReason(ctx, snapshot); why != "" {
		s.endSignInRequest(ctx, created.ID, why)
		return fail(http.StatusForbidden, reasonScopeChanged, credentialReauthScopeChangedRefusal,
			map[string]any{"approval_id": created.ID, "owner": snapshot.OwnerSubject})
	}
	writeJSON(w, http.StatusLocked, reauthPendingResponse{State: reauthPendingState, ApprovalID: created.ID})
	return true
}

// awsSSOGrantSnapshot reads the IMMUTABLE dispatch-time credential scope off
// the grant itself (grantSnapshot).
func (s *Server) awsSSOGrantSnapshot(ctx context.Context, runID, grantID uuid.UUID) (awsSSOScopeSnapshot, bool, error) {
	var sn awsSSOScopeSnapshot
	found, err := s.grantSnapshot(ctx, runID, grantID, &sn)
	if err != nil || !found || !sn.authored() {
		return awsSSOScopeSnapshot{}, false, err
	}
	return sn, true, nil
}

// grantSnapshot decodes the dispatch-time "snapshot" a grant's scope carries
// into dst, found=false when the grant or its snapshot is absent and err when
// the grant list could not be read: a read that failed is a transient store
// answer, never an absent snapshot. It looks the grant up through the RUN's own
// grant list, which re-proves run binding (I1) independently of the broker's own
// check.
func (s *Server) grantSnapshot(ctx context.Context, runID, grantID uuid.UUID, dst any) (bool, error) {
	if s.cfg.Store == nil {
		return false, nil
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, runID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		if g.ID != grantID {
			continue
		}
		var sc struct {
			Snapshot json.RawMessage `json:"snapshot"`
		}
		return json.Unmarshal(g.Spec.Scope, &sc) == nil && len(sc.Snapshot) > 0 &&
			json.Unmarshal(sc.Snapshot, dst) == nil, nil
	}
	return false, nil
}

// grantSnapshotRefusal is the answer for a grant whose snapshot could not be
// used: 503 when the grant list could not be read, else 403 with the arm's own
// missing-snapshot body.
func grantSnapshotRefusal(readErr error, missingBody string) (status int, reason, body string) {
	if readErr != nil {
		return http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable
	}
	return http.StatusForbidden, reasonMissingScopeSnapshot, missingBody
}

// authored reports whether a snapshot is present at all. OwnerSubject is
// deliberately NOT part of the test: the shared lane's owner is legitimately the
// empty string, so reading emptiness there as "absent" would refuse every
// shared-lane run.
func (sn awsSSOScopeSnapshot) authored() bool {
	return sn.Mechanism != "" && sn.CredentialSource != "" && sn.Region != ""
}

// the resolution side: a sign-in answers the request

// reauthRef names the sign-in a capture came from on its credential.reauth.resolve row: the login run an upload
// came from, or the sign_in_id of a sign-in wardynd ran itself.
type reauthRef struct {
	captureRunID uuid.UUID
	signInID     string
}

// loginRunRef is the reference of a capture uploaded from login run id.
func loginRunRef(id uuid.UUID) reauthRef { return reauthRef{captureRunID: id} }

// resolvePendingReauth moves every PENDING credential_reauth this capture satisfies to APPROVED. Best-effort and never
// fatal to the capture: the credential is already stored, and a resolution that does not land is repaired by the
// reconcile-on-read below rather than by asking the person to sign in twice. It returns the runs whose requests it
// resolved, for the caller to resume once it has released the AWS owner lock.
// Generation: a capture resolves a request only if its SIGN-IN STARTED AFTER the request was raised (an upload's login
// run's creation, a server sign-in's start), so an older sign-in cannot answer a newer question (an idle login sandbox
// must not resolve a hold with the session that lapsed).
// Only rows whose scope owner is this capture's own owner resolve.
// ORDERING: the caller runs this AFTER its own harness.credential.capture emit, never before: the chain is captured ->
// resolved -> retry, and a resolve that preceded its capture row would be a credential-bearing retry with no auditable
// predecessor.
func (s *Server) resolvePendingReauth(ctx context.Context, scope awsSSOScope, capturedBy string, startedAt time.Time, ref reauthRef) (closed []uuid.UUID) {
	// A deployment with no approval FSM wired (and every test double that does
	// not need one) has nothing to resolve. Nil-safe for the same reason the
	// mask-registry calls around it are: this is a best-effort courtesy on a
	// path whose real work is already done.
	if s.cfg.Approvals == nil {
		return nil
	}
	match := map[string]string{"owner": scope.owner, "credential_source": awsSSOCredentialSourceLabel(scope),
		"provider_uid": scope.provider, "component_id": scope.cli}
	err := s.eachPendingReauth(ctx, match, func(ap types.ApprovalRequest) {
		if !reauthResolvableBy(ap, scope, startedAt) {
			return
		}
		if err := s.settleReauth(ctx, ap, capturedBy, ref); err != nil {
			slog.WarnContext(ctx, "wardynd: could not resolve an AWS sign-in request after a capture; the next poll will",
				slog.String("approval_id", ap.ID.String()), slog.Any("err", err))
			return
		}
		closed = append(closed, ap.RunID)
	})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not list pending AWS sign-in requests after a capture; the next poll will resolve them",
			slog.Any("err", err))
	}
	return closed
}

// reauthResolvableBy is the WHOLE admission test, in one predicate, so the
// eager path and the reconcile-on-read cannot drift apart.
func reauthResolvableBy(ap types.ApprovalRequest, scope awsSSOScope, startedAt time.Time) bool {
	if ap.Kind != types.ApprovalCredentialReauth || ap.State != types.ApprovalPending {
		return false
	}
	var sc struct {
		Owner            string `json:"owner"`
		CredentialSource string `json:"credential_source"`
		ProviderUID      string `json:"provider_uid"`
		ComponentID      string `json:"component_id"`
	}
	if json.Unmarshal(ap.RequestedScope, &sc) != nil {
		return false
	}
	// I2 — whose credential this capture became, decided at the login run's
	// LAUNCH (loginRunScope), never from the live roster. And which provider's:
	// a capture answers only its own provider's holds, a roster capture only
	// roster holds (both "").
	if sc.Owner != scope.owner || sc.CredentialSource != awsSSOCredentialSourceLabel(scope) || sc.ProviderUID != scope.provider ||
		sc.ComponentID != scope.cli {
		return false
	}
	// I6 — generation. Strictly after: a sign-in started in the same instant
	// as the raise is a coincidence nobody should resolve a credential on.
	return startedAt.After(ap.RequestedAt)
}

// reauthResolver is the optional store seam that writes the APPROVED state and
// the credential.reauth.resolve row in ONE transaction — the broker's own mint
// precedent (state change and its durable record commit together, or neither).
//
// Optional, the approvalPageLister/store.Pager seam, so every test double that
// embeds store.Store keeps compiling; a store without it simply does not
// resolve eagerly, and the row stays PENDING until a poll finds it.
type reauthResolver interface {
	ResolveReauthApproval(ctx context.Context, id uuid.UUID, decision types.ApprovalDecision, ev types.AuditEvent) (types.ApprovalRequest, error)
}

// errReauthResolverUnavailable is what a store without the transactional seam
// returns. It is not an error the operator can act on — the reconcile-on-read
// repairs it — so it is logged, never surfaced.
var errReauthResolverUnavailable = errors.New("this store cannot resolve a re-auth approval transactionally")

// resolveReauth settles ONE row and resumes the run it held. The capture's caller holds the AWS owner lock,
// which the run's lock must precede (db.LockOrder), so it settles with settleReauth and resumes with
// approvalsClosed once it has released the lock.
func (s *Server) resolveReauth(ctx context.Context, ap types.ApprovalRequest, resolvedBy string, ref reauthRef) error {
	if err := s.settleReauth(ctx, ap, resolvedBy, ref); err != nil {
		return err
	}
	s.approvalClosed(ctx, ap.RunID)
	return nil
}

// settleReauth moves ONE row to APPROVED together with its audit row.
//
// NOT approval.Decide (O-6, third-party review): nobody clicked anything.
// Writing approval.decide here would put a decision in the trail that no human
// made, on a kind Server.decide refuses to decide at all. The row still moves to
// APPROVED so every existing list, count and sweeper reads it unchanged.
func (s *Server) settleReauth(ctx context.Context, ap types.ApprovalRequest, resolvedBy string, ref reauthRef) error {
	resolver, ok := s.cfg.Store.(reauthResolver)
	if !ok {
		return errReauthResolverUnavailable
	}
	var sc struct {
		Owner    string `json:"owner"`
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal(ap.RequestedScope, &sc)
	data := map[string]any{"approval_id": ap.ID, "owner": sc.Owner, "resolved_by": resolvedBy, "provider": awsSSOProvider}
	if ref.signInID != "" {
		data["sign_in_id"] = ref.signInID
	} else {
		data["capture_run_id"] = ref.captureRunID
	}
	ev := s.auditEvent(&ap.RunID, types.ActorHuman, resolvedBy,
		"credential.reauth.resolve", ap.ID.String(), "success", mustJSON(withModelProvider(data, sc.Provider)))
	if _, err := resolver.ResolveReauthApproval(ctx, ap.ID, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: resolvedBy, Reason: "signed in again",
	}, ev); err != nil {
		return err
	}
	s.metrics.credentialReauthResolved(s.boundNow(ctx).Sub(ap.RequestedAt)) // requested_at is the database's stamp
	return nil
}

// reauthScopeForApproval is the scope whose stored session answers ap: the
// AWS CLI row the hold names, while the run still carries it, else the run's
// own Bedrock provider scope. ok=false: nothing can answer it.
func (s *Server) reauthScopeForApproval(ctx context.Context, siteCfg types.SiteConfig, run types.AgentRun, ap types.ApprovalRequest) (awsSSOScope, bool) {
	owner := runIdentitySubject(ctx, run.CreatedBy)
	var sc struct {
		ComponentID string `json:"component_id"`
	}
	_ = json.Unmarshal(ap.RequestedScope, &sc)
	if sc.ComponentID == "" {
		return reauthScopeForRun(siteCfg, run, owner)
	}
	cs, isCS := s.cfg.Store.(store.ComponentStore)
	id, err := uuid.Parse(sc.ComponentID)
	if !isCS || err != nil || !runCarriesCLIComponent(ctx, cs, run, id) {
		return awsSSOScope{}, false
	}
	return cliAWSScope(sc.ComponentID, owner), true
}

// blobSignIn is the sign-in a stored blob came from: an upload's login run (its creation and creator), else a
// sign-in wardynd ran itself (its start and the blob's owner). ok=false: neither is on the blob.
func (s *Server) blobSignIn(ctx context.Context, blob awsSSOBlob, scope awsSSOScope) (time.Time, string, reauthRef, bool) {
	if blob.SourceRunID == "" {
		if blob.SignInID == "" || blob.SignInStartedAt.IsZero() {
			return time.Time{}, "", reauthRef{}, false
		}
		return blob.SignInStartedAt, scope.owner, reauthRef{signInID: blob.SignInID}, true
	}
	captureRunID, perr := uuid.Parse(blob.SourceRunID)
	if perr != nil {
		return time.Time{}, "", reauthRef{}, false
	}
	loginRun, lerr := s.cfg.Store.GetRun(ctx, captureRunID)
	if lerr != nil {
		return time.Time{}, "", reauthRef{}, false
	}
	return loginRun.CreatedAt, loginRun.CreatedBy, loginRunRef(captureRunID), true
}

// reconcileReauthOnRead repairs a resolution that did not land. The capture and the resolution are two writes; a crash
// between them, a failed list or a store blip would strand a VALID credential behind a PENDING row until the hold's
// budget ended, and replaying the upload cannot repair it (handleUploadSSOToken refuses an already-captured SourceRunID).
// So the resolution is ALSO derivable from state, idempotently, on the read the sidecar already makes: a PENDING row
// whose owner's stored blob was captured by a sign-in started after the raise IS a resolved row not yet written down.
// Everything it re-checks is what the eager path checks (reauthResolvableBy), because it resolves through the same
// ResolveReauthApproval transaction and must not be a second, weaker door.
func (s *Server) reconcileReauthOnRead(ctx context.Context, ap types.ApprovalRequest) types.ApprovalRequest {
	if ap.Kind != types.ApprovalCredentialReauth || ap.State != types.ApprovalPending || s.cfg.Approvals == nil {
		return ap
	}
	run, err := s.cfg.Store.GetRun(ctx, ap.RunID)
	if err != nil {
		return ap
	}
	siteCfg, scErr := s.cfg.Store.GetSiteConfig(ctx)
	if scErr != nil {
		return ap // never derive a scope from a read that failed
	}
	scope, ok := s.reauthScopeForApproval(ctx, siteCfg, run, ap)
	if !ok {
		return ap
	}
	blob, found, berr := s.readAWSSSOBlob(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), scope)
	if berr != nil || !found {
		return ap
	}
	startedAt, resolvedBy, ref, ok := s.blobSignIn(ctx, blob, scope)
	if !ok || !reauthResolvableBy(ap, scope, startedAt) {
		return ap
	}
	// The credential must actually be usable: a blob captured after the raise
	// but already lapsed resolves nothing.
	if blob.expired(s.cfg.Now()) && !blob.renewable(s.cfg.Now()) {
		return ap
	}
	if err := s.resolveReauth(ctx, ap, resolvedBy, ref); err != nil {
		if !errors.Is(err, errReauthResolverUnavailable) {
			slog.WarnContext(ctx, "wardynd: could not reconcile an AWS sign-in request on read",
				slog.String("approval_id", ap.ID.String()), slog.Any("err", err))
		}
		return ap
	}
	fresh, gerr := s.cfg.Approvals.Get(ctx, ap.ID)
	if gerr != nil {
		return ap
	}
	return fresh
}
