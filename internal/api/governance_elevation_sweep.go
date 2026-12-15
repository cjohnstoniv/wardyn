// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// elevationSweepBatch is how many ended elevations one sweep transaction deletes.
const elevationSweepBatch = 200

// sweepExpiredElevations deletes the memberships whose end has passed and writes one
// governance.elevation.expire per row, linked to the approval that wrote the row. The reads already ignore an
// ended row, so the sweep only tidies and audits; a run launched under one ends at its own capped lifetime. The
// row and its event commit together (store.AuditedElevationSweeper) when the store and the audit preparation
// allow it, so a stop between the two leaves neither. An approval that replaces an ended row records that
// row's event itself, after its commit. A store without the sweep has nothing to do.
func (s *Server) sweepExpiredElevations(ctx context.Context) error {
	if sw, ok := s.cfg.Store.(store.AuditedElevationSweeper); ok && s.cfg.RunnerAuditPrepare != nil {
		return s.sweepElevationsWithEvents(ctx, sw)
	}
	// The fallback below is the path for a store that is not Postgres or a server with no audit preparation, which
	// the daemon always sets: it deletes, then records, and finds the approval of an older row by person and unit.
	sw, ok := s.cfg.Store.(store.ElevationSweeper)
	if !ok {
		return nil
	}
	for {
		rows, err := sw.SweepExpiredMemberships(ctx, s.cfg.Now().UTC(), elevationSweepBatch)
		if err != nil {
			return err
		}
		for _, m := range rows {
			s.auditElevationEnd(ctx, m, s.elevationApproval(ctx, store.ExpiredMembership{GovernanceMembership: m}))
		}
		if len(rows) < elevationSweepBatch {
			return nil
		}
	}
}

// sweepElevationsWithEvents is the sweep that appends each event on the deleting transaction. The events are
// built and prepared first, since the preparation reads through the pool and nothing under the graph lock may
// wait for a second connection; a row renewed or cleared in between appends nothing.
func (s *Server) sweepElevationsWithEvents(ctx context.Context, sw store.AuditedElevationSweeper) error {
	for {
		now := s.cfg.Now().UTC()
		due, err := sw.ListExpiredMemberships(ctx, now, elevationSweepBatch)
		if err != nil {
			return err
		}
		events := make(map[uuid.UUID]types.AuditEvent, len(due))
		for _, m := range due {
			ev := s.stampAuditEvent(ctx, s.elevationEndEvent(m.GovernanceMembership, s.elevationApproval(ctx, m)))
			if events[m.ID], err = s.cfg.RunnerAuditPrepare(ctx, ev); err != nil {
				return fmt.Errorf("api: prepare an elevation expiry event: %w", err)
			}
		}
		written, err := sw.SweepExpiredMembershipsAudited(ctx, now, events)
		if err != nil {
			return err
		}
		for _, ev := range written {
			s.emitEgressCandidateRow(ctx, ev)
		}
		if len(due) < elevationSweepBatch || len(written) == 0 {
			return nil
		}
	}
}
