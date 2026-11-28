// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package store provides typed CRUD over the Wardyn schema using pgx/v5.
// Callers supply contexts with deadlines. InsertAuditEvent stays a free
// function taking the pool explicitly since it predates a Store value in
// the audit.Recorder wiring.
//
// Naming: Create* inserts and returns the hydrated row; Get* fetches by
// primary key (ErrNotFound when absent); List* returns a slice, empty never
// nil; Update*/Decide* are point mutations with explicit optimistic guards.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// Ping proves the pool can actually reach Postgres (a live query round-trip,
// not just a constructed pool).
func (s PG) Ping(ctx context.Context) error {
	return s.Pool.Ping(ctx)
}

// AgentRun

// createRunSQL is CreateRun's statement: one placeholder per runInsertCols
// runReservedCols and runInsertOnlyCols column, in order (TestCreateRunBindsEveryInsertColumn).
var createRunSQL = `
		INSERT INTO agent_runs (` + runInsertCols + `, ` + runReservedCols + `, ` + runInsertOnlyCols + `)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,` + runnerPoolFence + `,$44,$45,$46,$47,$48,$49,$50,$51,$52,$53,$54,$55,$56,$57,$58,$59,$60,$61,$62,$63,$64,$65,$66,$67)
		RETURNING ` + runCols

// createPortalRunSQL is createRunSQL for a run that mounts a portal's drive (types.AgentRun.PortalDrives): the
// created_via value is the portal read through its own row, locked FOR SHARE, only while it is not revoked. A revoked
// portal yields NULL, which agent_runs_portal_drive_fence refuses (runInsertErr). One statement, so no revoke can slip
// between the check and the row: a revoke is an UPDATE of that row and waits for the share lock, and an insert that
// waited reads the row again once the revoke has committed. The lock must stay FOR SHARE: FOR KEY SHARE does not
// conflict with that UPDATE. $34 is created_via's own placeholder.
var createPortalRunSQL = strings.Replace(createRunSQL, ",$34,", ",(SELECT id FROM delegates WHERE id = $34 AND revoked_at IS NULL FOR SHARE),", 1)

// runInsertFor is the insert for r: plain, which is createRunSQL, or its portal-fenced form when r mounts a portal's
// drive. Every writer passes createRunSQL itself, so a census of the writers still finds them.
func runInsertFor(r types.AgentRun, plain string) string {
	if r.PortalDrives {
		return createPortalRunSQL
	}
	return plain
}

// runnerPoolFence is the value of the runner_pool_id column in createRunSQL: the pool read through its
// own row, locked FOR SHARE, only when it is still active at the revision the run was admitted against.
// A pool that moved or was switched off since yields NULL, which agent_runs_runner_pool_binding refuses
// against the run's selection (runInsertErr). One statement, so no pool change can slip between the
// admission and the row. $43 and $44 are the pool id and revision columns' own placeholders.
const runnerPoolFence = `(SELECT id FROM runner_pools WHERE id = $43 AND revision = $44 AND state = 'active' FOR SHARE)`

// runInsertErr names a pool-fence failure (ErrRunnerPoolStale, store_runner_pools.go), a portal-fence failure
// (ErrPortalRevoked) and a Windows licence fence failure (windowsInsertErr); any other error passes through unchanged.
func runInsertErr(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23514" {
		switch cn := pe.ConstraintName; {
		case cn == "agent_runs_runner_pool_binding":
			return ErrRunnerPoolStale
		case cn == "agent_runs_portal_drive_fence":
			return ErrPortalRevoked
		case strings.HasPrefix(cn, "windows_"):
			return windowsInsertErr(cn)
		}
	}
	return err
}

// CreateRun inserts a new run and returns the persisted row. A run bound to a runner pool is inserted
// only while that pool is still active at the recorded revision, else ErrRunnerPoolStale. A run that
// carries a LaunchIntent is inserted with it in one transaction (store_launch_intents.go); the returned
// run carries it only when it was kept.
func (s PG) CreateRun(ctx context.Context, r types.AgentRun) (types.AgentRun, error) {
	if holdsRunnerSlot(r) || r.ConcurrentRunLimit > 0 {
		return s.CreateRunUnderCap(ctx, r, 0)
	}
	args, err := s.createRunArgs(r)
	if err != nil {
		return types.AgentRun{}, err
	}
	var out types.AgentRun
	write := func(q queryRower) (e error) {
		keep, e := lockLaunchIntent(ctx, q, r)
		if e != nil {
			return e
		}
		anchor, e := db.CaptureAppClock(ctx, q, s.now)
		if e != nil {
			return e
		}
		if r.UpdatedAt.IsZero() {
			args[2] = anchor.DatabaseAt
		} else {
			args[2] = anchor.Translate(r.UpdatedAt)
		}
		stampRunTimes(anchor, r, args)
		if out, e = scanRun(q.QueryRow(ctx, runInsertFor(r, createRunSQL), args...)); e != nil {
			return e
		}
		if e = bindRunCreateKey(ctx, q, out.ID); e != nil {
			return e
		}
		if e = insertRunContainers(ctx, q, out.ID, r.Containers); e != nil {
			return e
		}
		out.Containers = r.Containers
		if !keep {
			return nil
		}
		out, e = insertLaunchIntent(ctx, q, out, r.LaunchIntent)
		return e
	}
	// A run with an Idempotency-Key or extra containers takes the transaction path too, so the key and the
	// containers bind with the insert.
	if r.LaunchIntent != nil || len(r.Containers) > 0 || hasRunCreateKey(ctx) {
		err = s.createRunWithIntent(ctx, write)
	} else {
		err = s.guarded(ctx, write)
	}
	return out, runInsertErr(err)
}

// ErrRunCapReached is CreateRunUnderCap's refusal: the deployment already holds
// its cap of non-terminal runs.
var ErrRunCapReached = errors.New("store: deployment run cap reached")

// CreateRunUnderCap is CreateRun with a deployment-wide ceiling on non-terminal
// runs (WARDYN_MAX_CONCURRENT_RUNS). The count and the insert share one
// transaction-scoped advisory lock, so two replicas racing at the cap admit
// exactly the cap. limit <= 0 is unlimited and takes no lock. Rows are counted,
// not kept in a counter, so a crashed path cannot drift it. A run bound to a
// runner of either kind is also held to that runner's limits (Runs at once, its
// totals and its per-run limit, what it reserves counted) under its row lock, cap
// or none (RunnerAtCapacityError). A run that carries its creator's ConcurrentRunLimit is counted against it in
// the same transaction, under a lock on the creator (admitCreatorRun), cap or none.
func (s PG) CreateRunUnderCap(ctx context.Context, r types.AgentRun, limit int) (types.AgentRun, error) {
	if limit <= 0 && !holdsRunnerSlot(r) && r.ConcurrentRunLimit <= 0 {
		return s.CreateRun(ctx, r)
	}
	args, err := s.createRunArgs(r)
	if err != nil {
		return types.AgentRun{}, err
	}
	g, guarded := identityGuardFrom(ctx)
	var since int64
	if guarded {
		if since, err = ReadRevocationSeq(ctx, s.Pool); err != nil {
			return types.AgentRun{}, err
		}
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.AgentRun{}, err
	}
	defer db.Rollback(ctx, tx) // a no-op after Commit
	if guarded {
		if err := checkIdentityGuard(ctx, tx, g, since); err != nil {
			return types.AgentRun{}, err
		}
	}
	keep, err := lockLaunchIntent(ctx, tx, r)
	if err != nil {
		return types.AgentRun{}, err
	}
	// The creator's lock comes before every other: only an insert takes it, so no writer holding a later lock
	// waits for it.
	if r.ConcurrentRunLimit > 0 {
		if err := admitCreatorRun(ctx, tx, r.CreatedBy, r.ConcurrentRunLimit); err != nil {
			return types.AgentRun{}, err
		}
	}
	// Every writer that adds a slot-holder takes the pool row, then the deployment cap's advisory lock,
	// then runner rows: the insert's pool fence would take the pool row FOR SHARE after the advisory lock,
	// the other way round from a promotion or a revive, so it is taken here first. (The launch intent's
	// lock is a try-lock and never waits.)
	if r.RunnerPoolID != nil {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM runner_pools WHERE id = $1 FOR SHARE`, *r.RunnerPoolID); err != nil {
			return types.AgentRun{}, fmt.Errorf("store: lock run pool: %w", err)
		}
	}
	if limit > 0 {
		active, err := lockAndCountActiveRuns(ctx, tx, uuid.Nil)
		if err != nil {
			return types.AgentRun{}, err
		}
		if active >= limit {
			return types.AgentRun{}, ErrRunCapReached
		}
	}
	if holdsRunnerSlot(r) {
		if err := admitOnRunner(ctx, tx, runnerKeyOf(r.RunnerID, r.RunnerPoolExecutor), r.Reserved, uuid.Nil); err != nil {
			return types.AgentRun{}, err
		}
	}
	anchor, err := db.CaptureAppClock(ctx, tx, s.now)
	if err != nil {
		return types.AgentRun{}, err
	}
	if r.UpdatedAt.IsZero() {
		args[2] = anchor.DatabaseAt
	} else {
		args[2] = anchor.Translate(r.UpdatedAt)
	}
	stampRunTimes(anchor, r, args)
	created, err := scanRun(tx.QueryRow(ctx, runInsertFor(r, createRunSQL), args...))
	if err != nil {
		return types.AgentRun{}, runInsertErr(err)
	}
	if err := bindRunCreateKey(ctx, tx, created.ID); err != nil {
		return types.AgentRun{}, err
	}
	if err := insertRunContainers(ctx, tx, created.ID, r.Containers); err != nil {
		return types.AgentRun{}, err
	}
	created.Containers = r.Containers
	if keep {
		if created, err = insertLaunchIntent(ctx, tx, created, r.LaunchIntent); err != nil {
			return types.AgentRun{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return types.AgentRun{}, err
	}
	return created, nil
}

// lockAndCountActiveRuns takes the deployment cap's transaction-scoped advisory
// lock and counts the slot-holding runs (CountNonTerminalRuns' predicate) other than
// except (uuid.Nil for none), in one statement. Every writer that adds a run to
// that count (a create, a kept run's revive) holds the lock from this count to its
// commit. q must be a pgx.Tx.
func lockAndCountActiveRuns(ctx context.Context, q Querier, except uuid.UUID) (int, error) {
	if _, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, db.RunCapLockClass); err != nil {
		return 0, err
	}
	var active int
	if err := q.QueryRow(ctx, activeRunsCountSQL, slotHoldingStateNames(), except).Scan(&active); err != nil {
		return 0, fmt.Errorf("store: count active runs: %w", err)
	}
	return active, nil
}

// HoldsSandboxSQL is TRUE when the agent_runs row's agent may still be running: the run
// is not kept, or it was kept after a control-plane outage and no stop of its agent is
// recorded (agent_stopped_at, written by MarkRunAgentStopped once the lease sweep stopped
// it past its end). A failed stop records nothing, so the run holds its slot past its end
// until the stop is confirmed. A run kept after its end or a reboot, or an outage-kept run
// whose agent was stopped, has no agent, even if an extension has since moved its end
// ahead. It is the one rule for a live run under WARDYN_MAX_CONCURRENT_RUNS, in the fleet
// capacity view and under WARDYN_RUN_MAX_AGE.
const HoldsSandboxSQL = `(lost_at IS NULL OR (lost_reason = '` + string(types.LostOutage) + `' AND agent_stopped_at IS NULL))`

const activeRunsCountSQL = `SELECT count(*) FROM agent_runs WHERE state = ANY($1) AND id <> $2 AND ` + HoldsSandboxSQL

// CountNonTerminalRuns is the number of run rows that hold a slot: a slot-holding state
// (types.SlotHoldingRunStates, never QUEUED) whose agent still runs (HoldsSandboxSQL), the quantity CreateRunUnderCap holds under the cap. except is a
// run never counted (uuid.Nil for none): a revive counts the OTHER runs, as
// markRunRevivedUnderCap does. It takes no lock: a pre-flight read for a refusal that
// must come before an identity is minted, never the authority.
func (s PG) CountNonTerminalRuns(ctx context.Context, except uuid.UUID) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, activeRunsCountSQL, slotHoldingStateNames(), except).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count active runs: %w", err)
	}
	return n, nil
}

func (s PG) createRunArgs(r types.AgentRun) ([]any, error) {
	limitsJSON, err := json.Marshal(r.RunLimits)
	if err != nil {
		return nil, fmt.Errorf("store: marshal run limits: %w", err)
	}
	walls, err := innerWallsJSON(r.InnerWalls)
	if err != nil {
		return nil, err
	}
	var localFolder []byte
	if r.LocalFolder != nil {
		if localFolder, err = json.Marshal(r.LocalFolder); err != nil {
			return nil, fmt.Errorf("store: marshal local folder: %w", err)
		}
	}
	serviceJSON, err := runServiceJSON(r.Service)
	if err != nil {
		return nil, err
	}
	var vmMachine []byte
	if r.VMMachine != nil {
		if vmMachine, err = json.Marshal(r.VMMachine); err != nil {
			return nil, fmt.Errorf("store: marshal vm machine: %w", err)
		}
	}
	wallPreset, err := wallPresetJSON(r.WallPreset)
	if err != nil {
		return nil, err
	}
	imageAdmission, err := imageAdmissionJSON(r.ImageAdmission)
	if err != nil {
		return nil, err
	}
	viaActor, err := viaActorJSON(r.CreatedViaActor)
	if err != nil {
		return nil, err
	}
	return []any{
		r.ID, r.CreatedAt, r.UpdatedAt, r.CreatedBy, r.Agent, r.Repo, r.Task,
		r.PolicyID, string(r.ConfinementClass), string(r.State),
		r.SPIFFEID, r.RunnerTarget, r.SandboxRef, r.Interactive, r.WorkspacePath, r.WorkspaceID, r.SourceID, r.Image, r.AutoStopAfterSec,
		r.AgentExecID, r.Title, r.Description, r.WorkspaceIDs, string(r.AutonomyLevel),
		r.EndsAt, r.WaitBudgetSec, limitsJSON, r.UnitID, r.ModelProviderID, r.UserType,
		r.Preset, r.PresetVersion, r.OperatorOwned, r.CreatedVia, r.DiskMiB,
		string(r.Placement), r.PlacementFilled, r.RunnerID, string(r.EvidenceSource), string(r.Experience),
		r.LifetimeCapAt, string(r.LifetimeCapSource), r.RunnerPoolID, r.RunnerPoolRevision, string(r.RunnerPoolSelection), r.RunnerPoolExecutor, r.HumanAuthor, walls,
		string(r.MachineKind.Normalize()), r.BreakGlass, restrictionIDsParam(r.RestrictionIDs), serviceJSON, string(r.Shape), r.ImageInput, r.CorrelationID, viaActor, r.SiteID, string(r.GPU),
		r.Reserved.CPUMillis, r.Reserved.MemoryMiB, r.Reserved.DiskMiB,
		localFolder, vmMachine, wallPreset, imageAdmission, r.PortalDrives, r.LaunchGoverned,
	}, nil
}

// GetRun returns the run for id, or ErrNotFound.
func (s PG) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	const q = `
		SELECT ` + runCols + `
		FROM agent_runs WHERE id = $1`
	return scanRun(s.Pool.QueryRow(ctx, q, id))
}

// ListRuns returns all runs in reverse creation order (unbounded).
func (s PG) ListRuns(ctx context.Context) ([]types.AgentRun, error) {
	return s.ListRunsPage(ctx, Page{})
}

// CountActiveRunsBy counts createdBy's runs that have not ended yet — the
// governance quota's one read (GovernanceLimits.MaxConcurrentRuns).
//
// The state predicate is a POSITIVE list (types.NonTerminalRunStates), not
// `NOT IN (terminal)`: a state added to the enum and forgotten here merely
// undercounts, whereas the negated form would treat a new terminal state as
// active and wedge a capped member with nothing to stop it. Pinned against
// RunState.IsTerminal by a test in internal/types.
//
// ponytail: no new index — agent_runs_created_by_idx already covers the
// selective column and the state filter is cheap over one member's rows.
func (s PG) CountActiveRunsBy(ctx context.Context, createdBy string) (int, error) {
	return countActiveRunsBy(ctx, s.Pool, createdBy)
}

// countActiveRunsBy is CountActiveRunsBy on q, so the insert can count inside its transaction.
func countActiveRunsBy(ctx context.Context, q queryRower, createdBy string) (int, error) {
	states := make([]string, 0, len(types.NonTerminalRunStates))
	for _, st := range types.NonTerminalRunStates {
		states = append(states, string(st))
	}
	var n int
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM agent_runs WHERE created_by = $1 AND state = ANY($2)`,
		createdBy, states,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count active runs: %w", err)
	}
	return n, nil
}

// ConcurrentRunLimitError is the insert's refusal of a run whose creator already has Active runs going, at or
// over their Limit.
type ConcurrentRunLimitError struct{ Limit, Active int }

func (e *ConcurrentRunLimitError) Error() string {
	return fmt.Sprintf("store: the creator has %d runs going, at their limit of %d", e.Active, e.Limit)
}

// admitCreatorRun takes a transaction-scoped advisory lock on createdBy, then counts their active runs and
// refuses at limit. Every insert that carries a limit takes the lock before it counts, so two at once count one
// after the other: under read committed the second's count, a statement begun once the first committed and
// released the lock, sees the first's row.
func admitCreatorRun(ctx context.Context, tx pgx.Tx, createdBy string, limit int) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('wardyn.creator_runs:' || $1, 0))`, createdBy); err != nil {
		return fmt.Errorf("store: lock the creator's runs: %w", err)
	}
	n, err := countActiveRunsBy(ctx, tx, createdBy)
	if err != nil {
		return err
	}
	if n >= limit {
		return &ConcurrentRunLimitError{Limit: limit, Active: n}
	}
	return nil
}

// openHoldSQL is TRUE when agent_runs (the outer query's row) has a PENDING
// approval that has not yet reached its own min(requested_at+wait, ends_at)
// expiry — an "open request within its wait". A boolean expression, not a full
// statement, so UpdateRunStateIfIdle can splice it into a WHERE under NOT().
const openHoldSQL = `EXISTS (SELECT 1 FROM approvals a WHERE ` + openHoldCond + `)`

// openHoldCond is openHoldSQL's WHERE body, over approvals row "a", shared with
// store_run_pause.go so both use one definition of "open".
const openHoldCond = `a.run_id = agent_runs.id AND a.state = 'PENDING'
		  AND (
			LEAST(a.requested_at + make_interval(secs => NULLIF(agent_runs.wait_budget_sec, 0)), agent_runs.ends_at) IS NULL
			OR LEAST(a.requested_at + make_interval(secs => NULLIF(agent_runs.wait_budget_sec, 0)), agent_runs.ends_at) > now()
		  )`

// execRun is the shared body for the scoped single-column agent_runs writers
// below: Exec, wrap a driver error as "store: <verb>", translate zero rows
// affected into ErrNotFound. UpdateRunStateIf/UpdateRunStateIfIdle deliberately
// skip this: zero rows there is a legitimate guarded no-op, not a missing row.
func (s PG) execRun(ctx context.Context, verb, query string, args ...any) error {
	tag, err := s.Pool.Exec(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("store: %s: %w", verb, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSandboxRef records the runner reference (container ID / pod name). A
// non-empty ref also records this release as the one that started the run's
// proxy (proxy_release, migration 0084).
func (s PG) SetSandboxRef(ctx context.Context, id uuid.UUID, ref string) error {
	return s.execRun(ctx, "set sandbox ref",
		`UPDATE agent_runs SET sandbox_ref=$1, updated_at=now(),
		   proxy_release = CASE WHEN $1 <> '' THEN $3 ELSE proxy_release END
		 WHERE id=$2`, ref, id, version.Version)
}

// SetRunImage scoped-writes ONLY the resolved-image provenance column, once
// the image resolves after the row is inserted.
func (s PG) SetRunImage(ctx context.Context, id uuid.UUID, image string) error {
	return windowsFenceErr(s.execRun(ctx, "set run image",
		`UPDATE agent_runs SET image=$1, updated_at=now() WHERE id=$2`, image, id))
}

// SetRunImageArches scoped-writes ONLY the architectures the run's prewrapped image was checked on, once
// its image resolves to a ready prewrapped row.
func (s PG) SetRunImageArches(ctx context.Context, id uuid.UUID, arches []string) error {
	return s.execRun(ctx, "set run image arches",
		`UPDATE agent_runs SET image_arches=$1, updated_at=now() WHERE id=$2`, arches, id)
}

// SetRunDiskMiB scoped-writes ONLY the resolved ephemeral-disk-cap column.
// Called once applyEphemeralDisk resolves the effective disk_mib, since that
// needs dispatch-time inputs unavailable at CreateRun.
func (s PG) SetRunDiskMiB(ctx context.Context, id uuid.UUID, mib int) error {
	return s.execRun(ctx, "set run disk mib",
		`UPDATE agent_runs SET disk_mib=$1, updated_at=now() WHERE id=$2`, mib, id)
}

// RunSizing is the configured reservation recorded at dispatch (migration 0117). A nil
// ProxyCPUMillis means the proxy had no CPU cap.
type RunSizing struct {
	RunnerKind            string
	AgentCPURequestMillis int64
	AgentCPULimitMillis   int64
	AgentMemoryRequestMiB int64
	AgentMemoryLimitMiB   int64
	ProxyCPUMillis        *int64
	ProxyMemoryMiB        int64
}

// SetRunSizing scoped-writes ONLY the dispatch-time sizing columns. It does not bump
// updated_at: the record is not activity, and the idle clock reads updated_at.
func (s PG) SetRunSizing(ctx context.Context, id uuid.UUID, z RunSizing) error {
	return s.execRun(ctx, "set run sizing",
		`UPDATE agent_runs SET runner_kind=$1, agent_cpu_request_millis=$2, agent_cpu_limit_millis=$3,
		   agent_memory_request_mib=$4, agent_memory_limit_mib=$5, proxy_cpu_millis=$6, proxy_memory_mib=$7
		 WHERE id=$8`,
		z.RunnerKind, z.AgentCPURequestMillis, z.AgentCPULimitMillis, z.AgentMemoryRequestMiB,
		z.AgentMemoryLimitMiB, z.ProxyCPUMillis, z.ProxyMemoryMiB, id)
}

// SetRunAgentExecID scoped-writes ONLY agent_exec_id, once the driver execs the
// agent. The crash reconciler reads it to observe agent liveness across a restart.
func (s PG) SetRunAgentExecID(ctx context.Context, id uuid.UUID, execID string) error {
	return s.execRun(ctx, "set run agent exec id",
		`UPDATE agent_runs SET agent_exec_id=$1, updated_at=now() WHERE id=$2`, execID, id)
}

// SetRunFailureHint scoped-writes ONLY failure_hint — the one-line operator
// reason a run FAILED before its agent started, known only at the failure site
// (failAndRevoke). Best-effort at the call site; ErrNotFound when no row matched.
func (s PG) SetRunFailureHint(ctx context.Context, id uuid.UUID, hint string) error {
	return s.execRun(ctx, "set run failure hint",
		`UPDATE agent_runs SET failure_hint=$1, updated_at=now() WHERE id=$2`, hint, id)
}

// SetRunStatusDetail scoped-writes ONLY status_detail — what the substrate says
// a STARTING run is waiting on, or the control plane's own `image: Building`
// line on a PENDING run (a lifetime end reason rides KillRunAtLifetimeIf). Fed by runner.SandboxSpec.OnWaiting, once per
// CHANGE of reason. Deliberately does NOT bump updated_at: that column is also
// what the idle reaper and the killed-run tail-upload grace measure by, and a
// diagnostic line a kubelet triggers must never buy a run more life or hold a
// terminal run's upload door open.
func (s PG) SetRunStatusDetail(ctx context.Context, id uuid.UUID, detail string) error {
	return s.execRun(ctx, "set run status detail",
		`UPDATE agent_runs SET status_detail=$1 WHERE id=$2`, detail, id)
}

// TouchRun bumps a run's updated_at to now() without changing any other field —
// the activity keepalive interactive-attach calls so the idle reaper doesn't
// stop a run a human is attached to. The TERMINAL-run guard lives HERE, in one
// WHERE clause, rather than at each of the four callers: updated_at is also the
// clock the killed-run tail-upload grace is measured from, so an authenticated
// caller touching a killed run's row on a cadence could hold that upload door
// open indefinitely. State predicate is the positive list, for the reason given
// on CountActiveRunsBy.
func (s PG) TouchRun(ctx context.Context, id uuid.UUID) error {
	states := make([]string, 0, len(types.NonTerminalRunStates))
	for _, st := range types.NonTerminalRunStates {
		states = append(states, string(st))
	}
	return s.execRun(ctx, "touch run",
		`UPDATE agent_runs SET updated_at=now() WHERE id=$1 AND state = ANY($2)`, id, states)
}

// runInsertCols / runCols are THE agent_runs column lists, in scanRun's order.
// The read list is the write list plus the columns only a scoped UPDATE writes,
// so a column appended to runInsertCols reaches both lists at once.
const runInsertCols = `id, created_at, updated_at, created_by, agent, repo, task, policy_id, confinement_class, state, spiffe_id, runner_target, sandbox_ref, interactive, workspace_path, workspace_id, source_id, image, auto_stop_after_sec, agent_exec_id, title, description, workspace_ids, autonomy_level, ` +
	`ends_at, wait_budget_sec, run_limits, unit_id, model_provider_id, user_type, preset, preset_version, operator_owned, created_via, disk_mib, placement, placement_filled, runner_id, ` +
	`evidence_source, experience, lifetime_cap_at, lifetime_cap_source, runner_pool_id, runner_pool_revision, runner_pool_selection, runner_pool_executor, human_author, inner_walls, machine_kind, break_glass, restriction_ids, service, shape, image_input, correlation_id, created_via_actor, site_id, gpu`

// runReservedCols are what a run holds on its runner (0174, types.AgentRun.Reserved): written at
// insert and summed by runnerUsageSQL, never read back into a run.
const runReservedCols = `reserved_cpu_millis, reserved_memory_mib, reserved_disk_mib`

// runInsertOnlyCols are written at insert and read back only by their own reader: local_folder
// (0195, types.AgentRun.LocalFolder) by RunLocalFolderSeed. vm_machine is also in runCols: at insert it
// holds a macOS VM run's picked base alone (types.VMMachine.MacOSBase), until SetRunVMMachine.
// wall_preset (0248, types.AgentRun.WallPreset) and image_admission (types.AgentRun.ImageAdmission) are in
// runCols too, and a queued start rewrites both. proxy_addr (0275) is read through COALESCE AS proxy_addr,
// so a CTE that RETURNs runCols (promoteQueuedRun's moved) still has the column its SELECT names. data_out
// (0292, types.AgentRun.DataOut) is written only by RaiseRunDataOut. portal_drives (0297, types.AgentRun.PortalDrives) is in
// runCols too and never changes after the insert.
const runInsertOnlyCols = `local_folder, vm_machine, wall_preset, image_admission, portal_drives, launch_governed`

const runCols = runInsertCols + `, failure_hint, status_detail, lost_at, lost_reason, containment_error, containment_error_at, ended_at, paused_at, paused_reason, active_at, end_tightened_at, admitted_at, not_recorded, vm_machine, recording_level, image_arches, service_status, wall_preset, policy_digest, image_admission, ` +
	`COALESCE(proxy_addr, '') AS proxy_addr, data_out, portal_drives, launch_governed`

// scanRun is the ONE reader for runCols. A new column is appended to
// runInsertCols/runCols and to the end of this Scan — appending is the one edit
// that can't silently transpose two same-typed columns past the compiler.
func scanRun(row pgx.Row) (types.AgentRun, error) {
	var r types.AgentRun
	var cc, state, autonomyLevel, lostReason, pausedReason, placement, evidenceSource, experience, capSource, poolSelection, notRecorded, machineKind, recordingLevel, shape, gpu string
	var limitsRaw, wallsRaw, vmMachineRaw, serviceRaw, serviceStatusRaw, wallPresetRaw, imageAdmissionRaw, viaActorRaw []byte
	var containmentErr, dataOut *string
	err := row.Scan(
		&r.ID, &r.CreatedAt, &r.UpdatedAt, &r.CreatedBy, &r.Agent, &r.Repo, &r.Task,
		&r.PolicyID, &cc, &state,
		&r.SPIFFEID, &r.RunnerTarget, &r.SandboxRef, &r.Interactive, &r.WorkspacePath, &r.WorkspaceID, &r.SourceID, &r.Image, &r.AutoStopAfterSec,
		&r.AgentExecID, &r.Title, &r.Description, &r.WorkspaceIDs, &autonomyLevel,
		&r.EndsAt, &r.WaitBudgetSec, &limitsRaw, &r.UnitID, &r.ModelProviderID, &r.UserType,
		&r.Preset, &r.PresetVersion, &r.OperatorOwned, &r.CreatedVia, &r.DiskMiB,
		&placement, &r.PlacementFilled, &r.RunnerID, &evidenceSource, &experience, &r.LifetimeCapAt, &capSource,
		&r.RunnerPoolID, &r.RunnerPoolRevision, &poolSelection, &r.RunnerPoolExecutor, &r.HumanAuthor, &wallsRaw, &machineKind, &r.BreakGlass, &r.RestrictionIDs, &serviceRaw, &shape, &r.ImageInput, &r.CorrelationID, &viaActorRaw, &r.SiteID, &gpu,
		&r.FailureHint, &r.StatusDetail, &r.LostAt, &lostReason, &containmentErr, &r.ContainmentErrorAt, &r.EndedAt,
		&r.PausedAt, &pausedReason, &r.ActiveAt, &r.EndTightenedAt, &r.AdmittedAt, &notRecorded, &vmMachineRaw, &recordingLevel, &r.ImageArches, &serviceStatusRaw,
		&wallPresetRaw, &r.PolicyDigest, &imageAdmissionRaw, &r.ProxyAddr, &dataOut, &r.PortalDrives, &r.LaunchGoverned,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.AgentRun{}, ErrNotFound
	}
	if err != nil {
		return types.AgentRun{}, fmt.Errorf("store: scan run: %w", err)
	}
	r.ConfinementClass = types.ConfinementClass(cc)
	r.State = types.RunState(state)
	r.AutonomyLevel = types.AutonomyLevel(autonomyLevel)
	r.LostReason = types.LostReason(lostReason)
	r.PausedReason = types.PauseReason(pausedReason)
	r.Placement = types.Placement(placement)
	r.EvidenceSource = types.RunEvidenceSource(evidenceSource)
	r.Experience = types.RunExperience(experience)
	r.Shape = types.RunShape(shape)
	r.LifetimeCapSource = types.LimitSource(capSource)
	r.RunnerPoolSelection, r.NotRecorded = types.RunnerPoolSelection(poolSelection), types.RunNotRecorded(notRecorded)
	r.RecordingLevel = types.RecordingLevel(recordingLevel)
	if containmentErr != nil {
		r.ContainmentError = *containmentErr
	}
	if dataOut != nil {
		rule := types.TransferRule(*dataOut)
		r.DataOut = &rule
	}
	if err := json.Unmarshal(limitsRaw, &r.RunLimits); err != nil {
		return types.AgentRun{}, fmt.Errorf("store: unmarshal run limits: %w", err)
	}
	if wallsRaw != nil {
		r.InnerWalls = &types.HarnessInnerWalls{}
		if err := json.Unmarshal(wallsRaw, r.InnerWalls); err != nil {
			return types.AgentRun{}, fmt.Errorf("store: unmarshal run inner walls: %w", err)
		}
	}
	if r.CreatedViaActor, err = scanViaActor(viaActorRaw); err != nil {
		return types.AgentRun{}, err
	}
	if r.ImageAdmission, err = scanRunImageAdmission(imageAdmissionRaw); err != nil {
		return types.AgentRun{}, err
	}
	if r.WallPreset, err = scanRunWallPreset(wallPresetRaw); err != nil {
		return types.AgentRun{}, err
	}
	r.GPU = types.GPUKind(gpu)
	if err := scanRunMachine(&r, machineKind, vmMachineRaw); err != nil {
		return types.AgentRun{}, err
	}
	if err := scanRunService(&r, serviceRaw, serviceStatusRaw); err != nil {
		return types.AgentRun{}, err
	}
	return r, nil
}

// innerWallsJSON is the inner_walls column's value: NULL for a run with none.
func innerWallsJSON(w *types.HarnessInnerWalls) ([]byte, error) {
	if w == nil {
		return nil, nil
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("store: marshal run inner walls: %w", err)
	}
	return raw, nil
}

// RunPolicy

// CreatePolicy inserts a policy and returns the persisted row. Returns
// ErrConflict when the name's UNIQUE constraint (run_policies.name) rejects a
// duplicate — the caller maps that to 409, never the raw driver error.
func (s PG) CreatePolicy(ctx context.Context, p types.RunPolicy) (types.RunPolicy, error) {
	specJSON, err := json.Marshal(p.Spec)
	if err != nil {
		return types.RunPolicy{}, fmt.Errorf("store: marshal policy spec: %w", err)
	}
	const q = `
		INSERT INTO run_policies (id, name, created_at, updated_at, spec)
		VALUES ($1,$2,$3,$4,$5)
		RETURNING id, name, created_at, updated_at, spec`
	var out types.RunPolicy
	err = s.inTx(ctx, func(tx Querier) error {
		if err := ruleUIAppCallersQ(ctx, tx, specJSON); err != nil {
			return err
		}
		var serr error
		out, serr = scanPolicy(tx.QueryRow(ctx, q, p.ID, p.Name, p.CreatedAt, p.UpdatedAt, specJSON))
		return serr
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return types.RunPolicy{}, ErrConflict
		}
		return types.RunPolicy{}, err
	}
	return out, nil
}

// GetPolicy returns the policy for id, or ErrNotFound.
func (s PG) GetPolicy(ctx context.Context, id uuid.UUID) (types.RunPolicy, error) {
	const q = `SELECT id, name, created_at, updated_at, spec FROM run_policies WHERE id = $1`
	return scanPolicy(s.Pool.QueryRow(ctx, q, id))
}

// ListPolicies returns all policies in reverse creation order. The slice is
// empty (never nil) when no policies exist.
func (s PG) ListPolicies(ctx context.Context) ([]types.RunPolicy, error) {
	return s.ListPoliciesPage(ctx, Page{})
}

// DeletePolicy removes a policy by id. Returns ErrNotFound when no row matched.
// agent_runs.policy_id has no foreign key, so referencing runs keep a dangling
// policy_id; their authorization envelope survives via the run.policy.resolve
// audit event dispatch already recorded.
func (s PG) DeletePolicy(ctx context.Context, id uuid.UUID) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM run_policies WHERE id=$1`, id)
	if err != nil {
		return fmt.Errorf("store: delete policy: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func scanPolicy(row pgx.Row) (types.RunPolicy, error) {
	var p types.RunPolicy
	var specRaw []byte
	err := row.Scan(&p.ID, &p.Name, &p.CreatedAt, &p.UpdatedAt, &specRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.RunPolicy{}, ErrNotFound
	}
	if err != nil {
		return types.RunPolicy{}, fmt.Errorf("store: scan policy: %w", err)
	}
	if err := json.Unmarshal(specRaw, &p.Spec); err != nil {
		return types.RunPolicy{}, fmt.Errorf("store: unmarshal policy spec: %w", err)
	}
	return p, nil
}

// CredentialGrant

const grantCols = `id, run_id, created_at, spec, delivery`

// CreateGrant inserts a credential grant (eligibility record) and returns it.
func (s PG) CreateGrant(ctx context.Context, g types.CredentialGrant) (types.CredentialGrant, error) {
	specJSON, err := json.Marshal(g.Spec)
	if err != nil {
		return types.CredentialGrant{}, fmt.Errorf("store: marshal grant spec: %w", err)
	}
	const q = `
		INSERT INTO credential_grants (id, run_id, created_at, spec, delivery)
		VALUES ($1,$2,$3,$4,$5)
		RETURNING ` + grantCols
	return scanGrant(s.Pool.QueryRow(ctx, q, g.ID, g.RunID, g.CreatedAt, specJSON, string(g.Delivery)))
}

// ListGrantsByRun returns all grants for a run.
func (s PG) ListGrantsByRun(ctx context.Context, runID uuid.UUID) ([]types.CredentialGrant, error) {
	const q = `SELECT ` + grantCols + ` FROM credential_grants WHERE run_id=$1 ORDER BY created_at, id`
	return collect(ctx, s.Pool, "list", "grants", q, []any{runID}, scanGrant)
}

func scanGrant(row pgx.Row) (types.CredentialGrant, error) {
	var g types.CredentialGrant
	var specRaw []byte
	// No ErrNoRows mapping: the only callers are CreateGrant (INSERT ...
	// RETURNING always yields a row) and the ListGrantsByRun iteration.
	var delivery string
	err := row.Scan(&g.ID, &g.RunID, &g.CreatedAt, &specRaw, &delivery)
	if err != nil {
		return types.CredentialGrant{}, fmt.Errorf("store: scan grant: %w", err)
	}
	if err := json.Unmarshal(specRaw, &g.Spec); err != nil {
		return types.CredentialGrant{}, fmt.Errorf("store: unmarshal grant spec: %w", err)
	}
	g.Delivery = types.GrantDelivery(delivery)
	return g, nil
}

// ApprovalRequest

// CreateApproval inserts a new approval request. With approval notifications configured it also
// inserts the approval's outbox rows in the same transaction, so no crash can leave an approval nobody
// was told about; without them the INSERT is the only write.
func (s PG) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	scopeJSON, err := json.Marshal(a.RequestedScope)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: marshal approval scope: %w", err)
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: begin approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	profileID, err := admitApproval(ctx, tx, a.RunID)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	// A zero RequestedAt (pgx sends Go's zero time as 0001-01-01, never NULL) means the database's
	// clock, so the raise and its rejoin stamp share one; an explicit time is stored as given.
	// INSERT omits decision_scope/decision_expires_at: their SQL DEFAULTs already
	// mean "no decision"; RETURNING names them so the caller sees those defaults.
	const q = `
		INSERT INTO approvals (` + approvalInsertCols + `)
		VALUES ($1,$2,$3,$4,$5,$6,COALESCE(NULLIF($7::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),$8,$9,$10,$11)
		RETURNING ` + approvalCols
	out, err := scanApproval(tx.QueryRow(ctx, q,
		a.ID, a.RunID, a.GrantID, string(a.Kind), scopeJSON, string(a.State), a.RequestedAt,
		a.DecidedAt, a.DecidedBy, a.MintedJTI, a.Reason,
	))
	if err != nil {
		// A partial unique index rejecting the insert means a concurrent raise
		// already persisted the open PENDING row; surface a sentinel so
		// RequestApproval can dedup to the winner instead of erroring. The deferred
		// rollback is what makes the loser enqueue nothing.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return types.ApprovalRequest{}, ErrDuplicatePending
		}
		return types.ApprovalRequest{}, err
	}
	enq := notify.NewEnqueue(out.Kind, profileID)
	var raised, queued int64
	if enq.On() {
		const src = `WITH ins AS (SELECT $1::uuid AS id, $2::uuid AS run_id, $3::timestamptz AS requested_at)`
		args := append([]any{out.ID, out.RunID, out.RequestedAt}, enq.Args()...)
		if err := tx.QueryRow(ctx, src+enq.Tail(4), args...).Scan(&raised, &queued); err != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: enqueue approval notifications: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: commit approval: %w", err)
	}
	enq.Done(ctx, out.ID, out.RunID, raised, queued)
	return out, nil
}

// GetApproval returns the approval for id, or ErrNotFound.
func (s PG) GetApproval(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	const q = `
		SELECT ` + approvalCols + `
		FROM approvals WHERE id = $1`
	return scanApproval(s.Pool.QueryRow(ctx, q, id))
}

// ListApprovals returns approvals filtered by state. Pass empty string to list all.
func (s PG) ListApprovals(ctx context.Context, stateFilter types.ApprovalState) ([]types.ApprovalRequest, error) {
	return s.ListApprovalsPage(ctx, stateFilter, Page{})
}

// CountApprovalsForRun returns how many approvals a run has raised, in ANY
// state — the per-run DoS bound behind handleInternalRequestApproval
// (maxApprovalsPerRun), since a sandbox picks the hosts it asks about and could
// otherwise raise rows without limit. Counted in the database rather than List
// + filter in Go, which would read every approval row in the deployment. Its MCP
// servers' holds are left out: each server is counted on its own
// (CountMCPSandboxApprovals).
func (s PG) CountApprovalsForRun(ctx context.Context, runID uuid.UUID) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE run_id = $1 AND NOT `+mcpSandboxApprovalSQL, runID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count approvals for run: %w", err)
	}
	return n, nil
}

// CountMCPSandboxApprovals returns how many egress holds the run's MCP server key has raised, in any state:
// that server's own cap.
func (s PG) CountMCPSandboxApprovals(ctx context.Context, runID uuid.UUID, key string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE run_id = $1 AND `+mcpSandboxApprovalSQL+
		` AND requested_scope ->> 'mcp_sandbox' = $2`, runID, key).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count an MCP server's approvals: %w", err)
	}
	return n, nil
}

// DecideApproval transitions an approval from PENDING to decision.State.
// Returns ErrAlreadyDecided if the approval is not PENDING (fail-closed), via a
// single UPDATE with WHERE state='PENDING' to prevent TOCTOU races. SET is kept
// separate from RETURNING: updating only RETURNING would echo an un-updated row
// back as a green result over a silent no-op.
func (s PG) DecideApproval(ctx context.Context, id uuid.UUID, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	// The boot-heal newer-action guard compares this with a DB-stamped revert.
	// Freeze the decision before the UPDATE can wait on its row lock.
	decidedAt := s.now()
	anchor, err := db.CaptureAppClock(ctx, s.Pool, s.now)
	if err != nil {
		return types.ApprovalRequest{}, err
	}
	const q = `
		UPDATE approvals
		SET state=$1, decided_at=$2, decided_by=$3, reason=$4, decision_scope=$5, decision_expires_at=$6,
		    decision_basis=NULLIF($8, ''), decision_rule_unit=$9
		WHERE id=$7 AND state='PENDING'
		  AND (($1 IN ('EXPIRED', 'CANCELLED') AND $3 = 'system') OR COALESCE(` + approvalExpiresAtSQL + ` > $2, true))
		RETURNING ` + approvalCols
	var ruleUnit *uuid.UUID
	if decision.Rule != nil {
		ruleUnit = &decision.Rule.Unit
	}
	a, err := scanApproval(s.Pool.QueryRow(ctx, q,
		string(decision.State), anchor.Translate(decidedAt), decision.DecidedBy, decision.Reason,
		string(decision.Scope), decision.ExpiresAt, id, decision.Basis, ruleUnit,
	))
	if errors.Is(err, ErrNotFound) {
		// Distinguish "not PENDING or past its expires_at" from "doesn't exist" by checking existence.
		// A person's decision on a PENDING row past its expiry is refused like a decided one; only the system actor (the sweeper's EXPIRED, the run-end cascade's CANCELLED) still lands there.
		var exists bool
		if qerr := s.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM approvals WHERE id=$1)`, id).Scan(&exists); qerr != nil {
			return types.ApprovalRequest{}, fmt.Errorf("store: decide approval existence check: %w", qerr)
		}
		if exists {
			return types.ApprovalRequest{}, ErrAlreadyDecided
		}
		return types.ApprovalRequest{}, ErrNotFound
	}
	return a, err
}

// approvalInsertCols / approvalCols are THE approvals column lists, in
// scanApproval's order. Same shape as agent_runs: the read list adds the
// columns a raise does not set (see CreateApproval).
const approvalInsertCols = `id, run_id, grant_id, kind, requested_scope, state, requested_at, decided_at, decided_by, minted_jti, reason`
const approvalCols = approvalInsertCols + `, decision_scope, decision_expires_at, ` + approvalExpiresAtSQL + `, last_rejoined_at, takeover_holder, handed_back_at, COALESCE(decision_basis, ''), decision_rule_unit`

// approvalExpiresAtSQL computes a request's expiry from its run's CURRENT end
// and wait: min(requested_at + wait_budget_sec, ends_at); NULL when the run has
// neither bound. Read-time rather than a stored column so a change to the
// run's end or wait reaches open requests with no second write. Every splice
// site must name the approvals table unaliased — the correlated
// approvals.run_id depends on it.
const approvalExpiresAtSQL = `(SELECT LEAST(approvals.requested_at + make_interval(secs => NULLIF(r.wait_budget_sec, 0)), r.ends_at)
		FROM agent_runs r WHERE r.id = approvals.run_id)`

// scanApproval is the ONE reader for approvalCols. A new column is appended to
// approvalInsertCols/approvalCols and to the end of this Scan, same as scanRun.
func scanApproval(row pgx.Row) (types.ApprovalRequest, error) {
	var a types.ApprovalRequest
	var kind, state, decisionScope string
	var scopeRaw []byte
	err := row.Scan(
		&a.ID, &a.RunID, &a.GrantID, &kind, &scopeRaw, &state, &a.RequestedAt,
		&a.DecidedAt, &a.DecidedBy, &a.MintedJTI, &a.Reason, &decisionScope, &a.DecisionExpiresAt, &a.ExpiresAt,
		&a.LastRejoinedAt, &a.TakeoverHolder, &a.HandedBackAt, &a.DecisionBasis, &a.DecisionRuleUnit,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.ApprovalRequest{}, ErrNotFound
	}
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("store: scan approval: %w", err)
	}
	a.Kind = types.ApprovalKind(kind)
	a.State = types.ApprovalState(state)
	a.RequestedScope = json.RawMessage(scopeRaw)
	a.DecisionScope = types.ApprovalScope(decisionScope)
	return a, nil
}

// AuditEvent

// QueryAuditEvents returns audit events for a run in time order.
// limit <= 0 means no explicit limit (returns up to 1000).
func (s PG) QueryAuditEvents(ctx context.Context, runID uuid.UUID, limit int) ([]types.AuditEvent, error) {
	if limit <= 0 {
		limit = 1000
	}
	return s.QueryAuditEventsPage(ctx, runID, Page{Limit: limit})
}

// QueryRecentAuditEvents returns the most-recent audit events across ALL runs,
// newest first — the global SIEM-style feed the Audit view renders, unlike the
// chronological per-run QueryAuditEvents.
func (s PG) QueryRecentAuditEvents(ctx context.Context, limit int) ([]types.AuditEvent, error) {
	if limit <= 0 {
		limit = 500
	}
	return s.QueryRecentAuditEventsPage(ctx, Page{Limit: limit})
}

// auditCols is THE audit_events column list, in scanAuditEvent's order, shared
// by the insert and every read here. internal/broker keeps its own copy since
// it writes this table through its own pool without importing this package.
const auditCols = `id, time, run_id, actor_type, actor, action, target, outcome, source_ip, data`

func scanAuditEvent(row pgx.Row) (types.AuditEvent, error) {
	var ev types.AuditEvent
	var actorType string
	var dataRaw []byte
	if err := row.Scan(
		&ev.ID, &ev.Time, &ev.RunID, &actorType, &ev.Actor, &ev.Action,
		&ev.Target, &ev.Outcome, &ev.SourceIP, &dataRaw,
	); err != nil {
		return types.AuditEvent{}, err
	}
	ev.ActorType = types.ActorType(actorType)
	if len(dataRaw) > 0 {
		ev.Data = json.RawMessage(dataRaw)
	}
	ev.DeviceID = FederatedDeviceID(ev)
	return ev, nil
}

// SiteConfig

// GetSiteConfig returns the operator-wide site config, or a ZERO-VALUE
// SiteConfig (not an error) when no row has been written yet — first boot has
// no config, and "unconfigured" is a valid, common state rather than a
// failure the caller must special-case.
func (s PG) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	return GetSiteConfigQ(ctx, s.Pool)
}

// GetSiteConfigQ is GetSiteConfig on q.
func GetSiteConfigQ(ctx context.Context, q Querier) (types.SiteConfig, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT config FROM site_config WHERE singleton`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.SiteConfig{}, nil
	}
	if err != nil {
		return types.SiteConfig{}, fmt.Errorf("store: get site config: %w", err)
	}
	var cfg types.SiteConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return types.SiteConfig{}, fmt.Errorf("store: unmarshal site config: %w", err)
	}
	grants, err := storedServiceGrants(raw)
	if err != nil {
		return types.SiteConfig{}, err
	}
	attachServiceGrants(&cfg, grants)
	return cfg, nil
}

// PutSiteConfig upserts the single operator-wide site config row. The
// `singleton` primary key (CHECKed true) makes a second row impossible at the
// schema level. A write replaces every key types.SiteConfig declares (no
// partial merge; the API validates the full document first) but keeps any key
// it doesn't, which only a newer wardynd could have written (declaredJSONKeys).
func (s PG) PutSiteConfig(ctx context.Context, cfg types.SiteConfig) (types.SiteConfig, error) {
	return PutSiteConfigQ(ctx, s.Pool, cfg)
}

// PutSiteConfigQ is PutSiteConfig on q. A held governance change applies
// through it inside the decision transaction. Each provider row's service grant is lifted out into its own
// stored key and attached again on every read (store_service_grant.go).
func PutSiteConfigQ(ctx context.Context, q Querier, cfg types.SiteConfig) (types.SiteConfig, error) {
	return PutSiteConfigGrantsQ(ctx, q, cfg, ServiceGrantChange{})
}
