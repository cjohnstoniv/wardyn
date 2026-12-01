// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// capabilityGrantDenyHeldMsg is the keep_deny refusal. A deny is a wall, and "Available to" does not list denies,
// so an add from it must never quietly lift one.
const capabilityGrantDenyHeldMsg = "A deny for this subject on this resource already exists, so the allow was not added. " +
	"Remove the deny on Permissions first if this person should have access"

// upsertGrantKeepingDeny is the grant write: UpsertCapabilityGrant, or with keepDeny an allow that refuses
// (store.ErrCapabilityDenyHeld) when a deny holds its key. PG checks and writes in one transaction
// (store.CapabilityAllowAdder); a store without it reads the table first.
func (s *Server) upsertGrantKeepingDeny(ctx context.Context, g types.CapabilityGrant, keepDeny bool) (types.CapabilityGrant, error) {
	if !keepDeny {
		return s.cfg.Store.UpsertCapabilityGrant(ctx, g)
	}
	if adder, ok := s.cfg.Store.(store.CapabilityAllowAdder); ok {
		return adder.AddCapabilityAllow(ctx, g)
	}
	grants, err := s.cfg.Store.ListCapabilityGrants(ctx)
	if err != nil {
		return types.CapabilityGrant{}, err
	}
	for _, cur := range grants {
		if cur.Effect == types.CapabilityDeny && cur.SubjectType == g.SubjectType && cur.Subject == g.Subject &&
			cur.Capability == g.Capability && cur.Value == g.Value {
			return types.CapabilityGrant{}, store.ErrCapabilityDenyHeld
		}
	}
	return s.cfg.Store.UpsertCapabilityGrant(ctx, g)
}

// denyHeldIf answers store.ErrCapabilityDenyHeld as 409 capability_grant_deny_held and reports whether it did.
func denyHeldIf(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, store.ErrCapabilityDenyHeld) {
		return false
	}
	writeErrorReason(w, http.StatusConflict, reasonCapabilityGrantDenyHeld, capabilityGrantDenyHeldMsg)
	return true
}
