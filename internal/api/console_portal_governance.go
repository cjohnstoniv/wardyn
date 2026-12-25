// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The registration of a console portal (POST /admin/delegates with no issuer) under
// WARDYN_GOVERNANCE_SECOND_HUMAN: held for a second super admin as its own governance kind, as an issuer
// portal's is (delegate_governance.go). The portal row is written only in the decision transaction, so a
// rejected, withdrawn or expired change leaves no portal; the break-glass admin token writes it at once, with a
// governance.change.bypass row.
package api

import (
	"errors"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// govKindConsolePortal is the governance kind of a held console-portal registration. Its approver is a super
// admin, as for an issuer portal.
const govKindConsolePortal = "console_portal"

func init() {
	governanceChangeKinds[govKindConsolePortal] = govKind{approver: operatorApprover, apply: applyConsolePortalChange}
}

// consolePortalView is the approver's view of a held console-portal registration. It never carries the
// credential or its digest.
type consolePortalView struct {
	Name        string `json:"name"`
	IdPClientID string `json:"idp_client_id"`
	Group       string `json:"group"`
	RunInUnder  string `json:"run_in_under,omitempty"`
}

func consolePortalViewOf(d types.Delegate) *consolePortalView {
	v := &consolePortalView{Name: d.Name, IdPClientID: d.IdPClientID, Group: d.Group}
	if d.RunInUnder != nil {
		v.RunInUnder = d.RunInUnder.String()
	}
	return v
}

// consolePortalAudit is the delegate.create row's data for a console portal: never a credential or its digest.
func consolePortalAudit(d types.Delegate) map[string]any {
	data := map[string]any{"name": d.Name, "idp_client_id": d.IdPClientID, "group": d.Group}
	if d.RunInUnder != nil {
		data["run_in_under"] = d.RunInUnder.String()
	}
	return data
}

// holdConsolePortal stores a console-portal registration as a pending change. The credential is returned once,
// in the 202; the change holds only its digest.
func (s *Server) holdConsolePortal(w http.ResponseWriter, r *http.Request, d types.Delegate, raw string) {
	if _, ok := s.portalRegistryOf(); !ok {
		refuseRegistration(http.StatusNotImplemented, reasonDelegationStoreUnavailable, "", "delegation requires the Postgres store backend").write(w)
		return
	}
	after := consolePortalViewOf(d)
	s.proposeGovernanceChange(w, r, govProposal{
		kind: govKindConsolePortal, op: "create", key: d.ID.String(), payload: heldDelegate{Delegate: d, Digest: hashPortalCredential(raw)},
		after: after, changed: changedPaths(nil, after), baseState: delegateAbsent{ID: d.ID, Absent: true},
		answer: func(w http.ResponseWriter, saved types.GovernanceChange) {
			w.Header().Set("Location", "/api/v1/governance/changes/"+saved.ID.String())
			writeJSON(w, http.StatusAccepted, map[string]any{
				"pending_change": heldChangeAnswer{GovernanceChange: s.changeForRead(r, saved)},
				"credential":     raw,
			})
		},
	})
}

// applyConsolePortalChange registers a held console portal inside the decision transaction. The pinned unit is
// read again with its row held, so a unit removed while the change waited refuses the decision 409 and inserts
// nothing.
func applyConsolePortalChange(s *Server, r *http.Request, q store.Querier, ch types.GovernanceChange) (govApplied, error) {
	ctx := r.Context()
	var held heldDelegate
	if err := decodeHeldPayload(ch.Payload, &held); err != nil {
		return govApplied{}, writeRefusal(http.StatusBadRequest, reasonInvalidRequestBody, "invalid portal registration: %v", err)
	}
	reg, ok := s.portalRegistryOf()
	if !ok {
		return govApplied{}, writeRefusal(http.StatusNotImplemented, reasonDelegationStoreUnavailable, "delegation requires the Postgres store backend")
	}
	d := held.Delegate
	// A console portal has no user type; the built-in one makes lockPortalReferences hold only the unit.
	probe := d
	probe.UserType = types.UserTypeStandard
	if ref, err := lockPortalReferences(ctx, q, probe); err != nil || ref != nil {
		if ref != nil {
			return govApplied{}, ref.decided()
		}
		return govApplied{}, err
	}
	created, err := reg.CreateDelegateQ(ctx, q, d, held.Digest)
	if errors.Is(err, store.ErrDelegateAudienceTrusted) {
		return govApplied{}, writeRefusal(http.StatusUnprocessableEntity, reasonDelegateClientIDInvalid, "%s", delegateAudienceTrustedMsg)
	}
	if err != nil {
		return govApplied{}, err
	}
	return govApplied{action: "delegate.create", target: created.ID.String(), data: consolePortalAudit(created)}, nil
}
