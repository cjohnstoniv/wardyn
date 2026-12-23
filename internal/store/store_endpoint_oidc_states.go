// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"
)

// EndpointOIDCStateStore is optional, like the other stores a caller type-asserts: the shared record that makes a
// model-provider endpoint sign-in state single use across replicas and restarts.
type EndpointOIDCStateStore interface {
	SpendEndpointOIDCState(ctx context.Context, stateSHA256 string, expires time.Time) (bool, error)
}

// SpendEndpointOIDCState records the state, named by the hex SHA-256 of it, as used until the attempt that carries
// it expires, and reports whether this call was the first to use it. A row expired an hour ago can never match a
// state the callback would still admit, so rows past that are pruned by this process's clock, the one the callback
// admits on, so a database clock that runs ahead cannot drop a record early; 100 at a time, skipping rows another
// callback's prune holds so concurrent callbacks never wait on each other.
func (s PG) SpendEndpointOIDCState(ctx context.Context, stateSHA256 string, expires time.Time) (bool, error) {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM endpoint_oidc_spent_states WHERE state_sha256 IN (SELECT state_sha256 FROM endpoint_oidc_spent_states WHERE expires_at < $1::timestamptz - interval '1 hour' ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED)`, time.Now()); err != nil {
		return false, fmt.Errorf("store: prune spent endpoint sign-in states: %w", err)
	}
	tag, err := s.Pool.Exec(ctx, `INSERT INTO endpoint_oidc_spent_states (state_sha256, expires_at) VALUES ($1, $2) ON CONFLICT DO NOTHING`, stateSHA256, expires)
	if err != nil {
		return false, fmt.Errorf("store: spend endpoint sign-in state: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
