// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// unitPutCreateRefusal answers, on the write's transaction q, a PUT that would create at the id it named.
// A run keeps the id of the profile it was created under, so a profile created at a deleted one's id would
// govern that profile's runs: by default the PUT is a 404 and a new profile comes through POST, which mints
// its id. With Config.GovernanceUnitPutCreates the create goes through at an id nothing names
// (unitIDReuseRefusal) and is logged once it has stored.
func (s *Server) unitPutCreateRefusal(ctx context.Context, q store.Querier, creates bool, id uuid.UUID) error {
	switch {
	case !creates:
		return nil
	case !s.cfg.GovernanceUnitPutCreates:
		return &unitWriteError{status: http.StatusNotFound, reason: reasonGovernanceUnitNotFoundByID,
			msg: "governance profile not found; create a profile with POST /api/v1/governance/units"}
	}
	return unitIDReuseRefusal(ctx, q, id, uuid.Nil)
}

// unitIDReuseRefusal refuses, with the PUT's 404, a create at a unit id something still names
// (store.GovernanceUnitIDNamedQ): the id was a deleted unit's, and a unit made there would take over what
// names it. except is the held create being applied, which names its own id. Read on the create's own
// transaction, under the profile graph lock.
func unitIDReuseRefusal(ctx context.Context, q store.Querier, id, except uuid.UUID) error {
	named, err := store.GovernanceUnitIDNamedQ(ctx, q, id, except)
	if err != nil || !named {
		return err
	}
	return &unitWriteError{status: http.StatusNotFound, reason: reasonGovernanceUnitNotFoundByID,
		msg: "governance profile not found, and its id is still named by what a deleted profile left; create a profile with POST /api/v1/governance/units"}
}
