// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Revive and restart with current limits (long-holds design rev 4, RL-10 and
// RL-11; migration 0084): the claim a revive makes before it replaces a run's
// proxy, and the read the admin version-window listing makes.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RunReviver is the revive surface. Optional for RunLeaser's reason: the test
// doubles that embed store.Store would route these calls to a nil interface.
// The api layer type-asserts; production is always PG.
type RunReviver interface {
	// MarkRunRevived claims run id for a new proxy: while it is RUNNING and still as the revive read
	// it, live (from "") or lost to an outage or a reboot (from that reason), it clears the lost
	// mark (and any unresolved containment error — the old proxy it was about is replaced), stamps
	// the token as just renewed (the revive mints a fresh one, and the lapsed-token sweep must not
	// read the old stamp), and refreshes the watcher lease (a stopped agent starts only after the
	// new proxy, and the watcher sweep must not probe it before then).
	//
	// A run kept by its own end (from LostEnded) is claimed only with ended set: its exact mark,
	// its files grace still live, and its end after ended.Now. It also clears a pause ONLY when
	// from is a reboot: that revive restarts the agent container (docker start), so a stale pause
	// mark would 409 the run's files/resources reads over an agent that's actually running. A live
	// restart (from "") or an outage revive never touch the agent's own process, frozen or not, so
	// their pause mark, if any, must survive for the thaw an eventual resume still needs to
	// perform (a lease end already cleared the pause of a run kept by its own end).
	//
	// false means the run went terminal, ended, was lost or revived since, or its grace or end ran
	// out (an outage-kept run's end too, as revive admission requires) — it gets no proxy.
	//
	// startsAgent is a revive that starts the run's stopped agent (a reboot, an end, or an
	// outage whose agent was stopped). With limit > 0 its claim takes a slot under the
	// deployment cap like a create does: under CreateRunUnderCap's lock,
	// ErrRunCapReached when every OTHER run that holds a sandbox already reaches limit,
	// the run left as it was. The row's own count is not trusted for this: an outage-kept
	// run whose end was moved later reads as holding a sandbox though its agent is
	// stopped. A revive that starts no agent (a live restart, an outage revive whose agent
	// still runs) adds nothing and is never refused.
	MarkRunRevived(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, startsAgent bool) (bool, error)
	// SetRunProxyRelease records release as the one that started run id's
	// proxy, once a revive's new proxy runs.
	SetRunProxyRelease(ctx context.Context, id uuid.UUID, release string) error
	// ListRunProxyReleases returns every non-terminal run that has a sandbox,
	// with the release that started its proxy ("" before migration 0084).
	ListRunProxyReleases(ctx context.Context) ([]RunProxyRelease, error)
}

// RunProxyRelease is one row of the version-window listing.
type RunProxyRelease struct {
	RunID      uuid.UUID        `json:"run_id"`
	CreatedBy  string           `json:"created_by"`
	State      types.RunState   `json:"state"`
	LostReason types.LostReason `json:"lost_reason,omitempty"`
	Release    string           `json:"proxy_release"`
}

var _ RunReviver = PG{}

// MarkRunRevived — see RunReviver.
func (s PG) MarkRunRevived(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, startsAgent bool) (bool, error) {
	return s.MarkRunRevivedAtSlot(ctx, id, from, ended, limit, startsAgent, PolicySlot{})
}

// MarkRunRevivedAtSlot — see RunReviverAtSlot.
func (s PG) MarkRunRevivedAtSlot(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, startsAgent bool, expected PolicySlot) (bool, error) {
	claimed, _, err := s.claimRevived(ctx, id, from, ended, limit, startsAgent, false, expected)
	return claimed, err
}

// RunAgentStartOwed is a claim that owes its run's agent start, and the clear that settles it. The claim
// (MarkRunRevivedOwingStart) is MarkRunRevivedAtSlot for a revive that starts the agent: a lost row takes a
// slot as that does (a live row already holds its own and takes none), and it leaves agent_stopped_at set on the live row, to a fresh timestamp it returns, as "agent
// start still owed". ClearRunAgentStartOwed clears exactly that timestamp once the revive started the agent:
// only on a live RUNNING row, only while gen is still its newest generation (0 binds nothing), so a late
// clear never erases the mark a newer claim set, even at the same generation. A claim that starts no agent
// is refused (false) on a live row that owes a start, and clears the mark on a lost one as before.
// Optional: the api layer type-asserts.
type RunAgentStartOwed interface {
	MarkRunRevivedOwingStart(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, expected PolicySlot) (owedAt time.Time, claimed bool, err error)
	ClearRunAgentStartOwed(ctx context.Context, id uuid.UUID, gen int, owedAt time.Time) error
}

var _ RunAgentStartOwed = PG{}

// MarkRunRevivedOwingStart — see RunAgentStartOwed.
func (s PG) MarkRunRevivedOwingStart(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, expected PolicySlot) (time.Time, bool, error) {
	claimed, owedAt, err := s.claimRevived(ctx, id, from, ended, limit, true, true, expected)
	return owedAt, claimed, err
}

// ClearRunAgentStartOwed — see RunAgentStartOwed.
func (s PG) ClearRunAgentStartOwed(ctx context.Context, id uuid.UUID, gen int, owedAt time.Time) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET agent_stopped_at=NULL, updated_at=now()
		WHERE id=$1 AND state=$2 AND lost_at IS NULL AND agent_stopped_at = $3
		  AND ($4::int = 0 OR `+newestPolicyGenerationSQL+` = $4)`, id, string(types.RunRunning), owedAt, gen); err != nil {
		return fmt.Errorf("store: clear run agent start owed: %w", err)
	}
	return nil
}

// claimRevived is the claim behind MarkRunRevivedAtSlot (owe false) and MarkRunRevivedOwingStart (owe
// true). It returns whether the run was claimed and, for owe, the owed-start stamp the claim itself wrote.
func (s PG) claimRevived(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, startsAgent, owe bool, expected PolicySlot) (bool, time.Time, error) {
	switch from {
	case "", types.LostOutage, types.LostReboot:
	case types.LostEnded:
		if ended == nil {
			return false, time.Time{}, nil
		}
	default:
		return false, time.Time{}, nil
	}
	// Only a lost row takes a slot: a live row (from "") already holds its own, so a live run whose start is
	// owed is never refused for its pool's cap or its waiters. A claim that starts no agent takes none.
	if startsAgent && from != "" {
		return s.markRunRevivedUnderCap(ctx, id, from, ended, limit, owe, expected)
	}
	return markRunRevived(ctx, s.Pool, id, from, ended, expected, owe, startsAgent)
}

// markRunRevivedUnderCap is the claim of a revive that starts an agent, under the run's pool cap, the
// deployment cap and its runner's max_runs. A pooled run takes its pool row first (FOR NO KEY UPDATE, the
// lock an enqueue and a promotion take), the deployment advisory lock second and its runner's row last,
// the one order everything uses. The count
// and the claim share CreateRunUnderCap's transaction-scoped advisory lock and its counting predicate,
// so a revive and a create racing at the cap admit exactly the cap. It counts the OTHER runs in one statement: the run's own
// row is never read for admission, so an extension of it landing mid-claim (which
// takes neither lock) cannot make it look counted to one read and not to another.
//
// The claim does not pin the outage run's end either: admission does not depend on
// it, and an extension the owner makes meanwhile is legitimate, not a change that
// should fail the revive.
func (s PG) markRunRevivedUnderCap(ctx context.Context, id uuid.UUID, from types.LostReason, ended *EndedKept, limit int, owe bool, expected PolicySlot) (claimed bool, owedAt time.Time, err error) {
	err = s.inTx(ctx, func(q Querier) error {
		if err := lockPoolForRevive(ctx, q, id, s.now()); err != nil {
			return err
		}
		if limit > 0 {
			others, err := lockAndCountActiveRuns(ctx, q, id)
			if err != nil {
				return err
			}
			if others >= limit {
				return ErrRunCapReached
			}
		}
		// The run keeps what it reserved, and is held to its runner's limits beside the OTHER runs there.
		// A run no pool placed (one the server launched itself, stamped on its runner at dispatch) is
		// counted there and exempt from its limits, at a revive as at its start.
		var runner *uuid.UUID
		var remote string
		var pooled bool
		var need types.RunnerAmounts
		if err := q.QueryRow(ctx, `SELECT runner_id, runner_pool_executor, runner_pool_id IS NOT NULL, `+runReservedCols+` FROM agent_runs WHERE id = $1`, id).
			Scan(&runner, &remote, &pooled, &need.CPUMillis, &need.MemoryMiB, &need.DiskMiB); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: read revive runner: %w", err)
		}
		if key := runnerKeyOf(runner, remote); key != "" && (runner != nil || pooled) {
			if err := admitOnRunner(ctx, q, key, need, id); err != nil {
				return err
			}
		}
		var cerr error
		claimed, owedAt, cerr = markRunRevived(ctx, q, id, from, ended, expected, owe, true)
		return cerr
	})
	if !claimed || err != nil {
		return false, time.Time{}, err
	}
	return true, owedAt, nil
}

// markRunRevived clears the lost mark and, with it, agent_stopped_at, except for a claim that owes the
// agent's start (owe): that one sets agent_stopped_at to a fresh clock_timestamp() on the live row, as "agent start still owed"
// until ClearRunAgentStartOwed, and returns it. A live run holds its slot by lost_at alone, and a stale
// stop mark must not make a later outage-kept run look agentless, so every other claim clears it. A claim
// that starts no agent is refused on a live row whose mark is set: that mark is an owed start (nothing else
// sets it on a live row), which such a claim would erase; a lost row keeps today's rule, so an outage
// revive whose agent still runs clears the mark of its lost row. expected, when its generation is above 0,
// binds the claim to the policy slot the revive read (RunReviverAtSlot). The claim also refuses a run whose lifetime
// cap or end has passed on the database's clock (clock_timestamp, not the transaction's start), as the revive's own
// eligibility check does, so a cap or end that passed after that check restarts nothing.
func markRunRevived(ctx context.Context, q Querier, id uuid.UUID, from types.LostReason, ended *EndedKept, expected PolicySlot, owe, startsAgent bool) (bool, time.Time, error) {
	lostAt, keptAfter, now := endedArgs(ended)
	var owed *time.Time
	err := q.QueryRow(ctx, `
		UPDATE agent_runs SET lost_at=NULL, lost_reason='', containment_error=NULL, containment_error_at=NULL,
			agent_stopped_at=CASE WHEN $12 THEN clock_timestamp() ELSE NULL END,
			paused_at=CASE WHEN $3=$8 THEN NULL ELSE paused_at END,
			paused_reason=CASE WHEN $3=$8 THEN '' ELSE paused_reason END,
			token_renewed_at=now(), watcher_heartbeat=now(), updated_at=now(), exit_code=NULL
		WHERE id=$1 AND state=$2 AND (lost_at IS NOT NULL) = ($3 <> '') AND lost_reason=$3
		  AND ($3 <> $4 OR (lost_at = $5 AND lost_at > $6::timestamptz AND (ends_at IS NULL OR ends_at > $7::timestamptz)))
		  AND ($3 <> $9 OR ends_at IS NULL OR ends_at > now())
		  AND ($10::int = 0 OR (`+newestPolicyGenerationSQL+` = $10 AND `+newestPolicyAbandonedSQL+` = $11))
		  AND ($13 OR lost_at IS NOT NULL OR agent_stopped_at IS NULL)
		  AND (lifetime_cap_at IS NULL OR lifetime_cap_at > clock_timestamp())
		  AND (ends_at IS NULL OR ends_at > clock_timestamp())
		RETURNING agent_stopped_at`,
		id, string(types.RunRunning), string(from), string(types.LostEnded), lostAt, keptAfter, now, string(types.LostReboot), string(types.LostOutage),
		expected.Generation, expected.Abandoned, owe, startsAgent).Scan(&owed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, fmt.Errorf("store: mark run revived: %w", err)
	}
	if owed == nil {
		return true, time.Time{}, nil
	}
	return true, *owed, nil
}

// SetRunProxyRelease — see RunReviver.
func (s PG) SetRunProxyRelease(ctx context.Context, id uuid.UUID, release string) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET proxy_release=$2, updated_at=now() WHERE id=$1`, id, release); err != nil {
		return fmt.Errorf("store: set run proxy release: %w", err)
	}
	return nil
}

// ListRunProxyReleases — see RunReviver.
func (s PG) ListRunProxyReleases(ctx context.Context) ([]RunProxyRelease, error) {
	states := make([]string, 0, len(types.NonTerminalRunStates))
	for _, st := range types.NonTerminalRunStates {
		states = append(states, string(st))
	}
	q := `SELECT id, created_by, state, lost_reason, proxy_release FROM agent_runs
		WHERE state = ANY($1) AND sandbox_ref <> '' ORDER BY created_at`
	return collect(ctx, s.Pool, "list", "run proxy releases", q, []any{states},
		func(row pgx.Row) (RunProxyRelease, error) {
			var r RunProxyRelease
			var state, reason string
			err := row.Scan(&r.RunID, &r.CreatedBy, &state, &reason, &r.Release)
			r.State, r.LostReason = types.RunState(state), types.LostReason(reason)
			return r, err
		})
}

// ErrRunnerPoolFull is a revive's refusal when its pool is at its concurrent-run cap or has runs
// waiting: a waiting run is first in line, so a revive never jumps it (pool-queue.md section 10).
var ErrRunnerPoolFull = errors.New("store: runner pool is full")

// RunnerPoolFullError names the pool and its cap for the sentence; it is ErrRunnerPoolFull.
type RunnerPoolFullError struct {
	Pool string
	Max  int
}

func (e *RunnerPoolFullError) Error() string { return ErrRunnerPoolFull.Error() }
func (e *RunnerPoolFullError) Unwrap() error { return ErrRunnerPoolFull }

// ErrRunnerLeftPool is a revive's refusal when the run's runner is no longer a member of the pool the run was
// placed in; RunnerLeftPoolError names the pool for the sentence.
var ErrRunnerLeftPool = errors.New("store: the run's runner left its pool")

type RunnerLeftPoolError struct{ Pool string }

func (e *RunnerLeftPoolError) Error() string { return ErrRunnerLeftPool.Error() }
func (e *RunnerLeftPoolError) Unwrap() error { return ErrRunnerLeftPool }

// ErrRunnerPoolGone is a revive claim's refusal when the run's pool is deleted (a tombstone with no members) or gone.
var ErrRunnerPoolGone = errors.New("store: the run's runner pool is deleted")

// ErrPoolMembershipUnreadable wraps a failure to read the run's pool membership inside the revive claim, so the caller
// can answer it as an unverifiable check and not as a claim that could not be made.
var ErrPoolMembershipUnreadable = errors.New("store: the run's pool membership could not be read")

// requireRunnerInPool refuses with a RunnerLeftPoolError when run runID is bound to a pool and to a runner (a
// claimed one, or a remote-hosted one by its id) that is not among the pool's members, with ErrRunnerPoolGone when the
// pool is deleted, and with ErrPoolMembershipUnreadable when the read fails. A run on no pool, or on neither kind of
// runner, passes. The caller holds the pool's lock (lockPoolForRevive), which a member removal takes too.
func requireRunnerInPool(ctx context.Context, q Querier, runID uuid.UUID) error {
	var name string
	var state string
	var member bool
	err := q.QueryRow(ctx, `
		SELECT p.name, p.state, (r.runner_id IS NULL AND r.runner_pool_executor = '') OR EXISTS (
			SELECT 1 FROM runner_pool_members m WHERE m.pool_id = p.id
			  AND ((r.runner_id IS NOT NULL AND m.runner_id = r.runner_id)
			    OR (r.runner_id IS NULL AND m.remote_runner_id = r.runner_pool_executor)))
		FROM agent_runs r JOIN runner_pools p ON p.id = r.runner_pool_id WHERE r.id = $1`, runID).Scan(&name, &state, &member)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", ErrPoolMembershipUnreadable, err)
	case types.RunnerPoolState(state) == types.RunnerPoolDeleted:
		return ErrRunnerPoolGone
	case !member:
		return &RunnerLeftPoolError{Pool: name}
	}
	return nil
}

// lockPoolForRevive locks the run's pool row FOR NO KEY UPDATE, refuses a run whose runner left the pool or
// whose pool was deleted (requireRunnerInPool), and then refuses when the pool has a
// concurrent-run cap that its other slot-holders have reached or that has runs waiting. A scheduled run
// whose start time is still ahead of now is not waiting yet, as the promotion's page (queuePage) leaves
// it out. A run with no pool passes without a lock; a pool with no cap is still locked and checked for
// membership, and only skips the capacity refusal.
func lockPoolForRevive(ctx context.Context, q Querier, runID uuid.UUID, now time.Time) error {
	var poolID uuid.UUID
	var name string
	var limitsRaw []byte
	err := q.QueryRow(ctx, `
		SELECT p.id, p.name, p.limits FROM agent_runs r JOIN runner_pools p ON p.id = r.runner_pool_id
		WHERE r.id = $1 FOR NO KEY UPDATE OF p`, runID).Scan(&poolID, &name, &limitsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: lock revive pool: %w", err)
	}
	// Under the pool's lock and before the capacity decision, so a removal that commits first is seen and
	// one that waits for it follows the claim, and a deleted pool answers as gone, never as full.
	if err := requireRunnerInPool(ctx, q, runID); err != nil {
		return err
	}
	limits, err := unmarshalPoolLimits(limitsRaw)
	if err != nil {
		return err
	}
	if limits == nil || limits.MaxConcurrentRuns == nil {
		return nil
	}
	var others, waiting int
	if err := q.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM agent_runs WHERE runner_pool_id = $1 AND id <> $2 AND state = ANY($3) AND `+HoldsSandboxSQL+`),
		       (SELECT count(*) FROM run_queue WHERE pool_id = $1 AND (start_at IS NULL OR start_at <= $4))`,
		poolID, runID, slotHoldingStateNames(), now).Scan(&others, &waiting); err != nil {
		return fmt.Errorf("store: count revive pool: %w", err)
	}
	if others >= *limits.MaxConcurrentRuns || waiting > 0 {
		return &RunnerPoolFullError{Pool: name, Max: *limits.MaxConcurrentRuns}
	}
	return nil
}
