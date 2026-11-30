// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the approval policy stamp under concurrency: a decision and a policy write serialise
// on the subject's lock in both commit orders, for the run's proxy and for an MCP server; an abandon that commits
// first keeps a poll from closing; raises with one stamp meet the PENDING index once, raises of different subjects
// never; two stale decisions close a row once; an exempt raise takes no subject lock. Each held writer is a
// transaction on this goroutine, the contender runs on its own, and the test waits until Postgres reports the
// contender queued behind the holder. The fixtures are in approval_policy_pg_test.go. Guarded by WARDYN_TEST_PG;
// skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// apAwaitBlocked returns once another backend waits on a lock tx holds, and fails the test if done closes first or
// nothing queues within ten seconds. It reads pg_stat_activity through tx itself, so the test asks its pool for no
// second connection while it holds one.
func apAwaitBlocked(t *testing.T, ctx context.Context, tx pgx.Tx, done <-chan struct{}, what string) {
	t.Helper()
	var holder int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatalf("holder pid: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := tx.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatalf("clear the activity snapshot: %v", err)
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatalf("read lock waiters: %v", err)
		}
		if waiting {
			return
		}
		select {
		case <-done:
			t.Fatalf("%s finished without waiting on the held lock", what)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never queued behind the held lock", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// apProbeApprovalUnlocked proves that a decision queued behind tx's subject lock is queued at its own subject lock,
// not inside the fence. The fence also locks the subject, but only once the decision's UPDATE already holds the
// approval row. So while the decision waits, tx locks that row with NOWAIT: success means the waiting decision does
// not hold it yet, so it took the subject lock first. A decision that skipped its own subject lock would wait in
// the fence holding the row, and the probe would fail with 55P03. Call it after apAwaitBlocked and before tx
// releases the subject.
func apProbeApprovalUnlocked(t *testing.T, ctx context.Context, tx pgx.Tx, id uuid.UUID, what string) {
	t.Helper()
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM approvals WHERE id = $1 FOR UPDATE NOWAIT`, id).Scan(&one); err != nil {
		t.Fatalf("%s already holds the approval row while it waits on the subject (%s): %v; want it queued at the subject lock first",
			what, apSQLState(err), err)
	}
}

// apHoldDecide opens a transaction that decides approval id as DecideApproval does, and leaves it open: the
// subject's share lock (lockSQL, with $1 the run), then the UPDATE, which the fence passes on a current row.
func apHoldDecide(t *testing.T, ctx context.Context, pool *pgxpool.Pool, lockSQL string, runID, id uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, lockSQL, runID); err != nil {
		t.Fatalf("lock the subject: %v", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE approvals SET state = 'APPROVED', decided_at = now(), decided_by = 'u'
		WHERE id = $1 AND state = 'PENDING'`, id)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("held decide: %v, %d rows; want the current row approved", err, tag.RowsAffected())
	}
	return tx
}

// apMCPRestartingRow is a run whose server srvA's sandbox (ordinal 0) was ready with digest m1 when its proxy
// raised a tool call, stamped (0, m1, srvA), and is now restarting, before the new sandbox's digest is recorded.
func apMCPRestartingRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (uuid.UUID, types.ApprovalRequest) {
	t.Helper()
	runID := apRun(t, ctx, pool, apGens(), "jti-a", "1:enforced")
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	row := apMustCreate(t, apMCP(ctx, runID, "srvA", "jti-a"), store.NewPG(pool), runID, types.ApprovalToolCall, "tool.example.com")
	if apStampOf(row) != (types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvA"}) {
		t.Fatalf("raise: %+v; want (0, m1, srvA)", apStampOf(row))
	}
	if _, err := pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET state = 'restarting' WHERE run_id = $1`, runID); err != nil {
		t.Fatalf("restart: %v", err)
	}
	return runID, row
}

// TestPG_ApprovalDecideWaitsForARunAdvance: an advance holds the run row FOR UPDATE; a decision of a (1, d1) row
// waits for it at its own subject lock, not inside the fence, then reads the committed generation 2 and is refused,
// the row closed.
func TestPG_ApprovalDecideWaitsForARunAdvance(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	row := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "order.example.com")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR UPDATE`, runID); err != nil {
		t.Fatalf("lock the run: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'd2', policy_generations = $2::jsonb WHERE id = $1`,
		runID, apGens("1:T1", "2:edit-a")); err != nil {
		t.Fatalf("advance: %v", err)
	}
	var got types.ApprovalRequest
	var derr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, derr = pg.DecideApproval(ctx, row.ID, apApprove)
	}()
	apAwaitBlocked(t, ctx, tx, done, "the decision")
	apProbeApprovalUnlocked(t, ctx, tx, row.ID, "the decision")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the advance: %v", err)
	}
	<-done
	refusal := asPolicyChanged(t, derr)
	if got.State != types.ApprovalCancelled || refusal.RaisedGeneration != 1 || refusal.CurrentGeneration != 2 || refusal.CurrentDigest != "d2" {
		t.Errorf("decide after the advance: %+v, %+v; want closed with generation 2 current", got, refusal)
	}
}

// TestPG_ApprovalAdvanceWaitsForADecide: a decision holds the run row's share lock to its commit; the store's
// advance waits for it, so the decision lands under generation 1 and the advance after it.
func TestPG_ApprovalAdvanceWaitsForADecide(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	row := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "order.example.com")
	tx := apHoldDecide(t, ctx, pool, `SELECT 1 FROM agent_runs WHERE id = $1 FOR SHARE`, runID, row.ID)
	var gen int
	var aerr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		gen, aerr = pg.AdvanceRunPolicyGeneration(ctx, runID, store.PolicySlot{Generation: 1}, "d2", []string{"T1"}, "edit-a", nil)
	}()
	apAwaitBlocked(t, ctx, tx, done, "the advance")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the decision: %v", err)
	}
	<-done
	if aerr != nil || gen != 2 {
		t.Fatalf("advance after the decision: %d, %v; want generation 2", gen, aerr)
	}
	if got := apRead(t, ctx, pg, row.ID); got.State != types.ApprovalApproved {
		t.Errorf("the decided row: %s, want APPROVED", got.State)
	}
}

// TestPG_ApprovalDecideWaitsForAnMCPDigestWrite: RecordMCPSandboxCreated's UPDATE, held with a new digest m2, makes
// a decision of a (0, m1, srvA) row wait at its own subject lock, not inside the fence; the decision then refuses
// with the sandbox's m2 and key.
func TestPG_ApprovalDecideWaitsForAnMCPDigestWrite(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, row := apMCPRestartingRow(t, ctx, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `UPDATE run_mcp_sandboxes SET relay_addr = '', policy_digest = 'm2', proxy_config_sealed = NULL,
		updated_at = now() WHERE run_id = $1 AND ordinal = 0 AND state IN ('starting', 'restarting')`, runID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("held digest write: %v, %d rows", err, tag.RowsAffected())
	}
	var got types.ApprovalRequest
	var derr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, derr = pg.DecideApproval(ctx, row.ID, apDeny)
	}()
	apAwaitBlocked(t, ctx, tx, done, "the decision")
	apProbeApprovalUnlocked(t, ctx, tx, row.ID, "the decision")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the digest write: %v", err)
	}
	<-done
	refusal := asPolicyChanged(t, derr)
	if got.State != types.ApprovalCancelled || refusal.MCPServer != "srvA" || refusal.RaisedDigest != "m1" || refusal.CurrentDigest != "m2" {
		t.Errorf("decide after the digest write: %+v, %+v; want closed with srvA's m2", got, refusal)
	}
}

// TestPG_ApprovalMCPDigestWriteWaitsForADecide: a decision of a (0, m1, srvA) row holds the server's sandbox rows'
// share lock to its commit; RecordMCPSandboxCreated waits for it, so the decision lands under m1 and m2 after it.
func TestPG_ApprovalMCPDigestWriteWaitsForADecide(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, row := apMCPRestartingRow(t, ctx, pool)
	tx := apHoldDecide(t, ctx, pool, `SELECT 1 FROM run_mcp_sandboxes WHERE run_id = $1 AND server_key = 'srvA' FOR SHARE`, runID, row.ID)
	var ok bool
	var rerr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		ok, rerr = pg.RecordMCPSandboxCreated(ctx, runID, 0, store.MCPSandboxCreated{PolicyDigest: "m2"})
	}()
	apAwaitBlocked(t, ctx, tx, done, "the digest write")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the decision: %v", err)
	}
	<-done
	if rerr != nil || !ok {
		t.Fatalf("digest write after the decision: %v, %v; want it applied", ok, rerr)
	}
	if got := apRead(t, ctx, pg, row.ID); got.State != types.ApprovalApproved {
		t.Errorf("the decided row: %s, want APPROVED", got.State)
	}
	var digest string
	if err := pool.QueryRow(ctx, `SELECT policy_digest FROM run_mcp_sandboxes WHERE run_id = $1`, runID).Scan(&digest); err != nil || digest != "m2" {
		t.Errorf("sandbox digest: %q, %v; want m2", digest, err)
	}
}

// TestPG_ApprovalFenceTakesTheSubjectLock: the fence itself takes the subject's share lock. A bare UPDATE of
// a current row to APPROVED, with no lock of its own, waits behind a writer holding the run row (a run-proxy row)
// or the server's sandbox rows (an MCP row), and lands once that writer commits.
func TestPG_ApprovalFenceTakesTheSubjectLock(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	runRow := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "agent.example.com")
	mcpRow := apMustCreate(t, apMCP(ctx, runID, "srvA", "jti-a"), pg, runID, types.ApprovalToolCall, "server.example.com")
	for _, c := range []struct {
		name, lockSQL string
		id            uuid.UUID
	}{
		{"run-proxy row", `SELECT 1 FROM agent_runs WHERE id = $1 FOR UPDATE`, runRow.ID},
		{"MCP row", `SELECT 1 FROM run_mcp_sandboxes WHERE run_id = $1 AND server_key = 'srvA' FOR UPDATE`, mcpRow.ID},
	} {
		apFenceWaitsBehind(t, ctx, pool, c.name, c.lockSQL, runID, c.id)
		if got := apRead(t, ctx, pg, c.id); got.State != types.ApprovalApproved {
			t.Errorf("%s: %s after the holder committed, want APPROVED", c.name, got.State)
		}
	}
}

func apFenceWaitsBehind(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name, lockSQL string, runID, id uuid.UUID) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("%s: begin: %v", name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, lockSQL, runID); err != nil {
		t.Fatalf("%s: hold the subject: %v", name, err)
	}
	var uerr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, uerr = pool.Exec(ctx, `UPDATE approvals SET state = 'APPROVED', decided_at = now(), decided_by = 'u' WHERE id = $1`, id)
	}()
	apAwaitBlocked(t, ctx, tx, done, name+": the bare decide")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("%s: commit the holder: %v", name, err)
	}
	<-done
	if uerr != nil {
		t.Errorf("%s: bare decide after the holder: %v", name, uerr)
	}
}

// TestPG_ApprovalAbandonBeforeTheCloseLeavesItOpen: an abandon holding the run row makes a stale (1, d1) row
// current again; the raiser's poll waits for it, and its close then finds the row current and leaves it open. A
// decision after it lands.
func TestPG_ApprovalAbandonBeforeTheCloseLeavesItOpen(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	row := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "abandon.example.com")
	apEditInPlace(t, ctx, pool, runID)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR UPDATE`, runID); err != nil {
		t.Fatalf("lock the run: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'd1', policy_generations = $2::jsonb WHERE id = $1`,
		runID, apGens("1:T1", "2:edit-a!")); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	var got types.ApprovalRequest
	var closed bool
	var perr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		got, closed, perr = pg.ReconcilePolicyStale(raise, row.ID, runID, types.ApprovalEgressDomain)
	}()
	apAwaitBlocked(t, ctx, tx, done, "the poll's close")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the abandon: %v", err)
	}
	<-done
	if perr != nil || closed || got.State != types.ApprovalPending || got.PolicyChanged {
		t.Fatalf("poll after the abandon: %+v, closed=%v, %v; want the row open and current", got, closed, perr)
	}
	if got, err := pg.DecideApproval(ctx, row.ID, apApprove); err != nil || got.State != types.ApprovalApproved {
		t.Errorf("decide after the abandon: %+v, %v; want APPROVED", got, err)
	}
}

// apRaceN runs f(i) for i in [0, n) on n goroutines released together, and waits for all of them.
func apRaceN(n int, f func(i int)) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			f(i)
		}(i)
	}
	close(start)
	wg.Wait()
}

// TestPG_ApprovalConcurrentRaisesOneStamp: two raises of one scope under one stamp, racing, write one row:
// the other meets the PENDING index (23505, ErrDuplicatePending).
func TestPG_ApprovalConcurrentRaisesOneStamp(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	errs := make([]error, 2)
	apRaceN(2, func(i int) { _, errs[i] = apCreate(raise, pg, runID, types.ApprovalEgressDomain, "race.example.com") })
	won, dup := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, store.ErrDuplicatePending):
			dup++
		default:
			t.Errorf("raise: %v", err)
		}
	}
	if won != 1 || dup != 1 || apCount(t, ctx, pool, runID) != 1 {
		t.Errorf("won=%d duplicate=%d rows=%d; want one row and one ErrDuplicatePending", won, dup, apCount(t, ctx, pool, runID))
	}
}

// TestPG_ApprovalConcurrentRaisesAcrossSubjects: the run's proxy and two MCP servers whose digests
// all equal d1 raise identical scope bytes at once. The stamps differ in generation or key, so every raise writes
// its own row and none meets the index.
func TestPG_ApprovalConcurrentRaisesAcrossSubjects(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID := apRun(t, ctx, pool, apGens(), "T1", "1:enforced")
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "d1", "jti-a", "")
	apSandbox(t, ctx, pool, runID, 1, "srvB", "ready", "d1", "jti-b", "")
	raisers := []context.Context{audit.WithPolicyToken(ctx, runID, "T1"), apMCP(ctx, runID, "srvA", "jti-a"), apMCP(ctx, runID, "srvB", "jti-b")}
	want := []types.ApprovalPolicyStamp{{Generation: 1, Digest: "d1"}, {Digest: "d1", MCPServer: "srvA"}, {Digest: "d1", MCPServer: "srvB"}}
	rows := make([]types.ApprovalRequest, len(raisers))
	errs := make([]error, len(raisers))
	apRaceN(len(raisers), func(i int) {
		rows[i], errs[i] = apCreate(raisers[i], pg, runID, types.ApprovalEgressDomain, "same.example.com")
	})
	for i := range raisers {
		if errs[i] != nil || apStampOf(rows[i]) != want[i] {
			t.Errorf("raiser %d: %+v, %v; want its own row stamped %+v", i, apStampOf(rows[i]), errs[i], want[i])
		}
	}
	if n := apCount(t, ctx, pool, runID); n != len(raisers) {
		t.Errorf("rows = %d, want %d", n, len(raisers))
	}
}

// TestPG_ApprovalRacingStaleDecides: two decisions with no run claims race on one stale row. One returns the
// CANCELLED row with the refusal, the other ErrAlreadyDecided, and the row closes once.
func TestPG_ApprovalRacingStaleDecides(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	row := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "race.example.com")
	apEditInPlace(t, ctx, pool, runID)
	got := make([]types.ApprovalRequest, 2)
	errs := make([]error, 2)
	apRaceN(2, func(i int) { got[i], errs[i] = pg.DecideApproval(ctx, row.ID, apApprove) })
	refused, already := 0, 0
	for i, err := range errs {
		var refusal *types.ApprovalPolicyChangedError
		switch {
		case errors.As(err, &refusal) && got[i].State == types.ApprovalCancelled && refusal.CurrentGeneration == 2:
			refused++
		case errors.Is(err, store.ErrAlreadyDecided):
			already++
		default:
			t.Errorf("decide %d: %+v, %v", i, got[i], err)
		}
	}
	if refused != 1 || already != 1 {
		t.Errorf("refused=%d already decided=%d; want one each", refused, already)
	}
	if n := policyCloses(t, ctx, pool, row.ID); n != 1 {
		t.Errorf("closes = %d, want 1", n)
	}
}

// TestPG_ApprovalExemptRaiseTakesNoLock: with the run row held FOR NO KEY UPDATE (which an insert's foreign
// key check does not wait on, and a share lock does), an exempt raise lands at once, unstamped, on a run whose start
// is pending. A bound raise on the same run queues behind the holder, then is refused.
func TestPG_ApprovalExemptRaiseTakesNoLock(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID := apRun(t, ctx, pool, apGens(), "T1", "1:pending")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR NO KEY UPDATE`, runID); err != nil {
		t.Fatalf("hold the run: %v", err)
	}
	var exempt types.ApprovalRequest
	var eerr error
	exemptDone := make(chan struct{})
	go func() {
		defer close(exemptDone)
		exempt, eerr = apCreate(ctx, pg, runID, types.ApprovalHumanTakeover, "desk.example.com")
	}()
	select {
	case <-exemptDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the exempt raise waited on the held run row")
	}
	if eerr != nil || apStampOf(exempt) != (types.ApprovalPolicyStamp{}) {
		t.Fatalf("exempt raise: %+v, %v; want an unstamped row", apStampOf(exempt), eerr)
	}
	var berr error
	boundDone := make(chan struct{})
	go func() {
		defer close(boundDone)
		_, berr = apCreate(audit.WithPolicyToken(ctx, runID, "T1"), pg, runID, types.ApprovalEgressDomain, "bound.example.com")
	}()
	apAwaitBlocked(t, ctx, tx, boundDone, "the bound raise")
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the holder: %v", err)
	}
	<-boundDone
	if !errors.Is(berr, types.ErrApprovalPolicyUnknown) {
		t.Errorf("bound raise on a pending start: %v; want ErrApprovalPolicyUnknown", berr)
	}
}
