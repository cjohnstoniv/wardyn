// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// defaultUnitReadonlyMsg is the refusal of a write to the Default unit.
const defaultUnitReadonlyMsg = "The Default unit is set by WARDYN_DEFAULT_POLICY; change that and redeploy"

// defaultUnitWriteRefusal is the 409 for a write to id when id is the Default unit, else nil. Its walls
// are the deployment default, read at resolve, so no stored write could change them.
func defaultUnitWriteRefusal(id uuid.UUID) *unitWriteError {
	if id != store.DefaultUnitID {
		return nil
	}
	return writeRefusal(http.StatusConflict, reasonGovernanceUnitDefaultReadonly, "%s", defaultUnitReadonlyMsg)
}

// refuseDefaultUnitWrite writes defaultUnitWriteRefusal and reports true when there is one.
func refuseDefaultUnitWrite(w http.ResponseWriter, id uuid.UUID) bool {
	if e := defaultUnitWriteRefusal(id); e != nil {
		writeErrorReason(w, e.status, e.reason, e.msg)
		return true
	}
	return false
}

// writeUnitDeleteError answers a failed profile delete (or a dry run of one) and reports true, or
// reports false for a nil error.
func (s *Server) writeUnitDeleteError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	if notFoundIf(w, err, "governance profile", reasonGovernanceUnitNotFoundByID) {
		return true
	}
	var children *store.ErrProfileHasChildren
	if errors.As(err, &children) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse, fmt.Sprintf(
			"this governance profile is the base of %s — delete or re-base them first "+
				"(deleting it would silently widen them back to the deployment ceiling)", strings.Join(children.Names, ", ")))
		return true
	}
	var pinned *store.ErrUnitPinned
	if errors.As(err, &pinned) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse, unitPinnedMsg(pinned))
		return true
	}
	var live *store.ErrUnitHasLiveRuns
	if errors.As(err, &live) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitHasLiveRuns, unitLiveRunsMsg(live))
		return true
	}
	if errors.Is(err, store.ErrConflict) {
		writeErrorReason(w, http.StatusConflict, reasonGovernanceUnitInUse,
			"this governance profile is still assigned — delete its assignments first "+
				"(deleting it while assigned would silently widen everyone it bounds back to the deployment ceiling)")
		return true
	}
	writeServerError(w, r, "delete governance profile", err)
	return true
}

// unitPinnedMsg is the 409 a unit delete gets while workspaces or organisation components name it as
// their owning unit.
func unitPinnedMsg(e *store.ErrUnitPinned) string {
	var parts []string
	if len(e.Workspaces) > 0 {
		parts = append(parts, "workspace(s) "+strings.Join(e.Workspaces, ", "))
	}
	if len(e.Components) > 0 {
		parts = append(parts, "component(s) "+strings.Join(e.Components, ", "))
	}
	names := "a workspace or component"
	if len(parts) > 0 {
		names = strings.Join(parts, " and ")
	}
	return "this governance profile is pinned by " + names + "; unpin them first"
}

// unitLiveRunsMsg is the 409 a unit delete gets while runs that have not ended were launched under it: their
// entry limits are read from the unit.
func unitLiveRunsMsg(e *store.ErrUnitHasLiveRuns) string {
	return fmt.Sprintf("this governance profile has %d live run(s) launched under it; delete it after they end", e.Count)
}
