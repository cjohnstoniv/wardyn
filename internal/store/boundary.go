// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// BoundaryStore reads the Wardyn boundary (migration 0200). A side interface, as RunPATReader
// is: a store that does not implement it has no boundary, so every run resolves as before.
type BoundaryStore interface {
	GetBoundary(ctx context.Context) (types.Boundary, error)
	PutBoundary(ctx context.Context, b types.BoundaryWrite, by string) (types.Boundary, error)
}

// GetBoundary returns the boundary, or an empty no_limits one when none was ever written.
func (s PG) GetBoundary(ctx context.Context) (types.Boundary, error) {
	return GetBoundaryQ(ctx, s.Pool)
}

// PutBoundary replaces the boundary, and marks it seeded so a fresh-install seed never overwrites it.
func (s PG) PutBoundary(ctx context.Context, b types.BoundaryWrite, by string) (types.Boundary, error) {
	return PutBoundaryQ(ctx, s.Pool, b, by)
}

// GetBoundaryQ is GetBoundary on q.
func GetBoundaryQ(ctx context.Context, q Querier) (types.Boundary, error) {
	var b types.Boundary
	var spec, limits, contact, reasons, stamps []byte
	err := q.QueryRow(ctx, `SELECT mode, spec, limits, contact, updated_by, updated_at, locked_knobs, domain_reasons, list_stamps FROM governance_boundary WHERE singleton`).
		Scan(&b.Mode, &spec, &limits, &contact, &b.UpdatedBy, &b.UpdatedAt, &b.LockedKnobs, &reasons, &stamps)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.Boundary{Mode: types.BoundaryNoLimits}, nil
	}
	if err != nil {
		return types.Boundary{}, fmt.Errorf("store: get boundary: %w", err)
	}
	if err := json.Unmarshal(spec, &b.Spec); err != nil {
		return types.Boundary{}, fmt.Errorf("store: unmarshal boundary spec: %w", err)
	}
	if err := json.Unmarshal(limits, &b.Limits); err != nil {
		return types.Boundary{}, fmt.Errorf("store: unmarshal boundary limits: %w", err)
	}
	if contact != nil {
		if err := json.Unmarshal(contact, &b.Contact); err != nil {
			return types.Boundary{}, fmt.Errorf("store: unmarshal boundary contact: %w", err)
		}
	}
	if b.DomainReasons, err = unmarshalDomainReasons(reasons); err != nil {
		return types.Boundary{}, err
	}
	if b.ListStamps, err = unmarshalListStamps(stamps); err != nil {
		return types.Boundary{}, err
	}
	return b, nil
}

// PutBoundaryQ replaces the boundary on q and returns it as stored. A nil b.LockedKnobs keeps the
// stored locks. b.DomainReasons is stored exactly as given, '{}' when nil or empty: unlike the locks, a
// nil map does not keep the stored reasons, because the api's reason check already filled an omitted one.
func PutBoundaryQ(ctx context.Context, q Querier, b types.BoundaryWrite, by string) (types.Boundary, error) {
	spec, err := json.Marshal(b.Spec)
	if err != nil {
		return types.Boundary{}, fmt.Errorf("store: marshal boundary spec: %w", err)
	}
	limits, err := json.Marshal(b.Limits)
	if err != nil {
		return types.Boundary{}, fmt.Errorf("store: marshal boundary limits: %w", err)
	}
	var contact []byte
	if b.Contact != nil {
		if contact, err = json.Marshal(b.Contact); err != nil {
			return types.Boundary{}, fmt.Errorf("store: marshal boundary contact: %w", err)
		}
	}
	var locks []string // NULL keeps the stored locks
	if b.LockedKnobs != nil {
		locks = nonNil(*b.LockedKnobs)
	}
	var reasonMap map[string]string
	if b.DomainReasons != nil {
		reasonMap = *b.DomainReasons
	}
	reasons, err := marshalDomainReasons(reasonMap)
	if err != nil {
		return types.Boundary{}, err
	}
	// seeded_at: a written boundary is never seeded afterwards (internal/db/fresh_seed.go).
	if _, err := q.Exec(ctx, `
		INSERT INTO governance_boundary (singleton, mode, spec, limits, contact, updated_by, updated_at, locked_knobs, seeded_at, domain_reasons)
		VALUES (true, $1, $2, $3, $4, $5, now(), COALESCE($6::text[], '{}'), now(), $7)
		ON CONFLICT (singleton) DO UPDATE
			SET mode = EXCLUDED.mode, spec = EXCLUDED.spec, limits = EXCLUDED.limits, contact = EXCLUDED.contact,
			    updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at,
			    locked_knobs = COALESCE($6::text[], governance_boundary.locked_knobs),
			    domain_reasons = EXCLUDED.domain_reasons,
			    seeded_at = COALESCE(governance_boundary.seeded_at, now())`,
		string(b.Mode), spec, limits, contact, by, locks, reasons); err != nil {
		return types.Boundary{}, fmt.Errorf("store: put boundary: %w", err)
	}
	return GetBoundaryQ(ctx, q)
}

// marshalDomainReasons is the stored form of an allowlist's reasons: the map as JSON, '{}' when empty.
func marshalDomainReasons(m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte(`{}`), nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("store: marshal domain reasons: %w", err)
	}
	return b, nil
}

// unmarshalDomainReasons reads a stored reasons column; an empty map reads as nil.
func unmarshalDomainReasons(raw []byte) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("store: unmarshal domain reasons: %w", err)
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}
