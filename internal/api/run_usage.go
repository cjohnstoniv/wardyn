// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// runUsageInterval is how often the sampler ticks. The real gap between two readings is the larger of this and
	// the tick's own duration (wardyn_run_usage_tick_seconds).
	runUsageInterval = runusage.SampleInterval
	// runUsageSettle is how long after its end a run that kept its sandbox ref waits for its observation: a skipped
	// stop, a kept sandbox and an idle stop never clear the ref.
	runUsageSettle = 10 * time.Minute
	// runUsageBatch is how many runs one store page and one observe batch take.
	runUsageBatch = 256
	// runUsageTeardownRead bounds the reading taken at a run's end, and runUsageWriteBound the write of it.
	runUsageTeardownRead = 3 * time.Second
	runUsageWriteBound   = 5 * time.Second
)

// runUsageStore is the store surface the usage loop, the teardown hook and the metrics read. It is not on
// store.Store: PG implements it and a test's fake store does not, which turns the whole feature off.
type runUsageStore interface {
	RunUsageTargets(ctx context.Context, after uuid.UUID, limit int) ([]store.RunUsageTarget, error)
	ApplyRunUsage(ctx context.Context, id uuid.UUID, ref string, r runner.SandboxUsage, final bool) (bool, error)
	MarkRunUsageNoReading(ctx context.Context, id uuid.UUID, ref string) (bool, error)
	MarkEndedRunUsageNoReading(ctx context.Context, id uuid.UUID) (bool, error)
	RunsUsageToObserve(ctx context.Context, settle time.Duration, limit int) ([]uuid.UUID, error)
	ObserveRunUsage(ctx context.Context, id uuid.UUID) (bool, error)
	RunUsageAggregates(ctx context.Context) ([]types.RunUsageAggregate, error)
}

// usageOn reports whether runs' usage is read (WARDYN_RUN_USAGE). The observe sweep runs either way.
func (s *Server) usageOn() bool { return !s.cfg.RunUsageOff }

func (s *Server) usageSampler() (runner.UsageSampler, bool) {
	if s.cfg.Runner == nil || !s.usageOn() {
		return nil, false
	}
	smp, ok := s.cfg.Runner.(runner.UsageSampler)
	return smp, ok
}

// RunUsageSampler runs the usage tick every runUsageInterval until ctx ends, each pass recorded as the run_usage
// sweep. cmd/wardynd starts it on the sweeper leader only: every replica applies readings through the same persisted
// state, so the leader only saves load.
func (s *Server) RunUsageSampler(ctx context.Context) {
	t := time.NewTicker(runUsageInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		_ = s.cfg.SweepHealth.Tick(ctx, sweephealth.RunUsage, s.runUsageTick)
	}
}

// runUsageTick reads every live run's usage (when usage is on), then takes the observations of the runs that are
// owed one, and records how long that took.
func (s *Server) runUsageTick(ctx context.Context) error {
	us, ok := s.cfg.Store.(runUsageStore)
	if !ok {
		return nil
	}
	start := time.Now()
	defer func() { s.runUsage.tick.observe(time.Since(start)) }()
	var errs []error
	if smp, ok := s.usageSampler(); ok {
		errs = append(errs, s.sampleRunUsage(ctx, us, smp))
	}
	errs = append(errs, s.observeRunUsage(ctx, us))
	return errors.Join(errs...)
}

// sampleRunUsage pages through the runs holding a sandbox, asks the runner once for all their refs, and applies each
// reading. A substrate that cannot report is no error; an error that came with readings still lets them apply.
func (s *Server) sampleRunUsage(ctx context.Context, us runUsageStore, smp runner.UsageSampler) error {
	var (
		targets []store.RunUsageTarget
		after   uuid.UUID
	)
	for {
		page, err := us.RunUsageTargets(ctx, after, runUsageBatch)
		if err != nil {
			return err
		}
		targets = append(targets, page...)
		if len(page) < runUsageBatch {
			break
		}
		after = page[len(page)-1].ID
	}
	if len(targets) == 0 {
		return nil
	}
	refs := make([]string, len(targets))
	for i, t := range targets {
		refs[i] = t.Ref
	}
	callCtx, cancel := context.WithTimeout(ctx, runResourcesExecTimeout)
	defer cancel()
	got, err := smp.SampleUsage(callCtx, refs)
	s.runUsage.unavailable.Store(errors.Is(err, runner.ErrActivityUnavailable))
	for _, t := range targets {
		if r, ok := got[t.Ref]; ok {
			s.applyRunUsage(ctx, t.ID, t.Ref, r, false)
		}
	}
	return withoutUnavailable(err)
}

// withoutUnavailable is err without the substrates' "cannot report" answers, which are no failure, and with every
// other error a joined answer holds kept: one substrate that cannot report does not hide another's real error.
func withoutUnavailable(err error) error {
	if err == nil || !errors.Is(err, runner.ErrActivityUnavailable) {
		return err
	}
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}
	var keep []error
	for _, e := range j.Unwrap() {
		if e = withoutUnavailable(e); e != nil {
			keep = append(keep, e)
		}
	}
	return errors.Join(keep...)
}

// applyRunUsage writes one reading and says whether it was written; a store error is logged and the next tick tries
// again.
func (s *Server) applyRunUsage(ctx context.Context, id uuid.UUID, ref string, r runner.SandboxUsage, final bool) bool {
	us, ok := s.cfg.Store.(runUsageStore)
	if !ok {
		return false
	}
	applied, err := us.ApplyRunUsage(ctx, id, ref, r, final)
	if err != nil {
		slog.WarnContext(ctx, "api: could not record a run's usage", slog.String("run_id", id.String()), slog.Any("err", err))
	}
	return applied
}

// observeRunUsage takes the observation of every terminal run that is owed one and is ready for it. Each is one
// transaction in the store, so a replica that loses the race, or a crash, can neither lose nor repeat one.
func (s *Server) observeRunUsage(ctx context.Context, us runUsageStore) error {
	var failed []error
	for {
		ids, err := us.RunsUsageToObserve(ctx, runUsageSettle, runUsageBatch)
		if err != nil {
			return err
		}
		for _, id := range ids {
			s.markEndedRunNoReading(ctx, us, id)
			if _, err := us.ObserveRunUsage(ctx, id); err != nil {
				// One run that cannot be taken does not hold up the rest; it stays owed and the next tick tries again.
				slog.WarnContext(ctx, "api: could not take a run's usage observation", slog.String("run_id", id.String()), slog.Any("err", err))
				failed = append(failed, err)
			}
		}
		// A run that failed stays owed and would head the next page again, so a batch with a failure ends the pass.
		if len(ids) < runUsageBatch || len(failed) > 0 {
			return errors.Join(failed...)
		}
	}
}

// markEndedRunNoReading marks an ended run that is owed its observation and holds no reading, so a run whose end
// never reached the teardown mark, or whose mark write failed, still reads memory_unmeasured and final. It is the
// retry for every way a sandbox ends (an operator or lease kill, the idle and age stops, the containment stop, a
// strict outage end, a forced or orphan recovery), none of which waits on a usage read. It runs only where a read
// is possible: usage on, a runner that samples, and a substrate that has not just said it cannot report; the store
// leaves a macOS VM run, a remote runner's run and any run with a reading alone. A failure is logged and the next
// tick tries again.
func (s *Server) markEndedRunNoReading(ctx context.Context, us runUsageStore, id uuid.UUID) {
	if _, ok := s.usageSampler(); !ok || s.runUsage.unavailable.Load() {
		return
	}
	if _, err := us.MarkEndedRunUsageNoReading(ctx, id); err != nil {
		slog.WarnContext(ctx, "api: could not record that an ended run has no usage reading", slog.String("run_id", id.String()), slog.Any("err", err))
	}
}

// teardownUsageSample reads ref's usage for finalizeRunEffects, before it asks whether it still holds the run's lock
// and its end hold, so a slow read can only make those checks say no. The read is bounded by the lesser of
// runUsageTeardownRead and a third of the time left in ctx; nil is no reading (an error or a timeout, logged).
// readable is false where no reading is possible: usage off, a runner that cannot sample, a substrate that says it
// cannot report. A run that ends there with no reading stays without `usage`, as the docs say. Where it is true and
// the reading is nil, the run ended with no reading at all (markRunUsageNoReading).
func (s *Server) teardownUsageSample(ctx context.Context, ref string) (reading *runner.SandboxUsage, readable bool) {
	smp, ok := s.usageSampler()
	if !ok {
		return nil, false
	}
	bound := runUsageTeardownRead
	if dl, ok := ctx.Deadline(); ok {
		bound = min(bound, time.Until(dl)/3)
	}
	if bound <= 0 {
		return nil, true
	}
	rctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	got, err := smp.SampleUsage(rctx, []string{ref})
	unavailable := errors.Is(err, runner.ErrActivityUnavailable)
	s.runUsage.unavailable.Store(unavailable)
	if err != nil && !unavailable {
		slog.WarnContext(ctx, "api: the usage read at a run's end failed; its last tick's reading stands", slog.Any("err", err))
	}
	if r, ok := got[ref]; ok {
		return &r, true
	}
	return nil, !unavailable
}

// settleRunUsage writes the reading taken at a run's end. It is a measurement, not a stop, so a hold that ran out
// does not skip it (settleAfterTeardown would); only a lost lock does, as everywhere, and the store re-checks the ref.
func (s *Server) settleRunUsage(ctx context.Context, runID uuid.UUID, ref string, r runner.SandboxUsage) bool {
	fenced, release := db.WithoutCancelUnlessLost(ctx)
	defer release()
	wctx, cancel := context.WithTimeout(fenced, runUsageWriteBound)
	defer cancel()
	return s.applyRunUsage(wctx, runID, ref, r, true)
}

// markRunUsageNoReading records that a run ended with no reading at all, behind the same fences as settleRunUsage.
// The store writes nothing for a run that holds a reading, and none for a macOS VM run.
func (s *Server) markRunUsageNoReading(ctx context.Context, runID uuid.UUID, ref string) {
	us, ok := s.cfg.Store.(runUsageStore)
	if !ok {
		return
	}
	fenced, release := db.WithoutCancelUnlessLost(ctx)
	defer release()
	wctx, cancel := context.WithTimeout(fenced, runUsageWriteBound)
	defer cancel()
	if _, err := us.MarkRunUsageNoReading(wctx, runID, ref); err != nil {
		slog.WarnContext(ctx, "api: could not record that a run ended with no usage reading", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}
