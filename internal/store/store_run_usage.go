// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runUsageCols is the usage part of runCols, scanned in scanRun's order. Every column but final and overflow is
// nullable, and NULL for a run that has no reading.
type runUsageCols struct {
	cpu       *float64
	peak      *int64
	source    *string
	sampledAt *time.Time
	final     bool
	overflow  int64
}

// runUsage is the API's RunUsage, nil until a reading was written. Partial is a run that hit the instance cap;
// MemoryUnmeasured a run with a zero peak, which no complete reading raised (runusage.ApplyRead). A run whose
// end found no reading at all (MarkRunUsageNoReading) has only usage_final set, and is served as that and
// nothing else: no source, CPU, peak or time.
func (c runUsageCols) runUsage() *types.RunUsage {
	if c.source == nil || c.cpu == nil || c.peak == nil || c.sampledAt == nil {
		if c.final && c.source == nil && c.cpu == nil && c.peak == nil && c.sampledAt == nil {
			return &types.RunUsage{Final: true, MemoryUnmeasured: true}
		}
		return nil
	}
	return &types.RunUsage{CPUSeconds: *c.cpu, PeakMemoryBytes: *c.peak, Source: *c.source, SampledAt: *c.sampledAt,
		Final: c.final, Partial: c.overflow > 0, MemoryUnmeasured: *c.peak == 0}
}

// RunUsageTarget is a live run's id and the sandbox_ref its usage is read by, with the substrate that holds it:
// Target is the server's own (runner_target: docker or k8s) and Remote is true for a run on a registered runner.
type RunUsageTarget struct {
	ID     uuid.UUID
	Ref    string
	Target string
	Remote bool
}

// RunUsageTargets returns up to limit runs in STARTING or RUNNING that hold a sandbox_ref (a paused run is RUNNING,
// so it is included), with ids after the given one, in id order: the sampler pages through them.
func (s PG) RunUsageTargets(ctx context.Context, after uuid.UUID, limit int) ([]RunUsageTarget, error) {
	return collect(ctx, s.Pool, "list", "runs to sample usage for", `SELECT id, sandbox_ref, runner_target, runner_id IS NOT NULL FROM agent_runs
		WHERE state IN ('STARTING', 'RUNNING') AND sandbox_ref <> '' AND id > $1 ORDER BY id LIMIT $2`, []any{after, limit},
		func(r pgx.Row) (RunUsageTarget, error) {
			var t RunUsageTarget
			err := r.Scan(&t.ID, &t.Ref, &t.Target, &t.Remote)
			return t, err
		})
}

// ApplyRunUsage folds one reading into run id's persisted usage, in one transaction behind the row's lock, and
// reports whether it was written. Nothing is written when the run's sandbox_ref is no longer ref (a reassigned run,
// a cleared ref or another runner's ref), or when the reading's kind does not fit the run's machine_kind: a
// macos_vm run takes only a well-formed reserved reading and every other run only a measured one, so a runner's
// flag alone never chooses. final marks a teardown reading, and it sets the run's final flag only when the reading is
// a read of the run (runusage.ApplyRead: it added accepted data or repeated a stored time exactly). A run that is observed or final takes no further tick. It never touches usage_unobserved.
func (s PG) ApplyRunUsage(ctx context.Context, id uuid.UUID, ref string, r runner.SandboxUsage, final bool) (bool, error) {
	var applied bool
	err := s.inRunWriteTx(ctx, func(q Querier) error {
		var (
			cur, kind   string
			created     time.Time
			observed    bool
			c           runUsageCols
			countersRaw []byte
		)
		err := q.QueryRow(ctx, `SELECT sandbox_ref, created_at, machine_kind, usage_observed_at IS NOT NULL, usage_cpu_seconds,
			usage_peak_memory_bytes, usage_source, usage_sampled_at, usage_final, usage_overflow, usage_counters
			FROM agent_runs WHERE id = $1 FOR UPDATE`, id).
			Scan(&cur, &created, &kind, &observed, &c.cpu, &c.peak, &c.source, &c.sampledAt, &c.final, &c.overflow, &countersRaw)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock run usage: %w", err)
		}
		// A run whose usage was observed, or whose final reading is in, is closed: a late tick would make the run's
		// figures differ from the histograms that already counted it.
		if cur != ref || observed || (c.final && !final) {
			return nil
		}
		if (types.MachineKind(kind) == types.MachineMacOSVM) != r.Reserved || (r.Reserved && !runusage.ReservedShapeOK(r)) {
			slog.WarnContext(ctx, "store: run usage reading does not fit the run's machine kind, not applied",
				slog.String("run_id", id.String()), slog.String("origin", r.Origin), slog.String("machine_kind", kind), slog.Bool("reserved", r.Reserved))
			return nil
		}
		st, err := c.state(countersRaw)
		if err != nil {
			return err
		}
		if src := runusage.SourceOf(r); st.Source != "" && src != st.Source {
			slog.WarnContext(ctx, "store: run usage reading from a different source than the first, kept the first",
				slog.String("run_id", id.String()), slog.String("first", st.Source), slog.String("now", src))
		}
		next, read := runusage.ApplyRead(st, r, created, s.now(), runusage.SampleInterval)
		if next.Source == "" || !finiteWithin(next.CPUSeconds, runusage.MaxRunCPUSeconds) {
			return nil // no usable part and never a reading, or one the run cannot hold: the stored state stays
		}
		next.Final = st.Final || (final && read)
		counters, err := json.Marshal(next.Counters)
		if err != nil {
			return fmt.Errorf("store: marshal run usage counters: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE agent_runs SET usage_cpu_seconds=$2, usage_peak_memory_bytes=$3, usage_source=$4,
			usage_sampled_at=$5, usage_final=$6, usage_overflow=$7, usage_counters=$8 WHERE id=$1`,
			id, next.CPUSeconds, next.Peak, next.Source, next.SampledAt, next.Final, next.Overflow, counters); err != nil {
			return fmt.Errorf("store: write run usage: %w", err)
		}
		applied = true
		return nil
	})
	return applied, err
}

// MarkRunUsageNoReading records that run id ended with no usage reading at all: it sets usage_final and nothing
// else, so the run is served as `{memory_unmeasured, final}` and counted once as unmeasured when it is observed. It
// writes nothing when the run holds a reading (a measured figure is never replaced), when its sandbox_ref is no
// longer ref, for a macos_vm run (its absent cases are documented), or when the mark is already there. A late reading
// that the final flag lets through (ApplyRunUsage) replaces it with the measured figures.
func (s PG) MarkRunUsageNoReading(ctx context.Context, id uuid.UUID, ref string) (bool, error) {
	var marked bool
	err := s.inRunWriteTx(ctx, func(q Querier) error {
		var (
			cur, kind string
			source    *string
			final     bool
		)
		err := q.QueryRow(ctx, `SELECT sandbox_ref, machine_kind, usage_source, usage_final FROM agent_runs WHERE id = $1 FOR UPDATE`, id).
			Scan(&cur, &kind, &source, &final)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock run usage: %w", err)
		}
		if cur != ref || types.MachineKind(kind) == types.MachineMacOSVM || source != nil || final {
			return nil
		}
		if _, err := q.Exec(ctx, `UPDATE agent_runs SET usage_final = true WHERE id = $1`, id); err != nil {
			return fmt.Errorf("store: mark run usage with no reading: %w", err)
		}
		marked = true
		return nil
	})
	return marked, err
}

// MarkEndedRunUsageNoReading is MarkRunUsageNoReading for a terminal run found by the sweep, which has no sandbox ref
// to name: the run's end already released it. It sets usage_final on a run that holds no reading and is not final, and
// is not a macOS VM run, and is the server's own on one of the substrates in readable (runner_target; a remote
// runner's run may belong to an older or offline runner, so only its teardown, which asked, marks it). It reports
// whether it wrote. The caller says which substrates are known to report; with none, nothing is written.
func (s PG) MarkEndedRunUsageNoReading(ctx context.Context, id uuid.UUID, readable []string) (bool, error) {
	if len(readable) == 0 {
		return false, nil
	}
	tag, err := s.execRunWrite(ctx, `UPDATE agent_runs SET usage_final = true
		WHERE id = $1 AND state = ANY($2) AND usage_source IS NULL AND NOT usage_final
		  AND machine_kind <> $3 AND runner_id IS NULL AND runner_target = ANY($4)`,
		id, terminalStateNames(), string(types.MachineMacOSVM), readable)
	if err != nil {
		return false, fmt.Errorf("store: mark an ended run's usage with no reading: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// state is the persisted accumulation the columns hold, with counters decoded from usage_counters.
func (c runUsageCols) state(countersRaw []byte) (types.RunUsageState, error) {
	st := types.RunUsageState{Final: c.final, Overflow: c.overflow}
	if c.cpu != nil {
		st.CPUSeconds = *c.cpu
	}
	if c.peak != nil {
		st.Peak = *c.peak
	}
	if c.source != nil {
		st.Source = *c.source
	}
	if c.sampledAt != nil {
		st.SampledAt = *c.sampledAt
	}
	if countersRaw != nil {
		if err := json.Unmarshal(countersRaw, &st.Counters); err != nil {
			return st, fmt.Errorf("store: unmarshal run usage counters: %w", err)
		}
	}
	return st, nil
}

// RunsUsageToObserve returns up to limit ids of terminal runs that are owed their observation and are ready for it:
// the sandbox is released (sandbox_ref empty), or the run ended more than settle ago (a skipped stop, a kept sandbox
// or an idle stop never clears the ref).
func (s PG) RunsUsageToObserve(ctx context.Context, settle time.Duration, limit int) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "list", "runs owed a usage observation", `SELECT id FROM agent_runs
		WHERE usage_unobserved AND state = ANY($1)
		  AND (sandbox_ref = '' OR COALESCE(ended_at, lost_at, updated_at) < now() - make_interval(secs => $2))
		ORDER BY id LIMIT $3`, []any{terminalStateNames(), settle.Seconds(), limit},
		func(r pgx.Row) (uuid.UUID, error) {
			var id uuid.UUID
			err := r.Scan(&id)
			return id, err
		})
}

// afterUsageFlip is a test hook run inside ObserveRunUsage's transaction between the flip and the aggregate upsert.
var afterUsageFlip func() error

// ObserveRunUsage takes run id's one observation: it clears usage_unobserved and adds the run to
// run_usage_aggregates in one transaction, so a crash can neither lose nor repeat it. It reports whether this call
// took it; false means another replica already had.
func (s PG) ObserveRunUsage(ctx context.Context, id uuid.UUID) (bool, error) {
	var took bool
	err := s.inRunWriteTx(ctx, func(q Querier) error {
		var (
			class string
			c     runUsageCols
		)
		err := q.QueryRow(ctx, `UPDATE agent_runs SET usage_unobserved = false, usage_observed_at = now()
			WHERE id = $1 AND usage_unobserved
			RETURNING confinement_class, usage_cpu_seconds, usage_peak_memory_bytes, usage_source, usage_overflow`, id).
			Scan(&class, &c.cpu, &c.peak, &c.source, &c.overflow)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: flip run usage observation: %w", err)
		}
		took = true
		if afterUsageFlip != nil {
			if err := afterUsageFlip(); err != nil {
				return err
			}
		}
		if types.ConfinementClass(class).Rank() == 0 {
			class = "unknown"
		}
		return addRunUsageObservation(ctx, q, class, c)
	})
	return took && err == nil, err
}

// addRunUsageObservation adds one run to the aggregates: its CPU and peak to the histograms of its source, or one
// unmeasured run when it has no reading, and one partial run when it hit the instance cap. A zero peak is no
// measurement (RunUsage.MemoryUnmeasured), so such a run adds its CPU and nothing to the memory histogram.
func addRunUsageObservation(ctx context.Context, q Querier, class string, c runUsageCols) error {
	if c.source != nil && c.cpu != nil && c.peak != nil && finiteWithin(*c.cpu, runusage.MaxRunCPUSeconds) {
		if err := upsertUsageHistogram(ctx, q, types.RunUsageMetricCPU, class, *c.source, *c.cpu, types.RunUsageCPUBuckets); err != nil {
			return err
		}
		if *c.peak > 0 {
			if err := upsertUsageHistogram(ctx, q, types.RunUsageMetricMemory, class, *c.source, float64(*c.peak), types.RunUsageMemoryBuckets); err != nil {
				return err
			}
		}
	} else if err := upsertUsageCounter(ctx, q, types.RunUsageMetricUnmeasured, class); err != nil {
		return err
	}
	if c.overflow > 0 {
		return upsertUsageCounter(ctx, q, types.RunUsageMetricPartial, class)
	}
	return nil
}

// finiteWithin reports whether v is a number from 0 to limit; NaN and infinity are not.
func finiteWithin(v, limit float64) bool { return v >= 0 && v <= limit }

func upsertUsageCounter(ctx context.Context, q Querier, metric, class string) error {
	if _, err := q.Exec(ctx, `INSERT INTO run_usage_aggregates (metric, confinement_class, source, count) VALUES ($1, $2, '', 1)
		ON CONFLICT (metric, confinement_class, source) DO UPDATE SET count = run_usage_aggregates.count + 1`, metric, class); err != nil {
		return fmt.Errorf("store: count run usage %s: %w", metric, err)
	}
	return nil
}

// upsertUsageHistogram adds one value: count and sum, and one to every bucket whose bound is at or above it. The sum
// stops growing past 1e300, far above what accepted readings add up to, so an addition can never leave the range of a
// double and fail the observation.
func upsertUsageHistogram(ctx context.Context, q Querier, metric, class, source string, v float64, bounds []float64) error {
	add := make([]int64, len(bounds))
	for i, le := range bounds {
		if v <= le {
			add[i] = 1
		}
	}
	if _, err := q.Exec(ctx, `INSERT INTO run_usage_aggregates AS a (metric, confinement_class, source, count, sum, buckets)
		VALUES ($1, $2, $3, 1, $4, $5)
		ON CONFLICT (metric, confinement_class, source) DO UPDATE SET count = a.count + 1,
			sum = CASE WHEN a.sum > 1e300 THEN a.sum ELSE a.sum + EXCLUDED.sum END,
			buckets = ARRAY(SELECT COALESCE(x, 0) + COALESCE(y, 0) FROM unnest(a.buckets, EXCLUDED.buckets) WITH ORDINALITY AS t(x, y, n) ORDER BY n)`,
		metric, class, source, v, add); err != nil {
		return fmt.Errorf("store: add run usage %s: %w", metric, err)
	}
	return nil
}

// RunUsageAggregates returns every row of run_usage_aggregates: the fleet's cumulative usage observations.
func (s PG) RunUsageAggregates(ctx context.Context) ([]types.RunUsageAggregate, error) {
	return collect(ctx, s.Pool, "list", "run usage aggregates",
		`SELECT metric, confinement_class, source, count, sum, buckets FROM run_usage_aggregates`, nil,
		func(r pgx.Row) (types.RunUsageAggregate, error) {
			var a types.RunUsageAggregate
			err := r.Scan(&a.Metric, &a.Class, &a.Source, &a.Count, &a.Sum, &a.Buckets)
			return a, err
		})
}
