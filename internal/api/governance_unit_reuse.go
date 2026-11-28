// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// unitPutCreateRefusal answers, on the write's transaction q, a PUT that would create at the id it named.
// A run keeps the id of the profile it was created under, so a profile created at a deleted one's id would
// govern that profile's runs: by default the PUT is a 404 and a new profile comes through POST, which mints
// its id. With Config.GovernanceUnitPutCreates the create goes through at an id that was never retired and
// nothing names (unitIDReuseRefusal) and is logged once it has stored. q is nil for a store with no
// governance transaction (a test double), which answers the same read itself (unitIDNamedReader) or the
// create is refused.
func (s *Server) unitPutCreateRefusal(ctx context.Context, q store.Querier, creates bool, id uuid.UUID) error {
	switch {
	case !creates:
		return nil
	case !s.cfg.GovernanceUnitPutCreates:
		return &unitWriteError{status: http.StatusNotFound, reason: reasonGovernanceUnitNotFoundByID,
			msg: "governance profile not found; create a profile with POST /api/v1/governance/units"}
	case q != nil:
		return unitIDReuseRefusal(ctx, q, id, uuid.Nil)
	}
	r, ok := s.cfg.Store.(unitIDNamedReader)
	if !ok {
		return errUnitIDUnchecked
	}
	return unitIDNamedRefusal(r.GovernanceUnitIDNamed(ctx, id))
}

// unitIDNamedReader is a store with no governance transaction that can still say whether a unit id was
// retired or is named (store.GovernanceUnitIDNamedQ's answer).
type unitIDNamedReader interface {
	GovernanceUnitIDNamed(ctx context.Context, id uuid.UUID) (bool, error)
}

// errUnitIDUnchecked refuses a create at a caller's id on a store that can read neither.
var errUnitIDUnchecked = errors.New("api: the store cannot read whether a governance profile id belonged to a deleted profile, so no profile is created at it")

// unitIDReuseRefusal refuses, with the PUT's 404, a create at a unit id that was retired or that something
// still names (store.GovernanceUnitIDNamedQ): the id was a deleted unit's, and a unit made there would take
// over what names it. except is the held create being applied, which names its own id. Read on the
// create's own transaction, under the profile graph lock.
func unitIDReuseRefusal(ctx context.Context, q store.Querier, id, except uuid.UUID) error {
	return unitIDNamedRefusal(store.GovernanceUnitIDNamedQ(ctx, q, id, except))
}

// unitIDNamedRefusal is the 404 for an id that read named, or the read's error.
func unitIDNamedRefusal(named bool, err error) error {
	if err != nil || !named {
		return err
	}
	return &unitWriteError{status: http.StatusNotFound, reason: reasonGovernanceUnitNotFoundByID,
		msg: "governance profile not found, and its id is still named by what a deleted profile left; create a profile with POST /api/v1/governance/units"}
}
