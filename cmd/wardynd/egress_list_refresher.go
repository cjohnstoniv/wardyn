// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
)

// egressListRefreshInterval is how often the refresher looks for list sources whose interval has passed. A source's
// own interval is at least five minutes, so a source is never fetched more often than it asks. Not configurable,
// like the other housekeeping cadences.
const egressListRefreshInterval = time.Minute

// egressListRefresher is the *api.Server surface the refresher needs, narrowed so a test can drive a tick without a
// store.
type egressListRefresher interface {
	RefreshListSources(context.Context) (int, error)
	MaskListSourceCredentials(context.Context) error
}

// runEgressListRefresher refreshes at once and then every interval until ctx ends. ticks records each pass as the
// egress_list_refresh sweep (nil records nothing); an error is an attempt without a success. A source's fetch or
// parse failure is that source's status and no error here.
func runEgressListRefresher(ctx context.Context, srv egressListRefresher, interval time.Duration, ticks *sweephealth.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		_ = ticks.Tick(ctx, sweephealth.EgressListRefresh, func(ctx context.Context) error {
			n, err := srv.RefreshListSources(ctx)
			if n > 0 {
				slog.DebugContext(ctx, "wardynd: refreshed list sources", slog.Int("sources", n))
			}
			if err != nil {
				slog.WarnContext(ctx, "wardynd: list source refresh pass error", slog.Any("err", err))
			}
			return err
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// maskListCreds is one mask pass over every live list-source credential version on this replica. It changes nothing
// and records only the secret.read of a version it reads; a failed pass is logged and retried at the next.
func maskListCreds(ctx context.Context, srv egressListRefresher) {
	if err := srv.MaskListSourceCredentials(ctx); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "wardynd: list source credential mask pass failed; retried at the next", slog.Any("err", err))
	}
}

// runListCredMasker runs the mask pass every interval until ctx ends; the first pass is startEgressListRefresher's.
// A mask is held per process, so a version another replica staged is masked here by the next pass that reads it.
func runListCredMasker(ctx context.Context, srv egressListRefresher, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		maskListCreds(ctx, srv)
	}
}

// startEgressListRefresher runs the refresher on the elected sweeper leader, like the other leader sweeps, and the
// credential mask pass on every replica. The first mask pass runs before it returns, so boot goes on to serve only
// after one attempt to mask every live version; a version that pass could not read is masked by a later pass that
// reads it. A second leader for a moment writes nothing twice: each
// commit takes the source's locks and re-reads it under them.
func startEgressListRefresher(ctx context.Context, leader *db.SweeperLeader, srv egressListRefresher, ticks *sweephealth.Tracker) {
	maskListCreds(ctx, srv)
	go goSafe("egress.list.masker", func() { runListCredMasker(ctx, srv, egressListRefreshInterval) })
	leaderGo(ctx, leader, "egress.list.refresher", func(ctx context.Context) {
		runEgressListRefresher(ctx, srv, egressListRefreshInterval, ticks)
	})
	slog.Info("wardynd: list source refresher started", slog.Duration("interval", egressListRefreshInterval))
}

var _ egressListRefresher = (*api.Server)(nil)
