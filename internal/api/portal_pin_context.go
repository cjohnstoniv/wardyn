// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An issuer portal's people are known only through that portal, so no one adds them to a unit by hand. The pin
// the portal was registered with is their place to run: through that portal, the pin unit and every unit under
// it are their contexts for ordinary placement, at the user role. The contexts are built per request from the
// portal row and the unit tree as they stand, and are never stored.
//
// They count for placement only. A strict workspace or an organisation component with a unit pin is a protected
// resource's own condition, met only by a membership the person really holds, so a request carrying one is
// judged on actual memberships alone. The same holds when a run is extended, resumed or revived: the pin stands
// in for a membership only for a run with no such resource.

// errPortalUnitUnavailable: the portal row or the unit tree could not be read while placing an issuer portal's person.
var errPortalUnitUnavailable = errors.New("api: the portal's unit could not be read")

// portalPinsPerson is whether d is a live issuer portal with a pin and principal is one of its own people.
func portalPinsPerson(d types.Delegate, principal string) bool {
	if d.Issuer == "" || d.IssuerKey == "" || d.RevokedAt != nil || d.RunInUnder == nil {
		return false
	}
	prefix := types.PortalPersonPrefix + d.IssuerKey + ":"
	p := types.CanonicalUserSubject(principal)
	return strings.HasPrefix(p, prefix) && len(p) > len(prefix)
}

// stepsToAncestor counts the parent steps from id up to ancestor, which onPath has already found on its path.
func stepsToAncestor(byID map[uuid.UUID]types.GovernanceUnit, id, ancestor uuid.UUID) int {
	cur, n := &id, 0
	for ; cur != nil && *cur != ancestor && n <= store.MaxUnitDepthCap; n++ {
		cur = byID[*cur].ParentID
	}
	return n
}

// portalPinHoldsOwner is ownerMembershipRefusal's stand-in for a membership: true when the run was started by
// an issuer portal for its own person, that portal is still registered, its pin is on path (the run's unit
// and the units above it), and the run carries no strict workspace and no organisation component with a unit
// pin. Such a resource needs a membership the owner really holds, so for its run the pin never stands in. A
// resource that can no longer be read as ordinary (deleted since) counts as protected.
func (s *Server) portalPinHoldsOwner(ctx context.Context, run types.AgentRun, path map[uuid.UUID]bool) (bool, error) {
	if run.CreatedVia == nil || !types.IsPortalPersonPrincipal(run.CreatedBy) {
		return false, nil
	}
	dr, ok := s.cfg.Store.(store.DelegateReader)
	if !ok {
		return false, nil
	}
	d, err := dr.GetDelegateByID(ctx, *run.CreatedVia)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the portal that started the run: %w", err)
	}
	if !portalPinsPerson(d, run.CreatedBy) || !path[*d.RunInUnder] {
		return false, nil
	}
	protected, err := s.runHasStrictResource(ctx, run)
	if err != nil {
		return false, err
	}
	return !protected, nil
}

// runWorkspaceIDs is the workspaces a run records: every one its policy referenced at create, the attached ones
// first (AgentRun.WorkspaceIDs), and the workspace a governed scan run is linked to (AgentRun.WorkspaceID). Every
// check of a live run that reads its workspaces reads this set.
func runWorkspaceIDs(run types.AgentRun) []uuid.UUID {
	ids := slices.Clone(run.WorkspaceIDs)
	if run.WorkspaceID != nil && !slices.Contains(ids, *run.WorkspaceID) {
		ids = append(ids, *run.WorkspaceID)
	}
	return ids
}

// errRunResourcesUnreadable marks a failed read of the workspaces or organisation components a run records
// (runStrictPins), so a step that answers a failed read in its own reason (owner_unverifiable, or the revive's
// unreadable owner authority) can tell it from a failed read of the unit.
var errRunResourcesUnreadable = errors.New("api: a workspace or component the run records could not be read")

// strictResourceGone answers a run whose recorded workspace or organisation component no longer exists: what its
// pin was cannot be read, so every run is refused rather than judged as if it had none. A component answers as
// componentGoneRefusal does.
func strictResourceGone(component bool) *ownerRefusal {
	if component {
		return &ownerRefusal{status: http.StatusConflict, reason: reasonOwnerComponentGone,
			msg: "a component this run was launched with no longer exists; start a new run"}
	}
	return &ownerRefusal{status: http.StatusConflict, reason: reasonUnitMembershipGone, arm: "workspace_gone",
		msg: "a workspace this run was launched with no longer exists, so the unit it needs cannot be checked; start a new run without that workspace"}
}

// runStrictPins is the strict pins of the run's resources, read as they stand: the unit of each recorded workspace
// whose pin is strict (runWorkspaceIDs) and of each organisation component of the run's snapshot pinned to a unit.
// gone is the refusal for a recorded resource that can no longer be read (strictResourceGone), whoever the run's
// owner is.
func (s *Server) runStrictPins(ctx context.Context, run types.AgentRun) (pins []uuid.UUID, gone *ownerRefusal, err error) {
	if s.cfg.Store == nil {
		return nil, nil, nil
	}
	for _, id := range runWorkspaceIDs(run) {
		ws, err := s.cfg.Store.GetWorkspace(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, strictResourceGone(false), nil
		case err != nil:
			return nil, nil, fmt.Errorf("%w: read the run's workspace: %w", errRunResourcesUnreadable, err)
		case ws.OwningUnitID != nil && ws.OwningUnitStrict:
			pins = append(pins, *ws.OwningUnitID)
		}
	}
	comps, err := s.runComponentSnapshot(ctx, run.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errRunResourcesUnreadable, err)
	}
	cs, _ := s.cfg.Store.(store.ComponentStore)
	for _, c := range comps {
		if c.SelfDefined {
			continue
		}
		if c.ComponentID == nil || cs == nil {
			return nil, strictResourceGone(true), nil
		}
		row, err := cs.GetComponent(ctx, *c.ComponentID, "")
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, strictResourceGone(true), nil
		case err != nil:
			return nil, nil, fmt.Errorf("%w: read the run's component: %w", errRunResourcesUnreadable, err)
		case row.OwningUnitID != nil:
			pins = append(pins, *row.OwningUnitID)
		}
	}
	return pins, nil, nil
}

// runHasStrictResource is whether the run carries a strict resource as they stand, or one that is gone.
func (s *Server) runHasStrictResource(ctx context.Context, run types.AgentRun) (bool, error) {
	pins, gone, err := s.runStrictPins(ctx, run)
	return gone != nil || len(pins) > 0, err
}

// runLaunchedUngoverned is whether the run's launch stood outside governance (AgentRun.LaunchGoverned false) or, on a
// row from before that was recorded, is operator-owned or has no unit. Such a launch was held to no pin, so its run
// meets none later, whoever asks: the run row, not the caller, says how it was launched. A gone resource still
// refuses it (runStrictPins).
func runLaunchedUngoverned(run types.AgentRun) bool {
	if run.LaunchGoverned != nil {
		return !*run.LaunchGoverned
	}
	return run.OperatorOwned || run.UnitID == nil
}
