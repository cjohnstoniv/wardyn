// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// startApprovalNotify parses WARDYN_APPROVAL_NOTIFY, installs it for the two approval insertion seams
// and starts this replica's delivery worker and its service token notice worker. Unset or empty means off: no rows are written and no
// worker runs. A bad config refuses boot with an error that names a channel id and a rule, never a
// URL or secret; the config itself is never logged. It must run after installBootTransport, so the
// worker's client clones a transport that already carries the trusted CA. dead is the worker's write for
// a dead notification's audit row (notifyDeadAudit).
func startApprovalNotify(ctx context.Context, raw string, pool *pgxpool.Pool, rec audit.Recorder, masks *secretmask.Registry, expiry time.Duration, dead notify.DeadAudit) error {
	cfg, err := notify.Parse(raw)
	if err != nil || cfg == nil {
		return err
	}
	for _, w := range append(cfg.ExpiryWarnings(expiry), cfg.PlaintextWarnings()...) {
		slog.Warn("wardynd: approval notify: " + w)
	}
	notify.SetActive(cfg, rec)
	go notify.NewWorker(notify.Deps{Pool: pool, Config: cfg, Masks: masks, DeadAudit: dead}).Run(ctx)
	slog.Info("wardynd: approval notifications enabled (WARDYN_APPROVAL_NOTIFY)", slog.Int("channels", len(cfg.Channels)))
	// The service token notice worker runs whenever notify is configured, so it also cancels the rows of a channel
	// that has stopped opting in and purges old rows; it sends only for channels that set service_token_expiring.
	go notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg, Masks: masks, DeadAudit: dead}).Run(ctx)
	if ids := notify.ServiceTokenChannels(); len(ids) > 0 {
		slog.Info("wardynd: service token expiry notices enabled (WARDYN_APPROVAL_NOTIFY)", slog.Int("channels", len(ids)))
	}
	return nil
}

// notifyDeadAudit is the worker's write for a dead notification's approval.notify.failed row. The worker
// appends that row on the transaction that marks the notification dead, past the recorder chain
// (buildAuditChain), so this does for it what the chain does: the run's policy stamp, by
// audit.PolicyStampRecorder's rule (an unreadable policy leaves the keys off), the chain's mask and seal
// (prepareRunnerAudit, as for a runner's in-transaction rows), store.InsertAuditEventTx on that transaction,
// and the sinks once it commits (siem, nil without sinks).
func notifyDeadAudit(pool *pgxpool.Pool, mask maskingRecorder, seal *auditSealSource, siem audit.Sink) notify.DeadAudit {
	return notify.DeadAudit{
		Prepare: func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
			var stamp types.PolicyStamp
			if ev.RunID != nil {
				if st, _, err := store.RunPolicyStateOf(ctx, pool, *ev.RunID); err == nil {
					stamp = audit.PolicyStampFor(ctx, *ev.RunID, st)
				}
			}
			ev.Data = audit.StampPolicy(ev.Data, stamp)
			return prepareRunnerAudit(ctx, ev, mask, seal)
		},
		Append: store.InsertAuditEventTx,
		Sink:   siem,
	}
}

// sweptApprovalExpiry is the approval expiry the sweeper applies: 0 when its interval turns it off.
func sweptApprovalExpiry(interval, after time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	return after
}
