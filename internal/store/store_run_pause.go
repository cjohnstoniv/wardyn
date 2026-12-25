// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Pause and resume (long-holds design rev 4, §3, RL-7; migration 0097): the
// presence clock, the reads the pause sweep needs and its conditional writes.
// Kept out of store.go for the same size reason as store_run_lease.go.
package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ReauthHoldMax is the longest a credential re-auth hold keeps the agent's
// connection parked (WARDYN_CREDENTIAL_REAUTH_TIMEOUT's ceiling). A re-auth
// request counts toward a waiting pause only once it is older than this: until
// then the agent is still inside the connection that asked, and freezing it
// would cut a sign-in the person may be finishing.
const ReauthHoldMax = 1800 * time.Second

// waitingHoldSQL is openHoldSQL narrowed to the requests a waiting pause
// counts: a re-auth row only once its connection hold is over.
var waitingHoldSQL = fmt.Sprintf(`EXISTS (SELECT 1 FROM approvals a WHERE %s
		  AND (a.kind <> '%s' OR a.requested_at < now() - make_interval(secs => %d)))`,
	openHoldCond, types.ApprovalCredentialReauth, int(ReauthHoldMax.Seconds()))

// PauseCandidate is one live run as the pause sweep sees it.
type PauseCandidate struct {
	Run types.AgentRun
	// OpenRequest: the run has a PENDING request inside its wait (openHoldSQL).
	OpenRequest bool
	// WaitingRequest: one of those counts toward a waiting pause
	// (waitingHoldSQL).
	WaitingRequest bool
	// RequestDecidedSincePause: a request of the run was decided, or a takeover
	// of it handed back, after the run was paused (false for a run that is not
	// paused). It is how the sweep tells an idle pause whose closing request was
	// missed from one that simply has no request open.
	RequestDecidedSincePause bool
}

// decidedSincePauseSQL is TRUE when agent_runs (the outer query's row) is
// paused and has a request decided, or a takeover handed back, after paused_at.
const decidedSincePauseSQL = `EXISTS (SELECT 1 FROM approvals a WHERE a.run_id = agent_runs.id
		  AND agent_runs.paused_at IS NOT NULL
		  AND (a.decided_at > agent_runs.paused_at OR a.handed_back_at > agent_runs.paused_at))`

// RunPauser is the pause surface. Optional like RunLeaser and for the same
// reason; the api layer runs no pause sweep, and stamps no presence, when a
// store lacks it. Production is always PG.
type RunPauser interface {
	// ListPauseCandidates returns every RUNNING, not-kept run with a sandbox,
	// paused or not, and the store's own clock read with them.
	ListPauseCandidates(ctx context.Context) ([]PauseCandidate, time.Time, error)
	// StampRunActive moves run id's presence clock to now, and reports whether
	// the run is paused. A terminal or missing run is not stamped (false, nil).
	StampRunActive(ctx context.Context, id uuid.UUID) (paused bool, err error)
	// MarkRunPaused marks run id paused for reason, but only while it is still
	// RUNNING, not kept, not paused, its presence clock still reads activeAt
	// (the snapshot the caller judged idle; nil is "never stamped"), and — for
	// a waiting pause — it still has a request the waiting pause counts, or —
	// for an idle pause — it has no open request. The conditional UPDATE is
	// what makes a keystroke, or a request closing or opening, between the
	// caller's read and this write win: false means leave the run running.
	MarkRunPaused(ctx context.Context, id uuid.UUID, reason types.PauseReason, activeAt *time.Time) (bool, error)
	// ClearRunPaused clears run id's pause, and reports whether it was paused.
	// Clearing one restarts the run's presence clock in the same write: a
	// resume is the newest thing that happened to the run, so the sweep counts
	// its quiet period from there and not from the stamp the pause was judged on.
	ClearRunPaused(ctx context.Context, id uuid.UUID) (bool, error)
	// RunHasOpenRequest reports whether run id has a PENDING request inside
	// its wait.
	RunHasOpenRequest(ctx context.Context, id uuid.UUID) (bool, error)
}

var _ RunPauser = PG{}

// PauseSettle is one run a pause, or its compensation, may have left with its
// agent container not matching its pause mark (migration 0132).
type PauseSettle struct {
	RunID uuid.UUID
	DueAt time.Time
	// Last is true once DueAt is the listing's lookFor or more in the past (the
	// database's clock): the settle that finds it so is the record's last.
	Last bool
}

// PauseSettler is the durable record of the runs whose container may not match
// their pause mark. Optional like RunPauser; production is always PG.
type PauseSettler interface {
	// A record belongs to the call whose due_at it reads. Every write by
	// another call moves due_at, by a microsecond at least, so the record then
	// covers that call too and a ClearPauseSettle naming the older due_at no
	// longer deletes it.

	// NotePauseSettle records run id as owing a settle from after on (the
	// database's clock), moving a due_at already recorded only forward, and
	// returns the due_at it holds.
	NotePauseSettle(ctx context.Context, id uuid.UUID, after time.Duration) (time.Time, error)
	// ExtendPauseSettle moves run id's record to after from now, never back,
	// for the call that wrote it: only while it still reads due. It returns the
	// due_at the record then holds; held is false, and nothing is written, when
	// the record is gone or another call has written it since.
	ExtendPauseSettle(ctx context.Context, id uuid.UUID, due time.Time, after time.Duration) (moved time.Time, held bool, err error)
	// NotePauseIntent records run id as owing a settle from after on, as a
	// pause does before its freeze, moving one already held forward. It returns
	// the due_at the record holds and whether it is this call's alone.
	NotePauseIntent(ctx context.Context, id uuid.UUID, after time.Duration) (due time.Time, wrote bool, err error)
	// PauseSettleFor returns run id's due_at, or the zero time when no settle
	// is recorded for it.
	PauseSettleFor(ctx context.Context, id uuid.UUID) (time.Time, error)
	// DuePauseSettles lists the runs whose settle is due, each with Last set
	// once its due_at is lookFor or more in the past.
	DuePauseSettles(ctx context.Context, lookFor time.Duration) ([]PauseSettle, error)
	// ClearPauseSettle deletes run id's record only while it still reads due,
	// so a later note survives.
	ClearPauseSettle(ctx context.Context, id uuid.UUID, due time.Time) error
}

var _ PauseSettler = PG{}

// NotePauseSettle — see PauseSettler. due_at is what a clear or an extension names its record by.
func (s PG) NotePauseSettle(ctx context.Context, id uuid.UUID, after time.Duration) (time.Time, error) {
	var due time.Time
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO run_pause_settles (run_id, due_at) VALUES ($1, now() + make_interval(secs => $2))
		ON CONFLICT (run_id) DO UPDATE SET due_at = GREATEST(run_pause_settles.due_at + interval '1 microsecond', EXCLUDED.due_at)
		RETURNING due_at`, id, after.Seconds()).Scan(&due)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: note a pause settle: %w", err)
	}
	return due, nil
}

// ExtendPauseSettle — see PauseSettler.
func (s PG) ExtendPauseSettle(ctx context.Context, id uuid.UUID, due time.Time, after time.Duration) (time.Time, bool, error) {
	var moved time.Time
	err := s.Pool.QueryRow(ctx, `UPDATE run_pause_settles SET due_at = GREATEST(due_at, now() + make_interval(secs => $3))
		WHERE run_id = $1 AND due_at = $2 RETURNING due_at`, id, due, after.Seconds()).Scan(&moved)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: extend a pause settle: %w", err)
	}
	return moved, true, nil
}

// NotePauseIntent — see PauseSettler.
func (s PG) NotePauseIntent(ctx context.Context, id uuid.UUID, after time.Duration) (time.Time, bool, error) {
	var (
		due   time.Time
		wrote bool
	)
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO run_pause_settles (run_id, due_at) VALUES ($1, now() + make_interval(secs => $2))
		ON CONFLICT (run_id) DO UPDATE SET due_at = GREATEST(run_pause_settles.due_at + interval '1 microsecond', EXCLUDED.due_at)
		RETURNING due_at, (xmax = 0)`, id, after.Seconds()).Scan(&due, &wrote)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: note a pause intent: %w", err)
	}
	return due, wrote, nil
}

// PauseSettleFor — see PauseSettler.
func (s PG) PauseSettleFor(ctx context.Context, id uuid.UUID) (time.Time, error) {
	var due time.Time
	err := s.Pool.QueryRow(ctx, `SELECT due_at FROM run_pause_settles WHERE run_id = $1`, id).Scan(&due)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("store: read a pause settle: %w", err)
	}
	return due, nil
}

// DuePauseSettles — see PauseSettler.
func (s PG) DuePauseSettles(ctx context.Context, lookFor time.Duration) ([]PauseSettle, error) {
	rows, err := s.Pool.Query(ctx, `SELECT run_id, due_at, due_at + make_interval(secs => $1) <= now()
		FROM run_pause_settles WHERE due_at <= now() ORDER BY due_at`, lookFor.Seconds())
	if err != nil {
		return nil, fmt.Errorf("store: list due pause settles: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (PauseSettle, error) {
		var p PauseSettle
		return p, r.Scan(&p.RunID, &p.DueAt, &p.Last)
	})
	if err != nil {
		return nil, fmt.Errorf("store: list due pause settles: %w", err)
	}
	return out, nil
}

// ClearPauseSettle — see PauseSettler.
func (s PG) ClearPauseSettle(ctx context.Context, id uuid.UUID, due time.Time) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM run_pause_settles WHERE run_id = $1 AND due_at = $2`, id, due); err != nil {
		return fmt.Errorf("store: clear a pause settle: %w", err)
	}
	return nil
}

// withExtra scans runCols and then the extra columns a query appends.
type withExtra struct {
	pgx.Row
	extra []any
}

func (w withExtra) Scan(dest ...any) error { return w.Row.Scan(append(dest, w.extra...)...) }

// ListPauseCandidates — see RunPauser.
func (s PG) ListPauseCandidates(ctx context.Context) ([]PauseCandidate, time.Time, error) {
	q := `SELECT ` + runCols + `, ` + openHoldSQL + `, ` + waitingHoldSQL + `, ` + decidedSincePauseSQL + `, now() FROM agent_runs
		WHERE state = $1 AND lost_at IS NULL AND sandbox_ref <> ''`
	rows, err := s.Pool.Query(ctx, q, string(types.RunRunning))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("store: list pause candidates: %w", err)
	}
	defer rows.Close()
	var (
		out []PauseCandidate
		now time.Time
	)
	for rows.Next() {
		var c PauseCandidate
		run, err := scanRun(withExtra{Row: rows, extra: []any{&c.OpenRequest, &c.WaitingRequest, &c.RequestDecidedSincePause, &now}})
		if err != nil {
			return nil, time.Time{}, err
		}
		c.Run = run
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("store: iterate pause candidates: %w", err)
	}
	return out, now, nil
}

// StampRunActive — see RunPauser.
func (s PG) StampRunActive(ctx context.Context, id uuid.UUID) (bool, error) {
	var paused bool
	err := s.Pool.QueryRow(ctx, `
		UPDATE agent_runs SET active_at=now()
		WHERE id=$1 AND state = ANY($2)
		RETURNING paused_at IS NOT NULL`, id, nonTerminalStateStrings()).Scan(&paused)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: stamp run active: %w", err)
	}
	return paused, nil
}

// MarkRunPaused — see RunPauser.
func (s PG) MarkRunPaused(ctx context.Context, id uuid.UUID, reason types.PauseReason, activeAt *time.Time) (bool, error) {
	if !slices.Contains(types.PauseReasons, reason) || !reason.Automatic() {
		return false, fmt.Errorf("store: mark run paused: unknown reason %q", reason)
	}
	tag, err := s.execRunWrite(ctx, `
		UPDATE agent_runs SET paused_at=now(), paused_reason=$2
		WHERE id=$1 AND state=$3 AND lost_at IS NULL AND paused_at IS NULL
		  AND active_at IS NOT DISTINCT FROM $4
		  AND ($2 <> '`+string(types.PauseWaiting)+`' OR `+waitingHoldSQL+`)
		  AND ($2 <> '`+string(types.PauseIdle)+`' OR NOT `+openHoldSQL+`)`,
		id, string(reason), string(types.RunRunning), activeAt)
	if err != nil {
		return false, fmt.Errorf("store: mark run paused: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ClearRunPaused — see RunPauser.
func (s PG) ClearRunPaused(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.execRunWrite(ctx, `
		UPDATE agent_runs SET paused_at=NULL, paused_reason='', active_at=now()
		WHERE id=$1 AND paused_at IS NOT NULL`, id)
	if err != nil {
		return false, fmt.Errorf("store: clear run paused: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// RunStopPauser is the store half of a person's pause (POST /runs/{id}/pause) and of the Resume of a stopped one.
// Optional like RunPauser, and kept apart from it so a store that only pauses for the sweep still does; production is
// always PG.
type RunStopPauser interface {
	// MarkRunPausedBy marks run id paused by a person for reason (manual or stopped), while it is RUNNING, not kept,
	// and its pause still reads fromPausedAt: nil pauses a live run, a value converts that exact pause. A stopped
	// pause also sets agent_stopped_at, so a revive of the live row starts the agent again.
	MarkRunPausedBy(ctx context.Context, id uuid.UUID, reason types.PauseReason, fromPausedAt *time.Time) (bool, error)
	// ClearRunPausedAt is ClearRunPaused fenced on the pause generation pausedAt.
	ClearRunPausedAt(ctx context.Context, id uuid.UUID, pausedAt time.Time) (bool, error)
	// MarkRunResuming claims a stopped pause at fromPausedAt for a Resume: the row reads resuming at a strictly later
	// paused_at, which it returns. A resuming row is taken again only once its claim is older than claimTTL on the
	// database's clock, so a second Resume never revives a run another is reviving. agent_stopped_at is kept.
	MarkRunResuming(ctx context.Context, id uuid.UUID, fromPausedAt time.Time, claimTTL time.Duration) (time.Time, bool, error)
	// ReleaseRunResuming gives a Resume's claim at resumeAt back: the row reads stopped again at the same paused_at.
	ReleaseRunResuming(ctx context.Context, id uuid.UUID, resumeAt time.Time) (bool, error)
	// ListStaleResumingRuns lists the live runs whose Resume claim is older than claimTTL with the agent's start landed.
	ListStaleResumingRuns(ctx context.Context, claimTTL time.Duration) ([]StaleResuming, error)
	// RunAgentStartOwedAt is run id's agent_stopped_at: the mark ClearRunAgentStartOwed takes, nil when no start is owed.
	RunAgentStartOwedAt(ctx context.Context, id uuid.UUID) (*time.Time, error)
}

var _ RunStopPauser = PG{}

// StaleResuming is one run ListStaleResumingRuns found, with the paused_at its claim holds.
type StaleResuming struct {
	ID       uuid.UUID
	PausedAt time.Time
}

// stoppedPauseIdleSQL holds a stopped pause whose agent is stopped out of the watcher and lapse sweeps: it has no agent
// to exit and no proxy to renew until a Resume's start lands, which clears agent_stopped_at.
const stoppedPauseIdleSQL = "NOT (paused_reason IN ('" + string(types.PauseStopped) + "','" + string(types.PauseResuming) +
	"') AND agent_stopped_at IS NOT NULL)"

// MarkRunPausedBy — see RunStopPauser.
func (s PG) MarkRunPausedBy(ctx context.Context, id uuid.UUID, reason types.PauseReason, fromPausedAt *time.Time) (bool, error) {
	if reason != types.PauseManual && reason != types.PauseStopped {
		return false, fmt.Errorf("store: mark run paused by a person: unknown reason %q", reason)
	}
	tag, err := s.execRunWrite(ctx, `
		UPDATE agent_runs SET paused_at=now(), paused_reason=$2,
			agent_stopped_at=CASE WHEN $2='`+string(types.PauseStopped)+`' THEN now() ELSE agent_stopped_at END
		WHERE id=$1 AND state=$4 AND lost_at IS NULL AND paused_at IS NOT DISTINCT FROM $3`,
		id, string(reason), fromPausedAt, string(types.RunRunning))
	if err != nil {
		return false, fmt.Errorf("store: mark run paused by a person: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ClearRunPausedAt — see RunStopPauser.
func (s PG) ClearRunPausedAt(ctx context.Context, id uuid.UUID, pausedAt time.Time) (bool, error) {
	tag, err := s.execRunWrite(ctx, `
		UPDATE agent_runs SET paused_at=NULL, paused_reason='', active_at=now()
		WHERE id=$1 AND paused_at IS NOT NULL AND paused_at=$2`, id, pausedAt)
	if err != nil {
		return false, fmt.Errorf("store: clear run paused at: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MarkRunResuming — see RunStopPauser.
func (s PG) MarkRunResuming(ctx context.Context, id uuid.UUID, fromPausedAt time.Time, claimTTL time.Duration) (time.Time, bool, error) {
	var at time.Time
	err := s.inRunWriteTx(ctx, func(q Querier) error {
		return q.QueryRow(ctx, `
		UPDATE agent_runs SET paused_reason='`+string(types.PauseResuming)+`',
			paused_at=GREATEST(now(), $2::timestamptz + interval '1 microsecond')
		WHERE id=$1 AND state=$3 AND lost_at IS NULL AND paused_at=$2
		  AND (paused_reason='`+string(types.PauseStopped)+`'
		       OR (paused_reason='`+string(types.PauseResuming)+`' AND paused_at < now() - $4::interval))
		RETURNING paused_at`, id, fromPausedAt, string(types.RunRunning), claimTTL.String()).Scan(&at)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: mark run resuming: %w", err)
	}
	return at, true, nil
}

// ReleaseRunResuming — see RunStopPauser.
func (s PG) ReleaseRunResuming(ctx context.Context, id uuid.UUID, resumeAt time.Time) (bool, error) {
	tag, err := s.execRunWrite(ctx, `
		UPDATE agent_runs SET paused_reason='`+string(types.PauseStopped)+`'
		WHERE id=$1 AND state=$3 AND lost_at IS NULL AND paused_reason='`+string(types.PauseResuming)+`' AND paused_at=$2`,
		id, resumeAt, string(types.RunRunning))
	if err != nil {
		return false, fmt.Errorf("store: release run resuming: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ListStaleResumingRuns — see RunStopPauser.
func (s PG) ListStaleResumingRuns(ctx context.Context, claimTTL time.Duration) ([]StaleResuming, error) {
	return collect(ctx, s.Pool, "list", "stale resuming runs", `
		SELECT id, paused_at FROM agent_runs
		WHERE state=$1 AND lost_at IS NULL AND paused_reason='`+string(types.PauseResuming)+`'
		  AND agent_stopped_at IS NULL AND paused_at < now() - $2::interval
		ORDER BY paused_at LIMIT 100`,
		[]any{string(types.RunRunning), claimTTL.String()}, func(row pgx.Row) (StaleResuming, error) {
			var r StaleResuming
			return r, row.Scan(&r.ID, &r.PausedAt)
		})
}

// RunAgentStartOwedAt — see RunStopPauser.
func (s PG) RunAgentStartOwedAt(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	var at *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT agent_stopped_at FROM agent_runs WHERE id=$1`, id).Scan(&at); err != nil {
		return nil, fmt.Errorf("store: read run agent start owed: %w", err)
	}
	return at, nil
}

// RunHasOpenRequest — see RunPauser.
func (s PG) RunHasOpenRequest(ctx context.Context, id uuid.UUID) (bool, error) {
	var open bool
	err := s.Pool.QueryRow(ctx, `SELECT `+openHoldSQL+` FROM agent_runs WHERE id=$1`, id).Scan(&open)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: run has open request: %w", err)
	}
	return open, nil
}

// nonTerminalStateStrings is types.NonTerminalRunStates as the text[] a
// state = ANY($n) parameter takes.
func nonTerminalStateStrings() []string {
	out := make([]string, 0, len(types.NonTerminalRunStates))
	for _, st := range types.NonTerminalRunStates {
		out = append(out, string(st))
	}
	return out
}
