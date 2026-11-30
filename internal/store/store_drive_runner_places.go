// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// DriveRunnerPlaceStore keeps the drives kept on an organisation runner (drive_runner_places).
type DriveRunnerPlaceStore interface {
	// PutDriveRunnerPlace makes p the drive's one place, replacing any other, under the drive's row lock, and returns
	// the stored place and the one it replaced (nil for none). ErrNotFound when the drive or the runner is gone, and
	// *DrivePlaceRefusedError when the pair cannot hold a place.
	PutDriveRunnerPlace(ctx context.Context, p types.DriveRunnerPlace) (saved types.DriveRunnerPlace, prev *types.DriveRunnerPlace, err error)
	// DeleteDriveRunnerPlace removes the drive's place and returns it, nil when it had none.
	DeleteDriveRunnerPlace(ctx context.Context, driveID uuid.UUID) (*types.DriveRunnerPlace, error)
	// DriveRunnerPlaces returns the places of the drives named, by drive id; a drive with none is absent. A nil list
	// returns every place. A drive with two places is an error: the writer keeps one.
	DriveRunnerPlaces(ctx context.Context, driveIDs []uuid.UUID) (map[uuid.UUID]types.DriveRunnerPlace, error)
}

var _ DriveRunnerPlaceStore = PG{}

// ErrDriveKept refuses, under the drive's row lock, a drive write that would leave a kept drive unable to hold its
// place: any backend but k8s_pvc_static, or a second place.
var ErrDriveKept = errors.New("store: the drive is kept on an organisation runner; remove its place first")

// DrivePlaceRefusedError is PutDriveRunnerPlace's refusal of a drive and runner that cannot hold a place, judged
// inside its transaction under the drive's row lock and a share lock on the runner.
type DrivePlaceRefusedError struct{ Err error }

func (e *DrivePlaceRefusedError) Error() string { return e.Err.Error() }
func (e *DrivePlaceRefusedError) Unwrap() error { return e.Err }

// refuseEditOfKeptDrive is a drive write's check under the drive's FOR UPDATE lock (UpsertUserDrive), the mirror of
// PutDriveRunnerPlace's: a drive with a place keeps backend k8s_pvc_static and no second place.
func refuseEditOfKeptDrive(ctx context.Context, q rowQuerier, d types.UserDrive) error {
	if d.Backend == types.DriveBackendK8sPVCStatic && d.AltBackend == "" {
		return nil
	}
	var kept bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM drive_runner_places WHERE drive_id = $1)`, d.ID).Scan(&kept); err != nil {
		return fmt.Errorf("store: read the drive's place: %w", err)
	}
	if kept {
		return ErrDriveKept
	}
	return nil
}

func (s PG) PutDriveRunnerPlace(ctx context.Context, p types.DriveRunnerPlace) (types.DriveRunnerPlace, *types.DriveRunnerPlace, error) {
	var saved types.DriveRunnerPlace
	var prev *types.DriveRunnerPlace
	err := s.inTx(ctx, func(q Querier) error {
		// The drive-id lock UpsertUserDrive takes first, so a place write and a drive write of one drive run one
		// after another, then the drive's row lock, then a share lock on the runner: a revoke or a trust change
		// that commits later waits for this commit.
		if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('user_drives:' || $1::text, 0))`, p.DriveID.String()); err != nil {
			return fmt.Errorf("store: lock user drive id: %w", err)
		}
		var d types.UserDrive
		err := q.QueryRow(ctx, `SELECT name, backend, COALESCE(alt_backend, ''), COALESCE(owner_subject, '') FROM user_drives WHERE id = $1 FOR UPDATE`,
			p.DriveID).Scan(&d.Name, &d.Backend, &d.AltBackend, &d.OwnerSubject)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock the drive for its place: %w", err)
		}
		d.ID = p.DriveID
		rn := types.Runner{ID: p.RunnerID}
		err = q.QueryRow(ctx, `SELECT owner_kind, trust_class, state, revoked_at FROM runners WHERE id = $1 FOR SHARE`,
			p.RunnerID).Scan(&rn.OwnerKind, &rn.TrustClass, &rn.State, &rn.RevokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock the runner for the drive's place: %w", err)
		}
		if err := types.ValidateDriveRunnerPlace(d, rn); err != nil {
			return &DrivePlaceRefusedError{Err: err}
		}
		rows, err := q.Query(ctx, `SELECT runner_id, runs_namespace, placed_at FROM drive_runner_places WHERE drive_id = $1`, p.DriveID)
		if err != nil {
			return fmt.Errorf("store: read the drive's place: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			if prev != nil {
				return fmt.Errorf("store: drive %s has more than one place", p.DriveID)
			}
			old := types.DriveRunnerPlace{DriveID: p.DriveID}
			if err := rows.Scan(&old.RunnerID, &old.RunsNamespace, &old.PlacedAt); err != nil {
				return fmt.Errorf("store: scan the drive's place: %w", err)
			}
			prev = &old
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: read the drive's place: %w", err)
		}
		rows.Close()
		if _, err := q.Exec(ctx, `DELETE FROM drive_runner_places WHERE drive_id = $1`, p.DriveID); err != nil {
			return fmt.Errorf("store: replace the drive's place: %w", err)
		}
		saved = types.DriveRunnerPlace{DriveID: p.DriveID, RunnerID: p.RunnerID, RunsNamespace: p.RunsNamespace}
		if err := q.QueryRow(ctx, `INSERT INTO drive_runner_places (drive_id, runner_id, runs_namespace) VALUES ($1, $2, $3) RETURNING placed_at`,
			p.DriveID, p.RunnerID, p.RunsNamespace).Scan(&saved.PlacedAt); err != nil {
			return fmt.Errorf("store: write the drive's place: %w", err)
		}
		return nil
	})
	if err != nil {
		prev = nil
		return types.DriveRunnerPlace{}, nil, err
	}
	return saved, prev, nil
}

func (s PG) DeleteDriveRunnerPlace(ctx context.Context, driveID uuid.UUID) (*types.DriveRunnerPlace, error) {
	out := types.DriveRunnerPlace{DriveID: driveID}
	err := s.Pool.QueryRow(ctx, `DELETE FROM drive_runner_places WHERE drive_id = $1 RETURNING runner_id, runs_namespace, placed_at`,
		driveID).Scan(&out.RunnerID, &out.RunsNamespace, &out.PlacedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: remove the drive's place: %w", err)
	}
	return &out, nil
}

func (s PG) DriveRunnerPlaces(ctx context.Context, driveIDs []uuid.UUID) (map[uuid.UUID]types.DriveRunnerPlace, error) {
	const cols = `SELECT drive_id, runner_id, runs_namespace, placed_at FROM drive_runner_places`
	var rows pgx.Rows
	var err error
	if driveIDs == nil {
		rows, err = s.Pool.Query(ctx, cols+` ORDER BY drive_id, runner_id`)
	} else {
		rows, err = s.Pool.Query(ctx, cols+` WHERE drive_id = ANY($1) ORDER BY drive_id, runner_id`, driveIDs)
	}
	if err != nil {
		return nil, fmt.Errorf("store: read drive places: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]types.DriveRunnerPlace{}
	for rows.Next() {
		var p types.DriveRunnerPlace
		if err := rows.Scan(&p.DriveID, &p.RunnerID, &p.RunsNamespace, &p.PlacedAt); err != nil {
			return nil, fmt.Errorf("store: scan a drive place: %w", err)
		}
		if _, dup := out[p.DriveID]; dup {
			return nil, fmt.Errorf("store: drive %s has more than one place", p.DriveID)
		}
		out[p.DriveID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read drive places: %w", err)
	}
	return out, nil
}
