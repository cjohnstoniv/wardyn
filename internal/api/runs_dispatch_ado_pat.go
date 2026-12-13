// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The `minted_pat` lane: a personal access token per run, created in the
// person's name with only the run's access. Dispatch creates the first; the
// resolves create the rest, when the run's token nears its validTo (renewal),
// when an approval adds access (widening), when Azure DevOps refuses the
// current one (stale_jti), and after a pause or a restart left the cache empty.
//
// Every token is recorded in ado_run_pats BEFORE it is handed out, so a crash
// between the create and the first use still leaves it revocable. Nothing here
// revokes a token a host may still hold (ado_run_pat_cache.go says why); the
// revokes live in ado_run_pat_sweep.go.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// adoRunPATInjectFormat is the wire shape of a run's token: Basic with an
	// empty user name, which both the REST surface and git accept.
	adoRunPATInjectFormat = "Basic %s"
	// adoRunPATEndGrace is how far past the run's own end its token may live,
	// and the shortest life a token is ever created with.
	adoRunPATEndGrace = 15 * time.Minute
	// residentRejudgeEvery caps the expiry a relayed resolve (a self-hosted
	// runner's proxy) is told, so the proxy re-resolves at least this often and
	// relayedResidentADO judges the delivery policy, trust class, owner kind,
	// posture and opt-in again. Outside its renew window runPATFor hands back the
	// same cached token, so a re-resolve mints nothing; a refusal drops the
	// asking host's header at once and revokes the run's tokens, which is what
	// ends the proxy's other hosts' copies before their own next resolve.
	residentRejudgeEvery = 15 * time.Minute

	// Reasons beyond the contract's: a mint Azure DevOps' refusal of the
	// current token forced, the revoke of that token, and the admin's erase
	// of a person.
	adoPATMintUpstream401   = "upstream_401"
	adoPATRevokeUpstream401 = "upstream_401"
	adoPATRevokeOffboarding = "offboarding"
	// adoPATRevokeUnrecorded closes a token created but never handed out because its value
	// could not be recorded for the other replicas.
	adoPATRevokeUnrecorded = "unrecorded"
)

// adoPATCleanupTimeout bounds the revoke of a token that was created and could not be recorded.
const adoPATCleanupTimeout = 30 * time.Second

// The launch and resolve refusals: the approved mock's sentences and the
// owner-approved additions (2026-09-30).
const (
	adoRunPATNotConnected  = "Connect Azure DevOps once before launching; Wardyn creates the run's token from that connection."
	adoRunPATPolicyBlocked = "Azure DevOps refused to create a token for this run: your organisation restricts who can create personal access tokens. Ask an Azure DevOps administrator to add you to the allow list."
	adoRunPATLifespan      = "Longest token life is above your organisation's maximum token lifespan. Lower it."
	adoRunPATConsentNeeded = "Your app registration doesn't have the Azure DevOps token permissions yet. Add vso.pats and vso.pats_manage and grant admin consent."
	adoRunPATRefused       = "Azure DevOps refused to create a token for this run."
	adoRunPATUnreachable   = "Wardyn couldn't reach Azure DevOps to create this run's token. Try again."
	adoRunPATUnavailable   = "This deployment can't create Azure DevOps tokens for runs, so this run can't reach Azure DevOps. Ask an administrator to choose another way to connect."
	adoRunPATPaused        = "This run is paused, so Wardyn creates no Azure DevOps token for it until it resumes."
	adoRunPATEnded         = "This run has ended, so Wardyn creates no Azure DevOps token for it."
	adoRunPATUnmasked      = "This run started before Wardyn kept a record of its secrets for masking, so Wardyn creates no Azure DevOps token for it. Start the run again."
	adoRunPATRunUnread     = "Could not read this run, so no Azure DevOps token was created for it"
)

var (
	errADOPATUnavailable = errors.New("azure devops personal access tokens: this deployment cannot create one")
	errADOPATRunPaused   = errors.New("azure devops personal access tokens: the run is paused")
	errADOPATRunEnded    = errors.New("azure devops personal access tokens: the run has ended")
	errADOPATRunUnmasked = errors.New("azure devops personal access tokens: the run has no masking manifest")
	errADOPATRunUnread   = errors.New("azure devops personal access tokens: the run could not be read")
	// errADOPATStateUnavailable: the run's token state could not be read or written, so nothing
	// is created or handed out from a guess.
	errADOPATStateUnavailable = errors.New("azure devops personal access tokens: the run's token state is unavailable")
)

// adoInjectFormat is the header format a run's grants are authored with.
func adoInjectFormat(m types.ADOTokenMode) string {
	if m == types.ADOTokenModeMintedPAT {
		return adoRunPATInjectFormat
	}
	return adoEntraInjectFormat
}

// adoRunPATValue is the header value a token is sent as.
func adoRunPATValue(token string) string {
	return fmt.Sprintf(adoRunPATInjectFormat, base64.StdEncoding.EncodeToString([]byte(":"+token)))
}

// adoRunPATValidTo is when a token created now expires: the row's longest
// token life, but never more than adoRunPATEndGrace past the run's own end.
// ok is false when the run's end has already passed: no token is created
// then, since any lifetime would sit past the end-time bound.
func adoRunPATValidTo(now time.Time, hours int, endsAt *time.Time) (validTo time.Time, ok bool) {
	v := now.Add(time.Duration(hours) * time.Hour)
	if endsAt != nil {
		if endsAt.Before(now) {
			return time.Time{}, false
		}
		if end := endsAt.Add(adoRunPATEndGrace); end.Before(v) {
			v = end
		}
	}
	return v.UTC().Truncate(time.Second), true
}

// runPATClient is the token API a run's creates and revokes go to: the
// sign-in configuration's own vssps client, unless a test installed one.
func (s *Server) runPATClient(cfg ADOEntraConfig) (adoPATClient, error) {
	if s.adoPATs != nil {
		return s.adoPATs, nil
	}
	client, err := cfg.patClient()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errADOPATUnavailable, err)
	}
	return client, nil
}

// runPATRow is the ado_run_pats row for pat.
func runPATRow(runID uuid.UUID, sn adoEntraScopeSnapshot, pat adoPAT) (store.RunPAT, error) {
	id, err := uuid.Parse(pat.AuthorizationID)
	if err != nil {
		return store.RunPAT{}, fmt.Errorf("azure devops returned authorization id %q: %w", pat.AuthorizationID, err)
	}
	return store.RunPAT{
		RunID: runID, AuthorizationID: id, Owner: sn.OwnerSubject, ProviderRowID: sn.ProviderRowID,
		Org: sn.Organisation, Scope: pat.Scope, ValidTo: pat.ValidTo,
	}, nil
}

// mintRunPAT creates a token for runID scoped to caps, records it, masks it and
// audits it. The caller holds the run's cache entry.
func (s *Server) mintRunPAT(ctx context.Context, runID uuid.UUID, sn adoEntraScopeSnapshot, cfg ADOEntraConfig,
	caps []adoscope.Capability, validTo time.Time, reason string,
) (adoPAT, error) {
	st, ok := s.cfg.Store.(store.RunPATStore)
	if !ok {
		return adoPAT{}, errADOPATUnavailable
	}
	// The token's state is saved only against the run's masking manifest (adorunpat.Store.Save), so a run
	// without one is refused here, before Azure DevOps creates a token whose state cannot be saved.
	if s.cfg.ADORunPATs != nil {
		has, err := s.cfg.ADORunPATs.HasManifest(ctx, runID)
		switch {
		case err != nil:
			return adoPAT{}, fmt.Errorf("%w: %w", errADOPATStateUnavailable, err)
		case !has:
			return adoPAT{}, errADOPATRunUnmasked
		}
	}
	client, err := s.runPATClient(cfg)
	if err != nil {
		return adoPAT{}, err
	}
	scope, err := adoscope.PATScope(caps)
	if err != nil {
		return adoPAT{}, err
	}
	denied := func(err error) (adoPAT, error) {
		data := map[string]any{"reason": reason, "owner": sn.OwnerSubject, "provider_row": sn.ProviderRowID,
			"organisation": sn.Organisation, "scope": scope}
		var pe *adoPATError
		if errors.As(err, &pe) {
			data["refusal"], data["status"], data["pat_token_error"] = pe.Reason(), pe.Status, pe.PatTokenError
		} else {
			data["refusal"] = string(ADOEntraClassify(err))
		}
		s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", adoPATAuditMintDenied,
			runID.String(), "failure", mustJSON(data)))
		return adoPAT{}, err
	}
	// Read before the redeem: a disconnect or erase from here on is caught
	// after the record (adoSignInEnds).
	ends, err := s.readADOSignInEnds(ctx, sn.OwnerSubject)
	if err != nil {
		return denied(err)
	}
	// mintAccess holds S1: the sign-in is redeemed only with the console's
	// own secret.
	access, err := s.mintAccess(ctx, cfg, sn.OwnerSubject)
	if err != nil {
		return denied(err)
	}
	pat, err := client.Create(ctx, sn.Organisation, access.AccessToken, adoPATRequest{
		DisplayName: "Wardyn run " + runID.String()[:8], Scope: scope, ValidTo: validTo,
	})
	var pe *adoPATError
	if errors.As(err, &pe) && pe.Reason() == reasonADOPATPolicyBlocked {
		s.noteADOMintBlocked(ctx, cfg.RowID, sn.OwnerSubject, true) // /me/scm-access: blocked by the organisation
	}
	if err != nil {
		return denied(err)
	}
	s.noteADOMintBlocked(ctx, cfg.RowID, sn.OwnerSubject, false)
	// Mask before anything can render it: the value, and both forms it rides in,
	// on the run's masking manifest too so a restart still masks them. A token
	// whose renderings cannot be recorded is never handed out: it is revoked here.
	if err := s.maskMintedValue(ctx, runID, []byte(pat.Token),
		[]byte(base64.StdEncoding.EncodeToString([]byte(":"+pat.Token))), []byte(adoRunPATValue(pat.Token))); err != nil {
		s.revokeNeverRecordedPAT(ctx, runID, client, sn.Organisation, access.AccessToken, pat.AuthorizationID, adoPATRevokeUnrecorded)
		return adoPAT{}, fmt.Errorf("record the run token's masking renderings: %w", err)
	}
	if pat.ValidTo.IsZero() {
		pat.ValidTo = validTo
	}
	if pat.Scope == "" {
		pat.Scope = scope
	}
	row, err := runPATRow(runID, sn, pat)
	if err == nil {
		err = st.InsertRunPAT(ctx, row)
	}
	if err != nil {
		// An unrecorded token is never handed out: nothing could revoke it
		// after a crash. Revoke it now, best-effort.
		s.revokeNeverRecordedPAT(ctx, runID, client, sn.Organisation, access.AccessToken, pat.AuthorizationID, adoPATRevokeUnrecorded)
		return adoPAT{}, fmt.Errorf("record the run's personal access token: %w", err)
	}
	why, ended, err := s.adoSignInEndedSince(ctx, sn.OwnerSubject, ends)
	if err != nil {
		// The count cannot be read: the token cannot be shown to be clear of an end, so it is not handed out.
		s.revokeRunPATCreatedAcrossEnd(ctx, st, client, access.AccessToken, row, "ends_unreadable")
		return denied(err)
	}
	if ended {
		s.revokeRunPATCreatedAcrossEnd(ctx, st, client, access.AccessToken, row, why)
		return denied(fmt.Errorf("%w: the sign-in ended while this token was created", ErrADOEntraNotCaptured))
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", adoPATAuditMint,
		pat.AuthorizationID, "success", mustJSON(map[string]any{
			"reason": reason, "authorization_id": pat.AuthorizationID, "scope": pat.Scope,
			"valid_to": pat.ValidTo.UTC().Format(time.RFC3339), "owner": sn.OwnerSubject,
			"provider_row": sn.ProviderRowID, "organisation": sn.Organisation,
		})))
	return pat, nil
}

// adoRunPATRefusal maps a failed mint onto its answer. A transient status
// (adoPATTransientStatus) is a 503: the proxy keeps its last-good header and
// asks again.
func adoRunPATRefusal(err error) (status int, reason, body string) {
	var pe *adoPATError
	switch {
	case db.LockRefused(err), errors.Is(err, errADOPATStateUnavailable):
		return http.StatusServiceUnavailable, reasonLockUnavailable, lockUnavailableMsg
	case errors.Is(err, errADOPATUnavailable):
		return http.StatusForbidden, reasonADOPATUnavailable, adoRunPATUnavailable
	case errors.Is(err, ErrADOMintNeedsSecret):
		return http.StatusForbidden, ReasonADOPATNeedsConsoleApp, adoPATNeedsConsoleAppRefusal
	case errors.Is(err, errADOPATRunPaused):
		return http.StatusConflict, reasonADOPATRunInactive, adoRunPATPaused
	case errors.Is(err, errADOPATRunEnded):
		return http.StatusConflict, reasonADOPATRunInactive, adoRunPATEnded
	case errors.Is(err, errADOPATRunUnmasked):
		return http.StatusConflict, reasonADOPATRunUnmasked, adoRunPATUnmasked
	case errors.Is(err, errADOPATRunUnread):
		return http.StatusServiceUnavailable, reasonRunUnreadable, adoRunPATRunUnread
	case errors.As(err, &pe):
		status = http.StatusForbidden
		if adoPATTransientStatus(pe.Status) {
			status = http.StatusServiceUnavailable
		}
		switch reason = pe.Reason(); reason {
		case reasonADOPATPolicyBlocked:
			return status, reason, adoRunPATPolicyBlocked
		case reasonADOPATLifespanPolicy:
			return status, reason, adoRunPATLifespan
		case reasonADOPATConsentNeeded:
			return status, reason, adoRunPATConsentNeeded
		}
		return status, reason, adoRunPATRefused
	}
	class := ADOEntraClassify(err)
	if class == ADOEntraFailureUnavailable {
		return http.StatusServiceUnavailable, string(class), adoRunPATUnreachable
	}
	status, body = adoResolveFailureAnswer(class)
	if class == ADOEntraFailureNotCaptured {
		body = adoRunPATNotConnected
	}
	return status, string(class), body
}

// dispatchRunPAT creates the run's first token before any grant is written, so
// a person who has not connected is refused at launch. false means the run has
// been marked FAILED.
func (s *Server) dispatchRunPAT(ctx context.Context, run types.AgentRun, ado adoEntraRun) bool {
	sn := ado.snapshot()
	cfg, status, reason, body := s.adoEntraConfigFor(ctx, sn)
	if status != 0 {
		return s.refuseADOEntraDispatch(ctx, run, reason, body)
	}
	lctx, e, unlock, err := s.lockRunPAT(ctx, run.ID)
	if err != nil {
		_, reason, body := adoRunPATRefusal(err)
		return s.refuseADOEntraDispatch(ctx, run, reason, body)
	}
	// The caller's snapshot may predate an end: the stored run is read under the lock, as every later mint does.
	var pat adoPAT
	live, err := s.cfg.Store.GetRun(lctx, run.ID)
	validTo, ok := adoRunPATValidTo(s.boundNow(ctx), ado.patHours, live.EndsAt)
	switch {
	case err != nil:
		err = fmt.Errorf("%w: %w", errADOPATRunUnread, err)
	case live.State.IsTerminal(), !ok:
		err = errADOPATRunEnded
	default:
		pat, err = s.mintRunPAT(lctx, run.ID, sn, cfg, ado.caps, validTo, adoPATMintDispatch)
	}
	if err == nil {
		e.owner, e.cur, e.caps = sn.OwnerSubject, pat, slices.Clone(ado.caps)
		if err = s.saveRunPAT(lctx, run.ID, e); err != nil {
			s.revokeUnrecordedRunPAT(lctx, run.ID, sn, pat)
		}
	}
	// Unlocked before refusing: the refusal's revoke cascade takes this lock.
	unlock()
	if err != nil {
		_, reason, body := adoRunPATRefusal(err)
		return s.refuseADOEntraDispatch(ctx, run, reason, body)
	}
	return true
}

// resolveADORunPAT is resolveADOInjection's arm for a `minted_pat` run, reached
// once every snapshot check and the capability arm have passed. It always
// writes the answer.
func (s *Server) resolveADORunPAT(w http.ResponseWriter, r *http.Request, claims *identity.Claims,
	minted broker.Minted, grantID uuid.UUID, sn adoEntraScopeSnapshot, cfg ADOEntraConfig, sc types.SiteConfig,
	capAsk adoCapabilityGrant, responseCaps []adoscope.Capability, fail adoFail,
) bool {
	want := slices.Clone(responseCaps)
	if capAsk.capability != "" && !adoscope.Has(want, capAsk.capability) {
		want = append(want, capAsk.capability)
	}
	pat, err := s.runPATFor(r.Context(), claims.RunID, sn, cfg, sc, want, r.URL.Query().Get("stale_jti"))
	if err != nil {
		if s.answerADOSignInEnded(w, r, claims, sn, ADOEntraClassify(err), fail) {
			return true
		}
		status, reason, body := adoRunPATRefusal(err)
		return fail(status, reason, body, map[string]any{"owner": sn.OwnerSubject})
	}
	if capAsk.once != nil && s.spendADOOnce(w, r, claims, sn, grantID, minted.JTI, capAsk, fail) {
		return true
	}
	data := map[string]any{
		"purpose": "proxy-injection-ado", "grant_id": grantID, "jti": minted.JTI,
		"owner": sn.OwnerSubject, "provider_row": sn.ProviderRowID,
		"organisation": sn.Organisation, "capabilities": responseCaps,
		"authorization_id": pat.AuthorizationID, "pat_scope": pat.Scope,
	}
	if capAsk.capability != "" {
		data["capability"] = capAsk.capability
		if capAsk.once != nil {
			data["approval_id"] = capAsk.once.ID
		}
	}
	s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"secret.read", types.ADOEntraAccessTokenSecret, "success", mustJSON(data)))
	// The lease, not the PAT's validTo, brings the proxy back to re-judge drift
	// and the caps: 10 minutes on the cluster, as for bearer and own_pat, and 15
	// through a runner relay. Outside the renew window the re-resolve returns the
	// cached token, so it mints nothing.
	lease := storedKeyTTL
	if _, relayed := relayRunner(r.Context()); relayed {
		lease = residentRejudgeEvery
	}
	expires := pat.ValidTo
	if next := s.cfg.Now().Add(lease); next.Before(expires) {
		expires = next
	}
	// JTI is the token's own authorization id: the proxy names it back as
	// stale_jti when Azure DevOps refuses the header it holds.
	writeJSON(w, http.StatusOK, injectionResponse{
		Host: minted.Injection.Host, Header: adoEntraInjectHeader, Value: adoRunPATValue(pat.Token),
		JTI: pat.AuthorizationID, ExpiresAt: expires.UnixMilli(),
		CredentialExpiresAt: credentialExpiry(pat.ValidTo),
		Organisation:        sn.Organisation, Capabilities: adoCapabilityStrings(responseCaps),
	})
	return true
}

// runPATFor returns the token a resolve hands out, creating one when the run
// has none, when the cached one does not carry want, when it is inside
// adoRunPATRenewWindow of its validTo, or when staleJTI names it (at most once
// per adoRunPATForcedEvery). Only the last revokes the token it replaces, since
// Azure DevOps has already refused it.
func (s *Server) runPATFor(ctx context.Context, runID uuid.UUID, sn adoEntraScopeSnapshot, cfg ADOEntraConfig,
	sc types.SiteConfig, want []adoscope.Capability, staleJTI string,
) (adoPAT, error) {
	ctx, e, unlock, err := s.lockRunPAT(ctx, runID)
	if err != nil {
		return adoPAT{}, err
	}
	defer unlock()
	run, err := s.cfg.Store.GetRun(ctx, runID)
	switch {
	case err != nil:
		return adoPAT{}, fmt.Errorf("%w: %w", errADOPATRunUnread, err)
	case run.State.IsTerminal():
		return adoPAT{}, errADOPATRunEnded
	case run.PausedAt != nil:
		return adoPAT{}, errADOPATRunPaused
	}
	row, _ := gitProviderRowByID(sc, sn.ProviderRowID) // driftFrom proved it live with an Entra block
	ceiling := effectiveADOCeiling(row.Entra, adoCapOf(s.outerLayers(ctx, run)))
	now := s.boundNow(ctx)
	validTo, withinEnd := adoRunPATValidTo(now, row.Entra.PATHours(), run.EndsAt)
	stale := e.cur
	var reason string
	switch {
	case e.cur.Token == "":
		reason = adoPATMintRestart
		if e.paused {
			reason = adoPATMintResume
		}
		want = s.adoRunPATStanding(ctx, runID, sn, ceiling, want)
	case staleJTI != "" && staleJTI == e.cur.AuthorizationID && now.Sub(e.forcedAt) >= adoRunPATForcedEvery:
		reason = adoPATMintUpstream401
		e.forcedAt = now
	case !e.covers(want):
		reason = adoPATMintWiden
	case e.cur.ValidTo.Sub(now) < adoRunPATRenewWindow && withinEnd && validTo.After(e.cur.ValidTo):
		reason = adoPATMintRenewal
	default:
		if !withinEnd && !e.cur.ValidTo.After(now) {
			return adoPAT{}, errADOPATRunEnded // past the run's end, a token past its own validTo is not served
		}
		return e.cur, nil
	}
	if !withinEnd {
		return adoPAT{}, errADOPATRunEnded // a new token would outlive the run's end by more than the grace
	}
	// A new token never drops access the run already holds, only what the
	// live ceiling no longer allows.
	var caps []adoscope.Capability
	for _, c := range append(slices.Clone(e.caps), want...) {
		if adoscope.Has(ceiling, c) && !adoscope.Has(caps, c) {
			caps = append(caps, c)
		}
	}
	pat, err := s.mintRunPAT(ctx, runID, sn, cfg, caps, validTo, reason)
	if err != nil {
		if reason == adoPATMintUpstream401 {
			_ = s.saveRunPAT(ctx, runID, e) // the forced-mint mark holds even when the mint failed
		}
		if reason == adoPATMintRenewal && e.cur.ValidTo.After(now) && adoRenewalTransient(err) {
			// The current token still works until its validTo; the next resolve
			// tries again. Past it, or when the failure is not a passing one
			// (the sign-in ended, a refusal), the failure is the answer.
			return e.cur, nil
		}
		return adoPAT{}, err
	}
	e.owner, e.cur, e.caps, e.paused = sn.OwnerSubject, pat, caps, false
	if err := s.saveRunPAT(ctx, runID, e); err != nil {
		// Not handed out: no replica could be given it again, and nothing else records it.
		s.revokeUnrecordedRunPAT(ctx, runID, sn, pat)
		return adoPAT{}, err
	}
	if reason == adoPATMintUpstream401 {
		if st, ok := s.cfg.Store.(store.RunPATStore); ok {
			if old, rerr := runPATRow(runID, sn, stale); rerr == nil {
				s.revokeRunPAT(ctx, st, old, adoPATRevokeUpstream401)
			}
		}
	}
	return pat, nil
}

// adoRenewalTransient says a failed renewal is a passing outage, the only failure that leaves the cached
// token in use: a provider answer that is not a refusal, or an unreachable provider. A sign-in that ended, a
// refused or unauthorised create, a deployment that cannot mint and a run with no masking manifest are the
// answer.
func adoRenewalTransient(err error) bool {
	var pe *adoPATError
	if errors.As(err, &pe) {
		return adoPATTransientStatus(pe.Status)
	}
	switch {
	case errors.Is(err, errADOPATUnavailable), errors.Is(err, ErrADOMintNeedsSecret), errors.Is(err, errADOPATRunUnmasked):
		return false
	}
	return ADOEntraClassify(err) == ADOEntraFailureUnavailable
}

// revokeNeverRecordedPAT is the best-effort revoke of a token that was created but could not be
// recorded, so no row exists for the sweep to find. A failure is logged and audited with the
// authorization id: otherwise a live token nobody recorded is untraceable (#2802).
func (s *Server) revokeNeverRecordedPAT(ctx context.Context, runID uuid.UUID, client adoPATClient, org, accessToken, authorizationID, reason string) {
	// The mint may have failed because ctx was cut: the compensating revoke and its failure row run on a
	// context of their own, bounded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoPATCleanupTimeout)
	defer cancel()
	err := client.Revoke(ctx, org, accessToken, authorizationID)
	if err == nil {
		return
	}
	slog.ErrorContext(ctx, "wardynd: revoking an unrecorded Azure DevOps run token failed; it lives to its valid_to",
		slog.String("run_id", runID.String()), slog.String("authorization_id", authorizationID), slog.String("reason", reason), slog.Any("err", err))
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", adoPATAuditRevokeFailed, authorizationID, "failure",
		mustJSON(map[string]any{"reason": reason, "authorization_id": authorizationID, "organisation": org, "error": auditStepRevokeToken, "abandoned": true})))
}

// revokeUnrecordedRunPAT revokes a token mintRunPAT created whose value could not be recorded, so
// it is never handed out and not left to live to its validTo. Best-effort, like every revoke here.
func (s *Server) revokeUnrecordedRunPAT(ctx context.Context, runID uuid.UUID, sn adoEntraScopeSnapshot, pat adoPAT) {
	st, ok := s.cfg.Store.(store.RunPATStore)
	if !ok {
		return
	}
	if row, err := runPATRow(runID, sn, pat); err == nil {
		s.revokeRunPAT(ctx, st, row, adoPATRevokeUnrecorded)
	}
}

// adoRunPATStanding is want plus every capability approved for the whole run,
// for a token created with nothing cached to carry them forward (a restart or
// a resume), each held to the policy in force (adoApprovals). An unreadable approval list, or a stale capability
// that cannot be ended, adds nothing.
func (s *Server) adoRunPATStanding(ctx context.Context, runID uuid.UUID, sn adoEntraScopeSnapshot,
	ceiling, want []adoscope.Capability,
) []adoscope.Capability {
	if _, ok := s.cfg.Store.(runApprovalLister); !ok && s.cfg.Approvals == nil {
		return want
	}
	rows, cur, _, err := s.adoApprovals(ctx, runID)
	if err != nil {
		return want
	}
	out := slices.Clone(want)
	for _, c := range adoStanding(sn, ceiling, rows, cur) {
		if !adoscope.Has(out, c) {
			out = append(out, c)
		}
	}
	return out
}
