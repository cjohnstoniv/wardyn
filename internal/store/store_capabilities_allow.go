// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrCapabilityDenyHeld is AddCapabilityAllow's refusal: a deny already holds the grant's natural key, and an
// "Available to" add never turns a deny into an allow. Nothing was written.
var ErrCapabilityDenyHeld = errors.New("store: a deny holds this grant's key")

// CapabilityAllowAdder writes an allow row unless a deny holds its key. UpsertCapabilityGrant flips an existing
// row's effect in place, which is right for the Permissions screen's explicit choice and wrong for an add from a
// list that does not show denies. Optional: PG implements it.
type CapabilityAllowAdder interface {
	AddCapabilityAllow(ctx context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error)
}

var _ CapabilityAllowAdder = PG{}

// AddCapabilityAllow is UpsertCapabilityGrant for an allow row that refuses (ErrCapabilityDenyHeld) when a deny
// holds the key. The check and the write share one transaction under the governance target lock every writer of
// this grant takes, with the row locked, so no deny can land between them.
func (s PG) AddCapabilityAllow(ctx context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error) {
	if g.Effect != types.CapabilityAllow {
		return types.CapabilityGrant{}, errors.New("store: add capability allow: the grant is not an allow")
	}
	var out types.CapabilityGrant
	err := s.inTx(ctx, func(q Querier) error {
		if err := LockGovernanceTarget(ctx, q, "capability_grant", string(g.SubjectType), g.Subject, g.Capability, g.Value); err != nil {
			return err
		}
		cur, err := GetCapabilityGrantByKeyQ(ctx, q, string(g.SubjectType), g.Subject, g.Capability, g.Value, true)
		switch {
		case err == nil && cur.Effect == types.CapabilityDeny:
			return ErrCapabilityDenyHeld
		case err != nil && !errors.Is(err, ErrNotFound):
			return err
		}
		out, err = UpsertCapabilityGrantQ(ctx, q, g)
		return err
	})
	return out, err
}
