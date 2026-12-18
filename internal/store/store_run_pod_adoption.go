// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrPodAdoptionRefused is BindRunPodAdoption's answer for a run whose adoption was refused.
var ErrPodAdoptionRefused = errors.New("store: the pod adoption was refused")

// ErrPodAdoptionBound is the answer when a different pod is already bound to the run, or when a bound run's
// adoption is refused.
var ErrPodAdoptionBound = errors.New("store: the run is already bound to a pod")

// insertRunPodAdoption writes the adoption of the run just inserted on q, the same transaction.
func insertRunPodAdoption(ctx context.Context, q queryRower, runID uuid.UUID, a types.RunPodAdoption) error {
	doc, err := json.Marshal(a.Containers)
	if err != nil {
		return fmt.Errorf("store: marshal run pod adoption: %w", err)
	}
	var id uuid.UUID
	if err := q.QueryRow(ctx, `INSERT INTO run_pod_adoptions (run_id, namespace, ticket_sha256, containers)
		VALUES ($1, $2, $3, $4) RETURNING run_id`, runID, a.Namespace, a.TicketSHA256, doc).Scan(&id); err != nil {
		return fmt.Errorf("store: insert run pod adoption: %w", err)
	}
	return nil
}

// RunPodAdoption reads a run's pod adoption; none is nil, nil.
func (s PG) RunPodAdoption(ctx context.Context, runID uuid.UUID) (*types.RunPodAdoption, error) {
	var (
		a                       types.RunPodAdoption
		doc                     []byte
		podName, podUID, refuse *string
	)
	err := s.Pool.QueryRow(ctx, `SELECT namespace, ticket_sha256, containers, pod_name, pod_uid, bound_at, refusal
		FROM run_pod_adoptions WHERE run_id = $1`, runID).
		Scan(&a.Namespace, &a.TicketSHA256, &doc, &podName, &podUID, &a.BoundAt, &refuse)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read run pod adoption: %w", err)
	}
	if err := json.Unmarshal(doc, &a.Containers); err != nil {
		return nil, fmt.Errorf("store: decode run pod adoption: %w", err)
	}
	if podName != nil {
		a.PodName = *podName
	}
	if podUID != nil {
		a.PodUID = *podUID
	}
	if refuse != nil {
		a.Refusal = *refuse
	}
	return &a, nil
}

// BindRunPodAdoption binds the pod to the run's adoption. The same pod again is nil; no adoption is ErrNotFound,
// a refused one ErrPodAdoptionRefused and one bound to another pod ErrPodAdoptionBound.
func (s PG) BindRunPodAdoption(ctx context.Context, runID uuid.UUID, podName, podUID string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE run_pod_adoptions SET pod_name = $2, pod_uid = $3, bound_at = now()
		WHERE run_id = $1 AND pod_uid IS NULL AND refusal IS NULL`, runID, podName, podUID)
	if err != nil {
		return fmt.Errorf("store: bind run pod adoption: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	cur, err := s.RunPodAdoption(ctx, runID)
	switch {
	case err != nil:
		return err
	case cur == nil:
		return ErrNotFound
	case cur.Refusal != "":
		return ErrPodAdoptionRefused
	case cur.PodUID == podUID:
		return nil
	}
	return ErrPodAdoptionBound
}

// RefuseRunPodAdoption records why the adoption was refused. A second refusal is nil and keeps the first reason;
// no adoption is ErrNotFound and a bound one ErrPodAdoptionBound, left as it was.
func (s PG) RefuseRunPodAdoption(ctx context.Context, runID uuid.UUID, refusal string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE run_pod_adoptions SET refusal = $2
		WHERE run_id = $1 AND refusal IS NULL AND pod_uid IS NULL`, runID, refusal)
	if err != nil {
		return fmt.Errorf("store: refuse run pod adoption: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	cur, err := s.RunPodAdoption(ctx, runID)
	switch {
	case err != nil:
		return err
	case cur == nil:
		return ErrNotFound
	case cur.Refusal != "":
		return nil
	}
	return ErrPodAdoptionBound
}
