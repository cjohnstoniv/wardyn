// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Four-eyes on service identities. With WARDYN_GOVERNANCE_SECOND_HUMAN on, a human's create and any PATCH
// that changes the sponsor are held as one governance change of kind service_identity, the whole PATCH
// included, and apply only when a distinct human on the security tier approves them, against the state
// the proposal saw. A description or suspend PATCH, unsuspend and retire apply directly.
// A PATCH that sets or changes the prewrapped image prefix is held the same way; removing it on its own applies directly.
package api

import (
	"errors"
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
}

func serviceIdentityViewOf(si types.ServiceIdentity) *serviceIdentityDiffView {
	return &serviceIdentityDiffView{Name: si.Name, Description: si.Description, Sponsor: si.Sponsor,
		UserType: si.UserType, Suspended: si.SuspendedAt != nil, SponsorCap: si.SponsorCap, PrewrappedPrefix: si.PrewrappedPrefix, Controller: si.Controller}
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
		before: before, after: after, changed: changedPaths(before, after), baseState: serviceIdentityBaseOf(changed.Before),
	})
}

func serviceIdentityChangeOf(req updateServiceIdentityRequest, by string) store.ServiceIdentityChange {
	return store.ServiceIdentityChange{Description: req.Description, Sponsor: req.Sponsor, Suspended: req.Suspended,
		SponsorCap: req.SponsorCap, PrewrappedPrefix: req.PrewrappedPrefix, By: by}
}

// applyServiceIdentityChange applies a held create, sponsor change or cap-off inside the decision transaction.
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
	if ch.Op == "create" {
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
	if computeETag(serviceIdentityBaseOf(cur)) != ch.BaseHash {
		return govApplied{}, store.ErrGovernanceChangeStale
	}
	changed, err := store.UpdateServiceIdentityQ(ctx, q, ch.TargetKey, serviceIdentityChangeOf(req, ch.ProposedBy))
	if err != nil {
		return govApplied{}, stale(err)
	}
	return govApplied{action: "service_identity.update", target: changed.After.Principal(), data: serviceUpdateAuditData(changed),
		afterCommit: func() map[string]any {
			after := changed.After
			if s.withServiceState(r, &after) != nil {
				after.State = after.BaseState()
			}
			data := map[string]any{"state": after.State}
			// A suspend held with the sponsor change, and the sponsor change itself, end the identity's live runs
			// once it applies.
			if reason, ends := serviceRunsEndReason(req, changed); ends {
				maps.Copy(data, s.approvedSuspendRunsData(r, after.Principal(), ch.ID, reason))
			}
			return data
		}}, nil
}
