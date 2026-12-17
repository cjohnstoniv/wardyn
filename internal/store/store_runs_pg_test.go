// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration tests for the AgentRun store: CRUD round-trips, the conditional
// state machine (UpdateRunStateIf), the reaper "list idle candidates" query
// shape, the TouchRun keepalive, and grant/approval persistence. Guarded by
// WARDYN_TEST_PG. Run with: WARDYN_TEST_PG=postgres://... go test ./internal/store/...
//
// These COMPLEMENT store_pg_test.go / store_completed_state_pg_test.go /
// store_policy_pg_test.go: they exercise the run state-machine + reaper-backing
// queries those files do not. Every test mints UNIQUE uuids and asserts only on
// rows it created, so it is isolated within the shared DB (no empty-DB
// assumption) and safe to run repeatedly.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runsPGPoolIsolated gives the caller its own freshly-migrated throwaway
// database instead of runsPGPool's shared WARDYN_TEST_PG target (#983 part 3).
// The audit-chain whole-table verifiers (VerifyAuditChain reads every row)
// live on the shared database when they use runsPGPool — so a -p 4 run
// against internal/api, internal/db and internal/store together lets one of
// two brief windows on that shared database produce a row with NO hash at
// all, which a concurrent whole-chain verify (or another -count rep) then
// reads as "seq=N row carries no hash": internal/db's trigger-mutating
// migrate tests used to do that on the shared database (they now use
// pgPoolIsolated, #1301/#1318), and this package's own F11 probes
// (auditchain_f11_probe_pg_test.go) insert under `session_replication_role = replica`, which bypasses the same
// trigger. (auditchain_pg_test.go's TestPG_AuditChain_DetectsTamperedMiddleRow
// disables a DIFFERENT trigger — audit_events_no_update — to REWRITE a row
// in place, which produces a hash MISMATCH on that one row, never a missing
// hash; it is not a source of this failure shape.) This is a real race, not
// deterministic, so a single green run proves nothing. Every test in
// auditchain_pg_test.go, auditchain_f11_probe_pg_test.go,
// store_devices_federation_pg_test.go and store_devices_origin_pg_test.go
// uses this instead of runsPGPool, mirroring the per-package
// throwaway-database pattern #983a already used (internal/api's
// throwawayPGPool, internal/db's probeSchemaPool).
func runsPGPoolIsolated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := throwawayDatabase(t)
	if err := db.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

// runsPGPool connects + migrates against the live substrate, skipping cleanly
// when WARDYN_TEST_PG is unset (plain CI). It returns the concrete *pgxpool.Pool
// so it can be passed straight to the store functions. Mirrors the connect/
// migrate/cleanup dance the sibling store tests open-code inline.
func runsPGPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("WARDYN_TEST_PG")
	if dsn == "" {
		t.Skip("WARDYN_TEST_PG not set; skipping Postgres integration tests")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// newRun builds a RUNNING run with unique ids for the given pool. The caller
// owns persistence + cleanup. state defaults to RUNNING which is what the state-
// machine + reaper tests start from.
func newRun(state types.RunState) types.AgentRun {
	now := time.Now().UTC()
	id := uuid.New()
	return types.AgentRun{
		ID:               id,
		CreatedAt:        now,
		UpdatedAt:        now,
		CreatedBy:        "tester@example.com",
		Agent:            "claude-code",
		Repo:             "octocat/Hello-World",
		Task:             "store run integration",
		ConfinementClass: types.CC2,
		State:            state,
		SPIFFEID:         "spiffe://wardyn.test/agent-run/" + id.String(),
		RunnerTarget:     "docker",
	}
}

// persistRun inserts r and registers a cleanup that deletes it (cascading to its
// grants/approvals via the schema's ON DELETE CASCADE).
func persistRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, r types.AgentRun) types.AgentRun {
	t.Helper()
	created, err := store.NewPG(pool).CreateRun(ctx, r)
	if err != nil {
		t.Fatalf("create run %s: %v", r.ID, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE id=$1`, r.ID)
	})
	return created
}

// persistUnitRows gives each id a governance_units row and registers a cleanup that deletes it. A run insert refuses
// an unknown unit id, one with no governance_units row (runUnitFence), so a run frozen to a unit needs the row first.
func persistUnitRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, ids ...uuid.UUID) {
	t.Helper()
	st := store.NewPG(pool)
	for _, id := range ids {
		u := newGovernanceUnit("run-unit-" + id.String())
		u.ID = id
		if _, err := st.UpsertGovernanceUnit(ctx, u); err != nil {
			t.Fatalf("seed unit %s: %v", id, err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM governance_units WHERE id = $1`, id)
		})
	}
}

// TestPG_CreateGetRun_RoundTrip asserts CreateRun persists EVERY field and
// GetRun reads them back identically, including the nullable policy_id snapshot,
// the confinement class, the lifecycle state, and the sandbox_ref. This is the
// baseline the reaper + watcher rely on: an idle scan that misread state or
// confinement_class would stop the wrong runs.
func TestPG_CreateGetRun_RoundTrip(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	// A policy the run references, so policy_id round-trips as a real FK-ish
	// snapshot (agent_runs.policy_id is a plain UUID column, not a FK, but we
	// still point it at a real policy for realism).
	polID := uuid.New()
	pol := types.RunPolicy{
		ID:        polID,
		Name:      "run-roundtrip-" + polID.String(),
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		Spec: types.RunPolicySpec{
			AllowedDomains:      []string{"api.anthropic.com"},
			MinConfinementClass: types.CC2,
		},
	}
	if _, err := store.NewPG(pool).CreatePolicy(ctx, pol); err != nil {
		t.Fatalf("create policy: %v", err)
	}
	t.Cleanup(func() { _ = store.NewPG(pool).DeletePolicy(context.Background(), polID) })

	r := newRun(types.RunStarting)
	r.PolicyID = &polID
	r.ConfinementClass = types.CC3
	r.SandboxRef = "container-" + r.ID.String()
	r.AutoStopAfterSec = 900           // the effective idle cap persists on the run row
	r.AgentExecID = "agent-exec-01"    // the exec id persists for restart-safe liveness
	r.ModelProviderID = "corp-gateway" // the run's model-provider choice (#527) persists on the row
	// The model picked from the provider's list (0456), with its insert neighbours set, so a value bound to the
	// wrong column shows: gpu before it, the reserved columns and the insert-only columns after it.
	r.Model, r.GPU = "big-1", types.GPUNvidia
	r.Reserved.CPUMillis, r.Reserved.MemoryMiB, r.Reserved.DiskMiB = 1500, 2048, 4096
	governed := true
	r.LaunchGoverned = &governed
	created := persistRun(t, ctx, pool, r)

	// CreateRun returns the hydrated row.
	if created.ID != r.ID {
		t.Errorf("created.ID = %s, want %s", created.ID, r.ID)
	}

	got, err := store.NewPG(pool).GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}

	// Field-by-field round-trip. got/want on each so a single mismatch is clear.
	if got.CreatedBy != r.CreatedBy {
		t.Errorf("created_by = %q, want %q", got.CreatedBy, r.CreatedBy)
	}
	if got.Agent != r.Agent {
		t.Errorf("agent = %q, want %q", got.Agent, r.Agent)
	}
	if got.Repo != r.Repo {
		t.Errorf("repo = %q, want %q", got.Repo, r.Repo)
	}
	if got.Task != r.Task {
		t.Errorf("task = %q, want %q", got.Task, r.Task)
	}
	if got.PolicyID == nil || *got.PolicyID != polID {
		t.Errorf("policy_id = %v, want %s", got.PolicyID, polID)
	}
	if got.ConfinementClass != types.CC3 {
		t.Errorf("confinement_class = %q, want CC3", got.ConfinementClass)
	}
	if got.State != types.RunStarting {
		t.Errorf("state = %q, want STARTING", got.State)
	}
	if got.SPIFFEID != r.SPIFFEID {
		t.Errorf("spiffe_id = %q, want %q", got.SPIFFEID, r.SPIFFEID)
	}
	if got.AutoStopAfterSec != 900 {
		t.Errorf("auto_stop_after_sec = %d, want 900 (effective idle cap on the run row)", got.AutoStopAfterSec)
	}
	if got.AgentExecID != "agent-exec-01" {
		t.Errorf("agent_exec_id = %q, want %q (exec id persists for restart-safe liveness)", got.AgentExecID, "agent-exec-01")
	}
	if got.ModelProviderID != "corp-gateway" {
		t.Errorf("model_provider_id = %q, want %q (run's model-provider choice, #527)", got.ModelProviderID, "corp-gateway")
	}
	if got.Model != "big-1" || got.GPU != types.GPUNvidia || got.LaunchGoverned == nil || !*got.LaunchGoverned {
		t.Errorf("model = %q, gpu = %q, launch_governed = %v, want big-1, nvidia and true", got.Model, got.GPU, got.LaunchGoverned)
	}
	var cpu, mem, disk int64
	if err := pool.QueryRow(ctx, `SELECT reserved_cpu_millis, reserved_memory_mib, reserved_disk_mib FROM agent_runs WHERE id = $1`, r.ID).Scan(&cpu, &mem, &disk); err != nil {
		t.Fatalf("read reserved: %v", err)
	}
	if cpu != 1500 || mem != 2048 || disk != 4096 {
		t.Errorf("reserved = %d/%d/%d, want 1500/2048/4096", cpu, mem, disk)
	}
	// SetRunAgentExecID scoped-writes the column post-create (the real path: the
	// exec id is only known after Exec runs).
	if err := store.NewPG(pool).SetRunAgentExecID(ctx, r.ID, "agent-exec-02"); err != nil {
		t.Fatalf("set run agent exec id: %v", err)
	}
	if reread, _ := store.NewPG(pool).GetRun(ctx, r.ID); reread.AgentExecID != "agent-exec-02" {
		t.Errorf("after SetRunAgentExecID, agent_exec_id = %q, want agent-exec-02", reread.AgentExecID)
	}
	if got.DiskMiB != 0 {
		t.Errorf("disk_mib = %d, want 0 (unset at create — RL-13's SetRunDiskMiB is a scoped update)", got.DiskMiB)
	}
	// SetRunDiskMiB scoped-writes the column post-create (applyEphemeralDisk
	// resolves the effective size at dispatch, after the row exists).
	if err := store.NewPG(pool).SetRunDiskMiB(ctx, r.ID, 4096); err != nil {
		t.Fatalf("set run disk mib: %v", err)
	}
	if reread, _ := store.NewPG(pool).GetRun(ctx, r.ID); reread.DiskMiB != 4096 {
		t.Errorf("after SetRunDiskMiB, disk_mib = %d, want 4096", reread.DiskMiB)
	}
	if got.RunnerTarget != r.RunnerTarget {
		t.Errorf("runner_target = %q, want %q", got.RunnerTarget, r.RunnerTarget)
	}
	if got.SandboxRef != r.SandboxRef {
		t.Errorf("sandbox_ref = %q, want %q", got.SandboxRef, r.SandboxRef)
	}

	// GetRun of an unknown id => ErrNotFound.
	if _, err := store.NewPG(pool).GetRun(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("get unknown run err = %v, want ErrNotFound", err)
	}
}

// TestPG_UpdateRunStateIf_ConditionalTransition is the core state-machine
// guard behind the reaper and the completion watcher. UpdateRunStateIf must:
//   - apply (return true) only when the row is STILL in fromState, and
//   - return false WITHOUT clobbering when the row has already moved to a
//     terminal state (the TOCTOU "someone else won the transition" case).
//
// Both the STOPPED (reaper) and COMPLETED (watcher) targets are covered, plus
// the no-clobber guard which is the security-relevant half: a late reaper tick
// must never overwrite a KILLED run back to STOPPED.
func TestPG_UpdateRunStateIf_ConditionalTransition(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	tests := []struct {
		name      string
		from      types.RunState // precondition state in the WHERE clause
		to        types.RunState // target state
		startAs   types.RunState // the run's actual persisted state
		wantOK    bool           // expected applied result
		wantState types.RunState // expected state after the call
	}{
		{
			name:      "running_to_stopped_applies",
			from:      types.RunRunning,
			to:        types.RunStopped,
			startAs:   types.RunRunning,
			wantOK:    true,
			wantState: types.RunStopped,
		},
		{
			name:      "running_to_completed_applies",
			from:      types.RunRunning,
			to:        types.RunCompleted,
			startAs:   types.RunRunning,
			wantOK:    true,
			wantState: types.RunCompleted,
		},
		{
			name:      "running_to_stopped_no_clobber_when_already_killed",
			from:      types.RunRunning,
			to:        types.RunStopped,
			startAs:   types.RunKilled, // already terminal: precondition fails
			wantOK:    false,
			wantState: types.RunKilled, // must be untouched
		},
		{
			name:      "running_to_completed_no_clobber_when_already_completed",
			from:      types.RunRunning,
			to:        types.RunCompleted,
			startAs:   types.RunCompleted, // watcher fired twice: second is a no-op
			wantOK:    false,
			wantState: types.RunCompleted,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := persistRun(t, ctx, pool, newRun(tc.startAs))

			ok, err := store.NewPG(pool).UpdateRunStateIf(ctx, r.ID, tc.from, tc.to)
			if err != nil {
				t.Fatalf("UpdateRunStateIf: %v", err)
			}
			if ok != tc.wantOK {
				t.Errorf("applied = %v, want %v", ok, tc.wantOK)
			}

			got, err := store.NewPG(pool).GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run: %v", err)
			}
			if got.State != tc.wantState {
				t.Errorf("state after = %q, want %q", got.State, tc.wantState)
			}
		})
	}

	// UpdateRunStateIf against a nonexistent id is a no-op (false, nil) — never
	// an error: the watcher treats "row gone" the same as "lost the race".
	ok, err := store.NewPG(pool).UpdateRunStateIf(ctx, uuid.New(), types.RunRunning, types.RunStopped)
	if err != nil {
		t.Fatalf("UpdateRunStateIf unknown id: %v", err)
	}
	if ok {
		t.Error("UpdateRunStateIf on unknown id applied; want false")
	}
}

// TestPG_UpdateRunStateIfIdle_TOCTOU covers finding N3: the idle-guarded CAS must
// no-op when updated_at has advanced past the snapshot (an active `wardyn attach`
// TouchRun landed between the reaper's scan and its stop), and apply when it has
// not. Guarding only on state=RUNNING (UpdateRunStateIf) would clobber the
// now-active run; UpdateRunStateIfIdle adds the `updated_at <= notAfter` guard.
func TestPG_UpdateRunStateIfIdle_TOCTOU(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	// Case 1 — NOT touched since the snapshot: the stop must APPLY.
	notTouched := persistRun(t, ctx, pool, newRun(types.RunRunning))
	snap1, err := store.NewPG(pool).GetRun(ctx, notTouched.ID)
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	applied, err := store.NewPG(pool).UpdateRunStateIfIdle(ctx, notTouched.ID, types.RunRunning, types.RunStopped, snap1.UpdatedAt)
	if err != nil {
		t.Fatalf("idle CAS (not touched): %v", err)
	}
	if !applied {
		t.Error("idle CAS should APPLY when updated_at == snapshot (run not touched since scan)")
	}
	if got, _ := store.NewPG(pool).GetRun(ctx, notTouched.ID); got.State != types.RunStopped {
		t.Errorf("state after applied idle CAS = %q, want STOPPED", got.State)
	}

	// Case 2 — TOUCHED after the snapshot (active attach keepalive): the stop must
	// NO-OP and leave the run RUNNING.
	touched := persistRun(t, ctx, pool, newRun(types.RunRunning))
	snap2, err := store.NewPG(pool).GetRun(ctx, touched.ID)
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	// Advance updated_at strictly past the snapshot, as TouchRun would (now() is
	// monotonically later, but assert it moved to avoid a same-instant flake).
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at = $1 WHERE id = $2`,
		snap2.UpdatedAt.Add(time.Second), touched.ID); err != nil {
		t.Fatalf("simulate attach touch: %v", err)
	}
	applied, err = store.NewPG(pool).UpdateRunStateIfIdle(ctx, touched.ID, types.RunRunning, types.RunStopped, snap2.UpdatedAt)
	if err != nil {
		t.Fatalf("idle CAS (touched): %v", err)
	}
	if applied {
		t.Error("idle CAS must NO-OP when updated_at advanced past the snapshot (active attach)")
	}
	if got, _ := store.NewPG(pool).GetRun(ctx, touched.ID); got.State != types.RunRunning {
		t.Errorf("touched run state = %q, want RUNNING (left untouched by the no-op)", got.State)
	}

	// Case 3 — already terminal: the idle CAS no-ops on the state guard too (never
	// resurrects/clobbers a KILLED run), matching UpdateRunStateIf.
	killed := persistRun(t, ctx, pool, newRun(types.RunKilled))
	applied, err = store.NewPG(pool).UpdateRunStateIfIdle(ctx, killed.ID, types.RunRunning, types.RunStopped, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("idle CAS (killed): %v", err)
	}
	if applied {
		t.Error("idle CAS must NO-OP when the run is already terminal, even with a generous notAfter")
	}
	if got, _ := store.NewPG(pool).GetRun(ctx, killed.ID); got.State != types.RunKilled {
		t.Errorf("killed run state = %q, want KILLED (untouched)", got.State)
	}
}

// newApproval builds a PENDING approval for run, requested at requestedAt. The
// caller owns persistence via CreateApproval; cleanup rides the run's own
// ON DELETE CASCADE (persistRun's cleanup), so no separate teardown is needed.
func newApproval(runID uuid.UUID, requestedAt time.Time) types.ApprovalRequest {
	return types.ApprovalRequest{
		ID:             uuid.New(),
		RunID:          runID,
		Kind:           types.ApprovalToolCall,
		RequestedScope: json.RawMessage(`{}`),
		State:          types.ApprovalPending,
		RequestedAt:    requestedAt,
	}
}

// TestPG_UpdateRunStateIfIdle_HoldAware covers RL-5, the hold-aware idle
// reaper (long-holds-design.md §2.1: "idle stop never fires while a request
// is open within its wait"). The CAS guard lives inside UpdateRunStateIfIdle
// itself (store.openHoldSQL), not as an earlier skip in the reaper's scan
// loop, so this drives the store method directly exactly as
// TestPG_UpdateRunStateIfIdle_TOCTOU does for the touch guard.
func TestPG_UpdateRunStateIfIdle_HoldAware(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	notAfter := time.Now().UTC().Add(time.Hour) // generous: only the hold should block

	// Case 1 — a PENDING approval well inside the run's wait: the stop must
	// NO-OP, even though the idleness guard alone would let it through.
	openHold := persistRun(t, ctx, pool, func() types.AgentRun {
		r := newRun(types.RunRunning)
		r.WaitBudgetSec = 3600
		return r
	}())
	ap, err := st.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, openHold.ID), newApproval(openHold.ID, time.Now().UTC()))
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}
	applied, err := st.UpdateRunStateIfIdle(ctx, openHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (open hold): %v", err)
	}
	if applied {
		t.Error("idle CAS must NO-OP while a PENDING approval is open within its wait")
	}
	if got, _ := st.GetRun(ctx, openHold.ID); got.State != types.RunRunning {
		t.Errorf("open-hold run state = %q, want RUNNING (left untouched)", got.State)
	}

	// Deciding the approval closes the hold: the SAME idle CAS must now APPLY.
	if _, err := st.DecideApproval(ctx, ap.ID, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "tester@example.com",
	}); err != nil {
		t.Fatalf("decide approval: %v", err)
	}
	applied, err = st.UpdateRunStateIfIdle(ctx, openHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (decided hold): %v", err)
	}
	if !applied {
		t.Error("idle CAS must APPLY once the open approval has been decided")
	}
	if got, _ := st.GetRun(ctx, openHold.ID); got.State != types.RunStopped {
		t.Errorf("decided-hold run state = %q, want STOPPED", got.State)
	}

	// Case 2 — a PENDING approval whose wait has ALREADY elapsed (the sweeper
	// has not yet caught up and expired it): it is no longer "within its wait",
	// so it must NOT block the stop.
	staleHold := persistRun(t, ctx, pool, func() types.AgentRun {
		r := newRun(types.RunRunning)
		r.WaitBudgetSec = 1
		return r
	}())
	if _, err := st.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, staleHold.ID), newApproval(staleHold.ID, time.Now().UTC().Add(-time.Hour))); err != nil {
		t.Fatalf("create stale approval: %v", err)
	}
	applied, err = st.UpdateRunStateIfIdle(ctx, staleHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (stale hold): %v", err)
	}
	if !applied {
		t.Error("idle CAS must APPLY when the only PENDING approval's wait has already elapsed")
	}

	// Case 3 — a PENDING approval with NO run-scoped bound (wait_budget_sec 0,
	// ends_at NULL — a run created before migration 0072, or one with neither
	// set): openHoldSQL's LEAST(...) is NULL, which reads as "still open" (the
	// deployment's own approval-expiry ceiling reaps it, not the idle reaper).
	noBoundHold := persistRun(t, ctx, pool, newRun(types.RunRunning)) // WaitBudgetSec 0, EndsAt nil
	if _, err := st.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, noBoundHold.ID), newApproval(noBoundHold.ID, time.Now().UTC())); err != nil {
		t.Fatalf("create no-bound approval: %v", err)
	}
	applied, err = st.UpdateRunStateIfIdle(ctx, noBoundHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (no-bound hold): %v", err)
	}
	if applied {
		t.Error("idle CAS must NO-OP for a PENDING approval with no run-scoped expiry (NULL reads as open)")
	}

	// Case 4 — ends_at is the binding bound: a long wait, but the run's end has
	// already passed, so min(requested_at+wait, ends_at) is in the past and the
	// request is no longer open. The stop must APPLY.
	past := time.Now().UTC().Add(-time.Minute)
	endedHold := persistRun(t, ctx, pool, func() types.AgentRun {
		r := newRun(types.RunRunning)
		r.WaitBudgetSec = 3600
		r.EndsAt = &past
		return r
	}())
	if _, err := st.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, endedHold.ID), newApproval(endedHold.ID, time.Now().UTC())); err != nil {
		t.Fatalf("create ended-run approval: %v", err)
	}
	applied, err = st.UpdateRunStateIfIdle(ctx, endedHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (ended-run hold): %v", err)
	}
	if !applied {
		t.Error("idle CAS must APPLY when the run's ends_at has passed, even inside wait_budget_sec")
	}

	// Case 5 — ends_at alone bounds the request (no wait): the end is still in
	// the future, so the request is open and the stop must NO-OP.
	future := time.Now().UTC().Add(time.Hour)
	endOnlyHold := persistRun(t, ctx, pool, func() types.AgentRun {
		r := newRun(types.RunRunning)
		r.EndsAt = &future
		return r
	}())
	if _, err := st.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, endOnlyHold.ID), newApproval(endOnlyHold.ID, time.Now().UTC())); err != nil {
		t.Fatalf("create end-only approval: %v", err)
	}
	applied, err = st.UpdateRunStateIfIdle(ctx, endOnlyHold.ID, types.RunRunning, types.RunStopped, notAfter)
	if err != nil {
		t.Fatalf("idle CAS (end-only hold): %v", err)
	}
	if applied {
		t.Error("idle CAS must NO-OP while a PENDING approval is open before the run's ends_at")
	}
}

// keepRun persists a RUNNING run and then, in a second write (CreateRun never
// accepts lost_at/lost_reason/ends_at), stamps it with the given kept mark —
// exactly the row shape a lease-swept or lost run has when stopKeptRun reads it.
func keepRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, lostAt *time.Time, lostReason types.LostReason, endsAt *time.Time) types.AgentRun {
	t.Helper()
	r := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at=$2, lost_reason=$3, ends_at=$4 WHERE id=$1`,
		r.ID, lostAt, string(lostReason), endsAt); err != nil {
		t.Fatalf("stamp kept mark: %v", err)
	}
	got, err := store.NewPG(pool).GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	return got
}

// TestPG_StopKeptRunIf_ConditionalTransition is F04 CHECK (d): StopKeptRunIf
// must apply the destructive RUNNING->terminal transition only when the row
// STILL carries the exact kept mark (lost_at, lost_reason, ends_at) the caller
// read, on top of the state='RUNNING' guard UpdateRunStateIf already has. A
// stale lease-sweep row — read before an extension, a revive or a fresher end
// landed — must no-op instead of tearing the run down (the F04 TOCTOU).
func TestPG_StopKeptRunIf_ConditionalTransition(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)

	now := time.Now().UTC()
	lostAt := now.Add(-time.Hour)
	endsAt := now.Add(-time.Minute)

	t.Run("applies_on_the_same_mark", func(t *testing.T) {
		r := keepRun(t, ctx, pool, &lostAt, types.LostOutage, &endsAt)
		ok, err := st.StopKeptRunIf(ctx, r.ID, types.RunStopped, &lostAt, types.LostOutage, &endsAt)
		if err != nil || !ok {
			t.Fatalf("StopKeptRunIf = %v, %v; want applied", ok, err)
		}
		if got, _ := st.GetRun(ctx, r.ID); got.State != types.RunStopped {
			t.Errorf("state = %q, want STOPPED", got.State)
		}
	})

	t.Run("noops_on_a_changed_ends_at", func(t *testing.T) {
		r := keepRun(t, ctx, pool, &lostAt, types.LostOutage, &endsAt)
		staleEnds := endsAt.Add(-time.Hour) // the caller's stale read
		ok, err := st.StopKeptRunIf(ctx, r.ID, types.RunStopped, &lostAt, types.LostOutage, &staleEnds)
		if err != nil {
			t.Fatalf("StopKeptRunIf: %v", err)
		}
		if ok {
			t.Error("StopKeptRunIf applied despite a changed ends_at; a stale sweep must never win")
		}
		if got, _ := st.GetRun(ctx, r.ID); got.State != types.RunRunning {
			t.Errorf("state = %q, want RUNNING (untouched)", got.State)
		}
	})

	t.Run("noops_on_a_cleared_lost_at", func(t *testing.T) {
		r := keepRun(t, ctx, pool, nil, "", &endsAt) // a revive already cleared lost_at
		ok, err := st.StopKeptRunIf(ctx, r.ID, types.RunStopped, &lostAt, types.LostOutage, &endsAt)
		if err != nil {
			t.Fatalf("StopKeptRunIf: %v", err)
		}
		if ok {
			t.Error("StopKeptRunIf applied despite a cleared lost_at (revived); a stale sweep must never win")
		}
		if got, _ := st.GetRun(ctx, r.ID); got.State != types.RunRunning {
			t.Errorf("state = %q, want RUNNING (untouched)", got.State)
		}
	})

	t.Run("noops_on_a_different_lost_reason", func(t *testing.T) {
		r := keepRun(t, ctx, pool, &lostAt, types.LostReboot, &endsAt)
		ok, err := st.StopKeptRunIf(ctx, r.ID, types.RunStopped, &lostAt, types.LostOutage, &endsAt)
		if err != nil {
			t.Fatalf("StopKeptRunIf: %v", err)
		}
		if ok {
			t.Error("StopKeptRunIf applied despite a different lost_reason; a stale sweep must never win")
		}
		if got, _ := st.GetRun(ctx, r.ID); got.State != types.RunRunning {
			t.Errorf("state = %q, want RUNNING (untouched)", got.State)
		}
	})

	t.Run("noops_when_already_terminal", func(t *testing.T) {
		r := keepRun(t, ctx, pool, &lostAt, types.LostOutage, &endsAt)
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state=$1 WHERE id=$2`, string(types.RunKilled), r.ID); err != nil {
			t.Fatalf("force killed: %v", err)
		}
		ok, err := st.StopKeptRunIf(ctx, r.ID, types.RunStopped, &lostAt, types.LostOutage, &endsAt)
		if err != nil {
			t.Fatalf("StopKeptRunIf: %v", err)
		}
		if ok {
			t.Error("StopKeptRunIf applied over a concurrent kill's outcome; state=RUNNING must still be required")
		}
	})
}

// TestPG_ListRuns_ReaperCandidateQuery exercises the query shape the idle reaper
// relies on (internal/lifecycle): it lists runs, then selects RUNNING runs whose
// updated_at is older than the idle threshold. We backdate one run's updated_at
// to make it a candidate, keep a second RUNNING run fresh, and leave a third in
// a terminal state — then assert ListRuns returns all of OUR rows and that
// candidate filtering (the reaper's predicate: state==RUNNING && idle>threshold)
// picks exactly the stale RUNNING run.
func TestPG_ListRuns_ReaperCandidateQuery(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	// Stale RUNNING run: the reaper SHOULD treat this as an idle candidate.
	stale := persistRun(t, ctx, pool, newRun(types.RunRunning))
	// Fresh RUNNING run: too recently active to reap.
	fresh := persistRun(t, ctx, pool, newRun(types.RunRunning))
	// Terminal run: never a reap candidate regardless of age.
	terminal := persistRun(t, ctx, pool, newRun(types.RunStopped))

	// Backdate the stale run's updated_at by an hour. agent_runs has no update
	// trigger, so a direct UPDATE is the canonical way to simulate idleness
	// (the reaper measures idle = now - updated_at). Also backdate the terminal
	// run so age alone would tempt a naive reaper — state must still exclude it.
	threshold := 10 * time.Minute
	staleAt := time.Now().UTC().Add(-time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at=$1 WHERE id=$2`, staleAt, stale.ID); err != nil {
		t.Fatalf("backdate stale run: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at=$1 WHERE id=$2`, staleAt, terminal.ID); err != nil {
		t.Fatalf("backdate terminal run: %v", err)
	}

	all, err := store.NewPG(pool).ListRuns(ctx)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}

	// Index our rows out of the shared listing; never assume an empty DB.
	byID := make(map[uuid.UUID]types.AgentRun, len(all))
	for _, r := range all {
		byID[r.ID] = r
	}
	for _, want := range []uuid.UUID{stale.ID, fresh.ID, terminal.ID} {
		if _, ok := byID[want]; !ok {
			t.Fatalf("ListRuns omitted run %s we created", want)
		}
	}

	// Apply the reaper's candidate predicate over the listing and assert the
	// exact membership among OUR rows.
	now := time.Now().UTC()
	isCandidate := func(r types.AgentRun) bool {
		return r.State == types.RunRunning && now.Sub(r.UpdatedAt) > threshold
	}
	if !isCandidate(byID[stale.ID]) {
		t.Errorf("stale RUNNING run (idle %v) not selected as reap candidate", now.Sub(byID[stale.ID].UpdatedAt))
	}
	if isCandidate(byID[fresh.ID]) {
		t.Errorf("fresh RUNNING run wrongly selected as reap candidate")
	}
	if isCandidate(byID[terminal.ID]) {
		t.Errorf("terminal (STOPPED) run wrongly selected as reap candidate")
	}

	// ListRuns is ordered newest-first by created_at; verify monotonic ordering
	// across the full listing (a broken ORDER BY would scramble the UI feed).
	for i := 1; i < len(all); i++ {
		if all[i-1].CreatedAt.Before(all[i].CreatedAt) {
			t.Fatalf("ListRuns not in DESC created_at order at index %d: %v before %v",
				i, all[i-1].CreatedAt, all[i].CreatedAt)
		}
	}
}

// TestPG_TouchRun_Keepalive asserts the activity keepalive the interactive-
// attach handler calls actually bumps updated_at forward (so a reaper measuring
// idleness by updated_at will not stop an attached run), and that TouchRun on an
// unknown id returns ErrNotFound. This backs the never-reap-while-attached fix.
func TestPG_TouchRun_Keepalive(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	r := persistRun(t, ctx, pool, newRun(types.RunRunning))

	// Backdate updated_at to simulate a run that has gone idle.
	old := time.Now().UTC().Add(-time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at=$1 WHERE id=$2`, old, r.ID); err != nil {
		t.Fatalf("backdate run: %v", err)
	}

	before, err := store.NewPG(pool).GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("get run before touch: %v", err)
	}

	if err := store.NewPG(pool).TouchRun(ctx, r.ID); err != nil {
		t.Fatalf("touch run: %v", err)
	}

	after, err := store.NewPG(pool).GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("get run after touch: %v", err)
	}
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Errorf("updated_at not advanced by TouchRun: before=%v after=%v", before.UpdatedAt, after.UpdatedAt)
	}
	// TouchRun must not disturb any other field.
	if after.State != before.State {
		t.Errorf("TouchRun changed state: %q -> %q", before.State, after.State)
	}

	// Unknown id => ErrNotFound.
	if err := store.NewPG(pool).TouchRun(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("touch unknown run err = %v, want ErrNotFound", err)
	}
}

// TestPG_TouchRun_RefusesATerminalRun pins the guard that bounds the
// killed-run liveness gate's five-minute tail-upload grace.
//
// That grace is measured from agent_runs.updated_at, and TouchRun is called by
// the UI relay, the attach pumps and the SSH channel keepalives BEFORE any of
// them refuse a non-RUNNING run — so an authenticated caller could keep a
// TERMINAL run's row fresh indefinitely and hold the /internal/* upload door
// open for as long as they liked. The bound belongs in the shared writer, not
// in each of those four callers: one WHERE clause closes every lane at once,
// and a caller that appears later inherits it.
//
// A refused touch is ErrNotFound, which every caller already discards — a
// keepalive for a run that has ended is a no-op by definition.
func TestPG_TouchRun_RefusesATerminalRun(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	for _, st := range []types.RunState{types.RunKilled, types.RunFailed, types.RunCompleted, types.RunStopped} {
		t.Run(string(st), func(t *testing.T) {
			r := persistRun(t, ctx, pool, newRun(st))
			// The terminal transition is what starts the grace clock; backdate
			// updated_at to stand in for one that happened a while ago.
			at := time.Now().UTC().Add(-time.Hour)
			if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at=$1 WHERE id=$2`, at, r.ID); err != nil {
				t.Fatalf("backdate run: %v", err)
			}
			before, err := pg.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run before touch: %v", err)
			}

			if err := pg.TouchRun(ctx, r.ID); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("TouchRun on a %s run err = %v, want ErrNotFound", st, err)
			}

			after, err := pg.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run after touch: %v", err)
			}
			if !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("a %s run's updated_at moved on a keepalive touch: before=%v after=%v — the tail-upload "+
					"grace is measured from this column, so a caller could hold the /internal/* door open forever",
					st, before.UpdatedAt, after.UpdatedAt)
			}
		})
	}

	// NEGATIVE CONTROL: every state a live run can be in still touches, so the
	// idle reaper keeps seeing attach/relay/SSH activity.
	for _, st := range types.NonTerminalRunStates {
		t.Run("live "+string(st), func(t *testing.T) {
			r := persistRun(t, ctx, pool, newRun(st))
			if _, err := pool.Exec(ctx, `UPDATE agent_runs SET updated_at=$1 WHERE id=$2`,
				time.Now().UTC().Add(-time.Hour), r.ID); err != nil {
				t.Fatalf("backdate run: %v", err)
			}
			before, err := pg.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run before touch: %v", err)
			}
			if err := pg.TouchRun(ctx, r.ID); err != nil {
				t.Fatalf("TouchRun on a %s run: %v", st, err)
			}
			after, err := pg.GetRun(ctx, r.ID)
			if err != nil {
				t.Fatalf("get run after touch: %v", err)
			}
			if !after.UpdatedAt.After(before.UpdatedAt) {
				t.Errorf("a %s run's keepalive no longer advances updated_at — the idle reaper would stop an "+
					"actively attached run", st)
			}
		})
	}
}

// TestPG_GrantPersistence_RoundTrip covers the credential-grant store: a created
// grant round-trips through ListGrantsByRun with its JSON spec intact, scoped to
// its run (and not to a sibling run). Grants are the eligibility records the
// broker checks before minting, so a spec that did not survive the JSONB
// round-trip would silently widen or lose scope.
func TestPG_GrantPersistence_RoundTrip(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	owner := persistRun(t, ctx, pool, newRun(types.RunRunning))
	other := persistRun(t, ctx, pool, newRun(types.RunRunning))

	g := types.CredentialGrant{
		ID:        uuid.New(),
		RunID:     owner.ID,
		CreatedAt: time.Now().UTC(),
		Spec: types.GrantSpec{
			Kind:             types.GrantGitHubToken,
			Scope:            json.RawMessage(`{"repos":["octocat/Hello-World"],"permissions":{"contents":"read"}}`),
			TTLSeconds:       3600,
			RequiresApproval: true,
		},
	}
	if _, err := store.NewPG(pool).CreateGrant(ctx, g); err != nil {
		t.Fatalf("create grant: %v", err)
	}

	// Scoped listing: present for its run, absent from a sibling run.
	mine, err := store.NewPG(pool).ListGrantsByRun(ctx, owner.ID)
	if err != nil {
		t.Fatalf("list grants for owner: %v", err)
	}
	var got types.CredentialGrant
	for _, lg := range mine {
		if lg.ID == g.ID {
			got = lg
		}
	}
	if got.ID != g.ID {
		t.Fatalf("grant %s not in ListGrantsByRun(%s)", g.ID, owner.ID)
	}
	if got.RunID != owner.ID {
		t.Errorf("grant run_id = %s, want %s", got.RunID, owner.ID)
	}
	if got.Spec.Kind != types.GrantGitHubToken {
		t.Errorf("grant kind = %q, want github_token", got.Spec.Kind)
	}
	if got.Spec.TTLSeconds != 3600 {
		t.Errorf("grant ttl = %d, want 3600", got.Spec.TTLSeconds)
	}
	if !got.Spec.RequiresApproval {
		t.Error("grant requires_approval = false, want true")
	}
	// The kind-specific scope JSON must survive the JSONB round-trip byte-for-meaning.
	var gotScope, wantScope map[string]any
	if err := json.Unmarshal(got.Spec.Scope, &gotScope); err != nil {
		t.Fatalf("unmarshal got scope: %v", err)
	}
	if err := json.Unmarshal(g.Spec.Scope, &wantScope); err != nil {
		t.Fatalf("unmarshal want scope: %v", err)
	}
	if repos, ok := gotScope["repos"].([]any); !ok || len(repos) != 1 || repos[0] != "octocat/Hello-World" {
		t.Errorf("grant scope repos = %v, want [octocat/Hello-World]", gotScope["repos"])
	}

	otherGrants, err := store.NewPG(pool).ListGrantsByRun(ctx, other.ID)
	if err != nil {
		t.Fatalf("list grants for other: %v", err)
	}
	for _, lg := range otherGrants {
		if lg.ID == g.ID {
			t.Errorf("grant %s leaked into a sibling run's listing", g.ID)
		}
	}

	// A run with no grants lists EMPTY, never nil — the store's "empty, never
	// nil" List* contract, which is what keeps the API's JSON `[]` and not
	// `null`. Pins the one behaviour the shared collect helper carries.
	none, err := store.NewPG(pool).ListGrantsByRun(ctx, uuid.New())
	if err != nil {
		t.Fatalf("list grants for a run with none: %v", err)
	}
	if none == nil {
		t.Error("ListGrantsByRun with no matching rows = nil, want empty slice")
	}
}

// TestPG_ApprovalPersistence_RoundTrip covers approval persistence + the state
// filter on ListApprovals: a created PENDING approval round-trips through
// GetApproval (scope + grant linkage intact) and is returned by the PENDING
// filter but not by the APPROVED filter. This complements the single-decision
// test in store_pg_test.go (which covers the DecideApproval transition itself).
func TestPG_ApprovalPersistence_RoundTrip(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	run := persistRun(t, ctx, pool, newRun(types.RunRunning))

	// A grant the approval links back to (grant_id is a nullable FK).
	g := types.CredentialGrant{
		ID:        uuid.New(),
		RunID:     run.ID,
		CreatedAt: time.Now().UTC(),
		Spec:      types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{}`), TTLSeconds: 600},
	}
	if _, err := store.NewPG(pool).CreateGrant(ctx, g); err != nil {
		t.Fatalf("create grant: %v", err)
	}

	ap := types.ApprovalRequest{
		ID:             uuid.New(),
		RunID:          run.ID,
		GrantID:        &g.ID,
		Kind:           types.ApprovalCredential,
		RequestedScope: json.RawMessage(`{"kind":"github_token","repos":["octocat/Hello-World"]}`),
		State:          types.ApprovalPending,
		RequestedAt:    time.Now().UTC(),
	}
	if _, err := store.NewPG(pool).CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, ap.RunID), ap); err != nil {
		t.Fatalf("create approval: %v", err)
	}

	got, err := store.NewPG(pool).GetApproval(ctx, ap.ID)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}
	if got.RunID != run.ID {
		t.Errorf("approval run_id = %s, want %s", got.RunID, run.ID)
	}
	if got.GrantID == nil || *got.GrantID != g.ID {
		t.Errorf("approval grant_id = %v, want %s", got.GrantID, g.ID)
	}
	if got.Kind != types.ApprovalCredential {
		t.Errorf("approval kind = %q, want credential", got.Kind)
	}
	if got.State != types.ApprovalPending {
		t.Errorf("approval state = %q, want PENDING", got.State)
	}
	// RequestedScope must survive verbatim — it is EXACTLY what the approver saw.
	var gotScope, wantScope map[string]any
	if err := json.Unmarshal(got.RequestedScope, &gotScope); err != nil {
		t.Fatalf("unmarshal got scope: %v", err)
	}
	if err := json.Unmarshal(ap.RequestedScope, &wantScope); err != nil {
		t.Fatalf("unmarshal want scope: %v", err)
	}
	if gotScope["kind"] != "github_token" {
		t.Errorf("approval scope kind = %v, want github_token", gotScope["kind"])
	}

	// State filter: present under PENDING, absent under APPROVED.
	pending, err := store.NewPG(pool).ListApprovals(ctx, types.ApprovalPending)
	if err != nil {
		t.Fatalf("list pending approvals: %v", err)
	}
	if !containsApproval(pending, ap.ID) {
		t.Errorf("approval %s missing from PENDING listing", ap.ID)
	}

	approved, err := store.NewPG(pool).ListApprovals(ctx, types.ApprovalApproved)
	if err != nil {
		t.Fatalf("list approved approvals: %v", err)
	}
	if containsApproval(approved, ap.ID) {
		t.Errorf("PENDING approval %s wrongly returned by APPROVED filter", ap.ID)
	}

	// Empty filter lists all states; our PENDING row must be in it.
	all, err := store.NewPG(pool).ListApprovals(ctx, "")
	if err != nil {
		t.Fatalf("list all approvals: %v", err)
	}
	if !containsApproval(all, ap.ID) {
		t.Errorf("approval %s missing from unfiltered listing", ap.ID)
	}

	// Unknown approval id => ErrNotFound.
	if _, err := store.NewPG(pool).GetApproval(ctx, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("get unknown approval err = %v, want ErrNotFound", err)
	}
}

// containsApproval reports whether id appears in the approval slice.
func containsApproval(aps []types.ApprovalRequest, id uuid.UUID) bool {
	for _, a := range aps {
		if a.ID == id {
			return true
		}
	}
	return false
}

// TestPG_CountActiveRunsBy is the governance quota's one store read, against
// REAL Postgres — the api-layer tests drive a fake, so nothing else proves the
// `state = ANY($2)` binding works at all (a []string that did not bind as
// text[] would count zero and make every cap silently unlimited).
//
// Isolated by a unique creator, so it asserts only on rows it created and is
// safe against a shared DB.
func TestPG_CountActiveRunsBy(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	me := "quota-" + uuid.NewString() + "@example.com"

	count := func(t *testing.T, who string) int {
		t.Helper()
		n, err := pg.CountActiveRunsBy(ctx, who)
		if err != nil {
			t.Fatalf("count active runs: %v", err)
		}
		return n
	}

	if got := count(t, me); got != 0 {
		t.Fatalf("a creator with no runs = %d, want 0", got)
	}

	// One row per state, so the partition is exercised end to end rather than
	// on the two states a happy path happens to produce.
	var wantActive int
	for _, st := range []types.RunState{
		types.RunPending, types.RunStarting, types.RunRunning, types.RunWaiting,
		types.RunCompleted, types.RunFailed, types.RunKilled, types.RunStopped, types.RunArchived,
	} {
		r := newRun(st)
		r.CreatedBy = me
		persistRun(t, ctx, pool, r)
		if !st.IsTerminal() {
			wantActive++
		}
	}
	if got := count(t, me); got != wantActive {
		t.Errorf("active = %d, want %d — the non-terminal predicate and IsTerminal disagree in SQL", got, wantActive)
	}

	// Scoped to the creator: another human's active runs are not this one's.
	other := newRun(types.RunRunning)
	other.CreatedBy = "someone-else-" + uuid.NewString()
	persistRun(t, ctx, pool, other)
	if got := count(t, me); got != wantActive {
		t.Errorf("active = %d after ANOTHER creator's run, want %d — the count is not creator-scoped", got, wantActive)
	}
	if got := count(t, other.CreatedBy); got != 1 {
		t.Errorf("the other creator's active = %d, want 1", got)
	}
}
