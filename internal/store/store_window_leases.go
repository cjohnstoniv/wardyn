// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The window input lease (migration 0701): the one open Mac or local window of a run, in Postgres so every
// replica agrees who has the run's input. The database's clock decides when a lease lapses.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// WindowLease is one row of run_window_leases. GrantID is the window's identity: only it renews or releases
// the row.
type WindowLease struct {
	RunID   uuid.UUID
	GrantID uuid.UUID
	Surface string // "mac_window" or "local_window"
	Replica string // the replica serving the window
}

// WindowLeaseKey names one lease: its run and the grant that must still hold it.
type WindowLeaseKey struct{ RunID, GrantID uuid.UUID }

// WindowLeaseStore is the window input lease record. Optional like AttachLeaseStore: the api layer
// type-asserts, and a store without it leaves the window's hold in the process.
type WindowLeaseStore interface {
	// ClaimWindowLease takes l.RunID's lease for l.GrantID when it is free or has lapsed, for ttl. It
	// reports true only when the row is now l.GrantID's.
	ClaimWindowLease(ctx context.Context, l WindowLease, ttl time.Duration) (bool, error)
	// RenewWindowLeases extends by ttl each lease in keys that its grant still holds, unlapsed, and
	// reports the keys it extended. A key it leaves out was not extended: the row is gone, lapsed, or
	// another grant's.
	RenewWindowLeases(ctx context.Context, keys []WindowLeaseKey, ttl time.Duration) (map[WindowLeaseKey]bool, error)
	// ReleaseWindowLease deletes the lease if grantID holds it.
	ReleaseWindowLease(ctx context.Context, runID, grantID uuid.UUID) error
	// LiveWindowLeaseRuns returns the runs in runIDs that have an unlapsed lease.
	LiveWindowLeaseRuns(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]bool, error)
}

var _ WindowLeaseStore = PG{}

// ClaimWindowLease — see WindowLeaseStore.
func (s PG) ClaimWindowLease(ctx context.Context, l WindowLease, ttl time.Duration) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `
		INSERT INTO run_window_leases (run_id, grant_id, surface, replica, since, expires_at)
		VALUES ($1, $2, $3, $4, now(), now() + $5::interval)
		ON CONFLICT (run_id) DO UPDATE SET
			grant_id = EXCLUDED.grant_id, surface = EXCLUDED.surface, replica = EXCLUDED.replica,
			since = EXCLUDED.since, expires_at = EXCLUDED.expires_at
		WHERE run_window_leases.expires_at <= now()`,
		l.RunID, l.GrantID, l.Surface, l.Replica, ttl.String())
	if err != nil {
		return false, fmt.Errorf("store: claim the window lease: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// RenewWindowLeases — see WindowLeaseStore. Every key in one statement.
func (s PG) RenewWindowLeases(ctx context.Context, keys []WindowLeaseKey, ttl time.Duration) (map[WindowLeaseKey]bool, error) {
	runs, grants := make([]uuid.UUID, len(keys)), make([]uuid.UUID, len(keys))
	for i, k := range keys {
		runs[i], grants[i] = k.RunID, k.GrantID
	}
	rows, err := s.Pool.Query(ctx, `
		UPDATE run_window_leases AS l SET expires_at = now() + $3::interval
		FROM unnest($1::uuid[], $2::uuid[]) AS k(run_id, grant_id)
		WHERE l.run_id = k.run_id AND l.grant_id = k.grant_id AND l.expires_at > now()
		RETURNING l.run_id, l.grant_id`, runs, grants, ttl.String())
	if err != nil {
		return nil, fmt.Errorf("store: renew the window leases: %w", err)
	}
	defer rows.Close()
	renewed := make(map[WindowLeaseKey]bool, len(keys))
	for rows.Next() {
		var k WindowLeaseKey
		if err := rows.Scan(&k.RunID, &k.GrantID); err != nil {
			return nil, fmt.Errorf("store: renew the window leases: %w", err)
		}
		renewed[k] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: renew the window leases: %w", err)
	}
	return renewed, nil
}

// ReleaseWindowLease — see WindowLeaseStore.
func (s PG) ReleaseWindowLease(ctx context.Context, runID, grantID uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM run_window_leases WHERE run_id = $1 AND grant_id = $2`, runID, grantID); err != nil {
		return fmt.Errorf("store: release the window lease: %w", err)
	}
	return nil
}

// LiveWindowLeaseRuns — see WindowLeaseStore.
func (s PG) LiveWindowLeaseRuns(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT run_id FROM run_window_leases WHERE run_id = ANY($1::uuid[]) AND expires_at > now()`, runIDs)
	if err != nil {
		return nil, fmt.Errorf("store: read the window leases: %w", err)
	}
	defer rows.Close()
	live := make(map[uuid.UUID]bool, len(runIDs))
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: read the window leases: %w", err)
		}
		live[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the window leases: %w", err)
	}
	return live, nil
}
