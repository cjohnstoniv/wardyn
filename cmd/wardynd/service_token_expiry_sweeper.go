// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// serviceTokenExpirySweepInterval is how often the sweep ticks. The window is measured in days, so the interval only
// bounds how late a warning comes; not configurable.
const serviceTokenExpirySweepInterval = time.Hour

// serviceTokenExpiryBatch bounds the tokens one pass warns; the rest, later expiries, wait for the next pass.
const serviceTokenExpiryBatch = 500

// maxServiceTokenExpiryWarnDays is the widest warning window: the most a service token can live.
const maxServiceTokenExpiryWarnDays = 90

// serviceTokenExpiryStore is the store surface the sweep needs (store.PG.WarnExpiringServiceTokens), narrowed so a
// test can drive it without a database.
type serviceTokenExpiryStore interface {
	WarnExpiringServiceTokens(ctx context.Context, window time.Duration, limit int, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (int, error)
}

// validateServiceTokenExpiryWarnDays refuses a negative WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS and one above the most a
// service token can live; 0 is off.
func validateServiceTokenExpiryWarnDays(n int) error {
	if n < 0 || n > maxServiceTokenExpiryWarnDays {
		return fmt.Errorf("refusing to start: WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS is %d; it must be 0 (off) or from 1 to %d days", n, maxServiceTokenExpiryWarnDays)
	}
	return nil
}

// exitOnBadServiceTokenExpiryWarnDays exits on a WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS
// validateServiceTokenExpiryWarnDays refuses.
func exitOnBadServiceTokenExpiryWarnDays(f *bootFlags) {
	if err := validateServiceTokenExpiryWarnDays(orZero(f.serviceTokenWarnDays)); err != nil {
		slog.Error("wardynd: fatal", slog.Any("err", err))
		os.Exit(1)
	}
}

// startServiceTokenExpirySweeper runs the sweep on the elected sweeper leader, each term started and stopped with it;
// a nil leader runs it unconditionally. A pass runs as the term starts and every interval after. With days 0 it does
// not start. Each token's stamp re-checks it on its own transaction, so a second leader for a moment warns no token
// twice.
func startServiceTokenExpirySweeper(ctx context.Context, leader *db.SweeperLeader, st serviceTokenExpiryStore, days int, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error), interval time.Duration) {
	if days <= 0 {
		slog.Info("wardynd: service token expiry warning off (WARDYN_SERVICE_TOKEN_EXPIRY_WARN_DAYS=0)")
		return
	}
	window := time.Duration(days) * 24 * time.Hour
	leaderGo(ctx, leader, "service.token.expiry", func(ctx context.Context) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			n, err := st.WarnExpiringServiceTokens(ctx, window, serviceTokenExpiryBatch, prepare)
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "wardynd: service token expiry sweep error", slog.Any("err", err))
			}
			if n > 0 {
				slog.InfoContext(ctx, "wardynd: service token expiry sweep warned tokens", slog.Int("warned", n))
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	slog.Info("wardynd: service token expiry sweeper started", slog.Int("warn_days", days), slog.Duration("interval", interval))
}
