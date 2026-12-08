// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// fleetSnapshotTTL is how long one capacity aggregate serves every scrape on this replica.
const fleetSnapshotTTL = 15 * time.Second

// fleetSnapshot caches the run-capacity aggregate. The mutex is held across the refresh, so
// concurrent scrapes share one query (single-flight). A failed refresh is not cached.
// Zero value is ready to use.
type fleetSnapshot struct {
	mu   sync.Mutex
	at   time.Time
	data store.RunCapacity
	// lists is the number of failing list sources; listsOK is false when the store keeps none or the read failed.
	lists   int
	listsOK bool
	// tokenSoonest is the earliest expiry of a live service token; tokenOK is false when there is none or the read failed.
	tokenSoonest time.Time
	tokenOK      bool
}

// serviceTokenExpiryReader is the OPTIONAL read behind wardyn_service_token_soonest_expiry_seconds. A nil time means
// no live service token has an expiry.
type serviceTokenExpiryReader interface {
	ServiceTokenSoonestExpiry(ctx context.Context) (*time.Time, error)
}

// get returns the snapshot, refreshing it when older than the TTL. ok is false when the store
// cannot report capacity or the refresh failed.
func (f *fleetSnapshot) get(ctx context.Context, reader runCapacityReader, kind string, local func(string) bool) (store.RunCapacity, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.at.IsZero() && time.Since(f.at) < fleetSnapshotTTL {
		return f.data, true
	}
	f.lists, f.listsOK = 0, false
	if r, ok := reader.(listHealthReader); ok {
		if hs, err := r.EgressListSourceHealth(ctx); err == nil {
			f.listsOK = true
			for _, h := range hs {
				if h.FailingSince != nil {
					f.lists++
				}
			}
		}
	}
	f.tokenSoonest, f.tokenOK = time.Time{}, false
	if r, ok := reader.(serviceTokenExpiryReader); ok {
		if t, err := r.ServiceTokenSoonestExpiry(ctx); err == nil && t != nil {
			f.tokenSoonest, f.tokenOK = *t, true
		}
	}
	c, err := reader.RunCapacity(ctx, store.RunCapacityOpts{
		Now: time.Now().UTC(), CurrentKind: kind, UnschedulableReason: capacityBlockerReason,
		LocalExecutor: local,
	})
	if err != nil {
		f.at = time.Time{}
		return store.RunCapacity{}, false
	}
	f.at, f.data = time.Now(), c
	return c, true
}

// writeFleetGauges appends the fleet capacity families. On a refresh failure they are omitted,
// never written as zero: a dead store must not scrape as an empty cluster (see handleMetrics's
// store_up). There is no owner label on any family.
func (s *Server) writeFleetGauges(ctx context.Context, w io.Writer) {
	reader, ok := s.cfg.Store.(runCapacityReader)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, storePingTimeout)
	defer cancel()
	c, ok := s.fleet.get(ctx, reader, s.cfg.RunnerTarget, s.remoteRunnerConfigured)
	if !ok {
		return
	}
	fmt.Fprint(w, "# HELP wardyn_runs_active Non-terminal runs by state, from a 15-second snapshot. Aggregate across replicas with max(), never sum().\n"+
		"# TYPE wardyn_runs_active gauge\n")
	for _, st := range slices.Sorted(maps.Keys(c.States)) {
		fmt.Fprintf(w, "wardyn_runs_active{state=%q} %d\n", st, c.States[st])
	}
	fmt.Fprintf(w, "# HELP wardyn_runs_unschedulable Starting runs waiting for capacity on the runner.\n"+
		"# TYPE wardyn_runs_unschedulable gauge\nwardyn_runs_unschedulable %d\n", c.UnschedulableTotal)
	runners := slices.Sorted(maps.Keys(c.ByRunner))
	fmt.Fprint(w, "# HELP wardyn_runs_cpu_millis_held Configured CPU held by active runs per runner kind (Kubernetes requests, Docker caps). Configured reservations, not observed use.\n"+
		"# TYPE wardyn_runs_cpu_millis_held gauge\n")
	for _, k := range runners {
		fmt.Fprintf(w, "wardyn_runs_cpu_millis_held{runner=%q} %d\n", k, c.ByRunner[k].HeldCPUMillis)
	}
	fmt.Fprint(w, "# HELP wardyn_runs_memory_mib_held Configured memory held by active runs per runner kind (Kubernetes requests, Docker caps). Configured reservations, not observed use.\n"+
		"# TYPE wardyn_runs_memory_mib_held gauge\n")
	for _, k := range runners {
		fmt.Fprintf(w, "wardyn_runs_memory_mib_held{runner=%q} %d\n", k, c.ByRunner[k].HeldMemoryMiB)
	}
	fmt.Fprintf(w, "# HELP wardyn_runs_oldest_active_seconds Age of the oldest active run.\n"+
		"# TYPE wardyn_runs_oldest_active_seconds gauge\nwardyn_runs_oldest_active_seconds %d\n", c.OldestActiveSeconds)
	s.fleet.mu.Lock()
	lists, listsOK := s.fleet.lists, s.fleet.listsOK
	tokenSoonest, tokenOK := s.fleet.tokenSoonest, s.fleet.tokenOK
	s.fleet.mu.Unlock()
	if listsOK {
		fmt.Fprintf(w, "# HELP wardyn_egress_list_sources_failing List sources whose last refresh failed, from the same 15-second snapshot. Aggregate across replicas with max(), never sum().\n"+
			"# TYPE wardyn_egress_list_sources_failing gauge\nwardyn_egress_list_sources_failing %d\n", lists)
	}
	// The snapshot holds the expiry, not the seconds, so a cached read still counts down. A token that expired since the
	// snapshot, or has under a second left, is omitted rather than written as zero or below.
	if remaining := time.Until(tokenSoonest); tokenOK && remaining >= time.Second {
		fmt.Fprintf(w, "# HELP wardyn_service_token_soonest_expiry_seconds Seconds until the earliest expiry among live service-identity API tokens, from the same 15-second snapshot. One value for the deployment, no per-identity label. Aggregate across replicas with min(). Omitted when no live service token has an expiry or the read failed.\n"+
			"# TYPE wardyn_service_token_soonest_expiry_seconds gauge\nwardyn_service_token_soonest_expiry_seconds %d\n", int64(remaining.Seconds()))
	}
}
