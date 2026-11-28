// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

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
