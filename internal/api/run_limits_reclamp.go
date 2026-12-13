// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Tightened limits reach live runs (long-holds design rev 4, §2.2, RL-8). A run
// captures its owner's profile run limits at create and every later PATCH
// clamps against those. When an admin tightens that profile, each live run that
// captured it takes the tighter bound on the next sweep: its captured limits,
// its end (measured from now) and its wait. Loosening never reaches a live run,
// and re-assigning the owner to another profile does not re-clamp: the run is
// tied to the profile it launched under.

// sweepRunLimits is one pass of the re-clamp over every live run that captured
// a profile, then of the Wardyn boundary's maximum end over every other live
// run. Each write is a compare-and-set on the values read, so every replica can
// run it on its own tick and each re-clamp lands, and is audited, once. A
// failed read changes nothing and is retried next tick.
func (s *Server) sweepRunLimits(ctx context.Context) error {
	rc, ok := s.cfg.Store.(store.RunLimitsReclamper)
	if !ok {
		return nil
	}
	// The Wardyn boundary's run-limit maximum binds every live run, whatever its profile or none.
	capSec, err := s.boundaryMaxEndSec(ctx)
	if err != nil {
		return err
	}
	now, err := s.dbNow(ctx) // the cut ends_at and end_tightened_at are written from it; the lease sweep reads them on the database's clock
	if err != nil {
		return err // a failed read changes nothing and is retried next tick
	}
	if err := s.reclampProfiledRuns(ctx, rc, capSec, now); err != nil {
		return err
	}
	return s.boundaryCapUnprofiledRuns(ctx, rc, capSec, now)
}

// reclampPageSize is how many live runs a re-clamp pass holds at once. A variable so a test can shorten it.
var reclampPageSize = 500

// eachLiveRunPage walks a live-run population in keyset pages by id, holding one page at a time. Each run is
// handled by its own compare-and-set, so a run that changes between pages is read again next sweep.
func eachLiveRunPage(ctx context.Context, list func(ctx context.Context, after uuid.UUID, limit int) ([]types.AgentRun, error), page func([]types.AgentRun) error) error {
	for after := uuid.Nil; ; {
		runs, err := list(ctx, after, reclampPageSize)
		if err != nil || len(runs) == 0 {
			return err
		}
		if err := page(runs); err != nil {
			return err
		}
		if len(runs) < reclampPageSize {
			return nil
		}
		after = runs[len(runs)-1].ID
	}
}

// profileRunLimits is each profile's current effective limits: a child is tightened to what its base carries
// today. A profile that cannot be composed (a loop, a path past the maximum depth, a composition nothing
// satisfies) has no current limits to tighten to, as for a deleted one; its runs keep the limits they captured.
func (s *Server) profileRunLimits(ctx context.Context) (map[uuid.UUID]types.RunLimits, error) {
	profiles, err := s.resolveAllUnits(ctx)
	if err != nil {
		return nil, err
	}
	current := make(map[uuid.UUID]types.RunLimits, len(profiles))
	for _, p := range profiles {
		if p.Err != nil {
			slog.WarnContext(ctx, "wardynd: a governance profile cannot be composed, so its runs' limits are not re-clamped",
				slog.String("unit_id", p.Row.ID.String()), slog.Any("err", p.Err))
			continue
		}
		current[p.Row.ID] = p.Resolved.Limits.RunLimits
	}
	return current, nil
}

// reclampProfiledRuns takes each profile's current limits, held to the boundary's maximum capSec
// (0 for none), into every live run that captured it. The profiles are read with the first page, so a pass over
// no runs reads none.
func (s *Server) reclampProfiledRuns(ctx context.Context, rc store.RunLimitsReclamper, capSec int, now time.Time) error {
	var current map[uuid.UUID]types.RunLimits
	return eachLiveRunPage(ctx, rc.ListProfiledLiveRuns, func(runs []types.AgentRun) error {
		if current == nil {
			var err error
			if current, err = s.profileRunLimits(ctx); err != nil {
				return err
			}
		}
		for _, run := range runs {
			s.reclampProfiledRun(ctx, rc, run, current, capSec, now)
		}
		return nil
	})
}

// reclampProfiledRun is reclampProfiledRuns for one run.
func (s *Server) reclampProfiledRun(ctx context.Context, rc store.RunLimitsReclamper, run types.AgentRun, current map[uuid.UUID]types.RunLimits, capSec int, now time.Time) {
	// A deleted profile has no current limits to tighten to; the run keeps
	// the ones it captured, held to the boundary's maximum.
	l, ok := current[*run.UnitID]
	if !ok {
		if capSec == 0 && len(run.RestrictionIDs) == 0 {
			return
		}
		l = run.RunLimits
	}
	// The restrictions the run captured bind it at their current limits, whatever its unit says.
	l, err := s.restrictionRunLimits(ctx, run, l)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: a run's restrictions could not be read, so its limits are not re-clamped to them",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if capSec > 0 {
		l.MaxEndAheadSec, l.AllowNoEnd = composer.TighterSec(l.MaxEndAheadSec, capSec), false
	}
	s.reclampRun(ctx, rc, run, l, now, "")
}

// boundaryCapUnprofiledRuns holds every live run that captured no profile (an operator's, a super
// admin's, a break-glass or otherwise ungoverned run) to the boundary's maximum capSec, as the
// profiled pass does. With no maximum, in no_limits included, it reads nothing and changes nothing.
func (s *Server) boundaryCapUnprofiledRuns(ctx context.Context, rc store.RunLimitsReclamper, capSec int, now time.Time) error {
	ul, ok := rc.(store.UnprofiledLiveRunLister)
	if capSec == 0 || !ok {
		return nil
	}
	return eachLiveRunPage(ctx, ul.ListUnprofiledLiveRuns, func(runs []types.AgentRun) error {
		for _, run := range runs {
			l := run.RunLimits
			l.MaxEndAheadSec, l.AllowNoEnd = composer.TighterSec(l.MaxEndAheadSec, capSec), false
			s.reclampRun(ctx, rc, run, l, now, policyref.LayerBoundary)
		}
		return nil
	})
}

// reclampRun takes the profile's current limits into one run wherever they are
// tighter than what it captured, and cuts its end and wait to them. A non-empty
// source names what the limits came from on the audit rows: "boundary" for the
// Wardyn boundary's cut of a run with no profile.
func (s *Server) reclampRun(ctx context.Context, rc store.RunLimitsReclamper, run types.AgentRun, profile types.RunLimits, now time.Time, source string) {
	limits := composer.TightenRunLimits(run.RunLimits, profile)
	if limits == run.RunLimits {
		return
	}
	end := reclampEnd(run.EndsAt, limits, now)
	wait := reclampWait(run.WaitBudgetSec, limits, s.cfg.ApprovalExpiryAfter)
	endMoved := !sameEnd(end, run.EndsAt)
	var tightenedAt *time.Time
	if endMoved {
		tightenedAt = &now
	}
	applied, err := rc.ReclampRunLimits(ctx, run, limits, end, wait, tightenedAt)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: re-clamping a run's limits failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if !applied {
		return
	}
	if endMoved {
		// The runner contains a run at the end its lease carries, so a local run
		// whose end just moved is re-leased, as handleSetRunEndAndWait does (#2791).
		if run.Placement == types.PlacementLocal {
			s.renewLeaseAfterEndChange(ctx, run.ID)
		}
		data := map[string]any{
			"reason": "limits_tightened", "from": run.EndsAt, "to": end, "max": limits.MaxEndAheadSec,
			"unit_id": run.UnitID,
		}
		if source != "" {
			data["source"] = source
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.end.set", run.ID.String(),
			"success", mustJSON(data)))
	}
	if wait != run.WaitBudgetSec {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.wait_budget.set", run.ID.String(),
			"success", mustJSON(map[string]any{
				"reason": "limits_tightened", "from": run.WaitBudgetSec, "to": wait,
				"max": waitCeilingSec(limits, s.cfg.ApprovalExpiryAfter), "unit_id": run.UnitID,
			})))
	}
}

// reclampEnd is the run's end under limits: no later than now + the max, and
// an end where there was none once No end is no longer allowed. With no max
// there is nothing to cut to, as for a new run.
func reclampEnd(end *time.Time, l types.RunLimits, now time.Time) *time.Time {
	if l.MaxEndAheadSec <= 0 {
		return end
	}
	latest := now.Add(time.Duration(l.MaxEndAheadSec) * time.Second).Truncate(time.Second)
	if (end == nil && !l.AllowNoEnd) || (end != nil && end.After(latest)) {
		return &latest
	}
	return end
}

// reclampWait is the run's wait under limits: no longer than their ceiling.
// A wait of 0 (the deployment's expiry) is longer than any ceiling.
func reclampWait(wait int, l types.RunLimits, deployment time.Duration) int {
	if ceiling := waitCeilingSec(l, deployment); ceiling > 0 && (wait == 0 || wait > ceiling) {
		return ceiling
	}
	return wait
}

// sameEnd reports whether two ends are the same, nil being No end.
func sameEnd(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}
