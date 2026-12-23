// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Promotion and the other queue exits that need more than LeaveRunQueue: one transaction per pool
// that moves waiting runs to PENDING under the pool row's lock, the timeout scan, the stale-lease
// scan and the start's own column write. The state sets, the queue row and the single-statement exit
// are store_run_queue.go's.

// PromotePass is one promotion pass over one pool.
type PromotePass struct {
	PoolID uuid.UUID
	// DeploymentCap is WARDYN_MAX_CONCURRENT_RUNS, 0 for none. The pass counts the deployment's
	// slot-holders under the same advisory lock a create takes, so it never exceeds the cap.
	DeploymentCap int
	// ScanLimit is how many waiting runs the pass reads at a time; it reads on past runs it holds while it
	// still has room to fill. 0 reads them all at once.
	ScanLimit int
	// WatcherOwner is the lease holder written on each promoted run: the promoting process.
	WatcherOwner string
	// AtCapacityDetail is the status_detail of a run waiting behind the pool's cap. A pass that finds the
	// pool full writes it on every waiting run of the pool that says something else, so a run that waited
	// for a runner goes back to waiting for a slot. "" writes nothing.
	AtCapacityDetail string
	// HoldKey names the waiting runs one Owner verdict holds: once a run is held for a reason of its
	// owner's, the later runs with its key are passed over for the pass. nil keys every run by its owner.
	HoldKey func(RunQueueEntry) string
}

// QueueVerdict is the pass's answer for one waiting run.
type QueueVerdict struct {
	// Admit promotes the run. Wait is the reason it keeps its place otherwise, "" for none to say.
	Admit bool
	Wait  string
	// Stop says no run can be admitted this pass (the host has no room), so the rest are not judged.
	Stop bool
	// Owner says a held run's reason is its owner's (no runner of theirs could take any run now), so the
	// later runs with its hold key (PromotePass.HoldKey) are passed over this pass. A run held for a reason
	// of its own holds only itself.
	Owner bool
	// Runners are the registered runners an admitted run may be placed on, each with room as judged;
	// Remotes the remote-hosted runners. Both empty for a run placed on none. The promotion binds the
	// run to the self-hosted runner with the most room left that still fits it under the runner rows'
	// locks, else to such a remote-hosted runner, and leaves the run waiting when none has room.
	Runners []uuid.UUID
	Remotes []string
	// Needs is the size the run would start with on each of those runners, by runner key: the promotion
	// holds that size to the runner under its lock and writes it as the run's reservation. A runner
	// with none is held to the size the run joined the queue with.
	Needs map[string]types.RunnerAmounts
}

// QueueAdmit judges one waiting run before the pass takes any lock (pool-queue.md section 7 step 4), so it
// may read the store and ask the substrate. It must not write to the queue. An error leaves that run in
// its place and the pass judges the next. A pass asks every verdict before it promotes any run, so what
// one verdict reads about the runners may answer the pass's later verdicts.
type QueueAdmit func(ctx context.Context, pool types.RunnerPool, e RunQueueEntry) (QueueVerdict, error)

// PromotedRun is a run the pass moved to PENDING, with the queue row it carried.
type PromotedRun struct {
	Run   types.AgentRun
	Entry RunQueueEntry
}

// QueueHeld is a waiting run the pass left in its place and why.
type QueueHeld struct {
	RunID uuid.UUID
	Wait  string
}

// PromoteRunQueue moves waiting runs of one pool to PENDING, oldest first, while the pool has a free slot.
// It judges first, holding no lock: the pool's room and each candidate's verdict are read as they stand.
// Then one transaction takes the pool row (FOR NO KEY UPDATE, the lock an enqueue takes) and the
// deployment cap's advisory lock, always in that order, counts the slot-holders again, and moves the
// admitted runs by a state CAS while there is room. A run the verdict will not admit keeps its place and
// the pass judges the next, so one run that cannot be placed never blocks another's. An error with
// promoted runs is a judging cut short (a page read failed, or its time ran out) after those were
// admitted: they are promoted all the same, and the caller starts them.
func (s PG) PromoteRunQueue(ctx context.Context, pass PromotePass, admit QueueAdmit) ([]PromotedRun, []QueueHeld, error) {
	pool, room, err := s.queueRoom(ctx, pass)
	if err != nil || room <= 0 {
		return nil, nil, err
	}
	// A judging cut short still promotes what it admitted, and returns its error beside them; the next
	// pass reads on.
	admitted, held, jerr := s.judgeQueue(ctx, pass, pool, room, admit)
	if len(admitted) == 0 {
		return nil, held, jerr
	}
	promoted, err := s.promoteAdmitted(ctx, pass, admitted)
	if err != nil {
		return nil, nil, err
	}
	return promoted, held, jerr
}

// queueRoom is how many runs the pool and the deployment could take now, read without a lock: the
// promotion transaction counts again under its locks. A pool that is gone or not on has none; a pool at
// its cap has its waiting runs told so.
func (s PG) queueRoom(ctx context.Context, pass PromotePass) (types.RunnerPool, int, error) {
	pool, err := scanRunnerPool(s.Pool.QueryRow(ctx, `SELECT `+runnerPoolCols+` FROM runner_pools WHERE id = $1`, pass.PoolID))
	if errors.Is(err, ErrNotFound) || (err == nil && pool.State != types.RunnerPoolActive) {
		return pool, 0, nil
	}
	if err != nil {
		return pool, 0, err
	}
	running, err := countPoolSlotHolders(ctx, s.Pool, pool.ID)
	if err != nil {
		return pool, 0, err
	}
	room := 1 << 30
	if pool.Limits != nil && pool.Limits.MaxConcurrentRuns != nil {
		room = *pool.Limits.MaxConcurrentRuns - running
	}
	if room <= 0 {
		return pool, 0, s.setPoolQueueWait(ctx, pool.ID, pass.AtCapacityDetail)
	}
	if pass.DeploymentCap > 0 {
		active, err := s.CountNonTerminalRuns(ctx, uuid.Nil)
		if err != nil {
			return pool, 0, err
		}
		room = min(room, pass.DeploymentCap-active)
	}
	return pool, room, nil
}

// setPoolQueueWait writes detail on every waiting run of poolID whose status_detail says otherwise. It
// takes no pool lock, so it locks the run rows in id order before it writes them: a bulk update locks
// in whatever order its plan visits the rows, and a writer that takes them in id order could then
// hold a row this one wants while it waits for one this one holds.
func (s PG) setPoolQueueWait(ctx context.Context, poolID uuid.UUID, detail string) error {
	if detail == "" {
		return nil
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET status_detail = $2
		WHERE id IN (SELECT id FROM agent_runs
			WHERE state = $3 AND status_detail <> $2 AND id IN (SELECT run_id FROM run_queue WHERE pool_id = $1)
			ORDER BY id FOR NO KEY UPDATE)`,
		poolID, detail, string(types.RunQueued)); err != nil {
		return fmt.Errorf("store: set pool queue wait: %w", err)
	}
	return nil
}

// judgeQueue reads the pool's waiting runs oldest first, a page at a time, and asks the verdict of each
// until room runs are admitted, the queue ends, a verdict stops the pass, or half the pass's deadline is
// spent (the rest is the promotion's). Each verdict gets at most half of the judging time that is left, so
// one that hangs still leaves time for the runs behind it: its run is held, and the pass goes on and
// returns the timeout as its error at the end. Once a run is held for a reason of its owner's (Owner), the later
// runs with its hold key are passed over this time, so neither a long run of one person's held heads nor a
// fixed scan window keeps a run further back from being judged. A run admitted with runners but no size
// for them (a launch queued before its unbound size was recorded) was judged at no size: the promotion
// holds it to the size it joined with and may refuse it, so it does not count against room and the runs
// behind it are still judged. A read that fails, or a deadline spent, part way still returns the runs
// already admitted, with the error, and PromoteRunQueue promotes them.
func (s PG) judgeQueue(ctx context.Context, pass PromotePass, pool types.RunnerPool, room int, admit QueueAdmit) ([]admittedRun, []QueueHeld, error) {
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Now().Add(time.Until(dl)/2))
		defer cancel()
	}
	holdKey := pass.HoldKey
	if holdKey == nil {
		holdKey = func(e RunQueueEntry) string { return e.Owner }
	}
	var admitted []admittedRun
	var held []QueueHeld
	busy := map[string]bool{}
	counted := 0
	var cut error // the first verdict that ran out of time
	var after *RunQueueEntry
	for {
		page, err := s.queuePage(ctx, pool.ID, after, pass.ScanLimit)
		if err != nil {
			return admitted, held, err
		}
		for i := range page {
			e := page[i]
			if busy[holdKey(e)] {
				continue
			}
			if err := ctx.Err(); err != nil {
				if cut == nil {
					cut = fmt.Errorf("store: judge the queue: %w", err)
				}
				return admitted, held, cut
			}
			v, expired, err := judgeOne(ctx, pool, e, admit)
			if expired && cut == nil {
				cut = fmt.Errorf("store: judge waiting run %s: %w", e.RunID, context.DeadlineExceeded)
			}
			switch {
			case err != nil || (expired && !v.Admit):
				held = append(held, QueueHeld{RunID: e.RunID})
			case v.Stop:
				return admitted, held, cut
			case v.Admit:
				admitted = append(admitted, admittedRun{entry: e, runners: v.Runners, remotes: v.Remotes, needs: v.Needs})
				if len(v.Needs) > 0 || len(v.Runners)+len(v.Remotes) == 0 {
					counted++
				}
				if counted >= room {
					return admitted, held, cut
				}
			default:
				held = append(held, QueueHeld{RunID: e.RunID, Wait: v.Wait})
				busy[holdKey(e)] = v.Owner
			}
		}
		if pass.ScanLimit <= 0 || len(page) < pass.ScanLimit {
			return admitted, held, cut
		}
		after = &page[len(page)-1]
	}
}

// judgeOne asks one verdict in at most half of the time ctx has left. expired is a verdict that ran out of
// that time: its Wait, Stop or Owner may come from a read that was cut off, so it says nothing about the run,
// its owner or the host. An Admit stands, as for any quota the verdict could not read: the start does not
// ask the quota again, and the cluster's own admission decides.
func judgeOne(ctx context.Context, pool types.RunnerPool, e RunQueueEntry, admit QueueAdmit) (v QueueVerdict, expired bool, err error) {
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Now().Add(time.Until(dl)/2))
		defer cancel()
	}
	v, err = admit(ctx, pool, e)
	return v, ctx.Err() != nil, err
}

// admittedRun is a waiting run the verdict admitted and the runners it may be bound to.
type admittedRun struct {
	entry   RunQueueEntry
	runners []uuid.UUID
	remotes []string
	needs   map[string]types.RunnerAmounts
}

// keys are its runners' keys, self-hosted first.
func (a admittedRun) keys() []string {
	out := make([]string, 0, len(a.runners)+len(a.remotes))
	for _, id := range a.runners {
		out = append(out, id.String())
	}
	return append(out, a.remotes...)
}

// queuePage is one page of the pool's queue rows in line order (runQueueLine, then run_id), after the
// given row (nil: from the head). A scheduled run whose start time is still ahead is not in the page:
// nothing judges or promotes it before then, and neither is a run whose text an erasure blanked while it
// waits (tasks_erased_at): it waits for its cancel (RunsOwingErasure). It takes no lock: whether a
// run is still QUEUED and unmarked is the promotion CAS's to say.
func (s PG) queuePage(ctx context.Context, poolID uuid.UUID, after *RunQueueEntry, limit int) ([]RunQueueEntry, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	q, args := `SELECT `+runQueueCols+` FROM run_queue WHERE pool_id = $1 AND (start_at IS NULL OR start_at <= $3)
		AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.id = run_queue.run_id AND r.tasks_erased_at IS NOT NULL)`, []any{poolID, limit, s.now()}
	if after != nil {
		q += ` AND (` + runQueueLine + `, run_id) > ($4, $5)`
		args = append(args, after.lineAt(), after.RunID)
	}
	q += ` ORDER BY ` + runQueueLine + `, run_id LIMIT $2`
	return collect(ctx, s.Pool, "list", "promotable runs", q, args, func(row pgx.Row) (RunQueueEntry, error) { return scanRunQueueEntry(row) })
}

// promoteAdmitted is the pass's one transaction: the pool row, then the deployment cap's advisory lock,
// then the admitted runs' runners, what their slot-holders reserve summed again, and each admitted run
// moved by the promotion CAS while there is room, bound to a runner of its own that fits what it
// reserves. A run none of whose runners has room keeps its place. Nothing here waits on the substrate
// or judges a run.
func (s PG) promoteAdmitted(ctx context.Context, pass PromotePass, admitted []admittedRun) ([]PromotedRun, error) {
	var promoted []PromotedRun
	err := s.inTx(ctx, func(q Querier) error {
		promoted = nil
		pool, err := scanRunnerPool(q.QueryRow(ctx, `SELECT `+runnerPoolCols+` FROM runner_pools WHERE id = $1 FOR NO KEY UPDATE`, pass.PoolID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if pool.State != types.RunnerPoolActive {
			return nil
		}
		deployment := 0
		if pass.DeploymentCap > 0 {
			if deployment, err = lockAndCountActiveRuns(ctx, q, uuid.Nil); err != nil {
				return err
			}
		}
		running, err := countPoolSlotHolders(ctx, q, pool.ID)
		if err != nil {
			return err
		}
		var keys []string
		var ids []uuid.UUID
		for _, a := range admitted {
			keys = append(keys, a.keys()...)
			ids = append(ids, a.entry.RunID)
		}
		rooms, err := lockRunnerRooms(ctx, q, keys, uuid.Nil)
		if err != nil {
			return err
		}
		needs, err := reservedOf(ctx, q, ids)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, a := range admitted {
			e := a.entry
			if runnerpool.AtCapacity(pool, running) != nil || (pass.DeploymentCap > 0 && deployment >= pass.DeploymentCap) {
				break
			}
			// A run past its wait is the expiry sweep's to end, never to start.
			if !e.DeadlineAt.After(now) {
				continue
			}
			// The run's size on each runner is the one it would start with there (the verdict's); a runner
			// the verdict sized none for is held to the size the run joined the queue with.
			needOn := func(key string) types.RunnerAmounts {
				if n, ok := a.needs[key]; ok {
					return n
				}
				return needs[e.RunID]
			}
			bind, remote, key, sized, fits := queuedRunPlace(a, rooms, needOn)
			if !fits {
				continue
			}
			run, ok, err := promoteQueuedRun(ctx, q, e.RunID, pass.WatcherOwner, bind, remote, sized)
			if err != nil {
				return err
			}
			if !ok {
				// The run left QUEUED some other way and left its row behind; a row exists only while its
				// run is QUEUED, so put that right instead of judging it again every pass. A run still QUEUED
				// the CAS refused for its erasure mark keeps its row.
				if _, err := q.Exec(ctx, `DELETE FROM run_queue WHERE run_id = $1
					AND NOT EXISTS (SELECT 1 FROM agent_runs WHERE id = $1 AND state = $2)`, e.RunID, string(types.RunQueued)); err != nil {
					return fmt.Errorf("store: drop orphan queue row: %w", err)
				}
				continue
			}
			promoted = append(promoted, PromotedRun{Run: run, Entry: e})
			running++
			deployment++
			if key != "" {
				room := rooms[key]
				room.take(needOn(key))
				rooms[key] = room
			}
		}
		return nil
	})
	return promoted, err
}

// queuedRunPlace is the runner an admitted run is bound to: none when it names no runner, else the
// roomiest of its runners (a self-hosted one as bind, a remote-hosted one as remote) with the size the
// verdict gave it there. fits is false when it names runners and none has room.
func queuedRunPlace(a admittedRun, rooms map[string]runnerRoom, needOn func(string) types.RunnerAmounts) (bind *uuid.UUID, remote, key string, sized *types.RunnerAmounts, fits bool) {
	if len(a.runners)+len(a.remotes) == 0 {
		return nil, "", "", nil, true
	}
	if key = roomiest(a.keys(), rooms, needOn); key == "" {
		return nil, "", "", nil, false
	}
	if n, ok := a.needs[key]; ok {
		sized = &n
	}
	if id, err := uuid.Parse(key); err == nil {
		bind = &id
	} else {
		remote = key
	}
	return bind, remote, key, sized, true
}

// roomiest is the runner of keys, drained ones passed over, that fits the run at the size it reserves there
// (need) with the most runs left, the first of them on a tie, a self-hosted runner before any remote-hosted
// one, "" when none fits: a pass spreads its runs over the runners rather than filling the first.
func roomiest(keys []string, rooms map[string]runnerRoom, need func(key string) types.RunnerAmounts) string {
	best := ""
	for _, remote := range []bool{false, true} {
		for _, k := range keys {
			if _, err := uuid.Parse(k); (err != nil) != remote {
				continue
			}
			room := rooms[k]
			if room.drained {
				continue // a drained runner takes no promotion; the run waits for another
			}
			if room.fits(need(k)) && (best == "" || room.runsLeft() > rooms[best].runsLeft()) {
				best = k
			}
		}
		if best != "" {
			return best
		}
	}
	return ""
}

// reservedOf is what each of ids reserves on the runner it will hold a sandbox on.
func reservedOf(ctx context.Context, q Querier, ids []uuid.UUID) (map[uuid.UUID]types.RunnerAmounts, error) {
	type row struct {
		id   uuid.UUID
		need types.RunnerAmounts
	}
	rows, err := collect(ctx, q, "read", "run reservations", `SELECT id, `+runReservedCols+` FROM agent_runs WHERE id = ANY($1)`,
		[]any{ids}, func(r pgx.Row) (row, error) {
			var x row
			err := r.Scan(&x.id, &x.need.CPUMillis, &x.need.MemoryMiB, &x.need.DiskMiB)
			return x, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]types.RunnerAmounts, len(rows))
	for _, x := range rows {
		out[x.id] = x.need
	}
	return out, nil
}

// promoteQueuedRun is the promotion CAS: QUEUED to PENDING, admitted_at and the watcher lease stamped,
// the runner it now holds a place on written when runner or remote is set (and the other kind's cleared, so
// the run is counted on that one runner alone), and both cleared when the promotion bound it to none: the
// runner its create placed it on while it queued is a preference, not a place the promotion took, so its
// start never holds it as its own (a drained runner's exemption, StartQueuedRun). Its reservation is set
// to the size it was admitted at there (sized) when the promotion sized it, and the run_queue row deleted
// in the same statement, the run row before its queue row as every exit from the queue takes them. ok is false
// when another exit won first, or an erasure marked the run (tasks_erased_at) since the pass read it.
func promoteQueuedRun(ctx context.Context, q Querier, id uuid.UUID, owner string, runner *uuid.UUID, remote string, sized *types.RunnerAmounts) (types.AgentRun, bool, error) {
	var cpu, mem, disk *int64
	if sized != nil {
		cpu, mem, disk = &sized.CPUMillis, &sized.MemoryMiB, &sized.DiskMiB
	}
	run, err := scanRun(q.QueryRow(ctx, `
		WITH moved AS (
			UPDATE agent_runs SET state=$2, updated_at=now(), admitted_at=now(), watcher_owner=$3, watcher_heartbeat=now(),
				runner_id=$5::uuid, runner_pool_executor=$6,
				reserved_cpu_millis=COALESCE($7, reserved_cpu_millis), reserved_memory_mib=COALESCE($8, reserved_memory_mib),
				reserved_disk_mib=COALESCE($9, reserved_disk_mib)
			WHERE id=$1 AND state=$4 AND tasks_erased_at IS NULL RETURNING `+runCols+`),
		gone AS (DELETE FROM run_queue WHERE run_id IN (SELECT id FROM moved) RETURNING run_id)
		SELECT `+runCols+` FROM moved`,
		id, string(types.RunPending), owner, string(types.RunQueued), runner, remote, cpu, mem, disk))
	if errors.Is(err, ErrNotFound) {
		return types.AgentRun{}, false, nil
	}
	if err != nil {
		return types.AgentRun{}, false, fmt.Errorf("store: promote queued run: %w", err)
	}
	return run, true, nil
}

// ExpiredQueueEntries are the waiting runs whose deadline is at or before now, oldest deadline first.
func (s PG) ExpiredQueueEntries(ctx context.Context, now time.Time, limit int) ([]RunQueueEntry, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	return collect(ctx, s.Pool, "list", "expired run queue entries",
		`SELECT `+runQueueCols+` FROM run_queue WHERE deadline_at <= $1 ORDER BY deadline_at, run_id LIMIT $2`,
		[]any{now, limit}, func(row pgx.Row) (RunQueueEntry, error) { return scanRunQueueEntry(row) })
}

// DueScheduledQueueEntries are the waiting runs booked to start at or before now, earliest start first.
func (s PG) DueScheduledQueueEntries(ctx context.Context, now time.Time, limit int) ([]RunQueueEntry, error) {
	return collect(ctx, s.Pool, "list", "due scheduled run queue entries",
		`SELECT `+runQueueCols+` FROM run_queue WHERE start_at <= $1 ORDER BY start_at, run_id LIMIT $2`,
		[]any{now, limit}, func(row pgx.Row) (RunQueueEntry, error) { return scanRunQueueEntry(row) })
}

// QueuePoolIDs are the pools that have waiting runs: the sweep's and a kick's work list.
func (s PG) QueuePoolIDs(ctx context.Context) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "list", "pools with waiting runs",
		`SELECT DISTINCT pool_id FROM run_queue ORDER BY pool_id`, nil,
		func(row pgx.Row) (uuid.UUID, error) {
			var id uuid.UUID
			err := row.Scan(&id)
			return id, err
		})
}

// QueueOwnerEntries are the waiting runs of one owner, the leaver purge's and an erasure's work list.
func (s PG) QueueOwnerEntries(ctx context.Context, owner string) ([]RunQueueEntry, error) {
	return collect(ctx, s.Pool, "list", "run queue entries of an owner",
		`SELECT `+runQueueCols+` FROM run_queue WHERE owner = $1 ORDER BY queued_at, run_id`,
		[]any{owner}, func(row pgx.Row) (RunQueueEntry, error) { return scanRunQueueEntry(row) })
}

// QueueEntriesOfRevokedRunners are the waiting runs whose launch names a runner (its request's
// runner_id) that is revoked, oldest first: no promotion can ever place them.
func (s PG) QueueEntriesOfRevokedRunners(ctx context.Context, limit int) ([]RunQueueEntry, error) {
	return collect(ctx, s.Pool, "list", "run queue entries of revoked runners",
		`SELECT `+runQueueCols+` FROM run_queue
		  WHERE lower(launch->'request'->>'runner_id') IN (SELECT id::text FROM runners WHERE state = 'revoked')
		    AND EXISTS (SELECT 1 FROM agent_runs r WHERE r.id = run_queue.run_id AND r.state = 'QUEUED')
		  ORDER BY queued_at, run_id LIMIT $1`,
		[]any{limit}, func(row pgx.Row) (RunQueueEntry, error) { return scanRunQueueEntry(row) })
}

// GetRunQueueEntry is one waiting run's queue row, or ErrNotFound once the run has left the queue.
func (s PG) GetRunQueueEntry(ctx context.Context, id uuid.UUID) (RunQueueEntry, error) {
	e, err := scanRunQueueEntry(s.Pool.QueryRow(ctx, `SELECT `+runQueueCols+` FROM run_queue WHERE run_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return RunQueueEntry{}, ErrNotFound
	}
	return e, err
}

// QueueDepth is the number of waiting runs per pool that has any.
func (s PG) QueueDepth(ctx context.Context) (map[uuid.UUID]int, error) {
	return s.poolCounts(ctx, `SELECT pool_id, count(*) FROM run_queue GROUP BY pool_id`)
}

// PoolSlotsUsed is the number of slot-holding runs per pool that has any, the count promotion judges
// a pool's cap by.
func (s PG) PoolSlotsUsed(ctx context.Context) (map[uuid.UUID]int, error) {
	return s.poolCounts(ctx, `SELECT runner_pool_id, count(*) FROM agent_runs
		WHERE runner_pool_id IS NOT NULL AND state = ANY($1) AND `+HoldsSandboxSQL+` GROUP BY runner_pool_id`, slotHoldingStateNames())
}

func (s PG) poolCounts(ctx context.Context, q string, args ...any) (map[uuid.UUID]int, error) {
	rows, err := s.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: count by pool: %w", err)
	}
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("store: count by pool: %w", err)
		}
		out[id] = n
	}
	return out, rows.Err()
}

// StalePromotedRuns are the runs that were promoted out of the queue, are still PENDING with no
// sandbox, and whose start has not touched its lease for staleAfter: the process that promoted them
// is gone. Only promotion writes admitted_at, so a plain run in its image build, whose heartbeat is
// its insert time, is never listed.
func (s PG) StalePromotedRuns(ctx context.Context, staleAfter time.Duration) ([]types.AgentRun, error) {
	if staleAfter < 0 {
		staleAfter = 0
	}
	return collect(ctx, s.Pool, "list", "stale promoted runs",
		`SELECT `+runCols+` FROM agent_runs
		 WHERE state = $1 AND admitted_at IS NOT NULL AND sandbox_ref = '' AND lost_at IS NULL
		   AND watcher_heartbeat < now() - $2::interval
		 ORDER BY admitted_at`,
		[]any{string(types.RunPending), staleAfter.String()}, scanRun)
}

// FailStalePromotedRun moves run id from PENDING to FAILED only while it is still what StalePromotedRuns
// lists: promoted (admitted_at set), with no sandbox and no lost mark, and its start's lease still older
// than staleAfter by the database's clock at this statement. A start whose heartbeat landed after the list
// keeps its run: the answer is false, as it is for a run another writer already moved. The columns written
// are UpdateRunStateIf's for a terminal move.
func (s PG) FailStalePromotedRun(ctx context.Context, id uuid.UUID, staleAfter time.Duration) (bool, error) {
	if staleAfter < 0 {
		staleAfter = 0
	}
	tag, err := s.Pool.Exec(ctx,
		`UPDATE agent_runs SET state = $1, updated_at = now(), ended_at = COALESCE(ended_at, now())
		 WHERE id = $2 AND state = $3 AND admitted_at IS NOT NULL AND sandbox_ref = '' AND lost_at IS NULL
		   AND watcher_heartbeat < now() - $4::interval`,
		string(types.RunFailed), id, string(types.RunPending), staleAfter.String())
	if err != nil {
		return false, fmt.Errorf("store: fail a stale promoted run: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// QueueStart is the columns the start of a promoted run writes: everything a QUEUED run left empty
// (the identity, the end and its cap, the governance capture) and the placement the start settled.
type QueueStart struct {
	SPIFFEID string
	// TokenJTI is the id of the token the start minted. The start stamps it with token_renewed_at=now(),
	// so a run that waited in the queue does not start with the stamp of its enqueue.
	TokenJTI         string
	ConfinementClass types.ConfinementClass
	ModelProviderID  string
	AutonomyLevel    types.AutonomyLevel
	InnerWalls       *types.HarnessInnerWalls
	EndsAt           *time.Time
	WaitBudgetSec    int
	RunLimits        types.RunLimits
	UnitID           *uuid.UUID
	RestrictionIDs   []uuid.UUID
	// LaunchGoverned is whether the start's ceiling was governed (types.AgentRun.LaunchGoverned); nil keeps the
	// stored one.
	LaunchGoverned    *bool
	LifetimeCapAt     *time.Time
	LifetimeCapSource types.LimitSource
	Placement         types.Placement
	PlacementFilled   bool
	RunnerID          *uuid.UUID
	// RunnerFallbacks are the run's other runners, in order: when RunnerID has no room under its lock the
	// start takes the first of these that has, so a run is never ended for one full runner while another
	// can take it.
	RunnerFallbacks    []uuid.UUID
	EvidenceSource     types.RunEvidenceSource
	RunnerPoolExecutor string
	// RemoteFallbacks are the run's other remote-hosted runners, RunnerFallbacks' counterpart.
	RemoteFallbacks []string
	// Reserved is what the run holds on its runner as it starts: the start folds the run afresh, so
	// this is the size it starts with, never the one it joined the queue with.
	Reserved types.RunnerAmounts
	// ImageInput is the image the start's fold held to the digest rule (types.AgentRun.ImageInput), so a
	// revive re-checks what started, not what joined the queue; nil keeps the stored one.
	ImageInput *string
	// ImageAdmission is the image admission verdict the start's fold reached (types.AgentRun.ImageAdmission),
	// written as it is: nil clears the create's, since the start is what dispatches.
	ImageAdmission *types.ImageAdmissionVerdict
	// WallPreset is the frozen copy of the wall preset the start's fold took, nil for none.
	WallPreset *types.WallPresetOnRun
	// Binding, set for a custom resource's run, is the namespace binding its launch was authorised under:
	// the start holds only while that binding exists (ErrWorkloadBindingGone).
	Binding *uuid.UUID
	// Containers are the run's extras with the start's image admission verdicts (types.AgentRun.Containers),
	// written over the create's; nil leaves the stored row.
	Containers []types.RunExtraContainer
}

// ErrRunTasksErased is StartQueuedRun's answer for a promoted run, not yet started, that its owner's
// run_tasks erasure marked (tasks_erased_at): the start holds the queue row's copy taken before that
// erasure, task text included, so nothing is written and the start ends the run instead.
var ErrRunTasksErased = errors.New("store: the run's tasks were erased")

// StartQueuedRun writes the start's columns on a run that was promoted (PENDING, admitted_at set) and
// has not been dispatched, and returns the row. ok is false when the run is no longer in that state,
// so a kill that won leaves nothing written; a run still in it that the erasure marked answers
// ErrRunTasksErased. A run bound to a runner of either kind is held to that
// runner's limits at the size it starts with (Reserved, written to the row in the same statement), the
// run itself not counted, under the runner rows' locks: RunnerID when it has room (the promotion found
// it room there), else the first of RunnerFallbacks that has, else RunnerAtCapacityError; a
// remote-hosted run, RunnerPoolExecutor and then RemoteFallbacks, alike. With st.Binding set the
// transaction first locks that binding row FOR KEY SHARE: a delete that committed first refuses the start
// (ErrWorkloadBindingGone, nothing written), and a later one waits for the start to commit.
func (s PG) StartQueuedRun(ctx context.Context, id uuid.UUID, st QueueStart) (run types.AgentRun, ok bool, err error) {
	limits, err := json.Marshal(st.RunLimits)
	if err != nil {
		return types.AgentRun{}, false, fmt.Errorf("store: marshal run limits: %w", err)
	}
	err = s.inTx(ctx, func(q Querier) error {
		if st.Binding != nil {
			if err := lockWorkloadBinding(ctx, q, *st.Binding); err != nil {
				return err
			}
		}
		switch {
		case st.RunnerID != nil:
			keys := []string{st.RunnerID.String()}
			for _, f := range st.RunnerFallbacks {
				keys = append(keys, f.String())
			}
			// The runner the promotion bound the run to holds its place, taken before any drain since; a
			// drained fallback is a new sandbox there and is passed over.
			var held *uuid.UUID
			if err := q.QueryRow(ctx, `SELECT runner_id FROM agent_runs WHERE id = $1`, id).Scan(&held); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("store: read promoted runner: %w", err)
			}
			heldKey := ""
			if held != nil {
				heldKey = held.String()
			}
			chosen, err := admitOnFirstRunner(ctx, q, keys, st.Reserved, id, heldKey)
			if err != nil {
				return err
			}
			bound := uuid.MustParse(chosen)
			st.RunnerID = &bound
		case st.RunnerPoolExecutor != "":
			chosen, err := admitOnFirstRunner(ctx, q, append([]string{st.RunnerPoolExecutor}, st.RemoteFallbacks...), st.Reserved, id, "")
			if err != nil {
				return err
			}
			st.RunnerPoolExecutor = chosen
		}
		run, ok, err = startQueuedRun(ctx, q, id, st, limits)
		return err
	})
	return run, ok && err == nil, err
}

func startQueuedRun(ctx context.Context, q Querier, id uuid.UUID, st QueueStart, limits []byte) (types.AgentRun, bool, error) {
	walls, err := innerWallsJSON(st.InnerWalls)
	if err != nil {
		return types.AgentRun{}, false, err
	}
	wallPreset, err := wallPresetJSON(st.WallPreset)
	if err != nil {
		return types.AgentRun{}, false, err
	}
	imageAdmission, err := imageAdmissionJSON(st.ImageAdmission)
	if err != nil {
		return types.AgentRun{}, false, err
	}
	run, err := scanRun(q.QueryRow(ctx, `
		UPDATE agent_runs SET spiffe_id=$2, confinement_class=$3, model_provider_id=$4, autonomy_level=$5, ends_at=$6,
			wait_budget_sec=$7, run_limits=$8, unit_id=$9, lifetime_cap_at=$10, lifetime_cap_source=$11,
			placement=$12, placement_filled=$13, runner_id=$14, evidence_source=$15, runner_pool_executor=$16, updated_at=now(),
			reserved_cpu_millis=$18, reserved_memory_mib=$19, reserved_disk_mib=$20, inner_walls=$21, restriction_ids=$22,
			image_input=COALESCE($23, image_input), wall_preset=$24, image_admission=$25,
			token_renewed_at=now(), token_jti=NULLIF($26, ''), token_prev_jti=NULL, launch_governed=COALESCE($27, launch_governed)
		WHERE id=$1 AND state=$17 AND admitted_at IS NOT NULL AND sandbox_ref = '' AND tasks_erased_at IS NULL
		RETURNING `+runCols,
		id, st.SPIFFEID, string(st.ConfinementClass), st.ModelProviderID, string(st.AutonomyLevel), st.EndsAt,
		st.WaitBudgetSec, limits, st.UnitID, st.LifetimeCapAt, string(st.LifetimeCapSource),
		string(st.Placement), st.PlacementFilled, st.RunnerID, string(st.EvidenceSource), st.RunnerPoolExecutor,
		string(types.RunPending), st.Reserved.CPUMillis, st.Reserved.MemoryMiB, st.Reserved.DiskMiB, walls, restrictionIDsParam(st.RestrictionIDs),
		st.ImageInput, wallPreset, imageAdmission, st.TokenJTI, st.LaunchGoverned))
	if errors.Is(err, ErrNotFound) {
		// Nothing matched: a kill or another end moved the run, or the erasure marked it.
		var marked bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_runs WHERE id=$1 AND state=$2
			AND admitted_at IS NOT NULL AND sandbox_ref = '' AND tasks_erased_at IS NOT NULL)`,
			id, string(types.RunPending)).Scan(&marked); err != nil {
			return types.AgentRun{}, false, fmt.Errorf("store: start queued run: read the erasure mark: %w", err)
		}
		if marked {
			return types.AgentRun{}, false, ErrRunTasksErased
		}
		return types.AgentRun{}, false, nil
	}
	if err != nil {
		return types.AgentRun{}, false, fmt.Errorf("store: start queued run: %w", err)
	}
	if st.Containers != nil {
		doc, err := json.Marshal(st.Containers)
		if err != nil {
			return types.AgentRun{}, false, fmt.Errorf("store: start queued run: containers: %w", err)
		}
		tag, err := q.Exec(ctx, `UPDATE run_containers SET containers = $2 WHERE run_id = $1`, id, doc)
		if err != nil {
			return types.AgentRun{}, false, fmt.Errorf("store: start queued run: containers: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return types.AgentRun{}, false, fmt.Errorf("store: start queued run: containers: %d stored rows, want 1", tag.RowsAffected())
		}
		run.Containers = st.Containers
	}
	return run, true, nil
}

// SetPromotedStatusDetail writes the status_detail of a promoted run that has not been dispatched,
// so the reason a start refused it lands before the FAILED transition and a reader never sees a
// failed queue run without its token. It is a no-op once the run has left PENDING.
func (s PG) SetPromotedStatusDetail(ctx context.Context, id uuid.UUID, detail string) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET status_detail=$2 WHERE id=$1 AND state=$3 AND admitted_at IS NOT NULL`,
		id, detail, string(types.RunPending)); err != nil {
		return fmt.Errorf("store: set promoted status detail: %w", err)
	}
	return nil
}

// RequeuePromotedRun puts a promoted run whose start has not dispatched back in its pool's queue, with
// the queue row it was promoted with (e: its owner, authority snapshot, launch, deadline and start time,
// unchanged) and detail as its status_detail. Guarded: only a run still PENDING with admitted_at set and
// no sandbox moves, so a kill or another end that moved it first keeps its outcome, and a kill after it
// meets a QUEUED run. Its binding and size stay the promotion's; the next promotion sets them again.
// It takes the pool row first (FOR NO KEY UPDATE, the lock an enqueue takes), so it is ordered against a
// pool delete: ErrNotFound when the pool was deleted (or is gone) and nothing is written, since the
// delete ended every run it found waiting and a row put back now would wait in a pool no promotion
// serves. A disabled pool takes the run back.
// A run the person's run_tasks erasure marked (tasks_erased_at) never moves: e is the copy taken before
// that erasure, task text included, and putting it back would restore what was erased.
// false means the run had moved or was marked.
func (s PG) RequeuePromotedRun(ctx context.Context, e RunQueueEntry, detail string) (bool, error) {
	var moved int
	err := s.inTx(ctx, func(q Querier) error {
		var state string
		switch err := q.QueryRow(ctx, `SELECT state FROM runner_pools WHERE id = $1 FOR NO KEY UPDATE`, e.PoolID).Scan(&state); {
		case errors.Is(err, pgx.ErrNoRows) || (err == nil && state == string(types.RunnerPoolDeleted)):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("store: lock the requeue's pool: %w", err)
		}
		return q.QueryRow(ctx, `
		WITH moved AS (
			UPDATE agent_runs SET state=$2, updated_at=now(), admitted_at=NULL, status_detail=$3
			WHERE id=$1 AND state=$4 AND admitted_at IS NOT NULL AND sandbox_ref = '' AND tasks_erased_at IS NULL RETURNING id),
		back AS (
			INSERT INTO run_queue (`+runQueueCols+`)
			SELECT id, $5::uuid, $6::text, $7::timestamptz, $8::timestamptz, $9::jsonb, $10::jsonb, $11::jsonb, $12::timestamptz
			FROM moved RETURNING run_id)
		SELECT count(*) FROM back`,
			e.RunID, string(types.RunQueued), detail, string(types.RunPending), e.PoolID, e.Owner, e.QueuedAt, e.DeadlineAt,
			jsonOrEmpty(e.PolicyRef), jsonOrEmpty(e.Authority), jsonOrEmpty(e.Launch), e.StartAt).Scan(&moved)
	})
	switch {
	case errors.Is(err, ErrNotFound):
		return false, ErrNotFound
	case err != nil:
		return false, fmt.Errorf("store: requeue promoted run: %w", err)
	}
	return moved > 0, nil
}

// SetQueueWait records why a waiting run keeps its place: its "queue: <token>" status_detail, written
// only when it differs from what the run carries and only while the run is still QUEUED.
func (s PG) SetQueueWait(ctx context.Context, id uuid.UUID, detail string) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET status_detail=$2 WHERE id=$1 AND state=$3 AND status_detail <> $2`,
		id, detail, string(types.RunQueued)); err != nil {
		return fmt.Errorf("store: set queue wait: %w", err)
	}
	return nil
}

// SetHeldQueueWaits records, in one transaction, why each run a pass held keeps its place (details: run
// id to its "queue: <token>" status_detail), unless the pool is at its cap by now. A full pool outranks
// every other reason: a pass judges with no lock, so by the time it writes, a launch or a concurrent pass
// may have filled the pool and written runner_pool_at_capacity, and a held reason written after it would
// bring back a reason the pool's own cap has already replaced. Reading the pool under FOR SHARE keeps
// the writers that fill a capped pool (promotion and revive, both FOR NO KEY UPDATE on the pool row) from
// filling it between the count and the writes. Two passes on one pool hold FOR SHARE together, so the run
// rows are written in id order, as every multi-row lock in this package is: two passes then queue on the
// lowest id instead of each holding a row the other wants.
func (s PG) SetHeldQueueWaits(ctx context.Context, poolID uuid.UUID, details map[uuid.UUID]string) error {
	if len(details) == 0 {
		return nil
	}
	return s.inTx(ctx, func(q Querier) error {
		pool, err := scanRunnerPool(q.QueryRow(ctx, `SELECT `+runnerPoolCols+` FROM runner_pools WHERE id = $1 FOR SHARE`, poolID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		running, err := countPoolSlotHolders(ctx, q, poolID)
		if err != nil {
			return err
		}
		if runnerpool.AtCapacity(pool, running) != nil {
			return nil
		}
		ids := slices.SortedFunc(maps.Keys(details), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		for _, id := range ids {
			detail := details[id]
			if _, err := q.Exec(ctx, `UPDATE agent_runs SET status_detail=$2 WHERE id=$1 AND state=$3 AND status_detail <> $2`,
				id, detail, string(types.RunQueued)); err != nil {
				return fmt.Errorf("store: set held queue wait: %w", err)
			}
		}
		return nil
	})
}

// ExitQueuedRun moves a QUEUED run to a terminal state through LeaveRunQueueIn and, in the same
// statement, writes the reason the queue ended it: status_detail ("queue: <token>") and the sentence
// for failure_hint. false means another exit won first.
func (s PG) ExitQueuedRun(ctx context.Context, id uuid.UUID, to types.RunState, detail, hint string) (bool, error) {
	return LeaveRunQueueIn(ctx, s.Pool, id, to, QueueExit{Detail: detail, Hint: hint})
}

// cancelPoolQueue ends every run waiting for poolID as KILLED with the removal reason, deleting the
// queue rows with them, inside the caller's transaction, and returns each run with the time it queued and the
// time this statement ended it. The pool delete runs it under the pool row's lock, so no enqueue can add a
// run behind it.
func cancelPoolQueue(ctx context.Context, q Querier, poolID uuid.UUID, detail, hint string) ([]CancelledRun, error) {
	rows, err := q.Query(ctx, `
		WITH moved AS (
			UPDATE agent_runs a SET state=$2, updated_at=now(), ended_at=now(), status_detail=$3, failure_hint=$4
			FROM run_queue rq WHERE rq.pool_id=$1 AND a.id=rq.run_id AND a.state=$5 RETURNING a.id, rq.queued_at, a.ended_at),
		gone AS (DELETE FROM run_queue WHERE pool_id=$1 RETURNING run_id),
		held AS (`+keptDriveHoldSQL+`)
		SELECT id, queued_at, ended_at FROM moved`,
		poolID, string(types.RunKilled), detail, hint, string(types.RunQueued))
	if err != nil {
		return nil, fmt.Errorf("store: cancel pool queue: %w", err)
	}
	defer rows.Close()
	var cancelled []CancelledRun
	for rows.Next() {
		var c CancelledRun
		if err := rows.Scan(&c.ID, &c.QueuedAt, &c.EndedAt); err != nil {
			return nil, fmt.Errorf("store: cancel pool queue: %w", err)
		}
		cancelled = append(cancelled, c)
	}
	return cancelled, rows.Err()
}
