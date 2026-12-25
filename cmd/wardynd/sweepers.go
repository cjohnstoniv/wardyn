// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The periodic sweepers startBackgroundWorkers launches (approval expiry, run
// secrets, stored credentials, recording retention). Each records its ticks in
// the shared sweep health record.

// reauthExpiryCounter is the ONE thing the sweeper reports upward: how many
// credential_reauth rows it aged out. An interface rather than *api.Server so
// the sweeper keeps taking only what it needs, and nil is a no-op.
type reauthExpiryCounter interface {
	RecordCredentialReauthExpired(n int)
}

// runApprovalSweeper periodically transitions PENDING approvals older than
// `after` to EXPIRED via approval.ExpireStale, until ctx is cancelled. It mirrors
// the lifecycle reaper's goroutine shape; the first sweep runs after one tick.
//
// st is the INTERFACE the sweep already uses, not the concrete adapter: the
// body only ever hands it to approval.ExpireStaleByKind. Widening it is what
// lets the credential re-auth expiry counter be pinned against this loop with a
// fake store instead of a live Postgres (round-2 F2) — the wiring it counts is
// three lines here, and a metric nobody can test is a metric nobody can trust.
//
// ticks records each tick as the approval_expiry sweep (nil records nothing):
// a tick whose sweep did not finish is an attempt without a success.
func runApprovalSweeper(ctx context.Context, st approval.Store, interval, after time.Duration, m reauthExpiryCounter, ticks *sweephealth.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = ticks.Tick(ctx, sweephealth.ApprovalExpiry, func(ctx context.Context) error {
				return approvalSweepTick(ctx, st, after, m)
			})
		}
	}
}

// approvalExpirySweepInterval is the interval the approval sweeper runs at: the
// configured one, or 0 (the sweeper stays off) when after is not positive. A
// zero or negative age would put the cutoff at or past now and expire every
// PENDING approval on the first tick, while the sandbox is told the ceiling is
// the 24h default (approvalExpiryCeiling), so it would wait on a dead request.
func approvalExpirySweepInterval(interval, after time.Duration) time.Duration {
	if interval > 0 && after <= 0 {
		slog.Warn("wardynd: WARDYN_APPROVAL_EXPIRY_AFTER is zero or negative; the approval expiry sweeper is off and PENDING approvals never expire on their own",
			slog.Duration("after", after))
		return 0
	}
	return interval
}

// approvalSweepTick is one approval expiry sweep, returning the error of a sweep that did not finish. Rows a
// finished sweep could not expire are logged and counted (approval.ExpireRowFailures) and do not fail the tick: one
// wedged row must not make the sweep read as stalled while it expires every other.
func approvalSweepTick(ctx context.Context, st approval.Store, after time.Duration, m reauthExpiryCounter) error {
	n, byKind, err := approval.ExpireStaleByKind(ctx, st, after)
	if err != nil {
		// NOT a return: since the sweep collects per-row failures
		// instead of aborting on the first one, a non-nil error and a
		// non-zero count are both true on the same tick, and skipping
		// the count here would hide the work the sweep DID do behind
		// one wedged row.
		slog.ErrorContext(ctx, "wardynd: approval sweep error", slog.Any("err", err))
	}
	// At the transition: this is where a credential re-auth request
	// actually becomes EXPIRED, and the only place that can count it
	// honestly — the sidecar holding for it has long since given up, so
	// no later resolve will ever meet the row. AWS SSO re-auth rows
	// only (approval.TallyReauthAWSSSO), the series' HELP: an Azure
	// DevOps sign-in or consent row is credential_reauth too, and is
	// not — the same split CancelForRun's own tally already makes for
	// outcome="cancelled".
	if m != nil && byKind[approval.TallyReauthAWSSSO] > 0 {
		m.RecordCredentialReauthExpired(byKind[approval.TallyReauthAWSSSO])
	}
	if n > 0 {
		slog.InfoContext(ctx, "wardynd: approval sweep expired stale PENDING approvals",
			slog.Int("expired", n),
		)
	}
	var rows *approval.ExpireRowsError
	if errors.As(err, &rows) && ctx.Err() == nil {
		return nil
	}
	return err
}

// runSecretSweeperServer and credentialSweeperServer are the *api.Server
// surfaces the two sweepers need, narrowed so a test can drive a failing sweep
// without a store behind a real server.
type runSecretSweeperServer interface {
	SweepRunSecrets(context.Context) (int, error)
}

type credentialSweeperServer interface {
	SweepExpiredCredentials(context.Context) (int, error)
}

// ephemeralSweeperServer is the optional second surface of the credential sweep's server.
type ephemeralSweeperServer interface {
	SweepExpiredEphemeral(context.Context) (int, error)
}

// runSecretSweepInterval is how often the run-secret eviction lane ticks. Well
// under api.RunSecretGrace so a cold run's corpus is dropped promptly once it
// qualifies, and cheap enough to leave unconfigured: one run listing per tick,
// and none at all while the registry holds nothing.
const runSecretSweepInterval = 15 * time.Minute

// runSecretSweeper periodically evicts the plaintext masking corpus of runs
// that have been terminal past api.RunSecretGrace, until ctx is cancelled. Same
// goroutine shape as runApprovalSweeper; the first sweep runs after one tick.
// Every replica runs it and records its attempts as run_secret; only the
// sweeper leader's pass, which sweeps the committed rows, records a success.
func runSecretSweeper(ctx context.Context, srv runSecretSweeperServer, interval time.Duration, ticks *sweephealth.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = ticks.Tick(ctx, sweephealth.RunSecret, func(ctx context.Context) error {
				n, err := srv.SweepRunSecrets(ctx)
				if n > 0 {
					slog.InfoContext(ctx, "wardynd: evicted masking secrets for cold terminal runs",
						slog.Int("runs", n),
					)
				}
				return err
			})
		}
	}
}

// credentialSweepInterval is how often expired stored credentials are deleted
// (credential-storage design §2.7): daily, so a lapsed sign-in outlives its
// expiry by at most a day.
const credentialSweepInterval = 24 * time.Hour

// runCredentialSweeper deletes expired stored credentials once at start and
// then every interval, until ctx is cancelled. Unlike the sweepers above the
// first sweep does not wait a tick: a daemon restarted daily would otherwise
// never sweep. Several replicas may sweep at once; each row is deleted, and
// audited, by the one that wins its lock.
func runCredentialSweeper(ctx context.Context, srv credentialSweeperServer, interval time.Duration, ticks *sweephealth.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		_ = ticks.Tick(ctx, sweephealth.CredentialExpiry, func(ctx context.Context) error {
			n, err := srv.SweepExpiredCredentials(ctx)
			if n > 0 {
				slog.InfoContext(ctx, "wardynd: deleted expired stored credentials", slog.Int("deleted", n))
			}
			// The same daily tick clears expired attach tickets and delegated tokens.
			if es, ok := srv.(ephemeralSweeperServer); ok {
				gone, eerr := es.SweepExpiredEphemeral(ctx)
				if gone > 0 {
					slog.InfoContext(ctx, "wardynd: deleted expired attach tickets and delegated tokens", slog.Int("deleted", gone))
				}
				err = errors.Join(err, eerr)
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

// recordingSweepable is satisfied structurally by BOTH recording.FSStore and
// recording.PGStore. Sweep is deliberately NOT on recording.Store itself (see
// the package doc on internal/recording/store.go): retention is a
// storage-backend concern, and a future object-storage backend would use its
// bucket's own lifecycle rules instead of an app-level sweep. This unexported
// interface — rather than promoting Sweep to recording.Store, or duplicating
// the goroutine-launch code below per concrete type — is the smaller diff for
// the ONE call site (startBackgroundWorkers' type-assert in boot_serve.go)
// that needs to sweep whichever concrete store is selected.
type recordingSweepable interface {
	Sweep(olderThan time.Duration) (int, error)
}

// runRecordingSweeper periodically deletes stored session recordings older
// than `after`, until ctx is cancelled. Only started when the operator sets a
// retention window (WARDYN_RECORDING_RETENTION_DAYS); unset = keep forever,
// because a recording is governance evidence and deleting one is an operator
// decision, not a default.
//
// Deletions are audited: a sweep that removed anything emits one
// recording.retention.sweep event, so the disappearance of evidence is itself
// evidence. The first sweep runs after one tick, mirroring the other sweepers.
//
// ticks records each tick as the recording_retention sweep (nil records
// nothing); a Sweep error is an attempt without a success.
func runRecordingSweeper(ctx context.Context, s recordingSweepable, rec audit.Recorder, interval, after time.Duration, ticks *sweephealth.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var owed []deletionRow
	defer func() { finishRecordingSweeps(ctx, rec, after, &owed) }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = ticks.Tick(ctx, sweephealth.RecordingRetention, func(ctx context.Context) error {
				return recordingSweepTick(ctx, s, rec, after, &owed)
			})
		}
	}
}

// deletionRow is the recording.retention.sweep event of one sweep, and the number of deletions it counts.
type deletionRow struct {
	ev      types.AuditEvent
	deleted int
}

// recordingSweepTick is one retention sweep, returning the sweep's error. owed holds the rows that are neither
// stored nor spooled yet, oldest first: each is tried again as it is, on this tick and the next ones.
// ponytail: kept in memory, so a crash, or a term that ends with no row to be had (finishRecordingSweeps), loses
// them; a stored receipt like the run sweep's needs a table.
func recordingSweepTick(ctx context.Context, s recordingSweepable, rec audit.Recorder, after time.Duration, owed *[]deletionRow) error {
	n, err := s.Sweep(after)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: recording sweep error", slog.Any("err", err))
	}
	if n > 0 {
		slog.InfoContext(ctx, "wardynd: recording sweep deleted expired recordings", slog.Int("deleted", n))
		*owed = append(*owed, newDeletionRow(n, after))
	}
	// The recordings are already gone, so the row is written on a context that outlives the leader term.
	recordRecordingDeletions(context.WithoutCancel(ctx), rec, owed)
	return err
}

// recordingSweepLastTry bounds the store's part of finishRecordingSweeps' write. A spool append after it has its own
// waits (AuditSpool.AppendCtx), which this does not cut short: that would lose the row.
const recordingSweepLastTry = 5 * time.Second

// finishRecordingSweeps ends a sweeper's term. The rows still owed get one last try, since the next leader starts
// with none; when that fails too, their count is lost to the audit trail and the log says how many.
func finishRecordingSweeps(ctx context.Context, rec audit.Recorder, after time.Duration, owed *[]deletionRow) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordingSweepLastTry)
	defer cancel()
	recordRecordingDeletions(rctx, rec, owed)
	deleted := 0
	for _, row := range *owed {
		deleted += row.deleted
	}
	if deleted > 0 {
		slog.ErrorContext(ctx, "wardynd: RECORDING DELETIONS NOT IN THE AUDIT LOG: this replica's sweep ended before their row could be stored or spooled",
			slog.Int("deleted", deleted), slog.Duration("retention", after))
	}
}

// newDeletionRow is the row for a sweep that deleted n recordings.
func newDeletionRow(n int, after time.Duration) deletionRow {
	data, _ := json.Marshal(map[string]any{"deleted": n, "retention_sec": int64(after.Seconds())})
	return deletionRow{deleted: n, ev: types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		ActorType: types.ActorSystem,
		Actor:     "wardyn/recording-sweeper",
		Action:    "recording.retention.sweep",
		Target:    "recordings",
		Outcome:   "success",
		Data:      json.RawMessage(data),
	}}
}

// recordRecordingDeletions writes the owed rows in order and takes each one stored or spooled off owed, up to the
// first that is neither. A write that failed may still have landed, so a row keeps its id and time and is written
// as a replay: the deletions are in the store once however often it is tried.
func recordRecordingDeletions(ctx context.Context, rec audit.Recorder, owed *[]deletionRow) {
	ctx = store.WithAuditReplay(ctx)
	for len(*owed) > 0 {
		ev := (*owed)[0].ev
		err := rec.Record(ctx, ev)
		if err != nil {
			audit.LogWriteFailure(ctx, ev, err)
		}
		if err != nil && !errors.Is(err, audit.ErrSpooled) {
			return
		}
		*owed = (*owed)[1:]
	}
}
