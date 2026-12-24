// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Four-eyes on service identities. With WARDYN_GOVERNANCE_SECOND_HUMAN on, a human's create and any PATCH
// that changes the sponsor are held as one governance change of kind service_identity, the whole PATCH
// included, and apply only when a distinct human on the security tier approves them, against the state
// the proposal saw. A description or suspend PATCH, unsuspend and retire apply directly.
// A PATCH that sets or changes the prewrapped image prefix is held the same way; removing it on its own applies directly.
// Adding a co-sponsor is held too, and so is removing one from an identity with a sponsor cap, as op put with
// a payload an older server refuses.
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const govKindServiceIdentity = types.GovernanceTargetServiceIdentity

// serviceIdentityDiffView is the reviewer's view of a held service identity write.
type serviceIdentityDiffView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Sponsor     string `json:"sponsor"`
	UserType    string `json:"user_type"`
	Suspended   bool   `json:"suspended,omitempty"`
	SponsorCap  bool   `json:"sponsor_cap"`
	// PrewrappedPrefix is the bound value: "" once the sponsor has changed since it was set.
	PrewrappedPrefix string `json:"prewrapped_prefix,omitempty"`
	// Controller shows a held create of an identity controller. It is on this view only, never on serviceIdentityBase,
	// so the base hash of every identity stays what it was.
	Controller bool `json:"controller,omitempty"`
	// CoSponsors are the identity's current co-sponsors, so a held add or removal shows who joins or leaves. Like
	// Controller it is on this view only, never on serviceIdentityBase.
	CoSponsors []string `json:"co_sponsors,omitempty"`
}

func serviceIdentityViewOf(si types.ServiceIdentity) *serviceIdentityDiffView {
	v := &serviceIdentityDiffView{Name: si.Name, Description: si.Description, Sponsor: si.Sponsor,
		UserType: si.UserType, Suspended: si.SuspendedAt != nil, SponsorCap: si.SponsorCap, PrewrappedPrefix: si.PrewrappedPrefix, Controller: si.Controller}
	for _, c := range si.CoSponsors {
		v.CoSponsors = append(v.CoSponsors, c.Sponsor)
	}
	return v
}

// serviceIdentityBase is the state a held sponsor change is reviewed against: the identity's creation
// (a retired and recreated name differs), its retirement, its sponsor with the time it was set, and the
// suspension and description the held PATCH can also write, so a suspension or edit made after the
// proposal makes the change stale instead of being undone by it.
type serviceIdentityBase struct {
	Name         string     `json:"name"`
	CreatedAt    time.Time  `json:"created_at"`
	Sponsor      string     `json:"sponsor"`
	SponsorSince time.Time  `json:"sponsor_since"`
	RetiredAt    *time.Time `json:"retired_at,omitempty"`
	SuspendedAt  *time.Time `json:"suspended_at,omitempty"`
	Description  string     `json:"description,omitempty"`
	SponsorCap   bool       `json:"sponsor_cap,omitempty"`
	// PrewrappedPrefix is the bound value, so a prefix changed after the proposal, or unbound by any writer's sponsor
	// move, makes the held change stale. omitempty keeps the hash of an identity without one unchanged.
	PrewrappedPrefix string `json:"prewrapped_prefix,omitempty"`
	// SuspendedBy is in the base of a held PATCH that resumes the identity only (serviceUpdateBaseOf), so a suspension
	// taken over after the proposal, under the same suspended_at, makes the resume stale instead of being undone by it.
	// A resume held before this field existed was hashed without it, so it is refused as stale while a suspension names
	// who made it. omitempty keeps every other change's hash unchanged.
	SuspendedBy string `json:"suspended_by,omitempty"`
}

func serviceIdentityBaseOf(si types.ServiceIdentity) serviceIdentityBase {
	b := serviceIdentityBase{Name: si.Name, CreatedAt: si.CreatedAt.UTC(), Sponsor: si.Sponsor,
		SponsorSince: si.SponsorSince.UTC(), RetiredAt: si.RetiredAt, Description: si.Description, SponsorCap: si.SponsorCap,
		PrewrappedPrefix: si.PrewrappedPrefix}
	if si.SuspendedAt != nil {
		at := si.SuspendedAt.UTC()
		b.SuspendedAt = &at
	}
	return b
}

// serviceUpdateBaseOf is the base a held PATCH req is reviewed against: serviceIdentityBaseOf, with who made the
// suspension when req resumes the identity.
func serviceUpdateBaseOf(si types.ServiceIdentity, req updateServiceIdentityRequest) serviceIdentityBase {
	b := serviceIdentityBaseOf(si)
	if req.Suspended != nil && !*req.Suspended {
		b.SuspendedBy = si.SuspendedBy
	}
	return b
}

// serviceIdentityAbsent is a held create's base state: the name was free when it was proposed.
type serviceIdentityAbsent struct {
	Name   string `json:"name"`
	Absent bool   `json:"absent"`
}

// holdServiceIdentityCreate stores a create as a pending change. A dry run of the store write first
// shows it would apply, so a taken name, an unbound sponsor or an unknown type is the direct write's own
// refusal and is never held.
func (s *Server) holdServiceIdentityCreate(w http.ResponseWriter, r *http.Request, si types.ServiceIdentity) {
	err := s.readGovernanceState(r, func(q store.Querier) error {
		_, err := store.CreateServiceIdentityQ(r.Context(), q, si)
		return err
	})
	if writeServiceCreateError(w, r, err) {
		return
	}
	after := serviceIdentityViewOf(si)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindServiceIdentity, op: "create", key: si.Name,
		payload: serviceIdentityRequest{Name: si.Name, Description: si.Description, Sponsor: si.Sponsor, UserType: si.UserType, SponsorCap: si.SponsorCap, Controller: si.Controller},
		after:   after, changed: changedPaths(nil, after), baseState: serviceIdentityAbsent{Name: si.Name, Absent: true},
	})
}

// holdServiceIdentityUpdate stores a PATCH that changes the sponsor or turns the sponsor cap off as a pending
// change, whole: none of its description, suspend or cap change applies before the approval. A dry run first
// shows the store would accept it.
func (s *Server) holdServiceIdentityUpdate(w http.ResponseWriter, r *http.Request, cur types.ServiceIdentity, req updateServiceIdentityRequest) {
	var changed store.ServiceIdentityChanged
	err := s.readGovernanceState(r, func(q store.Querier) (err error) {
		changed, err = store.UpdateServiceIdentityQ(r.Context(), q, cur.Name, serviceIdentityChangeOf(req, principalFromRequest(r)))
		return err
	})
	if writeServiceUpdateError(w, r, err) {
		return
	}
	before, after := serviceIdentityViewOf(changed.Before), serviceIdentityViewOf(changed.After)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindServiceIdentity, op: "update", key: cur.Name, payload: req,
		before: before, after: after, changed: changedPaths(before, after), baseState: serviceUpdateBaseOf(changed.Before, req),
	})
}

func serviceIdentityChangeOf(req updateServiceIdentityRequest, by string) store.ServiceIdentityChange {
	return store.ServiceIdentityChange{Description: req.Description, Sponsor: req.Sponsor, Suspended: req.Suspended,
		SponsorCap: req.SponsorCap, PrewrappedPrefix: req.PrewrappedPrefix, By: by}
}

// applyServiceIdentityChange applies a held create, sponsor change, cap-off, co-sponsor add or co-sponsor removal inside
// the decision transaction.
// A create applies only while the name is free, the sponsor bound and active and the type defined; a
// sponsor change only while the identity is the one reviewed: not retired, not recreated, its sponsor,
// suspension and description unchanged. Anything else is store.ErrGovernanceChangeStale.
func applyServiceIdentityChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	if err := store.LockGovernanceTarget(ctx, q, govKindServiceIdentity, ch.TargetKey); err != nil {
		return govApplied{}, err
	}
	stale := func(err error) error {
		if errors.Is(err, store.ErrServiceNameTaken) || errors.Is(err, store.ErrServiceSponsorInvalid) ||
			errors.Is(err, store.ErrServiceUserTypeUnknown) || errors.Is(err, store.ErrServiceIdentityInactive) ||
			errors.Is(err, store.ErrNotFound) {
			return store.ErrGovernanceChangeStale
		}
		return err
	}
	switch ch.Op {
	case "put":
		return applyServiceSponsorChange(s, r, q, ch)
	case "create":
		var req serviceIdentityRequest
		if err := decodeHeldPayload(ch.Payload, &req); err != nil {
			return govApplied{}, writeRefusal(http.StatusBadRequest, reasonInvalidRequestBody, "invalid service identity: %v", err)
		}
		created, err := store.CreateServiceIdentityQ(ctx, q, types.ServiceIdentity{Name: req.Name, Description: req.Description,
			Sponsor: req.Sponsor, UserType: req.UserType, SponsorCap: req.SponsorCap, Controller: req.Controller, CreatedBy: ch.ProposedBy})
		if err != nil {
			return govApplied{}, stale(err)
		}
		data := map[string]any{"sponsor": created.Sponsor, "user_type": created.UserType, "sponsor_cap": created.SponsorCap}
		if created.Controller {
			data["controller"] = true
		}
		return govApplied{action: "service_identity.create", target: created.Principal(), data: data}, nil
	}
	var req updateServiceIdentityRequest
	if err := decodeHeldPayload(ch.Payload, &req); err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonInvalidRequestBody, "invalid service identity change: %v", err)
	}
	// The reviewed state is compared before anything is written: a stale decision commits its own state
	// change, so a write made ahead of it would commit too.
	cur, err := store.GetServiceIdentityForUpdateQ(ctx, q, ch.TargetKey)
	if err != nil {
		return govApplied{}, stale(err)
	}
	if computeETag(serviceUpdateBaseOf(cur, req)) != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	changed, err := store.UpdateServiceIdentityQ(ctx, q, ch.TargetKey, serviceIdentityChangeOf(req, ch.ProposedBy))
	if err != nil {
		return govApplied{}, stale(err)
	}
	return govApplied{action: "service_identity.update", target: changed.After.Principal(), data: serviceUpdateAuditData(changed),
		afterCommit: func() map[string]any {
			after := changed.After
			if after.Sponsor != changed.Before.Sponsor {
				s.sponsorsChanged()
			}
			if s.withServiceState(r, &after) != nil {
				after.State = after.BaseState()
			}
			data := map[string]any{"state": after.State}
			// A suspend held with the sponsor change, and the sponsor change itself, end the identity's live runs
			// once it applies.
			if reason, ends := serviceRunsEndReason(req, changed); ends {
				maps.Copy(data, s.approvedSuspendRunsData(r, after.Principal(), ch.ID, reason, s.changedRunsPick(changed, reason)))
			}
			return data
		}}, nil
}

// serviceSponsorChange is the payload of a held co-sponsor write, op put: exactly one field is set. An older server
// decodes a put as a PATCH, and its strict decoder refuses both names, so the apply fails closed there. The payload
// must never be {"sponsor": ...}: an older server would take that as a hand-over.
type serviceSponsorChange struct {
	AddSponsor    string `json:"add_sponsor,omitempty"`
	RemoveSponsor string `json:"remove_sponsor,omitempty"`
}

// holdServiceSponsorAdd stores a co-sponsor add as a pending change. A dry run of the store write first shows it
// would apply, so a person already sponsoring or not bound is the direct write's own refusal and is never held.
func (s *Server) holdServiceSponsorAdd(w http.ResponseWriter, r *http.Request, name, person string) {
	var changed store.ServiceIdentityChanged
	err := s.readGovernanceState(r, func(q store.Querier) (err error) {
		changed, err = store.AddServiceIdentitySponsorQ(r.Context(), q, name, person)
		return err
	})
	if writeServiceSponsorError(w, r, err) {
		return
	}
	s.proposeServiceSponsorChange(w, r, name, serviceSponsorChange{AddSponsor: person}, changed)
}

// holdServiceSponsorRemove is holdServiceSponsorAdd for a removal. Its after names the sponsor the identity is left
// with, which the apply passes back to the store as the sponsor the approver saw.
func (s *Server) holdServiceSponsorRemove(w http.ResponseWriter, r *http.Request, name, person string) {
	var removal store.ServiceSponsorRemoval
	err := s.readGovernanceState(r, func(q store.Querier) (err error) {
		removal, err = store.RemoveServiceIdentitySponsorQ(r.Context(), q, name, person, "")
		return err
	})
	if writeServiceSponsorError(w, r, err) {
		return
	}
	s.proposeServiceSponsorChange(w, r, name, serviceSponsorChange{RemoveSponsor: person}, removal.ServiceIdentityChanged)
}

func (s *Server) proposeServiceSponsorChange(w http.ResponseWriter, r *http.Request, name string, payload serviceSponsorChange, changed store.ServiceIdentityChanged) {
	before, after := serviceIdentityViewOf(changed.Before), serviceIdentityViewOf(changed.After)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindServiceIdentity, op: "put", key: name, payload: payload,
		before: before, after: after, changed: changedPaths(before, after), baseState: serviceIdentityBaseOf(changed.Before),
	})
}

// staleServiceSponsorWrite maps the refusals of a co-sponsor add or removal at an approval to a stale decision: the
// identity, or the people on it, are no longer what the proposal saw. Any other error is returned as it is.
func staleServiceSponsorWrite(err error) error {
	for _, stale := range []error{store.ErrServiceSponsorExists, store.ErrServiceSponsorLimit, store.ErrServiceSponsorNotFound,
		store.ErrServiceSponsorLast, store.ErrServiceSponsorPromotionChanged, store.ErrServiceSponsorInvalid,
		store.ErrDelegatePersonNotAllowed, store.ErrServiceIdentityInactive, store.ErrNotFound} {
		if errors.Is(err, stale) {
			return store.ErrGovernanceChangeStale
		}
	}
	return err
}

// reviewedSponsorOf is the sponsor a held removal's approver saw the identity left with: after.sponsor of its diff.
func reviewedSponsorOf(diff json.RawMessage) (string, bool) {
	var body governanceDiffBody
	if json.Unmarshal(diff, &body) != nil || len(body.After) == 0 {
		return "", false
	}
	var after serviceIdentityDiffView
	if json.Unmarshal(body.After, &after) != nil || after.Sponsor == "" {
		return "", false
	}
	return after.Sponsor, true
}

// applyServiceSponsorChange applies a held co-sponsor add or removal in the decision transaction, the identity's
// lock held. It applies only while the identity is the one reviewed (its base hash), and a removal only while it
// leaves the sponsor the approver saw. Every refusal comes before the store's first write.
func applyServiceSponsorChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var req serviceSponsorChange
	if err := decodeHeldPayload(ch.Payload, &req); err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonInvalidRequestBody, "invalid service identity sponsor change: %v", err)
	}
	if (req.AddSponsor == "") == (req.RemoveSponsor == "") {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonInvalidRequestBody, "invalid service identity sponsor change: name exactly one of add_sponsor and remove_sponsor")
	}
	cur, err := store.GetServiceIdentityForUpdateQ(ctx, q, ch.TargetKey)
	if err != nil {
		return govApplied{}, staleServiceSponsorWrite(err)
	}
	if computeETag(serviceIdentityBaseOf(cur)) != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	if req.RemoveSponsor != "" {
		return s.applyServiceSponsorRemove(r, q, ch, req.RemoveSponsor)
	}
	// An older replica may have connected since the proposal, and the person's access may have gone unreadable.
	if write, refused := s.serviceSponsorsPeerRefusal(r); refused {
		return govApplied{}, &govRefusal{why: "an older server is connected", write: func(w http.ResponseWriter, _ *http.Request) { write(w) }}
	}
	if cur.SponsorCap {
		var unresolved *errServiceSponsorUnresolved
		switch err := s.sponsorCapAdmits(ctx, req.AddSponsor); {
		case err == nil:
		case errors.As(err, &unresolved):
			return govApplied{}, &govRefusal{why: "the new sponsor's access cannot be read", write: func(w http.ResponseWriter, r *http.Request) {
				s.recordCapDenied(r, "service_identity.sponsor.add", cur.Principal(), unresolved)
				writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: serviceSponsorCapAddMsg,
					Reason: reasonServiceIdentitySponsorCapUnresolved, Detail: unresolved.cause})
			}}
		default:
			return govApplied{}, err
		}
	}
	changed, err := store.AddServiceIdentitySponsorQ(ctx, q, ch.TargetKey, req.AddSponsor)
	if err != nil {
		return govApplied{}, staleServiceSponsorWrite(err)
	}
	return govApplied{action: "service_identity.sponsor.add", target: changed.After.Principal(),
		data: map[string]any{"sponsor": req.AddSponsor, "co_sponsors": len(changed.After.CoSponsors)}}, nil
}

// applyServiceSponsorRemove is applyServiceSponsorChange's removal. The approver's after names the sponsor the
// identity is left with, and the store refuses the removal when it would now leave another.
func (s *Server) applyServiceSponsorRemove(r *http.Request, q store.Querier, ch types.GovernanceChange, person string) (govApplied, error) {
	reviewed, ok := reviewedSponsorOf(ch.Diff)
	if !ok {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	removal, err := store.RemoveServiceIdentitySponsorQ(r.Context(), q, ch.TargetKey, person, reviewed)
	if err != nil {
		return govApplied{}, staleServiceSponsorWrite(err)
	}
	return govApplied{action: "service_identity.sponsor.remove", target: removal.After.Principal(), data: serviceSponsorRemoveData(person, removal),
		afterCommit: func() map[string]any {
			s.sponsorsChanged()
			ended, left, err := s.endRunsOfRemovedSponsor(r, removal.After, person)
			data := map[string]any{"runs_ended": ended}
			if err != nil {
				slog.WarnContext(r.Context(), "api: an approved co-sponsor removal left runs live; they fall back to the identity's sponsor, who judges them from here",
					slog.String("service", removal.After.Principal()), slog.String("change_id", ch.ID.String()), slog.Any("err", err))
				data["runs_end_failed"], data["runs_left"] = true, uuidStrings(left)
			}
			return data
		}}, nil
}
