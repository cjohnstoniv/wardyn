// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The co-sponsor routes of a service identity: a security operator adds a person beside its sponsor, or removes
// one. Any current sponsor, signed in, lists, mints and revokes the identity's tokens (sponsoredIdentity); a
// removal revokes only the tokens that person minted, and ends the runs of a person who has signed out.
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

const (
	serviceSponsorExistsMsg  = "That person already sponsors this service identity"
	serviceSponsorMissingMsg = "That person does not sponsor this service identity"
	// serviceSponsorsChangedMsg answers a write that found the sponsors, or the cap, changed since its checks read them.
	serviceSponsorsChangedMsg = "The sponsors or the sponsor cap of this service identity changed while the request was checked: send it again"
	serviceSponsorLastMsg     = "No co-sponsor is bound and active to take over as the sponsor: hand the identity to another person with PATCH /service-identities/{name}, or retire it"
	// serviceSponsorCapAddMsg answers an add the sponsor cap refuses; the body's detail carries the cause.
	serviceSponsorCapAddMsg = "This service identity has a sponsor cap, so every sponsor's access must be readable, and that person's access could not be read"
	// serviceSponsorCapTurnOnMsg answers a PATCH turning sponsor_cap on while a co-sponsor's access cannot be read. It
	// names no one: the audit row does.
	serviceSponsorCapTurnOnMsg = "sponsor_cap cannot be turned on while a co-sponsor's access cannot be read; the audit row names them"
)

// serviceSponsorLimitMsg answers an add to an identity that has the most co-sponsors.
var serviceSponsorLimitMsg = fmt.Sprintf("A service identity has at most %d co-sponsors", types.MaxServiceCoSponsors)

// serviceSponsorRequest is POST /service-identities/{name}/sponsors's body, the person to add. It IS the SDK's body
// (dto_alias_test.go pins it).
type serviceSponsorRequest = client.AddServiceIdentitySponsorRequest

// handleAddServiceSponsor is POST /api/v1/service-identities/{name}/sponsors: the person becomes a co-sponsor, who
// may mint and revoke the identity's tokens and keeps it usable while signed in. On an identity with sponsor_cap the
// person's own access must be readable, as it bounds every request the identity makes from now on.
func (s *Server) handleAddServiceSponsor(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	var req serviceSponsorRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if !s.serviceSponsorShape(req.Sponsor) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
		return
	}
	ctx, name := r.Context(), chi.URLParam(r, "name")
	if s.refuseServiceSponsorsPeers(w, r) {
		return
	}
	var (
		changed store.ServiceIdentityChanged
		mode    govWriteMode
		err     error
	)
	// A cap turned on between the admission read and the locked write rolls the write back, and the add is admitted
	// and routed again against the cap that is now on.
	for attempt := 0; attempt < serviceSponsorAddAttempts; attempt++ {
		capped, ok := s.capAdmitsNewSponsor(w, r, ss, name, req.Sponsor)
		if !ok {
			return
		}
		if mode, ok = s.governanceWriteMode(w, r); !ok {
			return
		}
		if mode == govQueue {
			s.holdServiceSponsorAdd(w, r, name, req.Sponsor)
			return
		}
		if changed, err = s.addServiceSponsorNow(ctx, name, req.Sponsor, capped); !errors.Is(err, errServiceSponsorCapChanged) {
			break
		}
	}
	if writeServiceSponsorError(w, r, err) {
		return
	}
	after := changed.After
	stateErr := s.withServiceState(r, &after)
	if stateErr != nil {
		after.State = after.BaseState()
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "service_identity.sponsor.add",
		after.Principal(), "success", mustJSON(map[string]any{"sponsor": req.Sponsor, "co_sponsors": len(after.CoSponsors)})))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindServiceIdentity, after.Principal(), "success", nil)
	}
	if stateErr != nil {
		writeServerError(w, r, "read the sponsor's session", stateErr)
		return
	}
	writeJSON(w, http.StatusCreated, after)
}

// coSponsorsCheckedCtxKey carries the co-sponsor set a PATCH's sponsor_cap turn-on validated to the write that commits it.
type coSponsorsCheckedCtxKey struct{}

func withCoSponsorsChecked(ctx context.Context, checked *[]string) context.Context {
	return context.WithValue(ctx, coSponsorsCheckedCtxKey{}, checked)
}

func coSponsorsCheckedFrom(ctx context.Context) *[]string {
	checked, _ := ctx.Value(coSponsorsCheckedCtxKey{}).(*[]string)
	return checked
}

// serviceSponsorAddAttempts bounds how often a direct add is admitted again after the identity's sponsor cap changed.
const serviceSponsorAddAttempts = 3

// errServiceSponsorCapChanged rolls back a direct add whose locked identity has the sponsor cap on while the admission
// decision was made with it off.
var errServiceSponsorCapChanged = errors.New("api: the sponsor cap changed while the sponsor was admitted")

// addServiceSponsorNow adds sponsor to the identity name in one governance transaction. capped is the sponsor_cap
// state the admission decision used; the locked row must not have it on when the decision did not.
func (s *Server) addServiceSponsorNow(ctx context.Context, name, sponsor string, capped bool) (store.ServiceIdentityChanged, error) {
	var changed store.ServiceIdentityChanged
	err := s.writeGovernance(ctx, func(q store.Querier) (err error) {
		if changed, err = store.AddServiceIdentitySponsorQ(ctx, q, name, sponsor); err != nil {
			return err
		}
		if changed.Before.SponsorCap && !capped {
			return errServiceSponsorCapChanged
		}
		return nil
	})
	return changed, err
}

// capAdmitsNewSponsor reads the identity and, when it has sponsor_cap, asks sponsorCapAdmits of person. It reports
// capped, whether the cap was on for that decision, and ok false after answering: the identity is missing, the cap needs sign-in, person's access cannot be read (422, and a
// denied row naming them), or the read failed. A retired identity is left to the store's own refusal.
func (s *Server) capAdmitsNewSponsor(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name, person string) (capped, ok bool) {
	ctx := r.Context()
	cur, err := ss.GetServiceIdentity(ctx, name)
	if notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound) {
		return false, false
	}
	if err != nil {
		writeServerError(w, r, "read service identity", err)
		return false, false
	}
	if !cur.SponsorCap || cur.RetiredAt != nil {
		return false, true
	}
	if !s.sponsorCapNeedsSSO(w) {
		return false, false
	}
	var unresolved *errServiceSponsorUnresolved
	switch err := s.sponsorCapAdmits(ctx, person); {
	case err == nil:
		return true, true
	case errors.As(err, &unresolved):
		s.recordCapDenied(r, "service_identity.sponsor.add", cur.Principal(), unresolved)
		writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: serviceSponsorCapAddMsg,
			Reason: reasonServiceIdentitySponsorCapUnresolved, Detail: unresolved.cause})
	default:
		writeServerError(w, r, "read the new sponsor's access", err)
	}
	return false, false
}

// capTurnOnAdmitsCoSponsors is the check of a PATCH that turns sponsor_cap on: every co-sponsor's access must be
// readable, since the cap makes it bound every request. It does nothing when the cap is already on, or when the
// same PATCH hands the identity to another sponsor (handTo), which ends every co-sponsor in the same write, and
// reports false after answering. It names no one in the answer, and the denied service_identity.update row names
// the first co-sponsor whose access could not be read. The primary sponsor is not read here, as before.
// checked is the co-sponsor set that was read, which the PATCH's write must find unchanged; nil when none was.
func (s *Server) capTurnOnAdmitsCoSponsors(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string, handTo *string) (checked *[]string, ok bool) {
	ctx := r.Context()
	cur, err := ss.GetServiceIdentity(ctx, name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, true // the store's own refusal answers the PATCH
	case err != nil:
		writeServerError(w, r, "read service identity", err)
		return nil, false
	case cur.SponsorCap || cur.RetiredAt != nil, handTo != nil && *handTo != cur.Sponsor:
		return nil, true
	}
	names := []string{}
	for _, c := range cur.CoSponsors {
		names = append(names, c.Sponsor)
	}
	for _, c := range cur.CoSponsors {
		err := s.sponsorCapAdmits(ctx, c.Sponsor)
		var unresolved *errServiceSponsorUnresolved
		switch {
		case err == nil:
			continue
		case errors.As(err, &unresolved):
			s.recordCapDenied(r, "service_identity.update", cur.Principal(), unresolved)
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorCapUnresolved, serviceSponsorCapTurnOnMsg)
		default:
			writeServerError(w, r, "read a co-sponsor's access", err)
		}
		return nil, false
	}
	return &names, true
}

// recordCapDenied writes the denied row of a refusal for a sponsor whose access cannot be read, naming them.
func (s *Server) recordCapDenied(r *http.Request, action, target string, unresolved *errServiceSponsorUnresolved) {
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), action, target, "denied",
		mustJSON(map[string]any{"reason": reasonServiceIdentitySponsorCapUnresolved, "cause": unresolved.cause,
			audit.SponsorBlockingKey: unresolved.sponsor})))
}

// handleRemoveServiceSponsor is DELETE /api/v1/service-identities/{name}/sponsors/{principal}: the person stops
// sponsoring the identity. Removing the sponsor promotes the longest-standing co-sponsor who is bound and active.
// The tokens the person minted are revoked, and so are the inbound trusts they last confirmed and their attach
// tickets on the identity's runs. Their runs are ended too, when they have signed out or been deactivated: a removal
// must not undo a sign-out. Their other runs carry on under the identity's sponsor.
func (s *Server) handleRemoveServiceSponsor(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	ctx, name, person := r.Context(), chi.URLParam(r, "name"), principalParam(r)
	mode, ok := s.serviceSponsorRemoveMode(w, r, ss, name)
	if !ok {
		return
	}
	if mode == govQueue {
		s.holdServiceSponsorRemove(w, r, name, person)
		return
	}
	removal, err := s.removeServiceSponsorNow(ctx, name, person, mode)
	if errors.Is(err, errHoldForApproval) {
		// The cap was turned on after the mode was chosen: choose again, as for a capped identity.
		if mode, ok = s.governanceWriteMode(w, r); !ok {
			return
		}
		if mode == govQueue {
			s.holdServiceSponsorRemove(w, r, name, person)
			return
		}
		removal, err = s.removeServiceSponsorNow(ctx, name, person, mode)
	}
	if writeServiceSponsorError(w, r, err) {
		return
	}
	s.sponsorsChanged()
	after := removal.After
	ended, left, runsErr := s.endRunsOfRemovedSponsor(r, after, person)
	stateErr := s.withServiceState(r, &after)
	if stateErr != nil {
		after.State = after.BaseState()
	}
	data := serviceSponsorRemoveData(person, removal)
	data["runs_ended"] = ended
	if runsErr != nil {
		data["runs_end_failed"], data["runs_left"] = true, uuidStrings(left)
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "service_identity.sponsor.remove",
		after.Principal(), "success", mustJSON(data)))
	if mode == govBypass {
		s.recordGovernanceBypass(r, govKindServiceIdentity, after.Principal(), "success", nil)
	}
	// The removal is committed and a repeat of it answers not found, so the 500 names the remedy an approval's
	// answer does (serviceSponsorRemovalRunsNotEnded) and says runs_end_failed. It is written here, whatever class
	// the wrapped error is, so the sentence naming the remedy is not lost.
	if runsErr != nil {
		msg := serviceSponsorRemovalRunsNotEnded
		if len(left) == 0 {
			msg = serviceSponsorRemovalRunsUnread
		}
		writeJSON(w, http.StatusInternalServerError, struct {
			errorBody
			RunsEndFailed bool `json:"runs_end_failed"`
		}{errorBody{Error: loggedMsg(r.Context(), msg, runsErr), Reason: reasonInternalError}, true})
		return
	}
	if stateErr != nil {
		writeServerError(w, r, "read the sponsor's session", stateErr)
		return
	}
	writeJSON(w, http.StatusOK, after)
}

// removeServiceSponsorNow removes person from the identity name in one governance transaction. The mode was chosen
// from a read made without the identity's lock, so a direct write (govDirect) that finds the sponsor cap on in the
// locked row, with WARDYN_GOVERNANCE_SECOND_HUMAN on, rolls back with errHoldForApproval: that removal is held.
func (s *Server) removeServiceSponsorNow(ctx context.Context, name, person string, mode govWriteMode) (store.ServiceSponsorRemoval, error) {
	var removal store.ServiceSponsorRemoval
	err := s.writeGovernance(ctx, func(q store.Querier) (err error) {
		if removal, err = store.RemoveServiceIdentitySponsorQ(ctx, q, name, person, ""); err != nil {
			return err
		}
		if mode == govDirect && removal.Before.SponsorCap && envEnabled(envGovernanceSecondHuman) {
			return errHoldForApproval
		}
		return nil
	})
	return removal, err
}

// serviceSponsorRemoveData is the service_identity.sponsor.remove row's data without the runs the removal ended.
func serviceSponsorRemoveData(person string, removal store.ServiceSponsorRemoval) map[string]any {
	data := map[string]any{"sponsor": person, "tokens_revoked": removal.TokensRevoked, "trusts_removed": removal.TrustsRemoved,
		"tickets_ended": removal.TicketsEnded}
	if removal.Promoted != "" {
		data["sponsor_to"] = removal.Promoted
	}
	return data
}

// serviceSponsorRemoveMode is how a removal is carried out. Removing a co-sponsor from an identity without a sponsor
// cap only narrows the set, so it is direct; with the cap it can widen what the identity may do, so with
// WARDYN_GOVERNANCE_SECOND_HUMAN on it is held (the admin token writes it directly and the write is recorded). It
// reports false after answering.
func (s *Server) serviceSponsorRemoveMode(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string) (govWriteMode, bool) {
	if !envEnabled(envGovernanceSecondHuman) {
		return govDirect, true
	}
	cur, err := ss.GetServiceIdentity(r.Context(), name)
	if writeServiceSponsorError(w, r, err) {
		return govDirect, false
	}
	if !cur.SponsorCap {
		return govDirect, true
	}
	return s.governanceWriteMode(w, r)
}

func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// writeServiceSponsorError answers an add or remove error and reports whether it wrote one.
func writeServiceSponsorError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrServiceSponsorExists):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentitySponsorExists, serviceSponsorExistsMsg)
	case errors.Is(err, store.ErrServiceSponsorLimit):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorLimit, serviceSponsorLimitMsg)
	case errors.Is(err, store.ErrServiceSponsorNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonServiceIdentitySponsorNotFound, serviceSponsorMissingMsg)
	case errors.Is(err, store.ErrServiceSponsorLast):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentitySponsorLast, serviceSponsorLastMsg)
	case errors.Is(err, errServiceSponsorCapChanged), errors.Is(err, store.ErrServiceSponsorsChanged):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentitySponsorsChanged, serviceSponsorsChangedMsg)
	case errors.Is(err, store.ErrServiceSponsorInvalid), errors.Is(err, store.ErrDelegatePersonNotAllowed):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid, serviceSponsorMsg)
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonServiceIdentityNotFound, serviceNotFoundMsg)
	case errors.Is(err, store.ErrServiceIdentityInactive):
		writeErrorReason(w, http.StatusConflict, reasonServiceIdentityInactive, "the service identity is retired")
	default:
		writeServerError(w, r, "change the service identity's sponsors", err)
	}
	return true
}

// endRunsOfRemovedSponsor ends, after a removal has committed, the non-terminal runs of si that x authored when x
// can no longer stand behind them: x is deactivated or purged, or x's session was cut since the run began
// (CheckSession at the run's creation, identity mode). Every other run of x's carries on under the identity's
// sponsor, which judges it from its start. It returns how many it ended, and the runs whose kill failed. A crash
// between the commit and this sweep leaves those runs running.
func (s *Server) endRunsOfRemovedSponsor(r *http.Request, si types.ServiceIdentity, x string) (ended int, left []uuid.UUID, err error) {
	return s.endServiceRunsWhere(r, si.Principal(), killReasonServiceSponsorInactive, func(ctx context.Context, run types.AgentRun) (bool, error) {
		if run.HumanAuthor != x {
			return false, nil
		}
		return s.sponsorGoneAt(ctx, x, run.CreatedAt)
	})
}

// sponsorGoneAt reports whether person is deactivated or purged, or has no live session as of at.
func (s *Server) sponsorGoneAt(ctx context.Context, person string, at time.Time) (bool, error) {
	live, err := s.resumeNotBlocked(ctx, person)
	if err != nil || !live {
		return !live && err == nil, err
	}
	if s.cfg.SessionRevocations == nil {
		return true, nil
	}
	status, err := oidc.CheckSession(ctx, s.cfg.SessionRevocations, person, "", oidc.Issue{At: at}, -1)
	return err == nil && status != oidc.SessionLive, err
}
