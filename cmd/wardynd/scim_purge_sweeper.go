// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// scimPurgeSweepInterval is how often the purge sweeper ticks. The purge delay is measured in days, so
// the interval only bounds how late a purge or a resumed suspension runs; not configurable.
const scimPurgeSweepInterval = 15 * time.Minute

// scimPurgeSweeper is the *api.Server surface the sweep needs, narrowed so a test can drive a tick
// without a store.
type scimPurgeSweeper interface {
	SweepSCIMPurge(context.Context) error
}

// runSCIMPurgeSweeper ticks the sweep every interval until ctx ends; the first tick is one interval in,
// unlike the run-output, run-queue and run-schedule sweepers, which sweep at once. It records no sweep-health tick (ponytail: a name in the closed sweephealth
// set, its metric and its status row, if an operator needs to see this sweep stall).
func runSCIMPurgeSweeper(ctx context.Context, srv scimPurgeSweeper, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := srv.SweepSCIMPurge(ctx); err != nil {
				slog.WarnContext(ctx, "wardynd: scim purge sweep error", slog.Any("err", err))
			}
		}
	}
}

// startSCIMPurgeSweeper runs the sweep on the elected sweeper leader (the leader of its sweep family), each
// term started and stopped with it; a nil leader runs it unconditionally. Only when SCIM is on. Each
// purge re-checks under the identity row lock, so a second leader for a moment purges nobody twice.
func startSCIMPurgeSweeper(ctx context.Context, f *bootFlags, leader *db.SweeperLeader, srv scimPurgeSweeper, interval time.Duration) {
	if f.scimToken == nil || strings.TrimSpace(*f.scimToken) == "" {
		return
	}
	leaderGo(ctx, leader, "scim.purge.sweeper", func(ctx context.Context) {
		runSCIMPurgeSweeper(ctx, srv, interval)
	})
	slog.Info("wardynd: scim purge sweeper started", slog.Duration("interval", interval))
}

// scimLeftoverStore is what warnSCIMOffWithLeavers reads, narrowed so a test needs no database.
type scimLeftoverStore interface {
	ListDeactivatedIdentities(ctx context.Context, issuer, tenant string, limit int) ([]store.PrincipalIdentity, error)
	PendingLeavers(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]store.PendingLeaver, error)
	PendingGroupRemovals(ctx context.Context, issuer, tenant string, idleFor time.Duration, limit int) ([]store.PendingGroupRemoval, error)
}

// warnSCIMOffWithLeavers warns once at boot when SCIM is off while people it suspended still wait for their purge,
// or a suspension, purge or group removal is unfinished: no sweeper runs, so nothing finishes them. It reads the
// sign-in issuer's people, the ones the sweeper would take up again; the limit only bounds the counts it logs.
func warnSCIMOffWithLeavers(ctx context.Context, f *bootFlags, st scimLeftoverStore) {
	if strings.TrimSpace(orZero(f.scimToken)) != "" {
		return
	}
	issuer := strings.TrimSpace(orZero(f.oidcIssuer))
	if issuer == "" {
		return
	}
	const limit = 1000
	tenant := entraTenantFromIssuer(issuer)
	people, err := st.ListDeactivatedIdentities(ctx, issuer, tenant, limit)
	leavers, lerr := st.PendingLeavers(ctx, issuer, tenant, 0, limit)
	removals, rerr := st.PendingGroupRemovals(ctx, issuer, tenant, 0, limit)
	if err := errors.Join(err, lerr, rerr); err != nil {
		slog.WarnContext(ctx, "wardynd: SCIM is off and wardynd could not read whether it left work unfinished", slog.Any("err", err))
		return
	}
	scheduled := 0
	for _, p := range people {
		if p.PurgeAfter != nil {
			scheduled++
		}
	}
	if scheduled+len(leavers)+len(removals) == 0 {
		return
	}
	slog.WarnContext(ctx, "wardynd: SCIM is off (WARDYN_SCIM_TOKEN is not set) but people it suspended still have work pending: "+
		"their credentials, workspaces and grants stay until WARDYN_SCIM_TOKEN is set again",
		slog.Int("waiting_for_purge", scheduled), slog.Int("unfinished_leavers", len(leavers)), slog.Int("unfinished_group_removals", len(removals)))
}

var _ scimPurgeSweeper = (*api.Server)(nil)
